package api

import (
	"crypto/hmac"
	"crypto/sha256"
	"encoding/base64"
	"html/template"
	"net/http"
	"net/url"
	"strings"
	"time"

	"github.com/Busnes-app/ky-primitives/ssoroute"
	"github.com/Busnes-app/ky_server_base/internal/auth"
)

const (
	signInRoutePath = "/api/auth/sign-in-route"
	ssoLoginPath    = "/api/sso/kyidentity/login"
	ssoRecentCookie = "__Host-ky_sso_recent"
)

func (s *Server) selfHostedSSO() bool {
	return !s.config.Tenancy.IsMultiTenant() && s.kyidentity.SignInConfigured()
}

func (s *Server) handleSignInRoute(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Cache-Control", "no-store")
	if !s.selfHostedSSO() {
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
	method := "password"
	if ssoroute.Decide(strings.TrimSpace(req.Email), s.kyidentity.SuiteEmailDomains(r.Context())) == ssoroute.SSO {
		method = "sso"
	}
	s.writeJSON(w, http.StatusOK, map[string]string{"method": method})
}

func (s *Server) ssoLoopKey() []byte {
	secret := s.config.Security.SessionSecret
	if len(secret) < sha256.Size {
		return nil
	}
	mac := hmac.New(sha256.New, []byte(secret))
	_, _ = mac.Write([]byte("kymessages:sso-loop:v1"))
	return mac.Sum(nil)
}

func writeSSOLoopCookie(w http.ResponseWriter, marker string, maxAge int) {
	http.SetCookie(w, &http.Cookie{
		Name: ssoRecentCookie, Value: marker, Path: "/", MaxAge: maxAge,
		HttpOnly: true, Secure: true, SameSite: http.SameSiteLaxMode,
	})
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
	returnTo, _ := ssoroute.SafeReturnPath(string(decoded))
	return returnTo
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
