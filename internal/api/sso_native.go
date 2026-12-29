package api

import (
	"crypto/sha256"
	"crypto/subtle"
	"encoding/base64"
	"errors"
	"fmt"
	"log"
	"net/http"
	"strings"
	"time"

	"github.com/Busnes-app/ky-primitives/keyringhandoff"
	"github.com/Busnes-app/ky_server_base/internal/config"
	"github.com/Busnes-app/ky_server_base/internal/crypto"
	"github.com/Busnes-app/ky_server_base/internal/sso"
	"github.com/Busnes-app/ky_server_base/internal/store"
)

const (
	ssoNativeStartPath          = "/api/sso/kyidentity/native/start"
	ssoNativeExchangePath       = "/api/sso/kyidentity/native/exchange"
	androidCallbackFallbackPath = "/auth/android/callback"
	androidAssetLinksPath       = "/.well-known/assetlinks.json"

	// nativeKeyringFlowTTL covers KyIdentity's 5-minute login + 10-minute keyringHandoffTTL
	// extension from now + 60 s code TTL + 60 s binding TTL + 60 s margin (18 minutes).
	nativeKeyringFlowTTL = 18 * time.Minute
)

const androidFallbackScript = `history.replaceState(null,"",location.pathname);`

var androidFallbackCSP = func() string {
	sum := sha256.Sum256([]byte(androidFallbackScript))
	hash := base64.StdEncoding.EncodeToString(sum[:])
	return fmt.Sprintf("default-src 'none'; script-src 'sha256-%s'; base-uri 'none'; form-action 'none'; frame-ancestors 'none'", hash)
}()

const androidFallbackHTML = `<!doctype html>
<html lang="en">
<head>
<meta charset="utf-8">
<meta name="viewport" content="width=device-width, initial-scale=1">
<meta name="referrer" content="no-referrer">
<title>Return to Krotri Chat</title>
</head>
<body>
<main>
  <h1>Sign-in did not open the app</h1>
  <p>Return to Krotri Chat and try signing in again.</p>
</main>
<script>` + androidFallbackScript + `</script>
</body>
</html>
`

func validPKCEChallenge(c string) bool {
	raw, err := base64.RawURLEncoding.Strict().DecodeString(c)
	return err == nil && len(raw) == sha256.Size
}

func validPKCEVerifier(v string) bool {
	if len(v) < 43 || len(v) > 128 {
		return false
	}
	for _, r := range v {
		if !((r >= 'a' && r <= 'z') || (r >= 'A' && r <= 'Z') || (r >= '0' && r <= '9') || strings.ContainsRune("-._~", r)) {
			return false
		}
	}
	return true
}

func s256Challenge(verifier string) string {
	sum := sha256.Sum256([]byte(verifier))
	return base64.RawURLEncoding.EncodeToString(sum[:])
}

// handleNativeKeyringStart starts a hosted Android OIDC + keyring_pk flow (multi-tenant only).
// Stores only SHA-256(keyring_pk) and enforces hierarchical IPv4 /32+/24 and IPv6 /64+/56+/48
// quotas with fair eviction so floods never lock out unrelated callers.
func (s *Server) handleNativeKeyringStart(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Cache-Control", "no-store")
	w.Header().Set("Referrer-Policy", "no-referrer")
	if !s.config.Tenancy.IsMultiTenant() || !s.config.SSO.Enabled {
		s.writeError(w, http.StatusNotFound, "Unknown API endpoint")
		return
	}
	if !jsonRequest(r) {
		s.writeError(w, http.StatusUnsupportedMediaType, "Content-Type must be application/json")
		return
	}
	prefixLeaf, prefixMid, prefixAgg := store.NativePrefixHierarchy(s.requestIP(r))
	if !s.clientAttempts.allow("sso-native-start:"+prefixLeaf, 20, time.Minute) {
		w.Header().Set("Retry-After", "60")
		s.writeError(w, http.StatusTooManyRequests, "Too many sign-in attempts")
		return
	}

	var req struct {
		KeyringPK           string `json:"keyring_pk"`
		CodeChallenge       string `json:"code_challenge"`
		CodeChallengeMethod string `json:"code_challenge_method"`
		Fresh               bool   `json:"fresh"`
	}
	if !decodeStrict(w, r, &req) {
		s.writeError(w, http.StatusBadRequest, "Invalid sign-in request")
		return
	}
	if keyringhandoff.ValidatePublicKey(req.KeyringPK) != nil ||
		req.CodeChallengeMethod != "S256" ||
		!validPKCEChallenge(req.CodeChallenge) {
		s.writeError(w, http.StatusBadRequest, "Invalid sign-in request")
		return
	}

	redirectURI := s.config.Server.AppURL + androidCallbackFallbackPath
	state := crypto.RandomHex(32)
	nonce := crypto.RandomHex(32)
	now := time.Now().UTC()

	authURL, err := s.kyidentity.BuildNativeKeyringAuthURL(r.Context(), redirectURI, state, req.CodeChallenge, nonce, req.KeyringPK, req.Fresh)
	if err != nil {
		log.Printf("[SSO] native keyring sign-in unavailable: %s", store.LogError(err))
		s.writeError(w, http.StatusBadGateway, "Suite sign-in is unavailable")
		return
	}

	flow := &store.NativeFlow{
		State:         state,
		Nonce:         nonce,
		CodeChallenge: req.CodeChallenge,
		KeyringPKHash: crypto.SHA256Hex([]byte(req.KeyringPK)),
		RedirectURI:   redirectURI,
		PrefixLeaf:    prefixLeaf,
		PrefixMid:     prefixMid,
		PrefixAgg:     prefixAgg,
		CreatedAt:     now.Unix(),
		ExpiresAt:     now.Add(nativeKeyringFlowTTL).Unix(),
	}
	if err := s.store.Sessions().CreateNativeFlow(r.Context(), flow, now); err != nil {
		if errors.Is(err, store.ErrNativeFlowQuota) {
			w.Header().Set("Retry-After", "60")
			s.writeError(w, http.StatusTooManyRequests, "Too many pending sign-in attempts")
			return
		}
		log.Printf("[SSO] failed to store native flow: %s", store.LogError(err))
		s.writeError(w, http.StatusServiceUnavailable, "Suite sign-in is unavailable")
		return
	}

	s.writeJSON(w, http.StatusOK, map[string]string{
		"authorize_url": authURL,
		"state":         state,
	})
}

// handleNativeKeyringExchange consumes a pending native flow, verifies PKCE S256 and
// SHA-256(keyring_pk), exchanges the code with KyIdentity, mints a Bearer session, and
// stores the single-use 60 s keyring binding.
func (s *Server) handleNativeKeyringExchange(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Cache-Control", "no-store")
	w.Header().Set("Referrer-Policy", "no-referrer")
	if !s.config.Tenancy.IsMultiTenant() || !s.config.SSO.Enabled {
		s.writeError(w, http.StatusNotFound, "Unknown API endpoint")
		return
	}
	if !jsonRequest(r) {
		s.writeError(w, http.StatusUnsupportedMediaType, "Content-Type must be application/json")
		return
	}
	prefixLeaf, _, _ := store.NativePrefixHierarchy(s.requestIP(r))
	if !s.clientAttempts.allow("sso-native-exchange:"+prefixLeaf, 20, time.Minute) {
		w.Header().Set("Retry-After", "60")
		s.writeError(w, http.StatusTooManyRequests, "Too many sign-in attempts")
		return
	}

	var req struct {
		Code         string `json:"code"`
		State        string `json:"state"`
		CodeVerifier string `json:"code_verifier"`
		KeyringPK    string `json:"keyring_pk"`
	}
	if !decodeStrict(w, r, &req) {
		s.writeError(w, http.StatusBadRequest, "Invalid sign-in exchange request")
		return
	}
	if req.Code == "" || len(req.Code) > 512 ||
		req.State == "" || len(req.State) > 128 ||
		!validPKCEVerifier(req.CodeVerifier) ||
		keyringhandoff.ValidatePublicKey(req.KeyringPK) != nil {
		s.writeError(w, http.StatusBadRequest, "Invalid sign-in exchange request")
		return
	}

	flow, err := s.store.Sessions().ConsumeNativeFlow(r.Context(), req.State, time.Now().UTC())
	if errors.Is(err, store.ErrNotFound) {
		s.writeError(w, http.StatusNotFound, "Invalid or expired sign-in state")
		return
	}
	if err != nil {
		s.writeError(w, http.StatusServiceUnavailable, "Suite sign-in is unavailable")
		return
	}

	gotChallenge := s256Challenge(req.CodeVerifier)
	gotPKHash := crypto.SHA256Hex([]byte(req.KeyringPK))
	if subtle.ConstantTimeCompare([]byte(gotChallenge), []byte(flow.CodeChallenge)) != 1 ||
		subtle.ConstantTimeCompare([]byte(gotPKHash), []byte(flow.KeyringPKHash)) != 1 {
		s.writeError(w, http.StatusBadRequest, "Sign-in verification failed")
		return
	}

	generation, err := s.store.Sessions().SSOGeneration(r.Context())
	if err != nil {
		s.writeError(w, http.StatusServiceUnavailable, "Suite sign-in is unavailable")
		return
	}
	claims, err := s.kyidentity.ExchangeCode(r.Context(), req.Code, req.CodeVerifier, flow.RedirectURI, flow.Nonce)
	if err != nil {
		if errors.Is(err, sso.ErrCodeExpired) {
			s.writeJSON(w, http.StatusBadRequest, map[string]string{
				"error": "Authorization code expired; try again",
				"code":  "code_expired",
			})
			return
		}
		log.Printf("[SSO] native KyIdentity code exchange failed: %s", store.LogError(err))
		s.writeError(w, http.StatusUnauthorized, "Suite sign-in failed; try again")
		return
	}

	managed, allowed, err := s.store.InstallerIdentity(r.Context(), claims.Issuer, claims.Subject)
	if err != nil || (managed && !allowed) {
		s.writeError(w, http.StatusForbidden, "Identity is not assigned")
		return
	}
	orgID := strings.TrimSpace(claims.OrgID)
	if !config.IsCanonicalUUID(orgID) {
		s.auditFailure(r.Context(), "", r, "sso.missing_org_id", "session", fmt.Sprintf("subject=%q", claims.Subject))
		s.writeError(w, http.StatusForbidden, "Valid organization claim (org_id) is required")
		return
	}
	if claims.ExportOnly { // the export runs in the browser only
		s.auditFailure(r.Context(), "", r, "sso.export_only_refused", "tenant:"+orgID, "")
		s.writeOrgInactive(w)
		return
	}
	tenant, settingUp, err := s.signInTenant(r.Context(), orgID)
	if errors.Is(err, store.ErrNotFound) && !settingUp {
		s.auditFailure(r.Context(), "", r, "sso.tenant_inactive", "tenant:"+orgID, `status="unlisted"`)
		s.writeOrgInactive(w)
		return
	}
	if err != nil && !settingUp {
		s.writeError(w, http.StatusInternalServerError, "Failed to verify organization")
		return
	}
	if !settingUp && (tenant.Status != store.TenantStatusActive || !tenant.DirectoryReady) {
		s.auditFailure(r.Context(), "", r, "sso.tenant_inactive", "tenant:"+orgID, fmt.Sprintf("status=%q", tenant.Status))
		s.writeOrgInactive(w)
		return
	}

	user, err := s.store.Users().GetUserBySSO(r.Context(), "kyidentity", claims.Subject)
	if settingUp { // nobody passes here
		if s.maySignInLater(user, err, orgID) {
			s.writeOrgSettingUp(w)
			return
		}
		s.auditFailure(r.Context(), "", r, "sso.tenant_inactive", "tenant:"+orgID, `status="unlisted"`)
		s.writeOrgInactive(w)
		return
	}
	if errors.Is(err, store.ErrNotFound) {
		if !s.config.SSO.AutoProvision {
			s.writeError(w, http.StatusForbidden, "User account not provisioned")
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
			OrgID:       orgID,
		}
		err = s.createSSOUser(r.Context(), user, store.SSOSession{Issuer: claims.Issuer, SID: claims.SessionID, IssuedAt: claims.IssuedAt, Generation: generation})
		if errors.Is(err, store.ErrNotFound) {
			s.writeError(w, http.StatusUnauthorized, "Suite sign-in failed; try again")
			return
		}
		if errors.Is(err, store.ErrSubjectErased) {
			s.writeError(w, http.StatusForbidden, "Identity is not assigned")
			return
		}
		if errors.Is(err, store.ErrUsernameTaken) {
			s.auditFailure(r.Context(), "", r, "sso.login_conflict", claims.Subject, fmt.Sprintf("subject=%q", claims.Subject))
			s.writeError(w, http.StatusConflict, fmt.Sprintf("KyIdentity username %q is held by another KyMessages account; ask an administrator", user.Username))
			return
		}
		if err != nil {
			s.writeError(w, http.StatusInternalServerError, "Failed to provision SSO user")
			return
		}
	} else if err != nil {
		s.writeError(w, http.StatusInternalServerError, "Failed to look up SSO user")
		return
	}
	if user.OrgID != orgID {
		s.auditFailure(r.Context(), user.ID, r, "sso.org_mismatch", "session", fmt.Sprintf("expected=%q got=%q", user.OrgID, orgID))
		s.writeError(w, http.StatusForbidden, "Account belongs to a different organization")
		return
	}
	if user.Status != "active" {
		s.auditFailure(r.Context(), user.ID, r, "sso.login_refused", "session", fmt.Sprintf("status=%q", user.Status))
		if user.Status == store.UserPaused {
			s.writeOrgInactive(w)
			return
		}
		s.writeError(w, http.StatusForbidden, "Account is disabled or inactive")
		return
	}
	if claims.KeyringHandoff && claims.KeyringOrgID != orgID {
		s.auditFailure(r.Context(), user.ID, r, "sso.keyring_org_mismatch", "session", "")
		s.writeError(w, http.StatusForbidden, "Suite sign-in failed; try again")
		return
	}

	sess, rawToken, err := s.sessions.IssueNativeSession(r.Context(), r, user, claims.AuthenticatedAt, store.SSOSession{
		Issuer:     claims.Issuer,
		SID:        claims.SessionID,
		IssuedAt:   claims.IssuedAt,
		Generation: generation,
		Role:       s.signInRole(claims, orgID, managed),
	})
	if errors.Is(err, store.ErrNotFound) { // their access ended meanwhile
		s.writeError(w, http.StatusUnauthorized, "Suite sign-in failed; try again")
		return
	}
	if err != nil {
		s.writeError(w, http.StatusInternalServerError, "Session creation failed")
		return
	}
	s.audit(r.Context(), user.ID, r, "sso.native_login", "session", "")
	s.afterSignInRole(r, sess, claims, orgID)
	if err := s.recordKeyringBinding(r.Context(), sess.TokenHash, claims, orgID, req.Code, flow.RedirectURI, flow.Nonce, req.KeyringPK); err != nil {
		log.Printf("[SSO] native keyring binding not recorded: %s", store.LogError(err))
	}

	s.writeJSON(w, http.StatusOK, map[string]any{
		"token":            rawToken,
		"user_id":          user.ID,
		"org_id":           orgID,
		"handoff_expected": claims.KeyringHandoff,
	})
}

// handleAndroidCallbackFallback is the fail-closed fallback page when Android does not intercept
// the App Link. It never reads code server-side, never mints a session, and clears #kh= immediately.
func (s *Server) handleAndroidCallbackFallback(w http.ResponseWriter, r *http.Request) {
	if !s.config.Tenancy.IsMultiTenant() {
		s.writeError(w, http.StatusNotFound, "Unknown API endpoint")
		return
	}
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	w.Header().Set("Cache-Control", "no-store")
	w.Header().Set("Pragma", "no-cache")
	w.Header().Set("Referrer-Policy", "no-referrer")
	w.Header().Set("Content-Security-Policy", androidFallbackCSP)
	w.WriteHeader(http.StatusOK)
	_, _ = w.Write([]byte(androidFallbackHTML))
}

// handleAndroidAssetLinks serves /.well-known/assetlinks.json with HTTP 200 and zero redirects
// when KY_ANDROID_ASSETLINKS_JSON is configured (resolved at config load time).
func (s *Server) handleAndroidAssetLinks(w http.ResponseWriter, r *http.Request) {
	raw := strings.TrimSpace(s.config.Server.AndroidAssetLinksJSON)
	if raw == "" {
		http.NotFound(w, r)
		return
	}
	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("Cache-Control", "public, max-age=3600")
	w.WriteHeader(http.StatusOK)
	_, _ = w.Write([]byte(raw))
}
