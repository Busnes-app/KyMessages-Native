package api

import (
	"context"
	"encoding/base64"
	"errors"
	"fmt"
	"log"
	"net/http"
	"slices"
	"strings"
	"time"

	"github.com/Busnes-app/ky-primitives/keyringhandoff"
	"github.com/Busnes-app/ky-primitives/ssoroute"
	"github.com/Busnes-app/ky-primitives/syncauth"
	"github.com/Busnes-app/ky_server_base/internal/auth"
	"github.com/Busnes-app/ky_server_base/internal/config"
	"github.com/Busnes-app/ky_server_base/internal/crypto"
	"github.com/Busnes-app/ky_server_base/internal/sso"
	"github.com/Busnes-app/ky_server_base/internal/store"
	"golang.org/x/oauth2"
)

// keyringFlowTTL is how long a keyring_pk flow's cookies live: the browser keeps its seed for
// ten minutes (KyIdentity's handoff TTL), so the callback must still find them that long.
const keyringFlowTTL = 600

// ssoCookie sets (maxAge > 0) or deletes (maxAge < 0) one of the short-lived flow cookies.
// Path=/ because the __Host- prefix requires it.
func (s *Server) ssoCookie(w http.ResponseWriter, name, value string, maxAge int) {
	http.SetCookie(w, &http.Cookie{
		Name:     auth.CookieName(name, s.config.Security),
		Value:    value,
		Path:     "/",
		MaxAge:   maxAge,
		HttpOnly: true,
		Secure:   s.config.Security.CookieSecure,
		SameSite: http.SameSiteLaxMode,
	})
}

func (s *Server) handleKyIdentityLogin(w http.ResponseWriter, r *http.Request) {
	query := r.URL.Query()
	hosted := s.config.Tenancy.IsMultiTenant()
	web := hosted && query.Get("web") == "1"
	returnTo, _ := ssoroute.SafeReturnPath(query.Get("return_to"))
	var loginHint, keyringPK string
	retry := query.Get("retry") == "1"
	if query.Has(keyringhandoff.Param) {
		// The key would land in access logs and referrers: it travels in a POST body only.
		w.Header().Set("Cache-Control", "no-store")
		s.writeError(w, http.StatusBadRequest, "keyring_pk is accepted only in a POST body")
		return
	}
	if r.Method == http.MethodPost {
		w.Header().Set("Cache-Control", "no-store")
		if !hosted && !s.selfHostedSSO() {
			s.writeError(w, http.StatusNotFound, "Unknown API endpoint")
			return
		}
		if origin := r.Header.Get("Origin"); origin != "" && !sameOrigin(origin, s.config.Server.AppURL) {
			s.writeError(w, http.StatusForbidden, "Origin not allowed")
			return
		}
		var req struct {
			LoginHint string `json:"login_hint"`
			ReturnTo  string `json:"return_to"`
			KeyringPK string `json:"keyring_pk"`
			Retry     bool   `json:"retry"`
		}
		if !jsonRequest(r) || !decodeStrict(w, r, &req) {
			s.writeError(w, http.StatusBadRequest, "Invalid sign-in request")
			return
		}
		if hosted {
			// A hosted start always carries the browser's key, and its return path must stay
			// on this origin: #kh= follows a fragment-free redirect wherever it points.
			path, ok := ssoroute.SafeReturnPath(req.ReturnTo)
			if !ok || strings.Contains(req.ReturnTo, "#") || keyringhandoff.ValidatePublicKey(req.KeyringPK) != nil {
				s.writeError(w, http.StatusBadRequest, "Invalid sign-in request")
				return
			}
			web, keyringPK, returnTo, retry = true, req.KeyringPK, path, req.Retry
		} else if req.KeyringPK != "" {
			s.writeError(w, http.StatusBadRequest, "Invalid sign-in request")
			return
		} else {
			web = true
			returnTo, _ = ssoroute.SafeReturnPath(req.ReturnTo)
		}
		loginHint = req.LoginHint
	}
	fail := func(status int, message string) {
		if hosted && web && r.Method != http.MethodPost {
			s.writeSSOError(w, status, returnTo)
		} else {
			s.writeError(w, status, message)
		}
	}
	if !s.config.SSO.Enabled {
		fail(http.StatusNotFound, "Unknown API endpoint")
		return
	}
	var marker string
	if web {
		w.Header().Set("Cache-Control", "no-store")
		w.Header().Set("Referrer-Policy", "no-referrer")
		if hosted {
			key, now := s.ssoLoopKey(), time.Now()
			var recent string
			if c, err := r.Cookie(ssoRecentCookie); err == nil {
				recent = c.Value
			}
			if !retry && !ssoroute.ShouldAutoRedirect(key, recent, now, false) {
				fail(http.StatusTooManyRequests, "Suite sign-in already started")
				return
			}
			var err error
			marker, err = ssoroute.NewLoopMarker(key, now)
			if err != nil {
				fail(http.StatusServiceUnavailable, "Suite sign-in is unavailable")
				return
			}
		}
		if !s.allowClientAttempt("sso-start", r, 20, time.Minute) {
			fail(http.StatusTooManyRequests, "Too many login attempts")
			return
		}
	}
	state := crypto.RandomHex(16)
	nonce := crypto.RandomHex(16)
	verifier := oauth2.GenerateVerifier()

	redirectURI := fmt.Sprintf("%s/api/sso/kyidentity/callback", s.config.Server.AppURL)
	var authURL string
	var err error
	if keyringPK != "" {
		authURL, err = s.kyidentity.BuildKeyringAuthURL(r.Context(), redirectURI, state, verifier, nonce, keyringPK)
	} else {
		authURL, err = s.kyidentity.BuildAuthURL(r.Context(), redirectURI, state, verifier, nonce, query.Get("fresh") == "1", loginHint)
	}
	if err != nil {
		log.Printf("[SSO] KyIdentity sign-in unavailable: %s", store.LogError(err))
		fail(http.StatusBadGateway, "Suite sign-in is unavailable")
		return
	}

	// A keyring flow outlives the handoff screen's ten minutes, not the usual five.
	ttl := 300
	if keyringPK != "" {
		ttl = keyringFlowTTL
		s.ssoCookie(w, "ky_kpk_"+state, keyringPK, ttl)
	}
	s.ssoCookie(w, "ky_pkce_"+state, verifier, ttl)
	s.ssoCookie(w, "ky_nonce_"+state, nonce, ttl)
	if web {
		s.ssoCookie(w, "ky_return_"+state, base64.RawURLEncoding.EncodeToString([]byte(returnTo)), ttl)
		if hosted {
			writeSSOLoopCookie(w, marker, int(ssoroute.LoopWindow/time.Second))
		}
	}
	if r.Method == http.MethodPost {
		s.writeJSON(w, http.StatusOK, map[string]string{"authorization_url": authURL})
		return
	}
	http.Redirect(w, r, authURL, http.StatusFound)
}

// createSSOUser creates the account of a first sign-in. If the person got one after the caller
// looked for it, user becomes that account, for the caller to check like any other.
func (s *Server) createSSOUser(ctx context.Context, user *store.User, signIn store.SSOSession) error {
	err := s.store.Users().CreateSSOUser(ctx, user, signIn)
	if !errors.Is(err, store.ErrSubjectHasAccount) {
		return err
	}
	found, err := s.store.Users().GetUserBySSO(ctx, user.SSOProvider, user.SSOSubject)
	if err == nil {
		*user = *found
	}
	return err
}

// signInRole is the role a hosted sign-in gives (store.SSOSession.Role): administrator with
// sso.AdminAppRole in the staff organization, else an ordinary user. "" where the token does not
// decide: on a self-hosted server, and when kept is set.
func (s *Server) signInRole(claims *sso.IdentityClaims, orgID string, kept bool) string {
	switch {
	case kept || !s.config.Tenancy.IsMultiTenant():
		return ""
	case slices.Contains(claims.Roles, sso.AdminAppRole) && s.config.Tenancy.MayAdminister(orgID):
		return "admin"
	}
	return "user"
}

// afterSignInRole closes what a changed role ended, and records an administrator role that counts
// for nothing because the organization is a customer's.
func (s *Server) afterSignInRole(r *http.Request, sess *store.Session, claims *sso.IdentityClaims, orgID string) {
	if sess.RoleChanged {
		if err := s.checkUser(r.Context(), sess.UserID); err != nil {
			log.Printf("[SSO] connections after a changed role not closed yet: %s", store.LogError(err))
		}
	}
	if slices.Contains(claims.Roles, sso.AdminAppRole) && !s.config.Tenancy.MayAdminister(orgID) {
		s.audit(r.Context(), sess.UserID, r, "sso.customer_admin_ignored", "tenant:"+orgID, "")
	}
}

func (s *Server) handleKyIdentityCallback(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Cache-Control", "no-store")
	query := r.URL.Query()
	code, state := query.Get("code"), query.Get("state")
	returnTo := s.webSSOReturn(w, r, state)
	if returnTo == "" && s.config.Tenancy.IsMultiTenant() && strings.Contains(r.Header.Get("Accept"), "text/html") {
		returnTo = "/"
	}
	fail := func(status int, message string) {
		if returnTo != "" {
			s.writeSSOError(w, status, returnTo)
		} else {
			s.writeError(w, status, message)
		}
	}
	if !s.config.SSO.Enabled {
		fail(http.StatusNotFound, "Unknown API endpoint")
		return
	}

	cookie, err := r.Cookie(auth.CookieName("ky_pkce_"+state, s.config.Security))
	if err != nil || cookie.Value == "" {
		fail(http.StatusBadRequest, "Invalid or expired SSO state")
		return
	}
	verifier := cookie.Value
	nonceCookie, err := r.Cookie(auth.CookieName("ky_nonce_"+state, s.config.Security))
	if err != nil || nonceCookie.Value == "" {
		fail(http.StatusBadRequest, "Invalid or expired SSO nonce")
		return
	}
	var keyringPK string
	if c, err := r.Cookie(auth.CookieName("ky_kpk_"+state, s.config.Security)); err == nil && keyringhandoff.ValidatePublicKey(c.Value) == nil {
		keyringPK = c.Value
	}
	// One flow, one callback: the cookies go whatever the outcome.
	s.ssoCookie(w, "ky_pkce_"+state, "", -1)
	s.ssoCookie(w, "ky_nonce_"+state, "", -1)
	s.ssoCookie(w, "ky_kpk_"+state, "", -1)

	if returnTo != "" && (query.Has("error") || code == "") {
		fail(http.StatusBadRequest, "Suite sign-in did not finish")
		return
	}

	generation, err := s.store.Sessions().SSOGeneration(r.Context())
	if err != nil {
		fail(503, "Suite sign-in is unavailable")
		return
	}
	redirectURI := fmt.Sprintf("%s/api/sso/kyidentity/callback", s.config.Server.AppURL)
	claims, err := s.kyidentity.ExchangeCode(r.Context(), code, verifier, redirectURI, nonceCookie.Value)
	if err != nil {
		log.Printf("[SSO] KyIdentity code exchange failed: %s", store.LogError(err))
		fail(http.StatusUnauthorized, "Suite sign-in failed; try again")
		return
	}

	managed, allowed, err := s.store.InstallerIdentity(r.Context(), claims.Issuer, claims.Subject)
	if err != nil || (managed && !allowed) {
		fail(http.StatusForbidden, "Identity is not assigned")
		return
	}
	orgID := strings.TrimSpace(claims.OrgID)
	// An export-only token signs an existing person of an org that KyIdentity opened for export in
	// to auth.ExportRoutes. Any refusal is a suspended org's answer, and its audit row names the
	// org, never the person.
	exportOnly := claims.ExportOnly && s.config.Tenancy.IsMultiTenant()
	refuseExport := func() {
		s.auditFailure(r.Context(), "", r, "sso.export_only_refused", "tenant:"+orgID, "")
		fail(http.StatusForbidden, "Organization is suspended or inactive")
	}
	settingUp := false
	if s.config.Tenancy.IsMultiTenant() {
		if !config.IsCanonicalUUID(orgID) {
			s.auditFailure(r.Context(), "", r, "sso.missing_org_id", "session", fmt.Sprintf("subject=%q", claims.Subject))
			fail(http.StatusForbidden, "Valid organization claim (org_id) is required")
			return
		}
		var tenant *store.Tenant
		if exportOnly {
			tenant, err = s.store.Chat().GetTenant(r.Context(), orgID)
		} else {
			tenant, settingUp, err = s.signInTenant(r.Context(), orgID)
		}
		if exportOnly && (errors.Is(err, store.ErrNotFound) || err == nil && !tenant.ExportOpen) {
			refuseExport()
			return
		}
		if errors.Is(err, store.ErrNotFound) && !settingUp {
			s.auditFailure(r.Context(), "", r, "sso.tenant_inactive", "tenant:"+orgID, `status="unlisted"`)
			fail(http.StatusForbidden, "Organization is suspended or inactive")
			return
		}
		if err != nil && !settingUp {
			fail(http.StatusInternalServerError, "Failed to verify organization")
			return
		}
		if !exportOnly && !settingUp && (tenant.Status != store.TenantStatusActive || !tenant.DirectoryReady) {
			s.auditFailure(r.Context(), "", r, "sso.tenant_inactive", "tenant:"+orgID, fmt.Sprintf("status=%q", tenant.Status))
			fail(http.StatusForbidden, "Organization is suspended or inactive")
			return
		}
		if orgName := humanOrgName(claims.OrgName, orgID); orgName != "" && !exportOnly && !settingUp && orgName != tenant.DisplayName {
			if err := s.store.Chat().SetTenantDisplayName(r.Context(), orgID, orgName); err != nil {
				log.Printf("[SSO] failed to store org display name for %s: %s", orgID, store.LogError(err))
			}
		}
	}
	// Accounts are matched by subject only; a username never links to an existing account.
	user, err := s.store.Users().GetUserBySSO(r.Context(), "kyidentity", claims.Subject)
	if settingUp { // nobody passes here
		switch {
		case !s.maySignInLater(user, err, orgID):
			s.auditFailure(r.Context(), "", r, "sso.tenant_inactive", "tenant:"+orgID, `status="unlisted"`)
			fail(http.StatusForbidden, "Organization is suspended or inactive")
		case returnTo == "":
			s.writeOrgSettingUp(w)
		default:
			s.writeOrgSetUpPage(w, r, returnTo)
		}
		return
	}
	if errors.Is(err, store.ErrNotFound) {
		if exportOnly {
			refuseExport() // nobody without an account has anything to export
			return
		}
		if !s.config.SSO.AutoProvision {
			fail(http.StatusForbidden, "User account not provisioned")
			return
		}
		user = &store.User{
			ID:          fmt.Sprintf("usr_%s", crypto.RandomHex(12)),
			Username:    claims.PreferredUsername,
			Email:       claims.Email,
			DisplayName: claims.Name,
			Role:        "user",
			Status:      "active",
			SSOProvider: "kyidentity",
			SSOSubject:  claims.Subject,
		}
		if s.config.Tenancy.IsMultiTenant() {
			user.OrgID = orgID
		}
		err = s.createSSOUser(r.Context(), user, store.SSOSession{Issuer: claims.Issuer, SID: claims.SessionID, IssuedAt: claims.IssuedAt, Generation: generation})
		if errors.Is(err, store.ErrNotFound) {
			fail(http.StatusUnauthorized, "Suite sign-in failed; try again")
			return
		}
		if errors.Is(err, store.ErrSubjectErased) {
			fail(http.StatusForbidden, "Identity is not assigned")
			return
		}
		if errors.Is(err, store.ErrUsernameTaken) {
			log.Printf("[SSO] sign-in by %q refused: username conflict with another KyMessages account", claims.Subject)
			s.auditFailure(r.Context(), "", r, "sso.login_conflict", claims.Subject, fmt.Sprintf("subject=%q", claims.Subject))
			fail(http.StatusConflict, fmt.Sprintf("KyIdentity username %q is held by another KyMessages account; ask an administrator", user.Username))
			return
		}
		if err != nil {
			fail(http.StatusInternalServerError, "Failed to provision SSO user")
			return
		}
	} else if err != nil {
		fail(http.StatusInternalServerError, "Failed to look up SSO user")
		return
	}
	if s.config.Tenancy.IsMultiTenant() && user.OrgID != orgID {
		s.auditFailure(r.Context(), user.ID, r, "sso.org_mismatch", "session", fmt.Sprintf("expected=%q got=%q", user.OrgID, orgID))
		fail(http.StatusForbidden, "Account belongs to a different organization")
		return
	}
	if user.Status != "active" {
		s.auditFailure(r.Context(), user.ID, r, "sso.login_refused", "session", fmt.Sprintf("status=%q", user.Status))
		if user.Status == store.UserPaused {
			fail(http.StatusForbidden, "Organization is suspended or inactive")
			return
		}
		fail(http.StatusForbidden, "Account is disabled or inactive")
		return
	}

	// The handoff claim names this org; one that disagrees with the org_id claim is a forgery.
	if keyringPK != "" && s.config.Tenancy.IsMultiTenant() && claims.KeyringHandoff && claims.KeyringOrgID != orgID {
		s.auditFailure(r.Context(), user.ID, r, "sso.keyring_org_mismatch", "session", "")
		fail(http.StatusForbidden, "Suite sign-in failed; try again")
		return
	}

	// The session is as fresh as the IdP's signed auth_time; a missing one never passes step-up.
	sess, _, err := s.sessions.IssueFreshSession(r.Context(), w, r, user, claims.AuthenticatedAt, store.SSOSession{Issuer: claims.Issuer, SID: claims.SessionID, IssuedAt: claims.IssuedAt, Generation: generation, ExportOnly: exportOnly, Role: s.signInRole(claims, orgID, managed || exportOnly)})
	if errors.Is(err, store.ErrNotFound) { // their access ended meanwhile
		fail(http.StatusUnauthorized, "Suite sign-in failed; try again")
		return
	}
	if err != nil {
		fail(http.StatusInternalServerError, "Session creation failed")
		return
	}
	details := ""
	if exportOnly {
		details = "export_only=true"
	}
	s.audit(r.Context(), user.ID, r, "sso.login", "session", details)
	s.afterSignInRole(r, sess, claims, orgID)
	if keyringPK != "" && s.config.Tenancy.IsMultiTenant() {
		// Without a stored binding the browser stays locked and restarts sign-in; never a plaintext write.
		if err := s.recordKeyringBinding(r.Context(), sess.TokenHash, claims, orgID, code, redirectURI, nonceCookie.Value, keyringPK); err != nil {
			log.Printf("[SSO] keyring binding not recorded: %s", store.LogError(err))
		}
	}

	if returnTo == "" {
		http.Redirect(w, r, "/", http.StatusFound)
		return
	}
	if s.config.Tenancy.IsMultiTenant() {
		writeSSOLoopCookie(w, "", -1)
		s.ssoCookie(w, orgSetUpCookie, "", -1)
	}
	w.Header().Set("Location", returnTo)
	w.WriteHeader(http.StatusFound)
}

func (s *Server) handleKyIdentitySyncWebhook(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		s.writeError(w, http.StatusMethodNotAllowed, "Method not allowed")
		return
	}

	r, cancel := directoryTime(w, r)
	defer cancel()
	if _, err := s.store.Settings().GetSetting(r.Context(), store.InstallerConfigKey); err == nil {
		s.handleInstallerDirectory(w, r)
		return
	} else if !errors.Is(err, store.ErrNotFound) {
		s.directoryUnavailable(w, "setup unreadable")
		return
	}
	body, ok := s.directoryBody(w, r, 1<<20)
	if !ok {
		return
	}

	// 503 says that nothing is under way any more, so KyIdentity sends the event again and goes on. A
	// 500 makes it hold back everything about the person until an operator looks: only for a write
	// whose outcome the database did not tell.
	switch err := s.kyidentity.HandleSyncWebhook(r.Context(), syncauth.FromRequest(r), body); {
	case errors.Is(err, sso.ErrSyncUnauthorized):
		// The reason is derived from request headers; keep it on one log line.
		log.Printf("[SSO] directory webhook refused: %s", strings.NewReplacer("\n", "", "\r", "").Replace(err.Error()))
		s.writeError(w, http.StatusUnauthorized, "Directory webhook not authenticated")
		return
	case errors.Is(err, sso.ErrSyncMalformed):
		s.writeError(w, http.StatusBadRequest, err.Error())
		return
	case errors.Is(err, sso.ErrSyncUsernameConflict), errors.Is(err, sso.ErrSyncOrgMismatch):
		// Received and explained: KyIdentity fences a 500 as an uncertain write.
		s.writeError(w, http.StatusConflict, err.Error())
		return
	case errors.Is(err, sso.ErrSyncStaffOrgProtected):
		s.writeError(w, http.StatusForbidden, err.Error())
		return
	case errors.Is(err, store.ErrCommitUnknown):
		log.Printf("[SSO] directory delivery: outcome of the write unknown (%q)", store.ErrorCode(err))
		s.writeError(w, http.StatusInternalServerError, "Directory update outcome unknown")
		return
	case err != nil:
		why := "database error " + store.ErrorCode(err)
		if r.Context().Err() != nil {
			why = "out of time"
		}
		s.directoryUnavailable(w, why)
		return
	}

	if s.directoryChanged != nil {
		s.directoryChanged()
	}
	s.writeJSON(w, http.StatusOK, map[string]bool{"synced": true})
}
