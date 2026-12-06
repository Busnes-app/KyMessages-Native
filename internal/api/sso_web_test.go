package api_test

import (
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"
	"time"

	"github.com/Busnes-app/ky-primitives/ssoroute"
	"github.com/Busnes-app/ky_server_base/internal/api"
	"github.com/Busnes-app/ky_server_base/internal/auth"
	"github.com/Busnes-app/ky_server_base/internal/config"
	"github.com/Busnes-app/ky_server_base/internal/store"
)

const testSSOStart = "/api/sso/kyidentity/login"
const signInRoute = "/api/auth/sign-in-route"

func webSignInRequest(srv http.Handler, method, path string, cookies ...*http.Cookie) *httptest.ResponseRecorder {
	r := httptest.NewRequest(method, path, nil)
	r.Header.Set("Accept", "text/html")
	for _, cookie := range cookies {
		r.AddCookie(cookie)
	}
	w := httptest.NewRecorder()
	srv.ServeHTTP(w, r)
	return w
}

func TestHostedWebSSORoundTrip(t *testing.T) {
	t.Parallel()
	_, st, cfg := setupTestServer(t)
	cfg.Tenancy = config.TenancyConfig{Mode: config.TenancyMulti}
	cfg.SSO.AutoProvision = true
	idp := newFakeIdP(t, cfg)
	srv := api.NewServer(cfg, st)
	const org = "00000000-0000-4000-8000-0000000000e6"
	admitOrg(t, st, org)

	settings := webSignInRequest(srv, "GET", "/api/settings")
	if !strings.Contains(settings.Body.String(), `"sign_in_mode":"hosted"`) || settings.Header().Get("Cache-Control") != "no-store" {
		t.Fatalf("hosted settings: %d %s", settings.Code, settings.Body.String())
	}
	const deepLink = "/console?view=chat#room=welcome"
	start := func(returnTo string) *httptest.ResponseRecorder {
		w := webSignInRequest(srv, "GET", testSSOStart+"?web=1&return_to="+url.QueryEscape(returnTo))
		if w.Code != http.StatusFound || !strings.HasPrefix(w.Header().Get("Location"), idp.issuer+"/authorize?") {
			t.Fatalf("SSO start: %d %s", w.Code, w.Body.String())
		}
		return w
	}
	claims := map[string]any{"sub": "hosted-web", "preferred_username": "hosted-web", "org_id": org}
	t.Run("return path", func(t *testing.T) {
		for _, tc := range []struct{ in, want string }{
			{deepLink, deepLink},
			{"/console?view=%25", "/"},
			{"https://unrelated.invalid/", "/"},
			{"//unrelated.invalid/", "/"},
			{"/%2Funrelated.invalid/", "/"},
			{`/\unrelated.invalid/`, "/"},
		} {
			w := idp.completeSignIn(srv, start(tc.in), claims)
			if loc := w.Header().Get("Location"); w.Code != http.StatusFound || loc != tc.want || sessionCookie(w) == nil {
				t.Errorf("return for %q: status %d, Location %q, want %q with a session", tc.in, w.Code, loc, tc.want)
			}
			if c := loopCookie(w); c == nil || c.MaxAge >= 0 {
				t.Errorf("successful callback did not clear loop marker: %v", c)
			}
		}

	})
	t.Run("loop guard", func(t *testing.T) {
		c := loopCookie(start(deepLink))
		if c == nil || !c.HttpOnly || !c.Secure || c.Domain != "" || c.Path != "/" ||
			c.SameSite != http.SameSiteLaxMode || c.MaxAge != int(ssoroute.LoopWindow/time.Second) {
			t.Fatalf("loop cookie must be short-lived and host-only: %v", c)
		}
		path := testSSOStart + "?web=1&return_to=" + url.QueryEscape(deepLink)
		replica := api.NewServer(cfg, st)
		assertSSORetry(t, webSignInRequest(replica, "GET", path, c), http.StatusTooManyRequests, deepLink)
		c.Value = "invalid"
		assertSSORetry(t, webSignInRequest(replica, "GET", path, c), http.StatusTooManyRequests, deepLink)
		key := hmac.New(sha256.New, []byte(cfg.Security.SessionSecret))
		_, _ = key.Write([]byte("kymessages:sso-loop:v1"))
		var err error
		c.Value, err = ssoroute.NewLoopMarker(key.Sum(nil), time.Now().Add(-2*ssoroute.LoopWindow))
		if err != nil {
			t.Fatal(err)
		}
		if w := webSignInRequest(replica, "GET", path, c); w.Code != http.StatusFound {
			t.Fatalf("an expired authentic marker still blocked sign-in: %d %s", w.Code, w.Body.String())
		}
	})
	t.Run("callback error", func(t *testing.T) {
		login := start(deepLink)
		cookies := login.Result().Cookies()
		u, err := url.Parse(login.Header().Get("Location"))
		if err != nil {
			t.Fatal(err)
		}
		callback := "/api/sso/kyidentity/callback?error=access_denied&state=" + u.Query().Get("state")
		assertSSORetry(t, webSignInRequest(srv, "GET", callback, cookies...), http.StatusBadRequest, deepLink)
		assertSSORetry(t, webSignInRequest(srv, "GET", "/api/sso/kyidentity/callback?error=access_denied"), http.StatusBadRequest, "/")
	})
	t.Run("explicit retry", func(t *testing.T) {
		login := start(deepLink)
		cookies := login.Result().Cookies()
		w := webSignInRequest(srv, "GET", testSSOStart+"?web=1&retry=1&return_to="+url.QueryEscape(deepLink), cookies...)
		if w.Code != http.StatusFound {
			t.Fatalf("explicit retry: %d %s", w.Code, w.Body.String())
		}
		if w := idp.completeSignIn(srv, w, claims); w.Header().Get("Location") != deepLink || sessionCookie(w) == nil {
			t.Fatalf("retry lost the return route or session: %d %s", w.Code, w.Body.String())
		}
	})
}

func loopCookie(w *httptest.ResponseRecorder) *http.Cookie {
	for _, c := range w.Result().Cookies() {
		if c.Name == "__Host-ky_sso_recent" {
			return c
		}
	}
	return nil
}

func assertSSORetry(t *testing.T, w *httptest.ResponseRecorder, status int, returnTo string) {
	t.Helper()
	if w.Code != status || !strings.HasPrefix(w.Header().Get("Content-Type"), "text/html") || w.Header().Get("Location") != "" ||
		w.Header().Get("Cache-Control") != "no-store" || sessionCookie(w) != nil || !strings.Contains(w.Body.String(), "Try again") ||
		!strings.Contains(w.Body.String(), `return_to=`+url.QueryEscape(returnTo)) {
		t.Fatalf("wanted retry page for %q (%d): %d %s", returnTo, status, w.Code, w.Body.String())
	}
}

func TestHostedDoesNotOfferLocalPasswordRoutes(t *testing.T) {
	t.Parallel()
	srv, _, _ := newMultiTenantTestServer(t)
	for _, path := range []string{"/api/auth/login", "/api/auth/mfa/totp", "/api/auth/mfa/recovery-code", "/api/auth/change-password", "/api/auth/totp/begin"} {
		if w := postJSON(t, srv, path, "192.0.2.30:1", map[string]string{}); w.Code != http.StatusNotFound {
			t.Errorf("POST %s = %d; want 404", path, w.Code)
		}
	}
	if w := webSignInRequest(srv, "GET", "/api/auth/pow-challenge"); w.Code != http.StatusNotFound {
		t.Errorf("password challenge = %d; want 404", w.Code)
	}
	if w := postJSON(t, srv, signInRoute, "192.0.2.30:1", map[string]string{"email": "reader@suite.test"}); w.Code != http.StatusNotFound {
		t.Errorf("email routing in hosted mode = %d; want 404", w.Code)
	}
}

type noAccountReads struct{ store.Store }

func (noAccountReads) Users() store.UserStore { panic("email routing must not look up accounts") }

func TestSelfHostedEmailRoutesBySuiteDomain(t *testing.T) {
	t.Parallel()
	_, st, cfg := setupTestServer(t)
	cfg.SSO.KyIdentitySecret = "test-secret"
	idp := newFakeIdP(t, cfg)
	user := &store.User{ID: "usr_known_route", Username: "known", Email: "known@suite.test", Status: "active", Role: "user", SSOProvider: "kyidentity", SSOSubject: "known"}
	if err := st.Users().CreateUser(context.Background(), user); err != nil {
		t.Fatal(err)
	}
	srv := api.NewServer(cfg, st)
	if w := webSignInRequest(srv, "GET", "/api/settings"); !strings.Contains(w.Body.String(), `"sign_in_mode":"email"`) {
		t.Fatalf("self-hosted settings: %d %s", w.Code, w.Body.String())
	}
	// The actual account is present, but the route must not even access the users store.
	routeServer := api.NewServer(cfg, noAccountReads{st})
	for email, want := range map[string]string{
		"known@suite.test": "sso", "unknown@suite.test": "sso", "other@SUITE.test": "sso",
		"reader@bücher.test": "sso", "person@suite.test.": "sso", "person@other.test": "password", "person@sub.suite.test": "password",
	} {
		w := postJSON(t, routeServer, signInRoute, "192.0.2.31:1", map[string]string{"email": email})
		if w.Code != http.StatusOK || w.Body.String() != `{"method":"`+want+`"}`+"\n" || len(w.Result().Cookies()) != 0 {
			t.Errorf("email route for %q: %d %s; want only method %q", email, w.Code, w.Body.String(), want)
		}
	}
	const address = "known+tag@SUITE.test"
	postWithOldCookie := func(path, body, origin string) *httptest.ResponseRecorder {
		r := httptest.NewRequest("POST", path, strings.NewReader(body))
		r.Header.Set("Content-Type", "application/json")
		r.Header.Set("Origin", origin)
		r.AddCookie(&http.Cookie{Name: auth.CookieName(auth.SessionCookieName, cfg.Security), Value: "expired"})
		w := httptest.NewRecorder()
		srv.ServeHTTP(w, r)
		return w
	}
	if w := postWithOldCookie(signInRoute, `{"email":"someone@suite.test"}`, cfg.Server.AppURL); w.Code != http.StatusOK {
		t.Fatalf("expired session prevents email routing: %d %s", w.Code, w.Body.String())
	}
	body := `{"login_hint":"` + address + `","return_to":"/console#dm=colleague"}`
	if w := postWithOldCookie(testSSOStart, body, "https://unrelated.invalid"); w.Code != http.StatusForbidden {
		t.Fatalf("cross-origin SSO start = %d, want 403", w.Code)
	}
	w := postWithOldCookie(testSSOStart, body, cfg.Server.AppURL)
	var start struct {
		URL string `json:"authorization_url"`
	}
	if err := json.Unmarshal(w.Body.Bytes(), &start); err != nil || w.Code != http.StatusOK {
		t.Fatalf("SSO start: %d %s (%v)", w.Code, w.Body.String(), err)
	}
	u, err := url.Parse(start.URL)
	if err != nil || u.Query().Get("login_hint") != address || u.Query().Has("return_to") {
		t.Fatalf("SSO start with login hint: %s (%v)", start.URL, err)
	}
	w.Header().Set("Location", start.URL)
	if w := idp.completeSignIn(srv, w, map[string]any{"sub": "known"}); w.Header().Get("Location") != "/console#dm=colleague" || sessionCookie(w) == nil {
		t.Fatalf("hint changed callback auth or return path: %d %s", w.Code, w.Body.String())
	}
	w = postWithOldCookie(testSSOStart, `{"login_hint":"`+strings.Repeat("a", 255)+`"}`, cfg.Server.AppURL)
	if err := json.Unmarshal(w.Body.Bytes(), &start); err != nil || w.Code != http.StatusOK {
		t.Fatalf("an overlong hint blocked SSO: %d %s (%v)", w.Code, w.Body.String(), err)
	}
	u, err = url.Parse(start.URL)
	if err != nil || u.Query().Has("login_hint") || u.Query().Get("code_challenge_method") != "S256" {
		t.Fatalf("SSO start should omit the hint but keep PKCE: %s (%v)", start.URL, err)
	}
	for range 13 {
		if w := postJSON(t, routeServer, signInRoute, "192.0.2.31:1", map[string]string{"email": "unknown@suite.test"}); w.Code != http.StatusOK {
			t.Fatalf("unexpected response inside budget: %d %s", w.Code, w.Body.String())
		}
	}
	if w := postJSON(t, routeServer, signInRoute, "192.0.2.31:1", map[string]string{"email": "unknown@suite.test"}); w.Code != http.StatusTooManyRequests {
		t.Fatalf("no sign-in route rate limit: %d %s", w.Code, w.Body.String())
	}
}

func TestExistingSelfHostedSSOWorksWithoutDomainList(t *testing.T) {
	t.Parallel()
	_, st, cfg := setupTestServer(t)
	cfg.SSO.KyIdentitySecret = "existing-secret"
	idp := newFakeIdP(t, cfg) // The IdP refuses the domain lookup but still serves OIDC.
	user := &store.User{ID: "usr_existing_sso", Username: "existing", Email: "existing@suite.test", Status: "active", Role: "user", SSOProvider: "kyidentity", SSOSubject: "existing"}
	if err := st.Users().CreateUser(t.Context(), user); err != nil {
		t.Fatal(err)
	}
	srv := api.NewServer(cfg, st)
	settings := webSignInRequest(srv, "GET", "/api/settings")
	if settings.Code != http.StatusOK || strings.Contains(settings.Body.String(), `"sign_in_mode"`) ||
		!strings.Contains(settings.Body.String(), `"sso_enabled":true`) || settings.Header().Get("Cache-Control") != "no-store" {
		t.Errorf("wanted existing password and SSO options: %d %s", settings.Code, settings.Body.String())
	}
	if w := postJSON(t, srv, signInRoute, "192.0.2.32:1", map[string]string{"email": user.Email}); w.Code != http.StatusOK || w.Body.String() != "{\"method\":\"password\"}\n" {
		t.Errorf("a stale email screen should still reach the password and SSO options: %d %s", w.Code, w.Body.String())
	}
	if w := idp.signIn(srv, map[string]any{"sub": user.SSOSubject}); w.Code != http.StatusFound || sessionCookie(w) == nil {
		t.Fatalf("existing account could not sign in manually: %d %s", w.Code, w.Body.String())
	}
}

func TestUnconfiguredSSOLeavesPasswordSignInSettingsUnchanged(t *testing.T) {
	t.Parallel()
	srv, _, _ := setupTestServer(t)
	if w := webSignInRequest(srv, "GET", "/api/settings"); w.Code != http.StatusOK || strings.Contains(w.Body.String(), "sign_in_mode") {
		t.Fatalf("legacy settings: %d %s", w.Code, w.Body.String())
	}
	if w := postJSON(t, srv, signInRoute, "192.0.2.32:1", map[string]string{"email": "person@suite.test"}); w.Code != http.StatusNotFound {
		t.Errorf("unconfigured email routing = %d; want 404", w.Code)
	}
}
