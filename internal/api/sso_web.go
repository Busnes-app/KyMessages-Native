package api

import (
	"encoding/base64"
	"html/template"
	"net/http"
	"net/mail"
	"net/url"
	"strings"
	"time"

	"github.com/Busnes-app/ky_server_base/internal/auth"
	"golang.org/x/net/idna"
)

const (
	signInRoutePath = "/api/auth/sign-in-route"
	ssoLoginPath    = "/api/sso/kyidentity/login"
	ssoRecentCookie = "ky_sso_recent"
)

// Omit the mode for legacy password-only installs.
func (s *Server) webSignInMode() string {
	if s.config.Tenancy.IsMultiTenant() {
		return "hosted"
	}
	if s.kyidentity.SignInConfigured() {
		return "email"
	}
	return ""
}

func emailDomain(email string) string {
	if len(email) > 254 {
		return ""
	}
	addr, err := mail.ParseAddress(email)
	if err != nil || addr.Address != email {
		return ""
	}
	_, domain, _ := strings.Cut(email, "@")
	ascii, err := idna.Lookup.ToASCII(domain)
	if err != nil {
		return ""
	}
	return strings.ToLower(ascii)
}

func (s *Server) handleSignInRoute(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Cache-Control", "no-store")
	if s.webSignInMode() != "email" {
		s.writeError(w, http.StatusNotFound, "Unknown API endpoint")
		return
	}
	if !s.allowClientAttempt("login", r, 20, time.Minute) {
		s.writeError(w, http.StatusTooManyRequests, "Too many login attempts")
		return
	}
	var req struct {
		Email string `json:"email"`
	}
	if !jsonRequest(r) || !decodeStrict(w, r, &req) {
		s.writeError(w, http.StatusBadRequest, "Enter a valid email address")
		return
	}
	domain := emailDomain(strings.TrimSpace(req.Email))
	if domain == "" {
		s.writeError(w, http.StatusBadRequest, "Enter a valid email address")
		return
	}
	matches, err := s.kyidentity.IsSuiteEmailDomain(r.Context(), domain)
	if err != nil {
		s.writeError(w, http.StatusBadGateway, "Could not check the sign-in route")
		return
	}
	method := "password"
	if matches {
		method = "sso"
	}
	s.writeJSON(w, http.StatusOK, map[string]string{"method": method})
}

func webReturnPath(raw string) string {
	unsafe := func(r rune) bool { return r < 0x20 || r == 0x7f || r == '\\' }
	if len(raw) > 2048 || !strings.HasPrefix(raw, "/") || strings.HasPrefix(raw, "//") || strings.ContainsFunc(raw, unsafe) {
		return "/"
	}
	u, err := url.Parse(raw)
	if err != nil || u.Host != "" || strings.HasPrefix(u.Path, "//") || strings.ContainsFunc(u.Path, unsafe) {
		return "/"
	}
	return u.String()
}

func (s *Server) webSSOReturn(w http.ResponseWriter, r *http.Request, state string) string {
	name := "ky_return_" + state
	cookie, err := r.Cookie(auth.CookieName(name, s.config.Security))
	if err != nil {
		return ""
	}
	s.ssoCookie(w, name, "", -1)
	decoded, err := base64.RawURLEncoding.DecodeString(cookie.Value)
	if err != nil {
		return "/"
	}
	return webReturnPath(string(decoded))
}

var ssoErrorPage = template.Must(template.New("sso-error").Parse(`<!doctype html>
<html lang="en"><head><meta charset="utf-8"><meta name="viewport" content="width=device-width, initial-scale=1"><title>Sign-in didn’t finish</title></head>
<body><main><h1>Sign-in didn’t finish</h1><p>You can try signing in again.</p>
<a href="{{.}}" style="display:inline-block;padding:.5em .75em;border:1px solid currentColor;border-radius:.25em">Try again</a>
</main></body></html>`))

func (s *Server) writeSSOError(w http.ResponseWriter, status int, returnTo string) {
	action := "/login"
	params := url.Values{"return_to": {returnTo}}
	if s.config.Tenancy.IsMultiTenant() {
		action = ssoLoginPath
		params.Set("web", "1")
		params.Set("retry", "1")
	}
	w.Header().Set("Cache-Control", "no-store")
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	w.WriteHeader(status)
	_ = ssoErrorPage.Execute(w, action+"?"+params.Encode())
}
