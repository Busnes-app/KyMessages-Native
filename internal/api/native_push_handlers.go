package api

import (
	"encoding/json"
	"errors"
	"net/http"
	"strings"

	"github.com/Busnes-app/ky_server_base/internal/crypto"
	"github.com/Busnes-app/ky_server_base/internal/push"
	"github.com/Busnes-app/ky_server_base/internal/store"
)

// maxNativePushTargetsPerUser caps a user's ringing devices; the oldest last_ok_at goes.
const maxNativePushTargetsPerUser = 10

type nativePushRequest struct {
	Transport    string   `json:"transport"`
	Token        string   `json:"token"`
	P256DH       string   `json:"p256dh"`
	Auth         string   `json:"auth"`
	Capabilities []string `json:"capabilities"`
}

// validFCMToken accepts an FCM registration token's alphabet and size, nothing else.
func validFCMToken(t string) bool {
	if t == "" || len(t) > 4096 {
		return false
	}
	for _, c := range t {
		if !(c >= 'a' && c <= 'z' || c >= 'A' && c <= 'Z' || c >= '0' && c <= '9' || c == '-' || c == '_' || c == ':') {
			return false
		}
	}
	return true
}

// nativePushSession authenticates a native push call: a member's Bearer session (never a
// cookie, a bot token or a bot), its org admitted, within the per-user rate limit.
func (s *Server) nativePushSession(w http.ResponseWriter, r *http.Request) (*store.User, *store.Session, string, bool) {
	w.Header().Set("Cache-Control", "no-store")
	user, sess, ok := s.currentUser(w, r)
	if !ok {
		return nil, nil, "", false
	}
	// The session must be the one the Bearer token names: an empty "Bearer " header falls
	// back to the cookie in AuthenticateRequest, and a bot token's hash is prefixed.
	bearer := strings.TrimSpace(strings.TrimPrefix(r.Header.Get("Authorization"), "Bearer "))
	if !strings.HasPrefix(r.Header.Get("Authorization"), "Bearer ") || bearer == "" ||
		crypto.SHA256Hex([]byte(bearer)) != sess.TokenHash || user.Role == "bot" {
		s.writeError(w, http.StatusForbidden, "Native push needs a member's bearer session")
		return nil, nil, "", false
	}
	tenantID, ok := s.requireUserTenant(w, r, user)
	if !ok || !s.allowChatAction(w, user.ID, chatLimitRooms) {
		return nil, nil, "", false
	}
	return user, sess, tenantID, true
}

// PUT /api/v1/push/native registers this session's FCM token or UnifiedPush endpoint.
func (s *Server) handlePutNativePush(w http.ResponseWriter, r *http.Request) {
	user, sess, tenantID, ok := s.nativePushSession(w, r)
	if !ok {
		return
	}
	var req nativePushRequest
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 8<<10)).Decode(&req); err != nil {
		s.writeError(w, http.StatusBadRequest, "Invalid request body")
		return
	}
	ring := false
	for _, c := range req.Capabilities {
		ring = ring || c == store.NativeCapabilityRing
	}
	if !ring {
		s.writeError(w, http.StatusBadRequest, "Capability ring.v1 is required")
		return
	}
	t := &store.NativePushTarget{
		TenantID:     tenantID,
		UserID:       user.ID,
		SessionHash:  sess.TokenHash,
		Transport:    req.Transport,
		Token:        strings.TrimSpace(req.Token),
		Capabilities: store.NativeCapabilityRing,
	}
	switch req.Transport {
	case store.NativeTransportFCM:
		if !validFCMToken(t.Token) || req.P256DH != "" || req.Auth != "" {
			s.writeError(w, http.StatusBadRequest, "Invalid FCM registration")
			return
		}
	case store.NativeTransportUnifiedPush:
		if s.push == nil {
			s.writeError(w, http.StatusServiceUnavailable, "Web Push is disabled on this server")
			return
		}
		// Checked again at dial time by the Web Push sender.
		if _, err := push.ValidateEndpoint(t.Token, s.config != nil && s.config.Push.AllowPrivate); err != nil {
			s.writeError(w, http.StatusBadRequest, "Invalid or disallowed push endpoint URL")
			return
		}
		t.P256DH, t.Auth = strings.TrimSpace(req.P256DH), strings.TrimSpace(req.Auth)
		if _, _, err := push.ValidateSubscriptionKeys(t.P256DH, t.Auth); err != nil {
			s.writeError(w, http.StatusBadRequest, "Invalid push subscription keys")
			return
		}
	default:
		s.writeError(w, http.StatusBadRequest, "Unknown transport")
		return
	}
	_, err := s.store.Chat().UpsertNativePushTarget(r.Context(), t, maxNativePushTargetsPerUser)
	switch {
	case errors.Is(err, store.ErrNotFound):
		s.writeError(w, http.StatusUnauthorized, "Authentication required")
	case err != nil:
		// Includes a missing KY_ENCRYPTION_KEY: the token is never stored in plaintext.
		s.writeError(w, http.StatusServiceUnavailable, "Native push is unavailable on this server")
	default:
		w.WriteHeader(http.StatusNoContent)
	}
}

// DELETE /api/v1/push/native removes this session's target.
func (s *Server) handleDeleteNativePush(w http.ResponseWriter, r *http.Request) {
	_, sess, _, ok := s.nativePushSession(w, r)
	if !ok {
		return
	}
	if err := s.store.Chat().DeleteNativePushTarget(r.Context(), sess.TokenHash); err != nil {
		s.writeError(w, http.StatusInternalServerError, "Failed to remove push target")
		return
	}
	w.WriteHeader(http.StatusNoContent)
}
