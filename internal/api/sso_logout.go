package api

import (
	"context"
	"errors"
	"mime"
	"net/http"
	"time"

	"github.com/Busnes-app/ky_server_base/internal/sso"
	"github.com/Busnes-app/ky_server_base/internal/store"
)

// orgStatusReadTimeout bounds the KyIdentity read a logout delivery waits for.
const orgStatusReadTimeout = 10 * time.Second

// refreshOrgStatus applies KyIdentity's current org list when this server still serves orgID: the
// logout can arrive before the next tenancy sync. An org already refused needs no read, so one
// delivery per member costs one read per org.
func (s *Server) refreshOrgStatus(ctx context.Context, orgID string) error {
	active, err := tenantActive(ctx, s.store, orgID)
	if err != nil || !active {
		return err
	}
	ctx, cancel := context.WithTimeout(ctx, orgStatusReadTimeout)
	defer cancel()
	return s.SyncTenancy(ctx, false)
}

// The token is this public route's only credential. All state changes are transactional.
func (s *Server) handleKyIdentityLogout(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Cache-Control", "no-store")
	if !s.config.SSO.Enabled {
		s.writeError(w, 404, "Unknown API endpoint")
		return
	}
	if !s.allowClientAttempt("sso-logout", r, 60, time.Minute) {
		s.writeError(w, 429, "Try again later")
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
	claims, err := s.kyidentity.VerifyLogout(r.Context(), r.PostForm.Get("logout_token"))
	if err != nil {
		s.writeError(w, 400, "Invalid logout token")
		return
	}
	if claims.Reason == sso.LogoutOrgNotActive && s.config.Tenancy.IsMultiTenant() {
		// Nobody signed out: the sessions stay, refused while the org is not active. A delivery
		// that comes after the org was resumed finds it active and changes nothing.
		if err := s.refreshOrgStatus(r.Context(), claims.OrgID); err != nil {
			s.writeError(w, 503, "Logout unavailable")
			return
		}
		s.writeJSON(w, 200, map[string]bool{"logged_out": false})
		return
	}
	apply, closeSockets := s.store.Sessions().ApplySSOLogout, s.chatHub.RevokeSession
	if claims.Reason == sso.LogoutSignInAgain {
		apply, closeSockets = s.store.Sessions().ApplySSOSignInAgain, s.chatHub.ExpireSession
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
	for _, hash := range hashes {
		_ = closeSockets(r.Context(), userID, hash)
	}
	s.audit(r.Context(), userID, r, "sso.logout", "session", "")
	s.writeJSON(w, 200, map[string]bool{"logged_out": true})
}
