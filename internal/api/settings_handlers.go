package api

import (
	"encoding/json"
	"net/http"
	"strings"

	"github.com/Busnes-app/ky_server_base/internal/config"
	"github.com/Busnes-app/ky_server_base/internal/sso"
	"github.com/Busnes-app/ky_server_base/web"
)

type ThemeUpdateRequest struct {
	Theme string `json:"theme"`
}

// notExtra are settings extra_settings never carries: the logo is up to 1 MiB and is served at
// /app-icon.png; webhook records stay internal.
var notExtra = map[string]bool{brandLogoKey: true, sso.WebhookRecordKey: true}

func (s *Server) handleGetSettings(w http.ResponseWriter, r *http.Request) {
	theme, _ := s.store.Settings().GetSetting(r.Context(), "site_theme")
	if theme == "" {
		theme = "patina"
	}
	// The login screen must render: a read error shows the default name.
	name, err := s.effectiveName(r.Context())
	if err != nil {
		name = web.ProductName
	}

	// Public tier: what the login screen needs before a session exists.
	out := map[string]any{
		"app_name":         name,
		"app_url":          s.config.Server.AppURL,
		"theme":            theme,
		"captcha_provider": s.config.Captcha.Provider,
		"sso_enabled":      s.config.SSO.Enabled,
	}

	if s.config.Tenancy.IsMultiTenant() {
		out["sign_in_mode"] = "hosted"
		// Where the keyring handoff must come from: the browser checks the authorize URL's
		// origin and the redirect it will see against these, never against the page URL.
		out["keyring"] = map[string]string{"issuer": s.kyidentity.EffectiveIssuer(), "client_id": s.kyidentity.EffectiveClientID(), "redirect_uri": s.config.Server.AppURL + "/api/sso/kyidentity/callback"}
		w.Header().Set("Cache-Control", "no-store")
	} else if s.selfHostedSSO() {
		w.Header().Set("Cache-Control", "no-store")
		if len(s.kyidentity.SuiteEmailDomains(r.Context())) > 0 {
			out["sign_in_mode"] = "email"
		}
	}

	// While the tenancy freshness limit refuses tenant traffic, only the public tier is served.
	if s.tenancyStale(r.Context()) {
		s.writeJSON(w, http.StatusOK, out)
		return
	}
	user, sess, err := s.sessions.AuthenticateRequest(r)
	if err != nil && !definiteAuthAnswer(err) {
		s.writeUnavailable(w, err)
		return
	}
	if err == nil {
		out["version"] = config.AppVersion
	}
	if err != nil || (sess != nil && sess.ExportOnly) { // an export needs no more, whoever runs it
		s.writeJSON(w, http.StatusOK, out)
		return
	}

	out["scim_enabled"] = s.config.SCIM.Enabled
	out["db_driver"] = s.config.Database.Driver

	// extra_settings holds secrets such as the SCIM bearer token. The KyRecovery pairing
	// token is sealed at rest and never leaves the process in either form: an admin can see
	// that a recovery URL is set, never the token that authenticates to it.
	if user.Role == "admin" {
		settings, err := s.store.Settings().GetAllSettings(r.Context())
		if err != nil {
			s.writeError(w, http.StatusInternalServerError, "Failed to load settings")
			return
		}
		// By prefix, not by literal: the lib owns the token's key name, and a future
		// spelling must not leak by default.
		for k := range settings {
			if strings.HasPrefix(k, "installer.") || strings.HasPrefix(k, "kyrecovery_token") || notExtra[k] {
				delete(settings, k)
			}
		}
		out["extra_settings"] = settings
	}

	s.writeJSON(w, http.StatusOK, out)
}

func (s *Server) handleSetTheme(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		s.writeError(w, http.StatusMethodNotAllowed, "Method not allowed")
		return
	}

	var req ThemeUpdateRequest
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil || req.Theme == "" {
		s.writeError(w, http.StatusBadRequest, "Invalid theme")
		return
	}

	if err := s.store.Settings().SetSetting(r.Context(), "site_theme", req.Theme); err != nil {
		s.writeError(w, http.StatusInternalServerError, "Failed to save theme")
		return
	}

	s.writeJSON(w, http.StatusOK, map[string]string{"theme": req.Theme})
}
