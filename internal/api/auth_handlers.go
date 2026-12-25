package api

import (
	"encoding/json"
	"errors"
	"net/http"
	"strings"
	"time"

	"github.com/Busnes-app/ky-primitives/password"
	"github.com/Busnes-app/ky_server_base/internal/auth"
	"github.com/Busnes-app/ky_server_base/internal/crypto"
	"github.com/Busnes-app/ky_server_base/internal/store"
)

type LoginRequest struct {
	Username     string `json:"username"`
	Password     string `json:"password"`
	CaptchaToken string `json:"captcha_token,omitempty"`
}

type MFARequest struct {
	MFAToken string `json:"mfa_token"`
	Code     string `json:"code"`
}

// Failed password logins per loginFailWindow: loginFailLimit per account and client,
// loginFailCeiling per account from anywhere.
const (
	loginFailLimit   = 10
	loginFailCeiling = 100
	loginFailWindow  = 15 * time.Minute
)

func (s *Server) handlePoWChallenge(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		s.writeError(w, http.StatusMethodNotAllowed, "Method not allowed")
		return
	}

	challenge, err := auth.GeneratePoWChallenge(s.config.Captcha.DifficultyPoW, s.config.Security.SessionSecret)
	if err != nil {
		s.writeError(w, http.StatusInternalServerError, "Failed to generate PoW challenge")
		return
	}

	s.writeJSON(w, http.StatusOK, challenge)
}

func (s *Server) handleLogin(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		s.writeError(w, http.StatusMethodNotAllowed, "Method not allowed")
		return
	}
	if !s.allowClientAttempt("login", r, 20, time.Minute) {
		s.writeError(w, http.StatusTooManyRequests, "Too many login attempts")
		return
	}

	var req LoginRequest
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		s.writeError(w, http.StatusBadRequest, "Invalid request body")
		return
	}

	req.Username = strings.TrimSpace(req.Username)
	if req.Username == "" || req.Password == "" {
		s.writeError(w, http.StatusBadRequest, "Username and password are required")
		return
	}

	// Config refuses any provider other than "pow" and "none" at startup.
	if s.config.Captcha.Provider == "pow" && !s.pow.Spend(req.CaptchaToken, s.config.Security.SessionSecret) {
		s.writeError(w, http.StatusForbidden, "Security check failed. Please complete the CAPTCHA puzzle.")
		return
	}

	// Only local accounts sign in with a password; an SSO row with a case-variant name must
	// not shadow one.
	user, err := s.store.Users().GetLocalUserByUsername(r.Context(), req.Username)
	if err != nil {
		if errors.Is(err, store.ErrNotFound) {
			password.DummyVerify() // unknown names cost the same as wrong passwords
			s.writeError(w, http.StatusUnauthorized, "Invalid credentials")
			return
		}
		s.writeError(w, http.StatusInternalServerError, "Authentication error")
		return
	}
	// Only failures count. The lockout is per account and client, so an attacker's wrong
	// guesses cannot lock the owner out from elsewhere; the account-wide ceiling still bounds
	// guesses spread across many addresses. Checked before Verify, so a locked-out caller
	// learns nothing from a right password.
	pairKey := "login-fail:" + user.ID + ":" + s.clientKey(r)
	accountKey := "login-fail-user:" + user.ID
	if s.clientAttempts.blocked(pairKey, loginFailLimit) || s.accountAttempts.blocked(accountKey, loginFailCeiling) {
		s.writeError(w, http.StatusTooManyRequests, "Too many login attempts for this account")
		return
	}

	ok, err := password.Verify(req.Password, user.PasswordHash)
	if err != nil || !ok {
		s.clientAttempts.allow(pairKey, loginFailLimit, loginFailWindow)
		s.accountAttempts.allow(accountKey, loginFailCeiling, loginFailWindow)
		s.writeError(w, http.StatusUnauthorized, "Invalid credentials")
		return
	}
	if user.Status != "active" {
		s.writeError(w, http.StatusForbidden, "Account is disabled or inactive")
		return
	}

	// Check if MFA is required
	if user.TOTPEnabled {
		rawChallenge := crypto.RandomHex(32)
		if err := s.store.Sessions().CreateMFAChallenge(r.Context(), &store.MFAChallenge{
			TokenHash: crypto.SHA256Hex([]byte(rawChallenge)),
			UserID:    user.ID,
			ExpiresAt: time.Now().UTC().Add(5 * time.Minute),
		}, user.PasswordHash); err != nil {
			s.writeError(w, http.StatusInternalServerError, "Failed to start MFA verification")
			return
		}
		s.writeJSON(w, http.StatusOK, map[string]any{
			"mfa_required": true,
			"mfa_token":    rawChallenge,
			"methods":      []string{"totp", "recovery_code"},
		})
		return
	}

	// Issue active session
	sess, _, err := s.sessions.IssueSession(r.Context(), w, r, user)
	if err != nil {
		s.writeError(w, http.StatusInternalServerError, "Failed to issue session")
		return
	}

	_ = s.store.Audit().LogAudit(r.Context(), &store.AuditRecord{
		UserID:   user.ID,
		Action:   "auth.login",
		Resource: "session",
	})

	s.writeJSON(w, http.StatusOK, signedIn(user, sess))
}

func (s *Server) handleMFATOTP(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		s.writeError(w, http.StatusMethodNotAllowed, "Method not allowed")
		return
	}

	var req MFARequest
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		s.writeError(w, http.StatusBadRequest, "Invalid request body")
		return
	}
	// Key on the client alone. Nothing caller-supplied may reach the key: a token in the key
	// lets one client mint unbounded slots and starve every other window. Same shape as the
	// login limit above, so a client occupies one MFA slot no matter how it spends it.
	if !s.allowClientAttempt("mfa", r, 20, time.Minute) {
		s.writeError(w, http.StatusTooManyRequests, "Too many MFA attempts")
		return
	}

	userID, verifiedHash, err := s.store.Sessions().ConsumeMFAChallenge(r.Context(), crypto.SHA256Hex([]byte(req.MFAToken)))
	if err != nil {
		s.writeError(w, http.StatusUnauthorized, "Invalid or expired MFA transaction")
		return
	}
	// Per-account, so a botnet spread across many IPs cannot outrun the per-IP window. Each
	// guess already costs a fresh password login, since the challenge is consumed either way.
	if !s.allowAccountAttempt("mfa-user:"+userID, 5, 5*time.Minute) {
		s.writeError(w, http.StatusTooManyRequests, "Too many MFA attempts for this account")
		return
	}
	user, err := s.store.Users().GetUserByID(r.Context(), userID)
	if err != nil {
		s.writeError(w, http.StatusUnauthorized, "User not found")
		return
	}
	if user.Status != "active" || !user.TOTPEnabled || user.PasswordHash != verifiedHash {
		s.writeError(w, http.StatusForbidden, "Account is not eligible for MFA login")
		return
	}

	secretBytes, err := crypto.DecryptAESGCM(user.TOTPSecretEnc, s.config.Security.EncryptionKey)
	if err != nil {
		s.writeError(w, http.StatusInternalServerError, "Failed to decrypt MFA secret")
		return
	}

	counter, ok := auth.ValidateTOTP(string(secretBytes), req.Code)
	if !ok {
		s.writeError(w, http.StatusUnauthorized, "Invalid TOTP verification code")
		return
	}
	if err := s.store.Users().SpendTOTPCounter(r.Context(), user.ID, counter); err != nil {
		s.writeError(w, http.StatusUnauthorized, "TOTP code already used")
		return
	}

	sess, _, err := s.sessions.IssueSession(r.Context(), w, r, user)
	if err != nil {
		s.writeError(w, http.StatusInternalServerError, "Failed to issue session")
		return
	}

	_ = s.store.Audit().LogAudit(r.Context(), &store.AuditRecord{
		UserID:   user.ID,
		Action:   "auth.mfa_totp",
		Resource: "session",
	})

	s.writeJSON(w, http.StatusOK, signedIn(user, sess))
}

func (s *Server) handleMFARecovery(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		s.writeError(w, http.StatusMethodNotAllowed, "Method not allowed")
		return
	}

	var req MFARequest
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		s.writeError(w, http.StatusBadRequest, "Invalid request body")
		return
	}
	// Key on the client alone. Nothing caller-supplied may reach the key: a token in the key
	// lets one client mint unbounded slots and starve every other window. Same shape as the
	// login limit above, so a client occupies one MFA slot no matter how it spends it.
	if !s.allowClientAttempt("mfa", r, 20, time.Minute) {
		s.writeError(w, http.StatusTooManyRequests, "Too many MFA attempts")
		return
	}

	userID, verifiedHash, err := s.store.Sessions().ConsumeMFAChallenge(r.Context(), crypto.SHA256Hex([]byte(req.MFAToken)))
	if err != nil {
		s.writeError(w, http.StatusUnauthorized, "Invalid or expired MFA transaction")
		return
	}
	// Per-account, so a botnet spread across many IPs cannot outrun the per-IP window. Each
	// guess already costs a fresh password login, since the challenge is consumed either way.
	if !s.allowAccountAttempt("mfa-user:"+userID, 5, 5*time.Minute) {
		s.writeError(w, http.StatusTooManyRequests, "Too many MFA attempts for this account")
		return
	}
	user, err := s.store.Users().GetUserByID(r.Context(), userID)
	if err != nil {
		s.writeError(w, http.StatusUnauthorized, "User not found")
		return
	}
	if user.Status != "active" || !user.TOTPEnabled || user.PasswordHash != verifiedHash {
		s.writeError(w, http.StatusForbidden, "Account is not eligible for MFA login")
		return
	}

	updatedHashes, ok := auth.RedeemRecoveryCode(req.Code, user.RecoveryCodesHash)
	if !ok {
		s.writeError(w, http.StatusUnauthorized, "Invalid or already used recovery code")
		return
	}

	if err := s.store.Users().UpdateRecoveryCodes(r.Context(), user.ID, user.RecoveryCodesHash, updatedHashes); err != nil {
		s.writeError(w, http.StatusUnauthorized, "Recovery code was already used")
		return
	}

	sess, _, err := s.sessions.IssueSession(r.Context(), w, r, user)
	if err != nil {
		s.writeError(w, http.StatusInternalServerError, "Failed to issue session")
		return
	}

	_ = s.store.Audit().LogAudit(r.Context(), &store.AuditRecord{
		UserID:   user.ID,
		Action:   "auth.mfa_recovery_code",
		Resource: "session",
	})

	s.writeJSON(w, http.StatusOK, signedIn(user, sess))
}

func (s *Server) handleLogout(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		s.writeError(w, http.StatusMethodNotAllowed, "Method not allowed")
		return
	}
	user, sess, err := s.sessions.AuthenticateSignOut(r)
	if err != nil && !definiteAuthAnswer(err) {
		// Unknown whether the session exists: never report a sign-out that may not have happened.
		s.writeUnavailable(w, err)
		return
	}
	// A session the store could not delete stays valid: 503, so the browser says
	// the sign-out is not done and a retry really ends it.
	if err := s.sessions.RevokeSession(r.Context(), r); err != nil {
		s.writeUnavailable(w, err)
		return
	}
	// The browser names its push endpoint so it stops getting previews in the same request
	// that signs it out; a refused sign-out leaves push untouched.
	var body struct {
		PushEndpoint string `json:"push_endpoint"`
	}
	if sess != nil && json.NewDecoder(http.MaxBytesReader(w, r.Body, 8<<10)).Decode(&body) == nil && body.PushEndpoint != "" {
		tenantID := store.DefaultTenantID
		if s.config.Tenancy.IsMultiTenant() {
			tenantID = user.OrgID
		}
		_ = s.store.Chat().DeletePushSubscriptionByEndpoint(r.Context(), tenantID, sess.UserID, body.PushEndpoint)
	}
	if sess != nil && s.chatHub != nil {
		_ = s.chatHub.RevokeSession(r.Context(), sess.UserID, sess.TokenHash)
	}
	s.writeJSON(w, http.StatusOK, map[string]bool{"logged_out": true})
}

// meSignedOutLimit bounds what one address may ask about sessions that ended, a minute. A whole
// office can share an address; a browser over the limit asks again (429).
const meSignedOutLimit = 600

// signedIn is what a browser learns with a valid session. sign_in is the same for every page load of
// one sign-in, and prior_ended says that something had ended the session the browser held before: the
// page then deletes what it stored under another sign-in before it opens (web/src/localData.ts).
func signedIn(user *store.User, sess *store.Session) map[string]any {
	out := map[string]any{"authenticated": true, "user": user}
	if sess != nil && sess.SignIn != "" {
		out["sign_in"] = sess.SignIn
		if sess.PriorEnded {
			out["prior_ended"] = true
		}
	}
	return out
}

// POST /api/auth/data-deleted: the browser deleted what it had stored before this sign-in, so no page
// load of it does so again (prior_ended).
func (s *Server) handleDataDeleted(w http.ResponseWriter, r *http.Request) {
	_, sess, err := s.sessions.AuthenticateRequest(r)
	if err != nil {
		s.writeAuthError(w, err)
		return
	}
	if err := s.store.Sessions().ClearPriorEnded(r.Context(), sess.TokenHash); err != nil {
		s.writeUnavailable(w, err)
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

func (s *Server) handleMe(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Cache-Control", "no-store")
	user, sess, err := s.sessions.AuthenticateRequest(r)
	if err != nil && !definiteAuthAnswer(err) {
		// The store did not answer: not "signed out", which would end the client's session.
		s.writeUnavailable(w, err)
		return
	}
	if errors.Is(err, auth.ErrOrgInactive) {
		// Not "signed out", on which clients drop their keys: the session works again with the org.
		s.writeAuthError(w, err)
		return
	}
	if err != nil {
		// A native Bearer client must learn to drop its subkey; cookie answers stay unchanged.
		if strings.HasPrefix(r.Header.Get("Authorization"), "Bearer "+auth.NativeTokenPrefix) &&
			(errors.Is(err, store.ErrSessionRevoked) || errors.Is(err, store.ErrSessionExpired)) {
			s.writeAuthError(w, err)
			return
		}
		if !s.allowClientAttempt("me-signed-out", r, meSignedOutLimit, time.Minute) {
			w.Header().Set("Retry-After", "10")
			s.writeError(w, http.StatusTooManyRequests, "Too many requests")
			return
		}
		out := map[string]any{"authenticated": false}
		reason, rerr := s.sessions.EndReason(r, err)
		if rerr != nil {
			s.writeUnavailable(w, rerr)
			return
		}
		if reason != "" {
			out["reason"] = reason
		}
		s.writeJSON(w, http.StatusOK, out)
		return
	}

	// A browser that lost its CSRF cookie gets a new one here, so a sign-out it retries works.
	s.sessions.EnsureCSRFCookie(w, r, sess)
	out := signedIn(user, sess)
	// Hosted only, so a single-tenant answer is unchanged: what the sign-in said about the
	// keyring handoff ("expected" or "declined"), absent when it carried no key.
	if s.config.Tenancy.IsMultiTenant() && sess != nil && sess.KeyringState != keyringNone {
		out["keyring"] = map[int]string{keyringExpected: "expected", keyringDeclined: "declined"}[sess.KeyringState]
	}
	if sess != nil && sess.ExportOnly {
		out["export_only"] = true
	}
	s.writeJSON(w, http.StatusOK, out)
}
