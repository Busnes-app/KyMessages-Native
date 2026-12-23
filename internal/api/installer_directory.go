package api

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io"
	"log"
	"net/http"
	"strings"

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
	log.Printf("installer directory delivery not applied: %s", why)
	w.Header().Set("Retry-After", "5")
	s.writeError(w, http.StatusServiceUnavailable, "Directory temporarily unavailable")
}

func (s *Server) handleInstallerDirectory(w http.ResponseWriter, r *http.Request) {
	raw, err := io.ReadAll(io.LimitReader(r.Body, (64<<10)+1))
	if err != nil || len(raw) > 64<<10 {
		s.writeError(w, 400, "Invalid directory body")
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
			if role["value"] == "kymessage.admin" {
				admin = true
			}
		}
	}
	sum := sha256.Sum256(append([]byte(event.Type+"\x00"), raw...))
	digest := hex.EncodeToString(sum[:])
	ended, err := s.store.ApplyInstallerDirectory(r.Context(), s.config.SSO.KyIdentityIssuer, subject, event.Type, revision, digest, active, paused, admin, orgID)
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
	if ended != "" && paused {
		told = s.pauseUser(r.Context(), ended)
	} else if ended != "" {
		if s.chatHub != nil {
			_ = s.chatHub.RevokeUser(r.Context(), ended)
		}
		s.revokeAgentsForOwner(r.Context(), ended)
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
