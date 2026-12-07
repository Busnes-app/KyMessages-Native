package api

import (
	"encoding/base64"
	"errors"
	"fmt"
	"io"
	"log"
	"net/http"
	"strings"
	"time"

	"github.com/Busnes-app/ky-primitives/ssoroute"
	"github.com/Busnes-app/ky-primitives/syncauth"
	"github.com/Busnes-app/ky_server_base/internal/auth"
	"github.com/Busnes-app/ky_server_base/internal/config"
	"github.com/Busnes-app/ky_server_base/internal/crypto"
	"github.com/Busnes-app/ky_server_base/internal/sso"
	"github.com/Busnes-app/ky_server_base/internal/store"
	"golang.org/x/oauth2"
)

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
	var loginHint string
	if r.Method == http.MethodPost {
		w.Header().Set("Cache-Control", "no-store")
		if !s.selfHostedSSO() {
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
		}
		if !jsonRequest(r) || !decodeStrict(w, r, &req) {
			s.writeError(w, http.StatusBadRequest, "Invalid sign-in request")
			return
		}
		web = true
		loginHint = req.LoginHint
		returnTo, _ = ssoroute.SafeReturnPath(req.ReturnTo)
	}
	fail := func(status int, message string) {
		if hosted && web {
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
			if query.Get("retry") != "1" && !ssoroute.ShouldAutoRedirect(key, recent, now, false) {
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
	authURL, err := s.kyidentity.BuildAuthURL(r.Context(), redirectURI, state, verifier, nonce, query.Get("fresh") == "1", loginHint)
	if err != nil {
		log.Printf("[SSO] KyIdentity sign-in unavailable: %v", err)
		fail(http.StatusBadGateway, "Suite sign-in is unavailable")
		return
	}

	s.ssoCookie(w, "ky_pkce_"+state, verifier, 300)
	s.ssoCookie(w, "ky_nonce_"+state, nonce, 300)
	if web {
		s.ssoCookie(w, "ky_return_"+state, base64.RawURLEncoding.EncodeToString([]byte(returnTo)), 300)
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
	// One flow, one callback: the cookies go whatever the outcome.
	s.ssoCookie(w, "ky_pkce_"+state, "", -1)
	s.ssoCookie(w, "ky_nonce_"+state, "", -1)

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
		log.Printf("[SSO] KyIdentity code exchange failed: %v", err)
		fail(http.StatusUnauthorized, "Suite sign-in failed; try again")
		return
	}

	managed, allowed, err := s.store.InstallerIdentity(r.Context(), claims.Issuer, claims.Subject)
	if err != nil || (managed && !allowed) {
		fail(http.StatusForbidden, "Identity is not assigned")
		return
	}
	orgID := strings.TrimSpace(claims.OrgID)
	if s.config.Tenancy.IsMultiTenant() {
		if !config.IsCanonicalUUID(orgID) {
			s.audit(r.Context(), "", r, "sso.missing_org_id", "session", fmt.Sprintf("subject=%q", claims.Subject))
			fail(http.StatusForbidden, "Valid organization claim (org_id) is required")
			return
		}
		// An export-only token (the org is deletion_scheduled) gets no session: KyMessages has no
		// export route, and the server holds only ciphertext of encrypted rooms. Same answer as
		// a suspended org; the audit row names the org, never the person.
		if claims.ExportOnly {
			s.audit(r.Context(), "", r, "sso.export_only_refused", "tenant:"+orgID, "")
			fail(http.StatusForbidden, "Organization is suspended or inactive")
			return
		}
		tenant, err := s.store.Chat().GetTenant(r.Context(), orgID)
		if errors.Is(err, store.ErrNotFound) {
			fail(http.StatusForbidden, "Organization is suspended or inactive")
			return
		}
		if err != nil {
			fail(http.StatusInternalServerError, "Failed to verify organization")
			return
		}
		if tenant.Status != store.TenantStatusActive || !tenant.DirectoryReady {
			s.audit(r.Context(), "", r, "sso.tenant_inactive", "tenant:"+orgID, fmt.Sprintf("status=%q", tenant.Status))
			fail(http.StatusForbidden, "Organization is suspended or inactive")
			return
		}
		if orgName := humanOrgName(claims.OrgName, orgID); orgName != "" && orgName != tenant.DisplayName {
			if err := s.store.Chat().SetTenantDisplayName(r.Context(), orgID, orgName); err != nil {
				log.Printf("[SSO] failed to store org display name for %s: %v", orgID, err)
			}
		}
	}
	// Accounts are matched by subject only; a username never links to an existing account.
	user, err := s.store.Users().GetUserBySSO(r.Context(), "kyidentity", claims.Subject)
	if errors.Is(err, store.ErrNotFound) {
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
		err = s.store.Users().CreateUser(r.Context(), user)
		if errors.Is(err, store.ErrSubjectErased) {
			fail(http.StatusForbidden, "Identity is not assigned")
			return
		}
		if errors.Is(err, store.ErrUsernameTaken) {
			log.Printf("[SSO] sign-in by %q refused: username %q is held by another KyMessages account", claims.Subject, user.Username)
			s.audit(r.Context(), "", r, "sso.login_conflict", user.Username, fmt.Sprintf("subject=%q", claims.Subject))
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
		s.audit(r.Context(), user.ID, r, "sso.org_mismatch", "session", fmt.Sprintf("expected=%q got=%q", user.OrgID, orgID))
		fail(http.StatusForbidden, "Account belongs to a different organization")
		return
	}
	if user.Status != "active" {
		s.audit(r.Context(), user.ID, r, "sso.login_refused", "session", fmt.Sprintf("status=%q", user.Status))
		fail(http.StatusForbidden, "Account is disabled or inactive")
		return
	}

	// The session is as fresh as the IdP's signed auth_time; a missing one never passes step-up.
	_, _, err = s.sessions.IssueDerivedSession(r.Context(), w, r, user, claims.AuthenticatedAt, store.SSOSession{Issuer: claims.Issuer, SID: claims.SessionID, IssuedAt: claims.IssuedAt, Generation: generation})
	if err != nil {
		fail(http.StatusInternalServerError, "Session creation failed")
		return
	}
	s.audit(r.Context(), user.ID, r, "sso.login", "session", "")

	if returnTo == "" {
		http.Redirect(w, r, "/", http.StatusFound)
		return
	}
	if s.config.Tenancy.IsMultiTenant() {
		writeSSOLoopCookie(w, "", -1)
	}
	w.Header().Set("Location", returnTo)
	w.WriteHeader(http.StatusFound)
}

func (s *Server) handleKyIdentitySyncWebhook(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		s.writeError(w, http.StatusMethodNotAllowed, "Method not allowed")
		return
	}

	if _, err := s.store.Settings().GetSetting(r.Context(), store.InstallerConfigKey); err == nil {
		s.handleInstallerDirectory(w, r)
		return
	} else if !errors.Is(err, store.ErrNotFound) {
		s.writeError(w, 503, "Directory unavailable")
		return
	}
	body, err := io.ReadAll(r.Body)
	if err != nil {
		s.writeError(w, http.StatusBadRequest, "Failed to read request body")
		return
	}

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
	case err != nil:
		s.writeError(w, http.StatusInternalServerError, "Directory update failed")
		return
	}

	if s.directoryChanged != nil {
		s.directoryChanged()
	}
	s.writeJSON(w, http.StatusOK, map[string]bool{"synced": true})
}
