package api_test

import (
	"context"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/Busnes-app/ky_server_base/internal/api"
	"github.com/Busnes-app/ky_server_base/internal/auth"
	"github.com/Busnes-app/ky_server_base/internal/config"
	"github.com/Busnes-app/ky_server_base/internal/crypto"
	"github.com/Busnes-app/ky_server_base/internal/store"
	"github.com/coder/websocket"
)

type testClock struct {
	mu  sync.Mutex
	now time.Time
}

func newTestClock(t time.Time) *testClock {
	return &testClock{now: t.UTC()}
}

func (c *testClock) Now() time.Time {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.now
}

func (c *testClock) Advance(d time.Duration) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.now = c.now.Add(d)
}

func decodeCode(t *testing.T, w *httptest.ResponseRecorder) string {
	t.Helper()
	var body struct {
		Code string `json:"code"`
	}
	_ = json.Unmarshal(w.Body.Bytes(), &body)
	return body.Code
}

func TestHostedWebSessionBoundarySlideAndAbsoluteCap(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	_, st, cfg := setupTestServer(t)
	cfg.Tenancy = config.TenancyConfig{Mode: config.TenancyMulti, StaffOrgID: testStaffOrg}
	cfg.SSO.AutoProvision = true
	cfg.Security.CookieSecure = true
	cfg.Security.CookieDomain = ""
	idp := newFakeIdP(t, cfg)
	srv := api.NewServer(cfg, st)

	// Start 90 days in the past so both t0 and t0+90d have valid non-future OIDC auth_time values.
	t0 := time.Now().UTC().Add(-90 * 24 * time.Hour).Truncate(time.Second)
	clk := newTestClock(t0)
	srv.SetClock(clk.Now)

	const org = "00000000-0000-4000-8000-0000000000c1"
	admitOrg(t, st, org)

	// Sign in via KyIdentity SSO in hosted multi-tenant mode.
	w := idp.signIn(srv, map[string]any{
		"sub":                "ceil-web-1",
		"preferred_username": "ceilweb1",
		"org_id":             org,
		"auth_time":          t0.Unix(),
	})
	if w.Code != http.StatusFound {
		t.Fatalf("sso sign-in = %d %s", w.Code, w.Body.String())
	}

	var sessCookie, csrfCookie *http.Cookie
	for _, c := range w.Result().Cookies() {
		switch c.Name {
		case "__Host-ky_session":
			sessCookie = c
		case "__Host-ky_csrf":
			csrfCookie = c
		}
	}
	if sessCookie == nil || csrfCookie == nil {
		t.Fatalf("missing __Host- cookies: %+v", w.Result().Cookies())
	}

	// Cookie Expires/MaxAge must be <= 24 h.
	if sessCookie.MaxAge <= 0 || sessCookie.MaxAge > int(24*time.Hour/time.Second) {
		t.Errorf("session cookie MaxAge = %d, want (0, 86400]", sessCookie.MaxAge)
	}
	if d := sessCookie.Expires.Sub(t0); d <= 0 || d > 24*time.Hour+time.Second {
		t.Errorf("session cookie Expires offset = %v, want <= 24h", d)
	}
	if csrfCookie.MaxAge != sessCookie.MaxAge {
		t.Errorf("csrf cookie MaxAge = %d, want %d", csrfCookie.MaxAge, sessCookie.MaxAge)
	}

	tokHash := crypto.SHA256Hex([]byte(sessCookie.Value))
	stored, err := st.Sessions().GetSession(ctx, tokHash)
	if err != nil {
		t.Fatalf("GetSession: %v", err)
	}
	if stored.IdleTTL != 8*time.Hour {
		t.Errorf("IdleTTL = %v, want 8h", stored.IdleTTL)
	}
	if !stored.ExpiresAt.UTC().Equal(t0.Add(8 * time.Hour)) {
		t.Errorf("initial ExpiresAt = %v, want %v", stored.ExpiresAt, t0.Add(8*time.Hour))
	}
	if !stored.HardExpiresAt.UTC().Equal(t0.Add(24 * time.Hour)) {
		t.Errorf("HardExpiresAt = %v, want %v", stored.HardExpiresAt, t0.Add(24*time.Hour))
	}

	callAPI := func(c *http.Cookie) *httptest.ResponseRecorder {
		req := httptest.NewRequest(http.MethodGet, "/api/v1/rooms", nil)
		req.AddCookie(c)
		rec := httptest.NewRecorder()
		srv.ServeHTTP(rec, req)
		return rec
	}

	// Second session to verify pure idle expiry at the exact 8 h boundary (without sliding).
	wIdle := idp.signIn(srv, map[string]any{
		"sub":                "ceil-web-idle",
		"preferred_username": "ceilidle",
		"org_id":             org,
		"auth_time":          t0.Unix(),
	})
	var idleCookie *http.Cookie
	for _, c := range wIdle.Result().Cookies() {
		if c.Name == "__Host-ky_session" {
			idleCookie = c
		}
	}
	if idleCookie == nil {
		t.Fatal("missing idle session cookie")
	}

	// Advance 4 h: active session slides to t0 + 12h; idle session stays untouched.
	clk.Advance(4 * time.Hour)
	if r := callAPI(sessCookie); r.Code != http.StatusOK {
		t.Fatalf("active at +4h: %d %s", r.Code, r.Body.String())
	}
	stored, err = st.Sessions().GetSession(ctx, tokHash)
	if err != nil {
		t.Fatalf("GetSession +4h: %v", err)
	}
	if !stored.ExpiresAt.UTC().Equal(t0.Add(12 * time.Hour)) {
		t.Errorf("slid ExpiresAt = %v, want %v", stored.ExpiresAt, t0.Add(12*time.Hour))
	}

	// Advance to +7h59m59s: idle session is still alive if only read via store (no slide),
	// then at +8h exact boundary idle session expires with session_expired.
	clk.Advance(4*time.Hour - time.Second)
	idleHash := crypto.SHA256Hex([]byte(idleCookie.Value))
	if _, err := st.Sessions().GetSession(ctx, idleHash); err != nil {
		t.Fatalf("idle session at 7h59m59s should still be valid: %v", err)
	}
	clk.Advance(time.Second) // now at +8h exact
	if r := callAPI(idleCookie); r.Code != http.StatusUnauthorized || decodeCode(t, r) != "session_expired" {
		t.Fatalf("idle session at +8h = %d %s, want 401 session_expired", r.Code, r.Body.String())
	}
	// Tombstone keeps session_expired stable on retry.
	if r := callAPI(idleCookie); r.Code != http.StatusUnauthorized || decodeCode(t, r) != "session_expired" {
		t.Fatalf("idle session repeat = %d %s, want 401 session_expired", r.Code, r.Body.String())
	}

	// Continue active sliding at +8h and every 4 h up to 23h59m: must succeed and clamp ExpiresAt at t0 + 24h.
	for _, step := range []time.Duration{0, 4 * time.Hour, 4 * time.Hour, 4 * time.Hour, 3*time.Hour + 59*time.Minute} {
		clk.Advance(step)
		if r := callAPI(sessCookie); r.Code != http.StatusOK {
			t.Fatalf("active session at +%v: %d %s", clk.Now().Sub(t0), r.Code, r.Body.String())
		}
		stored, err = st.Sessions().GetSession(ctx, tokHash)
		if err != nil {
			t.Fatalf("GetSession at +%v: %v", clk.Now().Sub(t0), err)
		}
		if stored.ExpiresAt.UTC().After(t0.Add(24 * time.Hour)) {
			t.Fatalf("ExpiresAt %v exceeded 24h hard cap %v", stored.ExpiresAt, t0.Add(24*time.Hour))
		}
	}
	if !stored.ExpiresAt.UTC().Equal(t0.Add(24 * time.Hour)) {
		t.Errorf("clamped ExpiresAt = %v, want %v", stored.ExpiresAt, t0.Add(24*time.Hour))
	}

	// Advance 1 minute to +24h exact: absolute cap expires the session even though active 1 minute ago.
	clk.Advance(time.Minute)
	if r := callAPI(sessCookie); r.Code != http.StatusUnauthorized || decodeCode(t, r) != "session_expired" {
		t.Fatalf("active session at +24h = %d %s, want 401 session_expired", r.Code, r.Body.String())
	}
}

func TestHostedShortIdleWindowSlidesBeforeExpiry(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	_, st, cfg := setupTestServer(t)
	cfg.Tenancy = config.TenancyConfig{Mode: config.TenancyMulti, StaffOrgID: testStaffOrg}
	cfg.Security.SessionTTL = time.Hour
	cfg.Security.SessionIdleTTL = 2 * time.Minute
	cfg.Security.CookieSecure = true
	cfg.SSO.AutoProvision = true
	idp := newFakeIdP(t, cfg)
	srv := api.NewServer(cfg, st)

	t0 := time.Now().UTC().Truncate(time.Second)
	clk := newTestClock(t0)
	srv.SetClock(clk.Now)
	const org = "00000000-0000-4000-8000-0000000000c9"
	admitOrg(t, st, org)

	w := idp.signIn(srv, map[string]any{
		"sub":                "short-idle-1",
		"preferred_username": "shortidle",
		"org_id":             org,
		"auth_time":          t0.Unix(),
	})
	var c *http.Cookie
	for _, ck := range w.Result().Cookies() {
		if ck.Name == "__Host-ky_session" {
			c = ck
		}
	}
	if c == nil {
		t.Fatalf("sign-in failed: %d %s", w.Code, w.Body.String())
	}

	callAPI := func() *httptest.ResponseRecorder {
		req := httptest.NewRequest(http.MethodGet, "/api/v1/rooms", nil)
		req.AddCookie(c)
		rec := httptest.NewRecorder()
		srv.ServeHTTP(rec, req)
		return rec
	}

	// Activity at +59s followed by a 119s gap (+178s total, < 120s idleTTL) must still succeed
	// without premature expiry.
	clk.Advance(59 * time.Second)
	if r := callAPI(); r.Code != http.StatusOK {
		t.Fatalf("short-idle request at +59s = %d %s", r.Code, r.Body.String())
	}
	clk.Advance(119 * time.Second)
	if r := callAPI(); r.Code != http.StatusOK {
		t.Fatalf("short-idle request at +178s (119s after +59s) = %d %s, want 200", r.Code, r.Body.String())
	}
	// Continuous activity every 1 minute must keep the 2-minute idle session alive past 5 minutes.
	for i := 1; i <= 5; i++ {
		clk.Advance(time.Minute)
		if r := callAPI(); r.Code != http.StatusOK {
			t.Fatalf("short-idle request step %d = %d %s", i, r.Code, r.Body.String())
		}
	}
	// Two minutes idle after the last request must expire it.
	clk.Advance(2 * time.Minute)
	if r := callAPI(); r.Code != http.StatusUnauthorized || decodeCode(t, r) != "session_expired" {
		t.Fatalf("short-idle after 2m idle = %d %s, want 401 session_expired", r.Code, r.Body.String())
	}
	// Verify store cleaned it up.
	if _, err := st.Sessions().GetSession(ctx, crypto.SHA256Hex([]byte(c.Value))); err != store.ErrSessionExpired {
		t.Fatalf("stored session after short-idle expiry = %v, want ErrSessionExpired", err)
	}
}

func TestHostedSessionSlideDoesNotRefreshStepUp(t *testing.T) {
	t.Parallel()
	_, st, cfg := setupTestServer(t)
	cfg.Tenancy = config.TenancyConfig{Mode: config.TenancyMulti, StaffOrgID: testStaffOrg}
	cfg.SSO.AutoProvision = true
	cfg.Security.CookieSecure = true
	idp := newFakeIdP(t, cfg)
	srv := api.NewServer(cfg, st)

	// Start 90 days in the past so both t0 and t0+90d have valid non-future OIDC auth_time values.
	t0 := time.Now().UTC().Add(-90 * 24 * time.Hour).Truncate(time.Second)
	clk := newTestClock(t0)
	srv.SetClock(clk.Now)
	admitOrg(t, st, testStaffOrg)

	// Pre-create staff admin user bound to KyIdentity.
	staffAdmin := &store.User{
		ID:          "usr_staff_admin",
		Username:    "staffadmin",
		Role:        "admin",
		Status:      "active",
		SSOProvider: "kyidentity",
		SSOSubject:  "sub-staff-admin",
		OrgID:       testStaffOrg,
	}
	if err := st.Users().CreateUser(context.Background(), staffAdmin); err != nil {
		t.Fatal(err)
	}

	w := idp.signIn(srv, map[string]any{
		"sub":                "sub-staff-admin",
		"preferred_username": "staffadmin",
		"org_id":             testStaffOrg,
		"auth_time":          t0.Unix(),
	})
	var sessCookie, csrfCookie *http.Cookie
	for _, c := range w.Result().Cookies() {
		switch c.Name {
		case "__Host-ky_session":
			sessCookie = c
		case "__Host-ky_csrf":
			csrfCookie = c
		}
	}
	if sessCookie == nil || csrfCookie == nil {
		t.Fatalf("missing cookies: %+v", w.Result().Cookies())
	}

	// Advance 15 minutes (past 10m stepUpWindow, well within 8h idle) and slide the session.
	clk.Advance(15 * time.Minute)
	meReq := httptest.NewRequest(http.MethodGet, "/api/auth/me", nil)
	meReq.AddCookie(sessCookie)
	meRec := httptest.NewRecorder()
	srv.ServeHTTP(meRec, meReq)
	if meRec.Code != http.StatusOK {
		t.Fatalf("me after slide = %d %s", meRec.Code, meRec.Body.String())
	}

	// Fresh-admin route must still refuse with 403 reauthentication_required.
	req := httptest.NewRequest(http.MethodPost, "/api/admin/agents", strings.NewReader(`{"name":"agent-x","owner":"usr_staff_admin"}`))
	req.Header.Set("Content-Type", "application/json")
	req.AddCookie(sessCookie)
	req.AddCookie(csrfCookie)
	req.Header.Set(auth.HeaderCSRF, csrfCookie.Value)
	rec := httptest.NewRecorder()
	srv.ServeHTTP(rec, req)
	if rec.Code != http.StatusForbidden || decodeCode(t, rec) != "reauthentication_required" {
		t.Fatalf("fresh-admin after slide = %d %s, want 403 reauthentication_required", rec.Code, rec.Body.String())
	}
}

func TestSingleTenantWebSessionUnchanged(t *testing.T) {
	t.Parallel()
	_, st, cfg := setupTestServer(t)
	cfg.SSO.AutoProvision = true
	idp := newFakeIdP(t, cfg)
	srv := api.NewServer(cfg, st)

	// Start 90 days in the past so both t0 and t0+90d have valid non-future OIDC auth_time values.
	t0 := time.Now().UTC().Add(-90 * 24 * time.Hour).Truncate(time.Second)
	clk := newTestClock(t0)
	srv.SetClock(clk.Now)

	w := idp.signIn(srv, map[string]any{
		"sub":                "single-web-1",
		"preferred_username": "singleweb",
		"auth_time":          t0.Unix(),
	})
	c := sessionCookie(w)
	if c == nil {
		t.Fatalf("single-tenant sign-in failed: %d %s", w.Code, w.Body.String())
	}
	if d := c.Expires.Sub(t0); d < 7*24*time.Hour-time.Second || d > 7*24*time.Hour+time.Second {
		t.Errorf("single-tenant cookie Expires offset = %v, want ~7d", d)
	}

	callAPI := func() *httptest.ResponseRecorder {
		req := httptest.NewRequest(http.MethodGet, "/api/v1/rooms", nil)
		req.AddCookie(c)
		rec := httptest.NewRecorder()
		srv.ServeHTTP(rec, req)
		return rec
	}

	// Still valid after 3 days completely idle (no 8h idle or 24h cap in single mode).
	clk.Advance(3 * 24 * time.Hour)
	if r := callAPI(); r.Code != http.StatusOK {
		t.Fatalf("single-tenant at +3d idle = %d %s, want 200", r.Code, r.Body.String())
	}
	// Expires at 7 days.
	clk.Advance(4 * 24 * time.Hour)
	if r := callAPI(); r.Code != http.StatusUnauthorized || decodeCode(t, r) != "session_expired" {
		t.Fatalf("single-tenant at +7d = %d %s, want 401 session_expired", r.Code, r.Body.String())
	}
}

func TestHostedNativeSessionCeilingsAndExportOnlyRefusal(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	_, st, cfg := setupTestServer(t)
	cfg.Tenancy = config.TenancyConfig{Mode: config.TenancyMulti, StaffOrgID: testStaffOrg}
	cfg.SSO.AutoProvision = true
	idp := newFakeIdP(t, cfg)
	srv := api.NewServer(cfg, st)

	// Start 90 days in the past so both t0 and t0+90d have valid non-future OIDC auth_time values.
	t0 := time.Now().UTC().Add(-90 * 24 * time.Hour).Truncate(time.Second)
	clk := newTestClock(t0)
	srv.SetClock(clk.Now)

	const org = "00000000-0000-4000-8000-0000000000c2"
	admitOrg(t, st, org)

	exchangeNative := func(claims map[string]any) *httptest.ResponseRecorder {
		t.Helper()
		keyringPK := xwingPK(t)
		verifier := strings.Repeat("v", 43)
		sum := sha256.Sum256([]byte(verifier))
		challenge := base64.RawURLEncoding.EncodeToString(sum[:])

		startRec := postJSON(t, srv, "/api/sso/kyidentity/native/start", "198.51.100.10:1234", map[string]any{
			"keyring_pk":            keyringPK,
			"code_challenge":        challenge,
			"code_challenge_method": "S256",
		})
		if startRec.Code != http.StatusOK {
			t.Fatalf("native start: %d %s", startRec.Code, startRec.Body.String())
		}
		var startResp struct {
			AuthorizeURL string `json:"authorize_url"`
			State        string `json:"state"`
		}
		if err := json.Unmarshal(startRec.Body.Bytes(), &startResp); err != nil {
			t.Fatal(err)
		}
		au, err := url.Parse(startResp.AuthorizeURL)
		if err != nil {
			t.Fatal(err)
		}
		code := idp.issueNativeCode(au.Query().Get("nonce"), claims)
		return postJSON(t, srv, "/api/sso/kyidentity/native/exchange", "198.51.100.10:1234", map[string]any{
			"code":          code,
			"state":         startResp.State,
			"code_verifier": verifier,
			"keyring_pk":    keyringPK,
		})
	}

	// Native export_only token is refused (stricter than 1 h ceiling).
	expRec := exchangeNative(map[string]any{
		"sub":                "native-exp-1",
		"preferred_username": "nativeexp1",
		"org_id":             org,
		"export_only":        true,
		"auth_time":          t0.Unix(),
	})
	if expRec.Code != http.StatusForbidden {
		t.Fatalf("native export_only = %d %s, want 403", expRec.Code, expRec.Body.String())
	}

	// Standard hosted native sign-in stays at 7 d default (<= 14d idle / 30d abs, never loosened).
	okRec := exchangeNative(map[string]any{
		"sub":                "native-ok-1",
		"preferred_username": "nativeok1",
		"org_id":             org,
		"auth_time":          t0.Unix(),
	})
	if okRec.Code != http.StatusOK {
		t.Fatalf("native exchange = %d %s", okRec.Code, okRec.Body.String())
	}
	var exResp struct {
		Token string `json:"token"`
	}
	if err := json.Unmarshal(okRec.Body.Bytes(), &exResp); err != nil {
		t.Fatal(err)
	}
	if !strings.HasPrefix(exResp.Token, auth.NativeTokenPrefix) {
		t.Fatalf("native token %q missing prefix", exResp.Token)
	}

	tokHash := crypto.SHA256Hex([]byte(exResp.Token))
	sess, err := st.Sessions().GetSession(ctx, tokHash)
	if err != nil {
		t.Fatalf("GetSession native: %v", err)
	}
	if !sess.HardExpiresAt.UTC().Equal(t0.Add(7 * 24 * time.Hour)) {
		t.Errorf("native HardExpiresAt = %v, want %v", sess.HardExpiresAt, t0.Add(7*24*time.Hour))
	}

	callNative := func(tok string) *httptest.ResponseRecorder {
		req := httptest.NewRequest(http.MethodGet, "/api/v1/rooms", nil)
		req.Header.Set("Authorization", "Bearer "+tok)
		rec := httptest.NewRecorder()
		srv.ServeHTTP(rec, req)
		return rec
	}

	clk.Advance(7*24*time.Hour - time.Second)
	if r := callNative(exResp.Token); r.Code != http.StatusOK {
		t.Fatalf("native at 7d-1s = %d %s", r.Code, r.Body.String())
	}
	clk.Advance(time.Second)
	if r := callNative(exResp.Token); r.Code != http.StatusUnauthorized || decodeCode(t, r) != "session_expired" {
		t.Fatalf("native at 7d = %d %s, want 401 session_expired", r.Code, r.Body.String())
	}

	// Verify 14 d idle / 30 d absolute ceiling when NativeSessionTTL is raised past ceiling (e.g., 60d).
	cfg2 := *cfg
	cfg2.Security.NativeSessionTTL = 60 * 24 * time.Hour
	cfg2.Security.NativeSessionIdleTTL = 30 * 24 * time.Hour
	sm := auth.NewSessionManager(st, cfg2.Security)
	sm.EnableHostedCeilings()
	t1 := t0.Add(10 * 24 * time.Hour)
	clk2 := newTestClock(t1)
	sm.SetClock(clk2.Now)
	if cs, ok := st.(interface{ SetClock(func() time.Time) }); ok {
		cs.SetClock(clk2.Now)
	}
	u, err := st.Users().GetUserBySSO(ctx, "kyidentity", "native-ok-1")
	if err != nil {
		t.Fatal(err)
	}
	req := httptest.NewRequest(http.MethodPost, "/api/sso/kyidentity/native/exchange", nil)
	sIdle, tokIdle, err := sm.IssueNativeSession(ctx, req, u, t1)
	if err != nil {
		t.Fatal(err)
	}
	if sIdle.IdleTTL != 14*24*time.Hour || !sIdle.HardExpiresAt.UTC().Equal(t1.Add(30*24*time.Hour)) {
		t.Fatalf("clamped native session: idle=%v hard=%v (want 14d / +30d)", sIdle.IdleTTL, sIdle.HardExpiresAt)
	}
	sSlide, tokSlide, err := sm.IssueNativeSession(ctx, req, u, t1)
	if err != nil {
		t.Fatal(err)
	}

	authReq := func(tok string) error {
		r := httptest.NewRequest(http.MethodGet, "/api/auth/me", nil)
		r.Header.Set("Authorization", "Bearer "+tok)
		_, _, err := sm.AuthenticateRequest(r)
		return err
	}

	// Active native session slides at +10d and +20d and +29d, then hits 30d hard cap.
	clk2.Advance(10 * 24 * time.Hour)
	if err := authReq(tokSlide); err != nil {
		t.Fatalf("native slide +10d: %v", err)
	}
	// Idle native session expires at +14d exact.
	clk2.Advance(4 * 24 * time.Hour)
	if err := authReq(tokIdle); err != store.ErrSessionExpired {
		t.Fatalf("native idle at +14d = %v, want ErrSessionExpired", err)
	}
	// Active native session slides at +20d and +29d, clamped to +30d.
	clk2.Advance(6 * 24 * time.Hour) // +20d
	if err := authReq(tokSlide); err != nil {
		t.Fatalf("native slide +20d: %v", err)
	}
	clk2.Advance(9 * 24 * time.Hour) // +29d
	if err := authReq(tokSlide); err != nil {
		t.Fatalf("native slide +29d: %v", err)
	}
	gotSlide, err := st.Sessions().GetSession(ctx, sSlide.TokenHash)
	if err != nil {
		t.Fatal(err)
	}
	if !gotSlide.ExpiresAt.UTC().Equal(t1.Add(30 * 24 * time.Hour)) {
		t.Errorf("native slide clamped ExpiresAt = %v, want %v", gotSlide.ExpiresAt, t1.Add(30*24*time.Hour))
	}
	clk2.Advance(24 * time.Hour) // +30d exact
	if err := authReq(tokSlide); err != store.ErrSessionExpired {
		t.Fatalf("native active at +30d = %v, want ErrSessionExpired", err)
	}
}

func TestHostedBotToken90DayCapAndRenew(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	_, st, cfg := setupTestServer(t)
	cfg.Tenancy = config.TenancyConfig{Mode: config.TenancyMulti, StaffOrgID: testStaffOrg}
	cfg.SSO.AutoProvision = true
	cfg.Security.CookieSecure = true
	idp := newFakeIdP(t, cfg)
	srv := api.NewServer(cfg, st)

	// Start 90 days in the past so both t0 and t0+90d have valid non-future OIDC auth_time values.
	t0 := time.Now().UTC().Add(-90 * 24 * time.Hour).Truncate(time.Second)
	clk := newTestClock(t0)
	srv.SetClock(clk.Now)
	admitOrg(t, st, testStaffOrg)

	staffAdmin := &store.User{
		ID:          "usr_bot_staff",
		Username:    "botstaff",
		Role:        "admin",
		Status:      "active",
		SSOProvider: "kyidentity",
		SSOSubject:  "sub-bot-staff",
		OrgID:       testStaffOrg,
	}
	owner := &store.User{
		ID:          "usr_bot_owner",
		Username:    "botowner",
		Role:        "user",
		Status:      "active",
		SSOProvider: "kyidentity",
		SSOSubject:  "sub-bot-owner",
		OrgID:       testStaffOrg,
	}
	for _, u := range []*store.User{staffAdmin, owner} {
		if err := st.Users().CreateUser(ctx, u); err != nil {
			t.Fatal(err)
		}
	}

	signInStaff := func() (*http.Cookie, *http.Cookie) {
		w := idp.signIn(srv, map[string]any{
			"sub":                "sub-bot-staff",
			"preferred_username": "botstaff",
			"org_id":             testStaffOrg,
			"auth_time":          clk.Now().Unix(),
		})
		var sc, cc *http.Cookie
		for _, c := range w.Result().Cookies() {
			switch c.Name {
			case "__Host-ky_session":
				sc = c
			case "__Host-ky_csrf":
				cc = c
			}
		}
		if sc == nil || cc == nil {
			t.Fatalf("staff sign-in failed: %d %s", w.Code, w.Body.String())
		}
		return sc, cc
	}
	staffDo := func(sc, cc *http.Cookie, method, path string, body any) *httptest.ResponseRecorder {
		var r *strings.Reader
		if body != nil {
			b, _ := json.Marshal(body)
			r = strings.NewReader(string(b))
		} else {
			r = strings.NewReader("")
		}
		req := httptest.NewRequest(method, path, r)
		if body != nil {
			req.Header.Set("Content-Type", "application/json")
		}
		req.AddCookie(sc)
		req.AddCookie(cc)
		req.Header.Set(auth.HeaderCSRF, cc.Value)
		rec := httptest.NewRecorder()
		srv.ServeHTTP(rec, req)
		return rec
	}

	sc, cc := signInStaff()
	createRec := staffDo(sc, cc, http.MethodPost, "/api/admin/agents", map[string]string{
		"name":  "agent-hosted",
		"owner": owner.ID,
	})
	if createRec.Code != http.StatusOK {
		t.Fatalf("create hosted bot: %d %s", createRec.Code, createRec.Body.String())
	}
	var created struct {
		Agent struct {
			ID         string     `json:"id"`
			UserID     string     `json:"user_id"`
			TokenState string     `json:"token_state"`
			ExpiresAt  *time.Time `json:"expires_at"`
		} `json:"agent"`
		Token string `json:"token"`
	}
	if err := json.Unmarshal(createRec.Body.Bytes(), &created); err != nil {
		t.Fatal(err)
	}
	if created.Agent.ExpiresAt == nil || !created.Agent.ExpiresAt.UTC().Equal(t0.Add(90*24*time.Hour)) {
		t.Fatalf("created bot expires_at = %v, want %v", created.Agent.ExpiresAt, t0.Add(90*24*time.Hour))
	}

	// GET /api/admin/agents reports max_days=90 and expires_at.
	listRec := staffDo(sc, cc, http.MethodGet, "/api/admin/agents", nil)
	var listResp struct {
		MaxDays int `json:"max_days"`
		Agents  []struct {
			ID         string     `json:"id"`
			TokenState string     `json:"token_state"`
			ExpiresAt  *time.Time `json:"expires_at"`
		} `json:"agents"`
	}
	if err := json.Unmarshal(listRec.Body.Bytes(), &listResp); err != nil {
		t.Fatal(err)
	}
	if listResp.MaxDays != 90 || len(listResp.Agents) != 1 || listResp.Agents[0].ExpiresAt == nil {
		t.Fatalf("hosted agent list = %+v", listResp)
	}

	// Active use at 89d23h succeeds.
	clk.Advance(89*24*time.Hour + 23*time.Hour)
	if r := botDo(t, srv, created.Token, http.MethodGet, "/api/v1/rooms", nil); r.Code != http.StatusOK {
		t.Fatalf("bot at 89d23h = %d %s", r.Code, r.Body.String())
	}

	// At 90d exact (1 hour after last use!), absolute cap refuses immediately with visible code,
	// and WebSocket upgrade is also refused.
	clk.Advance(time.Hour)
	expiredReq := botDo(t, srv, created.Token, http.MethodGet, "/api/v1/rooms", nil)
	if expiredReq.Code != http.StatusUnauthorized || decodeCode(t, expiredReq) != "token_expired" {
		t.Fatalf("bot at 90d = %d %s, want 401 token_expired", expiredReq.Code, expiredReq.Body.String())
	}
	ts := httptest.NewServer(srv)
	defer ts.Close()
	wsURL := "ws" + strings.TrimPrefix(ts.URL, "http") + "/api/v1/ws"
	if conn, _, err := websocket.Dial(ctx, wsURL, &websocket.DialOptions{
		HTTPHeader: http.Header{"Authorization": []string{"Bearer " + created.Token}},
	}); err == nil {
		_ = conn.CloseNow()
		t.Fatal("expired hosted bot token opened WebSocket")
	}

	// Admin UI list immediately reports token_state="expired" with expires_at before sweep runs.
	sc2, cc2 := signInStaff()
	listAfterRec := staffDo(sc2, cc2, http.MethodGet, "/api/admin/agents", nil)
	var listAfter struct {
		Agents []struct {
			TokenState string     `json:"token_state"`
			ExpiresAt  *time.Time `json:"expires_at"`
		} `json:"agents"`
	}
	if err := json.Unmarshal(listAfterRec.Body.Bytes(), &listAfter); err != nil {
		t.Fatal(err)
	}
	if len(listAfter.Agents) != 1 || listAfter.Agents[0].TokenState != store.AgentTokenExpired || listAfter.Agents[0].ExpiresAt == nil {
		t.Fatalf("expired bot view = %+v", listAfter.Agents)
	}

	// Renew action (POST /rotate) issues a fresh 90-day token.
	renewTime := clk.Now()
	renewRec := staffDo(sc2, cc2, http.MethodPost, "/api/admin/agents/"+created.Agent.ID+"/rotate", nil)
	if renewRec.Code != http.StatusOK {
		t.Fatalf("renew bot = %d %s", renewRec.Code, renewRec.Body.String())
	}
	var renewed struct {
		Agent struct {
			TokenState string     `json:"token_state"`
			ExpiresAt  *time.Time `json:"expires_at"`
		} `json:"agent"`
		Token string `json:"token"`
	}
	if err := json.Unmarshal(renewRec.Body.Bytes(), &renewed); err != nil {
		t.Fatal(err)
	}
	if renewed.Token == created.Token || renewed.Agent.TokenState != store.AgentTokenActive {
		t.Fatalf("unexpected renew response: %+v", renewed)
	}
	if renewed.Agent.ExpiresAt == nil || !renewed.Agent.ExpiresAt.UTC().Equal(renewTime.Add(90*24*time.Hour)) {
		t.Fatalf("renewed expires_at = %v, want %v", renewed.Agent.ExpiresAt, renewTime.Add(90*24*time.Hour))
	}
	if r := botDo(t, srv, created.Token, http.MethodGet, "/api/v1/rooms", nil); r.Code != http.StatusUnauthorized {
		t.Fatalf("old token after renew = %d, want 401", r.Code)
	}
	if r := botDo(t, srv, renewed.Token, http.MethodGet, "/api/v1/rooms", nil); r.Code != http.StatusOK {
		t.Fatalf("renewed token = %d %s", r.Code, r.Body.String())
	}

	// Advance another 89d23h, use token, then advance 1h and run ExpireIdleAgents sweep:
	// absolute cap must expire it even though it was used 1 hour ago.
	clk.Advance(89*24*time.Hour + 23*time.Hour)
	if r := botDo(t, srv, renewed.Token, http.MethodGet, "/api/v1/rooms", nil); r.Code != http.StatusOK {
		t.Fatalf("renewed token at +89d23h = %d %s", r.Code, r.Body.String())
	}
	clk.Advance(time.Hour)
	if err := srv.ExpireIdleAgents(ctx, clk.Now()); err != nil {
		t.Fatalf("ExpireIdleAgents: %v", err)
	}
	stored, err := st.Agents().GetAgent(ctx, created.Agent.ID)
	if err != nil {
		t.Fatal(err)
	}
	if stored.TokenState != store.AgentTokenExpired || stored.TokenHash != "" || stored.ExpiresAt != nil {
		t.Fatalf("after 90d sweep: %+v", stored)
	}
}

func TestSingleTenantBotTokenHasNoAbsoluteCap(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	srv, st, _ := setupTestServer(t)
	// Start 90 days in the past so both t0 and t0+90d have valid non-future OIDC auth_time values.
	t0 := time.Now().UTC().Add(-90 * 24 * time.Hour).Truncate(time.Second)
	clk := newTestClock(t0)
	srv.SetClock(clk.Now)

	admin := loginAs(t, srv, st, "stadmin", "admin")
	_ = loginAs(t, srv, st, "stowner", "user")
	owner, err := st.Users().GetLocalUserByUsername(ctx, "stowner")
	if err != nil {
		t.Fatal(err)
	}

	w := adminDo(t, srv, admin, http.MethodPost, "/api/admin/agents", map[string]string{
		"name": "agent-single", "owner": owner.ID,
	})
	if w.Code != http.StatusOK {
		t.Fatalf("create single bot: %d %s", w.Code, w.Body.String())
	}
	var created struct {
		Agent struct {
			ID        string     `json:"id"`
			ExpiresAt *time.Time `json:"expires_at"`
		} `json:"agent"`
		Token string `json:"token"`
	}
	if err := json.Unmarshal(w.Body.Bytes(), &created); err != nil {
		t.Fatal(err)
	}
	if created.Agent.ExpiresAt != nil {
		t.Fatalf("single-tenant bot should have nil expires_at, got %v", created.Agent.ExpiresAt)
	}
	listRec := adminDo(t, srv, admin, http.MethodGet, "/api/admin/agents", nil)
	var listRaw map[string]any
	if err := json.Unmarshal(listRec.Body.Bytes(), &listRaw); err != nil {
		t.Fatal(err)
	}
	if _, hasMax := listRaw["max_days"]; hasMax {
		t.Fatalf("single-tenant /api/admin/agents should not set max_days: %v", listRaw)
	}

	// Active use at +85d and +95d keeps the bot working past 90d in single-tenant mode.
	clk.Advance(85 * 24 * time.Hour)
	if r := botDo(t, srv, created.Token, http.MethodGet, "/api/v1/rooms", nil); r.Code != http.StatusOK {
		t.Fatalf("single bot at +85d = %d %s", r.Code, r.Body.String())
	}
	clk.Advance(10 * 24 * time.Hour) // +95d
	if r := botDo(t, srv, created.Token, http.MethodGet, "/api/v1/rooms", nil); r.Code != http.StatusOK {
		t.Fatalf("single bot at +95d = %d %s", r.Code, r.Body.String())
	}
	if err := srv.ExpireIdleAgents(ctx, clk.Now()); err != nil {
		t.Fatalf("ExpireIdleAgents: %v", err)
	}
	got, err := st.Agents().GetAgent(ctx, created.Agent.ID)
	if err != nil || got.TokenState != store.AgentTokenActive {
		t.Fatalf("single bot after 95d active sweep: %+v err=%v", got, err)
	}
}

// TestSingleTenantMigratedIdleAgent verifies that migration 77's backfilled expires_at
// (now + 90 d) does not reset single-tenant idle expiry for an agent already idle > 90 days.
func TestSingleTenantMigratedIdleAgent(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	srv, st, _ := setupTestServer(t)

	now := time.Now().UTC().Truncate(time.Second)
	owner := &store.User{
		ID: "usr_st_mig_owner", Username: "stmigowner", Role: "user", Status: "active", SSOProvider: "local",
	}
	bot := &store.User{
		ID: "bot_st_mig", Username: "agent-st-mig", Role: "bot", Status: "active", SSOProvider: "bot",
	}
	for _, u := range []*store.User{owner, bot} {
		if err := st.Users().CreateUser(ctx, u); err != nil {
			t.Fatal(err)
		}
	}

	lastUsed := now.Add(-100 * 24 * time.Hour)
	migratedExp := now.Add(90 * 24 * time.Hour)
	if err := st.Agents().CreateAgent(ctx, &store.Agent{
		ID:          "agt_st_mig",
		UserID:      bot.ID,
		Username:    bot.Username,
		DisplayName: "Migrated Idle Bot",
		OwnerUserID: owner.ID,
		TokenHash:   crypto.SHA256Hex([]byte("kybot_migrated_idle")),
		TokenState:  store.AgentTokenActive,
		LastUsedAt:  &lastUsed,
		ExpiresAt:   &migratedExp,
		CreatedBy:   owner.ID,
		CreatedAt:   now.Add(-120 * 24 * time.Hour),
	}); err != nil {
		t.Fatal(err)
	}

	if err := srv.ExpireIdleAgents(ctx, now); err != nil {
		t.Fatalf("ExpireIdleAgents: %v", err)
	}
	got, err := st.Agents().GetAgent(ctx, "agt_st_mig")
	if err != nil {
		t.Fatal(err)
	}
	if got.TokenState != store.AgentTokenExpired || got.TokenHash != "" {
		t.Fatalf("migrated idle single-tenant agent survived sweep: %+v", got)
	}
}

// TestHostedPairingPreservesParentHardExpiry verifies that pairing a child (and chained
// grandchild) device from a hosted session inherits the parent's 24 h hard deadline so
// repeated pairing can never extend a session past the hosted absolute ceiling.
func TestHostedPairingPreservesParentHardExpiry(t *testing.T) {
	t.Parallel()
	_, st, cfg := setupTestServer(t)
	cfg.Tenancy = config.TenancyConfig{Mode: config.TenancyMulti, StaffOrgID: testStaffOrg}
	cfg.Security.SessionTTL = config.SingleTenantSessionTTL
	cfg.Security.CookieSecure = true
	cfg.SSO.AutoProvision = true
	idp := newFakeIdP(t, cfg)
	srv := api.NewServer(cfg, st)

	t0 := time.Now().UTC().Truncate(time.Second)
	clk := newTestClock(t0)
	srv.SetClock(clk.Now)

	const org = "00000000-0000-4000-8000-0000000000d1"
	admitOrg(t, st, org)

	w := idp.signIn(srv, map[string]any{
		"sub":                "pair-parent-1",
		"preferred_username": "pairparent",
		"org_id":             org,
		"auth_time":          t0.Unix(),
	})
	var parentSess, parentCSRF *http.Cookie
	for _, ck := range w.Result().Cookies() {
		switch ck.Name {
		case "__Host-ky_session":
			parentSess = ck
		case "__Host-ky_csrf":
			parentCSRF = ck
		}
	}
	if parentSess == nil || parentCSRF == nil {
		t.Fatalf("sign-in failed: %d %s", w.Code, w.Body.String())
	}

	callWith := func(sessCookie *http.Cookie) *httptest.ResponseRecorder {
		req := httptest.NewRequest(http.MethodGet, "/api/v1/rooms", nil)
		req.AddCookie(sessCookie)
		rec := httptest.NewRecorder()
		srv.ServeHTTP(rec, req)
		return rec
	}

	// Keep the parent session alive via HTTP sliding up to +23h (1 hour before its 24 h hard cap).
	for _, step := range []time.Duration{6 * time.Hour, 6 * time.Hour, 6 * time.Hour, 5 * time.Hour} {
		clk.Advance(step)
		if r := callWith(parentSess); r.Code != http.StatusOK {
			t.Fatalf("parent keepalive = %d %s", r.Code, r.Body.String())
		}
	}

	pairFrom := func(sessCk, csrfCk *http.Cookie, name string) (*http.Cookie, *http.Cookie) {
		t.Helper()
		initReq := httptest.NewRequest(http.MethodPost, "/api/devices/pair/init", nil)
		initReq.AddCookie(sessCk)
		initReq.AddCookie(csrfCk)
		initReq.Header.Set("X-CSRF-Token", csrfCk.Value)
		initRec := httptest.NewRecorder()
		srv.ServeHTTP(initRec, initReq)
		if initRec.Code != http.StatusOK {
			t.Fatalf("pair/init (%s) = %d %s", name, initRec.Code, initRec.Body.String())
		}
		var initOut struct {
			Secret string `json:"secret"`
		}
		if err := json.Unmarshal(initRec.Body.Bytes(), &initOut); err != nil || initOut.Secret == "" {
			t.Fatalf("pair/init decode (%s): %v %s", name, err, initRec.Body.String())
		}

		body := fmt.Sprintf(`{"secret":%q,"device_name":%q,"platform":"desktop"}`, initOut.Secret, name)
		verReq := httptest.NewRequest(http.MethodPost, "/api/devices/pair/verify", strings.NewReader(body))
		verReq.Header.Set("Content-Type", "application/json")
		verRec := httptest.NewRecorder()
		srv.ServeHTTP(verRec, verReq)
		if verRec.Code != http.StatusOK {
			t.Fatalf("pair/verify (%s) = %d %s", name, verRec.Code, verRec.Body.String())
		}
		var cSess, cCSRF *http.Cookie
		for _, ck := range verRec.Result().Cookies() {
			switch ck.Name {
			case "__Host-ky_session":
				cSess = ck
			case "__Host-ky_csrf":
				cCSRF = ck
			}
		}
		if cSess == nil || cCSRF == nil {
			t.Fatalf("pair/verify (%s) missing session/csrf cookies", name)
		}
		return cSess, cCSRF
	}

	childSess, childCSRF := pairFrom(parentSess, parentCSRF, "child-laptop")
	if childSess.MaxAge > 3600 || childSess.Expires.After(t0.Add(24*time.Hour)) {
		t.Fatalf("child cookie exceeded parent 24h cap: MaxAge=%d Expires=%v (parent cap %v)", childSess.MaxAge, childSess.Expires, t0.Add(24*time.Hour))
	}

	// Advance +30m (t0+23h30m): child works and pairs a grandchild; grandchild must also inherit t0+24h.
	clk.Advance(30 * time.Minute)
	if r := callWith(childSess); r.Code != http.StatusOK {
		t.Fatalf("child at +23h30m = %d %s", r.Code, r.Body.String())
	}
	grandchildSess, _ := pairFrom(childSess, childCSRF, "grandchild-tablet")
	if grandchildSess.MaxAge > 1800 || grandchildSess.Expires.After(t0.Add(24*time.Hour)) {
		t.Fatalf("grandchild cookie exceeded parent 24h cap: MaxAge=%d Expires=%v", grandchildSess.MaxAge, grandchildSess.Expires)
	}

	// At +23h59m: child and grandchild are still valid.
	clk.Advance(29 * time.Minute)
	if r := callWith(childSess); r.Code != http.StatusOK {
		t.Fatalf("child at +23h59m = %d %s", r.Code, r.Body.String())
	}
	if r := callWith(grandchildSess); r.Code != http.StatusOK {
		t.Fatalf("grandchild at +23h59m = %d %s", r.Code, r.Body.String())
	}

	// At +24h00m exact: parent, child, and grandchild must all expire together.
	clk.Advance(time.Minute)
	for label, ck := range map[string]*http.Cookie{
		"parent":     parentSess,
		"child":      childSess,
		"grandchild": grandchildSess,
	} {
		r := callWith(ck)
		if r.Code != http.StatusUnauthorized || decodeCode(t, r) != "session_expired" {
			t.Fatalf("%s at +24h = %d %s, want 401 session_expired", label, r.Code, r.Body.String())
		}
	}
}

// TestHostedMigratedIdleBotExpiresOnStartupSweep verifies that migration 77's backfilled
// agents.expires_at (now + 90 d) does not reset idle age for hosted bot tokens that were
// already unused for >90 days, while deliberate rotation resets last_used_at atomically.
func TestHostedMigratedIdleBotExpiresOnStartupSweep(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	_, st, cfg := setupTestServer(t)
	cfg.Tenancy = config.TenancyConfig{Mode: config.TenancyMulti, StaffOrgID: testStaffOrg}
	cfg.Security.SessionTTL = config.SingleTenantSessionTTL
	cfg.Security.CookieSecure = true
	srv := api.NewServer(cfg, st)

	now := time.Now().UTC().Truncate(time.Second)
	srv.SetClock(func() time.Time { return now })
	admitOrg(t, st, testStaffOrg)

	owner := &store.User{
		ID: "usr_hmig_owner", Username: "hmigowner", Role: "user", Status: "active",
		SSOProvider: "kyidentity", SSOSubject: "sub-hmig-owner", OrgID: testStaffOrg,
	}
	if err := st.Users().CreateUser(ctx, owner); err != nil {
		t.Fatal(err)
	}
	for _, b := range []struct{ id, name string }{
		{"bot_hmig_idle_used", "agent-hmig-idle-used"},
		{"bot_hmig_idle_never", "agent-hmig-idle-never"},
		{"bot_hmig_recent", "agent-hmig-recent"},
	} {
		if err := st.Users().CreateUser(ctx, &store.User{
			ID: b.id, Username: b.name, Role: "bot", Status: "active", SSOProvider: "bot", OrgID: testStaffOrg,
		}); err != nil {
			t.Fatal(err)
		}
	}

	backfilledExp := now.Add(config.HostedAgentTokenMaxTTL)
	usedOld := now.Add(-100 * 24 * time.Hour)
	usedRecent := now.Add(-5 * 24 * time.Hour)
	for _, a := range []*store.Agent{
		{
			ID: "agt_hmig_idle_used", UserID: "bot_hmig_idle_used", Username: "agent-hmig-idle-used",
			DisplayName: "Dormant Used", OwnerUserID: owner.ID, TokenHash: crypto.SHA256Hex([]byte("kybot_dormant_used")),
			TokenState: store.AgentTokenActive, LastUsedAt: &usedOld, ExpiresAt: &backfilledExp,
			CreatedBy: owner.ID, CreatedAt: now.Add(-120 * 24 * time.Hour),
		},
		{
			ID: "agt_hmig_idle_never", UserID: "bot_hmig_idle_never", Username: "agent-hmig-idle-never",
			DisplayName: "Dormant Never", OwnerUserID: owner.ID, TokenHash: crypto.SHA256Hex([]byte("kybot_dormant_never")),
			TokenState: store.AgentTokenActive, LastUsedAt: nil, ExpiresAt: &backfilledExp,
			CreatedBy: owner.ID, CreatedAt: now.Add(-100 * 24 * time.Hour),
		},
		{
			ID: "agt_hmig_recent", UserID: "bot_hmig_recent", Username: "agent-hmig-recent",
			DisplayName: "Recent Active", OwnerUserID: owner.ID, TokenHash: crypto.SHA256Hex([]byte("kybot_recent_active")),
			TokenState: store.AgentTokenActive, LastUsedAt: &usedRecent, ExpiresAt: &backfilledExp,
			CreatedBy: owner.ID, CreatedAt: now.Add(-120 * 24 * time.Hour),
		},
	} {
		if err := st.Agents().CreateAgent(ctx, a); err != nil {
			t.Fatal(err)
		}
	}

	if err := srv.ExpireIdleAgents(ctx, now); err != nil {
		t.Fatalf("ExpireIdleAgents: %v", err)
	}

	for _, id := range []string{"agt_hmig_idle_used", "agt_hmig_idle_never"} {
		got, err := st.Agents().GetAgent(ctx, id)
		if err != nil {
			t.Fatalf("GetAgent(%s): %v", id, err)
		}
		if got.TokenState != store.AgentTokenExpired || got.TokenHash != "" {
			t.Fatalf("dormant migrated hosted bot %s survived sweep: %+v", id, got)
		}
	}
	recent, err := st.Agents().GetAgent(ctx, "agt_hmig_recent")
	if err != nil {
		t.Fatal(err)
	}
	if recent.TokenState != store.AgentTokenActive || recent.TokenHash == "" {
		t.Fatalf("recently active migrated hosted bot was wrongly expired: %+v", recent)
	}

	// Deliberate rotation resets last_used_at atomically so the renewed token survives the sweep.
	newExp := now.Add(config.HostedAgentTokenMaxTTL)
	if err := st.Agents().SetAgentToken(ctx, "agt_hmig_idle_used", "", crypto.SHA256Hex([]byte("kybot_rotated")), store.AgentTokenActive, &newExp); err != nil {
		t.Fatalf("SetAgentToken rotate: %v", err)
	}
	if err := srv.ExpireIdleAgents(ctx, now); err != nil {
		t.Fatalf("ExpireIdleAgents after rotate: %v", err)
	}
	renewed, err := st.Agents().GetAgent(ctx, "agt_hmig_idle_used")
	if err != nil {
		t.Fatal(err)
	}
	if renewed.TokenState != store.AgentTokenActive || renewed.TokenHash == "" || renewed.LastUsedAt == nil {
		t.Fatalf("deliberately rotated bot should remain active with fresh last_used_at: %+v", renewed)
	}
}
