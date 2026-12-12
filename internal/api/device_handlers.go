package api

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"time"

	"github.com/Busnes-app/ky_server_base/internal/devices"
	"github.com/Busnes-app/ky_server_base/internal/sso"
	"github.com/Busnes-app/ky_server_base/internal/store"
)

type VerifyDeviceRequest struct {
	Secret     string `json:"secret"`
	DeviceName string `json:"device_name"`
	Platform   string `json:"platform"`
	PushToken  string `json:"push_token,omitempty"`
}

func (s *Server) handlePairInit(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		s.writeError(w, http.StatusMethodNotAllowed, "Method not allowed")
		return
	}

	user, sess, err := s.sessions.AuthenticateRequest(r)
	if err != nil {
		s.writeAuthError(w, err)
		return
	}
	if user.Role == "bot" {
		s.writeError(w, http.StatusForbidden, "Bot accounts cannot pair devices")
		return
	}
	if !s.allowAccountAttempt("pair-init:"+user.ID, 10, time.Minute) {
		s.writeError(w, http.StatusTooManyRequests, "Too many pairing requests")
		return
	}

	res, err := s.pairing.InitPairingWithCeiling(r.Context(), user, sess.CreatedAt, sess.EffectiveHardExpiry(), sess.SSOSession)
	if err != nil {
		s.writeError(w, http.StatusInternalServerError, "Failed to initialize pairing")
		return
	}

	s.writeJSON(w, http.StatusOK, res)
}

func (s *Server) handlePairVerify(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		s.writeError(w, http.StatusMethodNotAllowed, "Method not allowed")
		return
	}

	var req VerifyDeviceRequest
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		s.writeError(w, http.StatusBadRequest, "Invalid request body")
		return
	}
	if !s.allowClientAttempt("pair", r, 10, time.Minute) {
		s.writeError(w, http.StatusTooManyRequests, "Too many pairing attempts")
		return
	}
	if len(req.DeviceName) > 255 || len(req.Platform) > 32 || len(req.PushToken) > 4096 {
		s.writeError(w, http.StatusBadRequest, "Device fields are too long")
		return
	}

	pairing, user, err := s.pairing.VerifyPairing(r.Context(), req.Secret, req.DeviceName, req.Platform, req.PushToken, s.identityAllowsPairing)
	switch {
	case errors.Is(err, devices.ErrPairingNotFound):
		s.writeError(w, http.StatusBadRequest, err.Error())
		return
	case errors.Is(err, errPairingDenied):
		s.writeError(w, http.StatusForbidden, "This account no longer has access")
		return
	case errors.Is(err, errIdentityUnavailable):
		s.writeError(w, http.StatusServiceUnavailable, "Could not confirm the account with KyIdentity; try again")
		return
	case err != nil:
		s.writeError(w, http.StatusInternalServerError, "Pairing failed")
		return
	}
	if pairing.UserID != "" && s.config.Tenancy.IsMultiTenant() && pairing.ParentHardExpiresAt.IsZero() {
		// Refuse legacy pending pairings with no recorded parent deadline rather than guessing.
		s.writeError(w, http.StatusBadRequest, devices.ErrPairingNotFound.Error())
		return
	}
	_ = s.store.Audit().LogAudit(r.Context(), &store.AuditRecord{
		UserID:    user.ID,
		Action:    "device.paired",
		Resource:  "session",
		Details:   "platform=" + auditValue(req.Platform),
		IPAddress: s.requestIP(r),
	})

	// Issue session token for the mobile device if pairing had user
	var sessionToken string
	if pairing.UserID != "" {
		// Pairing verifies no credentials, so the new session is only as fresh as its parent
		// and never outlives its parent's absolute hosted deadline.
		_, rawToken, err := s.sessions.IssueDerivedSession(r.Context(), w, r, user, pairing.AuthenticatedAt, pairing.ParentHardExpiresAt, pairing.SSOSession)
		if err != nil {
			if errors.Is(err, store.ErrSessionExpired) {
				s.writeAuthError(w, err)
				return
			}
			s.writeError(w, http.StatusInternalServerError, "Failed to issue paired session")
			return
		}
		sessionToken = rawToken
	}

	s.writeJSON(w, http.StatusOK, map[string]any{
		"paired":        true,
		"session_token": sessionToken,
		"device_name":   pairing.DeviceName,
	})
}

var (
	errPairingDenied       = errors.New("account no longer has access")
	errIdentityUnavailable = errors.New("kyidentity unavailable")
)

// identityAllowsPairing asks KyIdentity whether a KyIdentity account may still open this app.
// Pairing mints a fresh session without credentials, so without this a removed or disabled
// member could renew a session forever (audit F-2-05). Local accounts, and installs without
// KyIdentity, have no one to ask. It runs before the pairing is consumed, so a retry works.
func (s *Server) identityAllowsPairing(ctx context.Context, user *store.User) error {
	if user.SSOProvider != "kyidentity" || user.SSOSubject == "" {
		return nil
	}
	ok, err := s.kyidentity.MayOpen(ctx, user.SSOSubject)
	switch {
	case errors.Is(err, sso.ErrSuiteOff):
		return nil
	case err != nil:
		return errIdentityUnavailable
	case !ok:
		return errPairingDenied
	}
	return nil
}

// handlePairPoll takes the secret in a POST body: it is the credential pair/verify redeems for
// a session, so it must never sit in a URL where proxy and access logs keep it.
func (s *Server) handlePairPoll(w http.ResponseWriter, r *http.Request) {
	var req struct {
		Secret string `json:"secret"`
	}
	if !decodeStrict(w, r, &req) || req.Secret == "" {
		s.writeError(w, http.StatusBadRequest, "Request body must be {\"secret\": ...}")
		return
	}

	pairing, err := s.pairing.PollPairingStatus(r.Context(), req.Secret)
	if err != nil {
		s.writeError(w, http.StatusNotFound, "Pairing not found or expired")
		return
	}

	// The poll route is unauthenticated: project, never marshal the record. Secret, user_id
	// and push_token stay on the server.
	s.writeJSON(w, http.StatusOK, map[string]any{
		"status":      pairing.Status,
		"expires_at":  pairing.ExpiresAt.Unix(),
		"device_name": pairing.DeviceName,
	})
}
