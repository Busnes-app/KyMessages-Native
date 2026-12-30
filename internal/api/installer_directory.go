package api

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io"
	"log"
	"net/http"
	"strings"
	"time"

	"github.com/Busnes-app/ky-primitives/applysetup"
	"github.com/Busnes-app/ky-primitives/syncauth"
	"github.com/Busnes-app/ky_server_base/internal/auth"
	"github.com/Busnes-app/ky_server_base/internal/sso"
	"github.com/Busnes-app/ky_server_base/internal/store"
	protocol "github.com/elimity-com/scim"
)

// directoryUnavailable answers a directory delivery this server cannot take now, for a reason of
// its own: 503, so KyIdentity sends the same one again. why is logged: fixed text, since the cause
// may name the person.
func (s *Server) directoryUnavailable(w http.ResponseWriter, why string) {
	log.Printf("directory delivery not applied: %q", why)
	w.Header().Set("Retry-After", "5")
	s.writeError(w, http.StatusServiceUnavailable, "Directory temporarily unavailable")
}

// directoryAnswerTime is how long a directory delivery may take. KyIdentity waits 5 seconds, and
// takes no answer as a write that may still come: it then holds back everything about the person.
const directoryAnswerTime = 4 * time.Second

// directoryTime limits r, its body included, to directoryAnswerTime, counted from the first call.
func directoryTime(w http.ResponseWriter, r *http.Request) (*http.Request, context.CancelFunc) {
	end := time.Now().Add(directoryAnswerTime)
	if d, ok := r.Context().Deadline(); ok && d.Before(end) {
		end = d
	}
	_ = http.NewResponseController(w).SetReadDeadline(end) // a test's recorder has none
	ctx, cancel := context.WithDeadline(r.Context(), end)
	return r.WithContext(ctx), cancel
}

// directoryBody reads a delivery of at most limit bytes, or answers. A body that did not arrive is
// 503: a 400 is final for KyIdentity.
func (s *Server) directoryBody(w http.ResponseWriter, r *http.Request, limit int64) ([]byte, bool) {
	raw, err := io.ReadAll(http.MaxBytesReader(w, r.Body, limit))
	var tooLarge *http.MaxBytesError
	switch {
	case errors.As(err, &tooLarge):
		s.writeError(w, http.StatusBadRequest, "Directory body too large")
	case err != nil:
		s.directoryUnavailable(w, "body not received")
	}
	return raw, err == nil
}

func (s *Server) handleInstallerDirectory(w http.ResponseWriter, r *http.Request) {
	r, cancel := directoryTime(w, r)
	defer cancel()
	raw, ok := s.directoryBody(w, r, 64<<10)
	if !ok {
		return
	}
	if !s.config.SSO.Enabled || s.config.SSO.KyIdentityIssuer == "" || s.config.InstallerSSO == nil {
		s.directoryUnavailable(w, "setup missing")
		return
	}
	secret, err := applysetup.Secret(s.config.InstallerSSO.DirectorySecretFile)
	if err != nil || len(secret) < syncauth.MinKeyBytes {
		s.directoryUnavailable(w, "credential unavailable")
		return
	}
	event, err := syncauth.Verify([]byte(secret), syncauth.FromRequest(r), raw, syncauth.Options{})
	if err != nil {
		s.writeError(w, 401, "Invalid directory signature")
		return
	}
	orgID, err := sso.DirectoryOrg(raw, s.config.Tenancy)
	if err != nil {
		s.writeError(w, 400, "Invalid directory organization")
		return
	}
	var attrs protocol.ResourceAttributes
	if json.Unmarshal(raw, &attrs) != nil {
		s.writeError(w, 400, "Invalid directory resource")
		return
	}
	subject, _ := attrs["id"].(string)
	active, hasActive := attrs["active"].(bool)
	meta, _ := attrs["meta"].(map[string]any)
	version, _ := meta["version"].(string)
	revision := strings.TrimSuffix(strings.TrimPrefix(version, `W/"`), `"`)
	if version != `W/"`+revision+`"` || subject == "" || len(subject) > 256 || ((event.Type == "user.updated" || event.Type == "user.created" || event.Type == "user.mfa_reset") && !hasActive) {
		s.writeError(w, 400, "Invalid directory identity or revision")
		return
	}
	reason, _ := attrs["ky_reason"].(string)
	paused := !active && reason == sso.LogoutOrgNotActive && (event.Type == "user.created" || event.Type == "user.updated")
	admin := false
	if roles, ok := attrs["roles"].([]any); ok {
		for _, item := range roles {
			role, _ := item.(map[string]any)
			if role["value"] == sso.AdminAppRole {
				admin = true
			}
		}
	}
	sum := sha256.Sum256(append([]byte(event.Type+"\x00"), raw...))
	digest := hex.EncodeToString(sum[:])
	userID, again, err := s.store.ApplyInstallerDirectory(r.Context(), s.config.SSO.KyIdentityIssuer, subject, event.Type, revision, digest, active, paused, admin, orgID, sso.EventCutoff(attrs["ky_event_at"]))
	if err != nil {
		switch {
		case errors.Is(err, store.ErrDirectoryRefused):
			s.writeError(w, 422, "Directory revision or assigned identity refused")
		case errors.Is(err, store.ErrDirectoryState):
			s.directoryUnavailable(w, "retained state unreadable")
		default:
			s.directoryUnavailable(w, "store failed")
		}
		return
	}
	var told error
	if userID != "" {
		tell := s.endLive
		if paused {
			tell = s.pauseUser
		} else if again {
			tell = s.checkUser
		}
		told = sso.Within(r.Context(), func() error { return tell(r.Context(), userID) })
	}
	if s.directoryChanged != nil {
		s.directoryChanged()
	}
	if told != nil {
		s.directoryUnavailable(w, "live connections not told") // the repeat tells them again
		return
	}
	w.WriteHeader(http.StatusNoContent)
}
func (s *Server) handleInstallerNetwork(w http.ResponseWriter, r *http.Request) {
	trusted := auth.TrustedPeer(r, s.config.Security.TrustedProxies)
	scheme := "http"
	if r.TLS != nil {
		scheme = "https"
	}
	if trusted {
		switch r.Header.Get("X-Forwarded-Proto") {
		case "https", "http":
			scheme = r.Header.Get("X-Forwarded-Proto")
		}
	}
	w.Header().Set("Cache-Control", "no-store")
	s.writeJSON(w, 200, map[string]any{"clientIp": s.requestIP(r), "proxyHeadersTrusted": trusted, "scheme": scheme})
}
