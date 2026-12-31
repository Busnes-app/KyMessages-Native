package api

import (
	"context"
	"errors"
	"log"
	"mime"
	"net/http"
	"time"

	"github.com/Busnes-app/ky_server_base/internal/sso"
	"github.com/Busnes-app/ky_server_base/internal/store"
)

// orgStatusReadTimeout bounds the KyIdentity read a logout delivery waits for.
const orgStatusReadTimeout = 10 * time.Second

// refreshOrgStatus applies KyIdentity's current org list when this server still serves orgID: the
// logout can arrive before the next tenancy sync. KyIdentity sends one logout per member: an org
// already refused needs no read, and deliveries that wait share one.
func (s *Server) refreshOrgStatus(ctx context.Context, orgID string) error {
	active, err := tenantActive(ctx, s.store, orgID)
	if err != nil || !active {
		return err
	}
	ctx, cancel := context.WithTimeout(ctx, orgStatusReadTimeout)
	defer cancel()
	return s.orgStatus.do(ctx, orgStatusReadTimeout, func(ctx context.Context) error { return s.SyncTenancy(ctx, false) })
}

// refusedMeanwhile reports whether the person's requests are refused although their sessions stay:
// the org is not active by KyIdentity's current list, or the person is not (single mode has no org).
func (s *Server) refusedMeanwhile(ctx context.Context, userID, orgID string) (bool, error) {
	if s.config.Tenancy.IsMultiTenant() {
		if err := s.refreshOrgStatus(ctx, orgID); err != nil {
			return false, err
		}
		if active, err := tenantActive(ctx, s.store, orgID); err != nil || !active {
			return !active, err
		}
	}
	user, err := s.store.Users().GetUserByID(ctx, userID)
	if err != nil {
		return false, err
	}
	return user.Status != "active", nil
}

// A client gets 429 for its invalid tokens after logoutFailLimit of them within logoutFailWindow.
// logoutVerifySlots tokens are checked at a time. logoutKeysInterval is the least time between two
// reads of KyIdentity's keys; KyIdentity repeats a delivery after a minute.
const (
	logoutFailLimit    = 60
	logoutFailWindow   = time.Minute
	logoutVerifySlots  = 8
	logoutKeysInterval = 5 * time.Second
)

var errLogoutLimited = errors.New("too many invalid logout tokens")

// verifyLogout checks a delivery's token, if need be after reading KyIdentity's keys: without a slot,
// so tokens that wait for a slow KyIdentity hold up no other. sso.ErrLogoutUnchecked is an outage, or
// a key newer than the ones just read; it counts nothing.
func (s *Server) verifyLogout(ctx context.Context, key, token string) (*sso.LogoutClaims, error) {
	arrived := time.Now()
	claims, err := s.checkLogout(ctx, key, token, arrived)
	if errors.Is(err, sso.ErrLogoutUnchecked) {
		s.kyidentity.ReadLogoutKeys(ctx, s.logoutKeysEvery)
		claims, err = s.checkLogout(ctx, key, token, arrived)
	}
	return claims, err
}

// checkLogout limits only invalid tokens. A valid one always passes, whatever else came from the same
// address (a proxy's, say): KyIdentity sends one logout per session, very many at once when an org is
// suspended, and gives up on a delivery refused too often. Each replica counts in its own memory.
func (s *Server) checkLogout(ctx context.Context, key, token string, arrived time.Time) (*sso.LogoutClaims, error) {
	select {
	case s.logoutVerifies <- struct{}{}:
	case <-ctx.Done():
		return nil, sso.ErrLogoutUnchecked
	}
	defer func() { <-s.logoutVerifies }()
	claims, err := s.kyidentity.VerifyLogout(ctx, token, arrived)
	if err != nil && !errors.Is(err, sso.ErrLogoutUnchecked) && !s.logoutFails.allow(key, logoutFailLimit, logoutFailWindow) {
		return nil, errLogoutLimited
	}
	return claims, err
}

// The token is this public route's only credential. All state changes are transactional.
func (s *Server) handleKyIdentityLogout(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Cache-Control", "no-store")
	if !s.config.SSO.Enabled {
		s.writeError(w, 404, "Unknown API endpoint")
		return
	}
	media, _, err := mime.ParseMediaType(r.Header.Get("Content-Type"))
	if err != nil || media != "application/x-www-form-urlencoded" {
		s.writeError(w, 400, "Expected logout token form")
		return
	}
	r.Body = http.MaxBytesReader(w, r.Body, 64<<10)
	if err := r.ParseForm(); err != nil || len(r.PostForm["logout_token"]) != 1 {
		s.writeError(w, 400, "Expected one logout token")
		return
	}
	claims, err := s.verifyLogout(r.Context(), "sso-logout:"+s.clientKey(r), r.PostForm.Get("logout_token"))
	if errors.Is(err, errLogoutLimited) {
		s.writeError(w, 429, "Try again later")
		return
	}
	if errors.Is(err, sso.ErrLogoutUnchecked) {
		s.writeError(w, 503, "Logout unavailable")
		return
	}
	if err != nil {
		s.writeError(w, 400, "Invalid logout token")
		return
	}
	switch marker, before, err := claims.Marker(); {
	case err != nil:
		s.writeError(w, 400, "Logout token refused")
		return
	case marker == sso.LogoutAgents:
		s.endOwnerAgentTokens(w, r, claims, before)
		return
	case marker == sso.LogoutUnknownMarker: // never a logout of the person
		s.writeJSON(w, 200, map[string]bool{"logged_out": false})
		return
	}
	if claims.Reason == sso.LogoutOrgNotActive {
		// Nobody signed out: the sessions stay, refused while the org is not active or the person is
		// store.UserPaused. A sign-in to export is made while the org is not active, so it ends in any
		// case. The subject must belong to the token's org, as for a sign-out.
		userID, err := s.store.Sessions().EndExportSessions(r.Context(), s.kyidentity.EffectiveIssuer(), claims.Subject, claims.OrgID, claims.SID, claims.IssuedAt)
		if errors.Is(err, store.ErrNotFound) {
			s.writeError(w, 400, "Logout token refused")
			return
		}
		refused := false
		if err == nil && userID != "" {
			refused, err = s.refusedMeanwhile(r.Context(), userID, claims.OrgID)
		}
		if err != nil {
			s.writeError(w, 503, "Logout unavailable")
			return
		}
		if refused {
			s.writeJSON(w, 200, map[string]bool{"logged_out": false})
			return
		}
		// Nothing refuses the person yet: the directory update that pauses them may be late or lost.
		// Until it comes only the end of the sessions does: as expired, so apps and browsers keep their data. A
		// person unknown here gets the fence that refuses a first sign-in already under way.
	}
	apply, closeSockets := s.store.Sessions().ApplySSOLogout, s.chatHub.RevokeSession
	switch claims.Reason {
	case sso.LogoutSignInAgain:
		apply, closeSockets = s.store.Sessions().ApplySSOSignInAgain, s.chatHub.ExpireSession
		if claims.Restored { // no auth.revoked for a browser: it asks /api/auth/me, as after a session that ran out
			apply, closeSockets = s.store.Sessions().ApplySSORestored, s.chatHub.RenewSession
		}
	case sso.LogoutOrgNotActive:
		apply, closeSockets = s.store.Sessions().ApplySSOOrgPause, s.chatHub.RenewSession
	}
	userID, hashes, err := apply(r.Context(), s.kyidentity.EffectiveIssuer(), claims.Subject, claims.OrgID, claims.SID, claims.JTI, claims.IssuedAt)
	if errors.Is(err, store.ErrNotFound) || errors.Is(err, store.ErrAlreadyExists) {
		s.writeError(w, 400, "Logout token refused")
		return
	}
	if err != nil {
		s.writeError(w, 503, "Logout unavailable")
		return
	}
	if claims.Reason == sso.LogoutOrgNotActive && len(hashes) > 0 {
		if err := s.calls.RemoveUser(r.Context(), userID); err != nil {
			log.Printf("[CALL] SFU room retirement after a logout remains pending")
		}
	}
	for _, hash := range hashes {
		_ = closeSockets(r.Context(), userID, hash)
	}
	s.audit(r.Context(), userID, r, "sso.logout", "session", "")
	s.writeJSON(w, 200, map[string]bool{"logged_out": true})
}
