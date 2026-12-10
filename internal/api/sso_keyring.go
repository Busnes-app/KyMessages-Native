package api

import (
	"context"
	"encoding/json"
	"net/http"
	"time"

	"github.com/Busnes-app/ky-primitives/keyringhandoff"
	"github.com/Busnes-app/ky_server_base/internal/sso"
	"github.com/Busnes-app/ky_server_base/internal/store"
)

const keyringBindingPath = "/api/auth/sso/keyring-binding"

// Keyring state on a session (sessions.keyring_expected): none (sign-in did not carry a key),
// expected (KyIdentity's ID token carried keyring_handoff) or declined (a keyring_pk flow whose
// token carried none: administrators, staff and export-only sessions bypass the handoff).
const (
	keyringNone = iota
	keyringExpected
	keyringDeclined
)

// recordKeyringBinding stores the single-use, 60-second binding the browser claims after the
// callback. The code and nonce here are spent coordinates, never keys; nothing logs them.
func (s *Server) recordKeyringBinding(ctx context.Context, tokenHash string, claims *sso.IdentityClaims, orgID, code, redirectURI, nonce, keyringPK string) error {
	b := keyringhandoff.Binding{
		HandoffExpected: claims.KeyringHandoff,
		Issuer:          claims.Issuer,
		OrgID:           orgID,
		UserID:          claims.Subject,
		ClientID:        claims.ClientID,
		RedirectURI:     redirectURI,
		Code:            code,
		Nonce:           nonce,
		KeyringPK:       keyringPK,
	}
	raw, err := json.Marshal(b)
	if err != nil {
		return err
	}
	state := keyringDeclined
	if b.HandoffExpected {
		state = keyringExpected
	}
	return s.store.Sessions().SetKeyringBinding(ctx, tokenHash, state, string(raw), time.Now().Add(keyringhandoff.BindingTTL))
}

// handleKeyringBinding hands the signed-in browser its binding once. A replay, an expired
// binding or a session that never carried a keyring_pk all answer 404.
func (s *Server) handleKeyringBinding(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Cache-Control", "no-store")
	if !s.config.Tenancy.IsMultiTenant() {
		s.writeError(w, http.StatusNotFound, "Unknown API endpoint")
		return
	}
	_, sess, err := s.sessions.AuthenticateRequest(r)
	if err != nil || sess == nil {
		s.writeError(w, http.StatusUnauthorized, "Not signed in")
		return
	}
	if !s.allowAccountAttempt("keyring-binding:"+sess.TokenHash, 10, time.Minute) {
		w.Header().Set("Retry-After", "60")
		s.writeError(w, http.StatusTooManyRequests, "Too many requests")
		return
	}
	raw, err := s.store.Sessions().ClaimKeyringBinding(r.Context(), sess.TokenHash)
	if err != nil {
		if err == store.ErrNotFound {
			s.writeError(w, http.StatusNotFound, "No keyring binding")
		} else {
			s.writeError(w, http.StatusServiceUnavailable, "Keyring binding unavailable")
		}
		return
	}
	w.Header().Set("Content-Type", "application/json")
	_, _ = w.Write([]byte(raw))
}
