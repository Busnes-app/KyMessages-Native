package api_test

import (
	"context"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"errors"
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

	// The cookies outlive the session (<= 24 h) by auth.EndedCookieTTL, and open nothing then.
	if age := sessCookie.MaxAge - int(auth.EndedCookieTTL/time.Second); age <= 0 || age > int(24*time.Hour/time.Second) {
		t.Errorf("session cookie MaxAge = %d past EndedCookieTTL, want (0, 86400]", age)
	}
	if d := sessCookie.Expires.Sub(t0) - auth.EndedCookieTTL; d <= 0 || d > 24*time.Hour+time.Second {
		t.Errorf("session cookie Expires offset = %v past EndedCookieTTL, want <= 24h", d)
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
		"roles":              []string{"kymessage.admin"},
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
	if d := c.Expires.Sub(t0) - auth.EndedCookieTTL; d < 7*24*time.Hour-time.Second || d > 7*24*time.Hour+time.Second {
		t.Errorf("single-tenant cookie Expires offset = %v, want ~7d past EndedCookieTTL", d)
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
			"roles":              []string{"kymessage.admin"},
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
		CreatedBy:   "admin",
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
	kept := int(auth.EndedCookieTTL / time.Second) // the cookies outlive the session
	if childSess.MaxAge > 3600+kept || childSess.Expires.After(t0.Add(24*time.Hour+auth.EndedCookieTTL)) {
		t.Fatalf("child cookie exceeded parent 24h cap: MaxAge=%d Expires=%v (parent cap %v)", childSess.MaxAge, childSess.Expires, t0.Add(24*time.Hour))
	}

	// Advance +30m (t0+23h30m): child works and pairs a grandchild; grandchild must also inherit t0+24h.
	clk.Advance(30 * time.Minute)
	if r := callWith(childSess); r.Code != http.StatusOK {
		t.Fatalf("child at +23h30m = %d %s", r.Code, r.Body.String())
	}
	grandchildSess, _ := pairFrom(childSess, childCSRF, "grandchild-tablet")
	if grandchildSess.MaxAge > 1800+kept || grandchildSess.Expires.After(t0.Add(24*time.Hour+auth.EndedCookieTTL)) {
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
			CreatedBy: "admin", CreatedAt: now.Add(-120 * 24 * time.Hour),
		},
		{
			ID: "agt_hmig_idle_never", UserID: "bot_hmig_idle_never", Username: "agent-hmig-idle-never",
			DisplayName: "Dormant Never", OwnerUserID: owner.ID, TokenHash: crypto.SHA256Hex([]byte("kybot_dormant_never")),
			TokenState: store.AgentTokenActive, LastUsedAt: nil, ExpiresAt: &backfilledExp,
			CreatedBy: "admin", CreatedAt: now.Add(-100 * 24 * time.Hour),
		},
		{
			ID: "agt_hmig_recent", UserID: "bot_hmig_recent", Username: "agent-hmig-recent",
			DisplayName: "Recent Active", OwnerUserID: owner.ID, TokenHash: crypto.SHA256Hex([]byte("kybot_recent_active")),
			TokenState: store.AgentTokenActive, LastUsedAt: &usedRecent, ExpiresAt: &backfilledExp,
			CreatedBy: "admin", CreatedAt: now.Add(-120 * 24 * time.Hour),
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
	beforeRot, err := st.Agents().GetAgent(ctx, "agt_hmig_idle_used")
	if err != nil {
		t.Fatal(err)
	}
	newExp := now.Add(config.HostedAgentTokenMaxTTL)
	if err := st.Agents().SetAgentToken(ctx, "agt_hmig_idle_used", store.AgentTokenExpect{
		TokenHash: beforeRot.TokenHash,
		State:     beforeRot.TokenState,
		Revision:  beforeRot.TokenRevision,
	}, crypto.SHA256Hex([]byte("kybot_rotated")), store.AgentTokenActive, &newExp, true, store.AgentIssuer{}); err != nil {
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

// TestHostedBotRenewalInvalidatesVouchedDevices verifies that renewing a hosted bot token
// invalidates its uploaded devices and its owner-vouched device list so an admin cannot extend
// a bot's encrypted access indefinitely without the owner vouching again.
func TestHostedBotRenewalInvalidatesVouchedDevices(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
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
	admitOrg(t, st, testStaffOrg)

	signInAs := func(sub, uname string, roles []string) (*http.Cookie, *http.Cookie) {
		t.Helper()
		claims := map[string]any{
			"sub":                sub,
			"preferred_username": uname,
			"org_id":             testStaffOrg,
			"auth_time":          clk.Now().Unix(),
		}
		if len(roles) > 0 {
			claims["roles"] = roles
		}
		w := idp.signIn(srv, claims)
		var sc, cc *http.Cookie
		for _, ck := range w.Result().Cookies() {
			switch ck.Name {
			case "__Host-ky_session":
				sc = ck
			case "__Host-ky_csrf":
				cc = ck
			}
		}
		if sc == nil || cc == nil {
			t.Fatalf("signIn(%s) failed: %d %s", uname, w.Code, w.Body.String())
		}
		return sc, cc
	}

	staffAdmin := &store.User{
		ID: "usr_staff_renew", Username: "staffrenew", Role: "admin", Status: "active",
		SSOProvider: "kyidentity", SSOSubject: "staff-bot-renew-1", OrgID: testStaffOrg,
	}
	if err := st.Users().CreateUser(ctx, staffAdmin); err != nil {
		t.Fatal(err)
	}
	staffSC, staffCC := signInAs("staff-bot-renew-1", "staffrenew", []string{"kymessage.admin"})
	ownerSC, _ := signInAs("owner-bot-renew-1", "ownerrenew", nil)
	peerSC, _ := signInAs("peer-bot-renew-1", "peerenew", nil)
	owner, err := st.Users().GetUserBySSO(ctx, "kyidentity", "owner-bot-renew-1")
	if err != nil {
		t.Fatal(err)
	}
	peer, err := st.Users().GetUserBySSO(ctx, "kyidentity", "peer-bot-renew-1")
	if err != nil {
		t.Fatal(err)
	}

	staffDo := func(sc, cc *http.Cookie, method, path string, body any) *httptest.ResponseRecorder {
		t.Helper()
		var rdr *strings.Reader
		if body != nil {
			raw, _ := json.Marshal(body)
			rdr = strings.NewReader(string(raw))
		} else {
			rdr = strings.NewReader("")
		}
		req := httptest.NewRequest(method, path, rdr)
		req.AddCookie(sc)
		if method != http.MethodGet {
			req.AddCookie(cc)
			req.Header.Set("X-CSRF-Token", cc.Value)
			if body != nil {
				req.Header.Set("Content-Type", "application/json")
			}
		}
		rec := httptest.NewRecorder()
		srv.ServeHTTP(rec, req)
		return rec
	}

	createRec := staffDo(staffSC, staffCC, http.MethodPost, "/api/admin/agents", map[string]string{
		"name":  "agent-hosted-vouch",
		"owner": owner.ID,
	})
	if createRec.Code != http.StatusOK {
		t.Fatalf("create hosted bot: %d %s", createRec.Code, createRec.Body.String())
	}
	var created struct {
		Agent struct {
			ID     string `json:"id"`
			UserID string `json:"user_id"`
		} `json:"agent"`
		Token string `json:"token"`
	}
	if err := json.Unmarshal(createRec.Body.Bytes(), &created); err != nil {
		t.Fatal(err)
	}
	botID := created.Agent.UserID
	shareRoom(t, st, testStaffOrg, owner.ID, botID)
	shareRoom(t, st, testStaffOrg, peer.ID, botID)

	// Set up owner's E2EE master key and device, and bot's device d1.
	ownerID := newIdentity(t, testStaffOrg, owner.ID)
	if rec := doBearerJSON(t, srv, http.MethodPut, "/api/v1/keys/master", ownerSC.Value, ownerID.put(t, 0), nil); rec.Code != http.StatusOK {
		t.Fatalf("owner master key = %d %s", rec.Code, rec.Body.String())
	}
	ownerDev := newTestDevice(t, owner.ID, "OWNERDEVICE1")
	registerDevice(t, srv, ownerSC.Value, ownerDev)
	d1 := newTestDevice(t, botID, "BOTDEVICE1")
	registerDevice(t, srv, created.Token, d1)

	vouchPath := "/api/v1/keys/bots/" + botID + "/devices"
	if rec := doBearerJSON(t, srv, http.MethodPut, vouchPath, ownerSC.Value, botList(t, ownerID, owner.ID, botID, 0, 1, d1), nil); rec.Code != http.StatusOK {
		t.Fatalf("owner vouch = %d %s", rec.Code, rec.Body.String())
	}

	sendMail := func(tok string) int {
		return doBearerJSON(t, srv, http.MethodPut, "/api/v1/to-device", tok, map[string]any{
			"device_id": d1.id,
			"messages":  []map[string]string{{"user_id": owner.ID, "device_id": ownerDev.id, "type": "olm.v1", "content": "x"}},
		}, nil).Code
	}
	if c := sendMail(created.Token); c != http.StatusOK {
		t.Fatalf("send before renewal = %d, want 200", c)
	}

	// Admin renews the bot token without the owner taking part.
	renewRec := staffDo(staffSC, staffCC, http.MethodPost, "/api/admin/agents/"+created.Agent.ID+"/rotate", nil)
	if renewRec.Code != http.StatusOK {
		t.Fatalf("renew hosted bot = %d %s", renewRec.Code, renewRec.Body.String())
	}
	var renewed struct {
		Token string `json:"token"`
	}
	if err := json.Unmarshal(renewRec.Body.Bytes(), &renewed); err != nil {
		t.Fatal(err)
	}

	type queryResp struct {
		Devices    map[string][]map[string]any `json:"devices"`
		BotDevices map[string]struct {
			OwnerID string              `json:"owner_id"`
			Epoch   int64               `json:"epoch"`
			Devices []map[string]string `json:"devices"`
		} `json:"bot_devices"`
		BotEpochs map[string]int64 `json:"bot_epochs"`
	}
	queryAs := func(tok string) queryResp {
		t.Helper()
		var q queryResp
		rec := doBearerJSON(t, srv, http.MethodPost, "/api/v1/keys/query", tok, map[string]any{"user_ids": []string{botID}}, nil)
		if rec.Code != http.StatusOK {
			t.Fatalf("keys/query = %d %s", rec.Code, rec.Body.String())
		}
		decodeBody(t, rec.Body.Bytes(), &q)
		return q
	}

	// Immediately after renewal: bot has no uploaded devices and no vouched device list.
	if q := queryAs(peerSC.Value); len(q.Devices[botID]) != 0 || len(q.BotDevices) != 0 {
		t.Fatalf("after hosted renewal, peer still sees bot devices or vouch: devices=%v bot_devices=%v", q.Devices[botID], q.BotDevices)
	}

	// Even if the bot re-uploads its exact same old keys with the renewed token, it must remain
	// unvouched (no bot_devices in query, 403 on to-device) until the owner vouches again.
	registerDevice(t, srv, renewed.Token, d1)
	if q := queryAs(peerSC.Value); len(q.BotDevices) != 0 {
		t.Fatalf("after bot re-uploaded old keys post-renewal, bot_devices still vouched: %+v", q.BotDevices)
	}
	if c := sendMail(renewed.Token); c != http.StatusForbidden {
		t.Fatalf("bot sent mail after renewal without owner re-vouch = %d, want 403", c)
	}

	// Non-owner query does not receive bot_epochs; owner query sees epoch floor 2 (bumped from 1).
	if q := queryAs(peerSC.Value); len(q.BotEpochs) != 0 {
		t.Fatalf("peer received bot_epochs = %+v, want empty", q.BotEpochs)
	}
	if q := queryAs(ownerSC.Value); q.BotEpochs[botID] != 2 {
		t.Fatalf("owner bot_epochs[%s] = %d, want 2", botID, q.BotEpochs[botID])
	}

	// Rolling back or using the pre-renewal epoch must be refused; vouching at epoch 3 succeeds.
	if rec := doBearerJSON(t, srv, http.MethodPut, vouchPath, ownerSC.Value, botList(t, ownerID, owner.ID, botID, 0, 1, d1), nil); rec.Code != http.StatusConflict {
		t.Fatalf("vouch rollback epoch 0->1 = %d %s, want 409", rec.Code, rec.Body.String())
	}
	if rec := doBearerJSON(t, srv, http.MethodPut, vouchPath, ownerSC.Value, botList(t, ownerID, owner.ID, botID, 1, 2, d1), nil); rec.Code != http.StatusConflict {
		t.Fatalf("stale pre-renewal vouch epoch 1->2 = %d %s, want 409", rec.Code, rec.Body.String())
	}
	if rec := doBearerJSON(t, srv, http.MethodPut, vouchPath, ownerSC.Value, botList(t, ownerID, owner.ID, botID, 2, 3, d1), nil); rec.Code != http.StatusOK {
		t.Fatalf("owner re-vouch epoch 2->3 = %d %s", rec.Code, rec.Body.String())
	}
	if q := queryAs(peerSC.Value); q.BotDevices[botID].Epoch != 3 || len(q.BotDevices[botID].Devices) != 1 {
		t.Fatalf("after owner re-vouch, peer query = %+v", q.BotDevices)
	}
	if c := sendMail(renewed.Token); c != http.StatusOK {
		t.Fatalf("bot send after owner re-vouch = %d, want 200", c)
	}
}

// TestHostedBotRenewalRejectsConcurrentVouch verifies that an owner-signed bot device update
// prepared before hosted renewal (both from an existing epoch E and from unvouched epoch 0)
// cannot commit after renewal even if the renewed bot re-uploads its old device keys.
func TestHostedBotRenewalRejectsConcurrentVouch(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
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
	admitOrg(t, st, testStaffOrg)

	staffAdmin := &store.User{
		ID: "usr_staff_cvouch", Username: "staffcvouch", Role: "admin", Status: "active",
		SSOProvider: "kyidentity", SSOSubject: "staff-cvouch-1", OrgID: testStaffOrg,
	}
	if err := st.Users().CreateUser(ctx, staffAdmin); err != nil {
		t.Fatal(err)
	}
	signIn := func(sub, uname string) (*http.Cookie, *http.Cookie) {
		t.Helper()
		claims := map[string]any{"sub": sub, "preferred_username": uname, "org_id": testStaffOrg, "auth_time": clk.Now().Unix()}
		if sub == staffAdmin.SSOSubject {
			claims["roles"] = []string{"kymessage.admin"}
		}
		w := idp.signIn(srv, claims)
		var sc, cc *http.Cookie
		for _, ck := range w.Result().Cookies() {
			if ck.Name == "__Host-ky_session" {
				sc = ck
			} else if ck.Name == "__Host-ky_csrf" {
				cc = ck
			}
		}
		if sc == nil || cc == nil {
			t.Fatalf("signIn(%s): %d %s", uname, w.Code, w.Body.String())
		}
		return sc, cc
	}
	staffSC, staffCC := signIn("staff-cvouch-1", "staffcvouch")
	ownerSC, _ := signIn("owner-cvouch-1", "ownercvouch")
	owner, err := st.Users().GetUserBySSO(ctx, "kyidentity", "owner-cvouch-1")
	if err != nil {
		t.Fatal(err)
	}
	ownerID := newIdentity(t, testStaffOrg, owner.ID)
	if rec := doBearerJSON(t, srv, http.MethodPut, "/api/v1/keys/master", ownerSC.Value, ownerID.put(t, 0), nil); rec.Code != http.StatusOK {
		t.Fatalf("master key = %d %s", rec.Code, rec.Body.String())
	}

	staffDo := func(method, path string, body any) *httptest.ResponseRecorder {
		var rdr *strings.Reader
		if body != nil {
			raw, _ := json.Marshal(body)
			rdr = strings.NewReader(string(raw))
		} else {
			rdr = strings.NewReader("")
		}
		req := httptest.NewRequest(method, path, rdr)
		req.AddCookie(staffSC)
		req.AddCookie(staffCC)
		req.Header.Set("X-CSRF-Token", staffCC.Value)
		if body != nil {
			req.Header.Set("Content-Type", "application/json")
		}
		rec := httptest.NewRecorder()
		srv.ServeHTTP(rec, req)
		return rec
	}

	// Case A: bot already vouched at epoch 1; owner prepares update (1->2) before renewal.
	var botA struct {
		Agent struct {
			ID     string `json:"id"`
			UserID string `json:"user_id"`
		} `json:"agent"`
		Token string `json:"token"`
	}
	decodeBody(t, staffDo(http.MethodPost, "/api/admin/agents", map[string]string{"name": "agent-cvouch-a", "owner": owner.ID}).Body.Bytes(), &botA)
	dA := newTestDevice(t, botA.Agent.UserID, "BOTCVOUCHA1")
	registerDevice(t, srv, botA.Token, dA)
	vouchPathA := "/api/v1/keys/bots/" + botA.Agent.UserID + "/devices"
	if rec := doBearerJSON(t, srv, http.MethodPut, vouchPathA, ownerSC.Value, botList(t, ownerID, owner.ID, botA.Agent.UserID, 0, 1, dA), nil); rec.Code != http.StatusOK {
		t.Fatalf("botA initial vouch = %d %s", rec.Code, rec.Body.String())
	}
	// Owner signs concurrent update reading epoch 1 before renewal.
	preRenewalVouchA := botList(t, ownerID, owner.ID, botA.Agent.UserID, 1, 2, dA)
	var renewedA struct {
		Token string `json:"token"`
	}
	renewRecA := staffDo(http.MethodPost, "/api/admin/agents/"+botA.Agent.ID+"/rotate", nil)
	if renewRecA.Code != http.StatusOK {
		t.Fatalf("renew botA = %d %s", renewRecA.Code, renewRecA.Body.String())
	}
	decodeBody(t, renewRecA.Body.Bytes(), &renewedA)
	// Bot re-uploads its old device keys with the renewed token; stale pre-renewal vouch must fail.
	registerDevice(t, srv, renewedA.Token, dA)
	if rec := doBearerJSON(t, srv, http.MethodPut, vouchPathA, ownerSC.Value, preRenewalVouchA, nil); rec.Code != http.StatusConflict {
		t.Fatalf("botA pre-renewal concurrent vouch (1->2) = %d %s, want 409", rec.Code, rec.Body.String())
	}
	// Fresh post-renewal vouch at bumped epoch floor (2->3) succeeds.
	if rec := doBearerJSON(t, srv, http.MethodPut, vouchPathA, ownerSC.Value, botList(t, ownerID, owner.ID, botA.Agent.UserID, 2, 3, dA), nil); rec.Code != http.StatusOK {
		t.Fatalf("botA post-renewal vouch (2->3) = %d %s, want 200", rec.Code, rec.Body.String())
	}

	// Case B: bot never vouched (epoch 0); owner prepares initial vouch (0->1) before renewal.
	var botB struct {
		Agent struct {
			ID     string `json:"id"`
			UserID string `json:"user_id"`
		} `json:"agent"`
		Token string `json:"token"`
	}
	decodeBody(t, staffDo(http.MethodPost, "/api/admin/agents", map[string]string{"name": "agent-cvouch-b", "owner": owner.ID}).Body.Bytes(), &botB)
	dB := newTestDevice(t, botB.Agent.UserID, "BOTCVOUCHB1")
	registerDevice(t, srv, botB.Token, dB)
	vouchPathB := "/api/v1/keys/bots/" + botB.Agent.UserID + "/devices"
	preRenewalVouchB := botList(t, ownerID, owner.ID, botB.Agent.UserID, 0, 1, dB)
	var renewedB struct {
		Token string `json:"token"`
	}
	renewRecB := staffDo(http.MethodPost, "/api/admin/agents/"+botB.Agent.ID+"/rotate", nil)
	if renewRecB.Code != http.StatusOK {
		t.Fatalf("renew botB = %d %s", renewRecB.Code, renewRecB.Body.String())
	}
	decodeBody(t, renewRecB.Body.Bytes(), &renewedB)
	registerDevice(t, srv, renewedB.Token, dB)
	if rec := doBearerJSON(t, srv, http.MethodPut, vouchPathB, ownerSC.Value, preRenewalVouchB, nil); rec.Code != http.StatusConflict {
		t.Fatalf("botB pre-renewal concurrent vouch (0->1) = %d %s, want 409", rec.Code, rec.Body.String())
	}
	// Fresh post-renewal vouch at bumped epoch floor (1->2) succeeds.
	if rec := doBearerJSON(t, srv, http.MethodPut, vouchPathB, ownerSC.Value, botList(t, ownerID, owner.ID, botB.Agent.UserID, 1, 2, dB), nil); rec.Code != http.StatusOK {
		t.Fatalf("botB post-renewal vouch (1->2) = %d %s, want 200", rec.Code, rec.Body.String())
	}
}

// TestHostedLegacyPendingPairingRefused verifies that in hosted multi-tenant mode, a pending
// device pairing without ParentHardExpiresAt is refused instead of guessing created_at + 24h.
func TestHostedLegacyPendingPairingRefused(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	_, st, cfg := setupTestServer(t)
	cfg.Tenancy = config.TenancyConfig{Mode: config.TenancyMulti, StaffOrgID: testStaffOrg}
	cfg.Security.SessionTTL = config.SingleTenantSessionTTL
	cfg.Security.CookieSecure = true
	srv := api.NewServer(cfg, st)

	t0 := time.Now().UTC().Truncate(time.Second)
	srv.SetClock(func() time.Time { return t0 })
	const org = "00000000-0000-4000-8000-0000000000d9"
	admitOrg(t, st, org)

	u := &store.User{
		ID: "u_legacy_pair", Username: "legacypair", Role: "user", Status: "active",
		SSOProvider: "kyidentity", SSOSubject: "sub-legacy-pair", OrgID: org,
	}
	if err := st.Users().CreateUser(ctx, u); err != nil {
		t.Fatal(err)
	}

	// Simulate an upgraded legacy pending pairing with zero ParentHardExpiresAt.
	const secret = "legacy-pending-pairing-secret-0123456789abcdef"
	if err := st.Devices().CreatePairing(ctx, &store.DevicePairing{
		Secret:          secret,
		UserID:          u.ID,
		Status:          "pending",
		CreatedAt:       t0,
		ExpiresAt:       t0.Add(90 * time.Second),
		AuthenticatedAt: t0.Add(-23 * time.Hour),
	}, u.PasswordHash); err != nil {
		t.Fatalf("CreatePairing: %v", err)
	}

	body := fmt.Sprintf(`{"secret":%q,"device_name":"legacy-phone","platform":"android"}`, secret)
	req := httptest.NewRequest(http.MethodPost, "/api/devices/pair/verify", strings.NewReader(body))
	req.Header.Set("Content-Type", "application/json")
	rec := httptest.NewRecorder()
	srv.ServeHTTP(rec, req)
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("legacy pending pairing verify = %d %s, want 400 refused", rec.Code, rec.Body.String())
	}
	for _, ck := range rec.Result().Cookies() {
		if ck.Name == "__Host-ky_session" || ck.Name == "ky_session" {
			t.Fatalf("refused legacy pairing still set session cookie: %+v", ck)
		}
	}
	var resp map[string]any
	_ = json.Unmarshal(rec.Body.Bytes(), &resp)
	if tok, _ := resp["session_token"].(string); tok != "" {
		t.Fatalf("refused legacy pairing returned session_token")
	}
	if _, err := st.Audit().LatestAuditRecord(ctx, "device.paired"); !errors.Is(err, store.ErrNotFound) {
		t.Fatalf("refused legacy pairing logged device.paired audit: %v", err)
	}
}

// TestSingleTenantBotRotationKeepsVouchedDevices verifies that single-tenant bot rotation
// keeps existing vouched device behavior unchanged.
func TestSingleTenantBotRotationKeepsVouchedDevices(t *testing.T) {
	t.Parallel()
	srv, st, _ := setupTestServer(t)
	alice, _ := createChatTestUser(t, st, "u_st_rot_alice", "strotalice", "user")
	aliceTok := freshSession(t, st, alice)
	admin := loginAs(t, srv, st, "strotadmin", "admin")
	created := decode[agentTokenBody](t, adminDo(t, srv, admin, http.MethodPost, "/api/admin/agents", map[string]string{
		"name": "agent-st-rot", "owner": alice.ID,
	}))
	botID := created.Agent.UserID
	aliceID := newIdentity(t, store.DefaultTenantID, alice.ID)
	if rec := doBearerJSON(t, srv, http.MethodPut, "/api/v1/keys/master", aliceTok, aliceID.put(t, 0), nil); rec.Code != http.StatusOK {
		t.Fatalf("master key = %d %s", rec.Code, rec.Body.String())
	}
	d1 := newTestDevice(t, botID, "STBOTDEVICE1")
	registerDevice(t, srv, created.Token, d1)
	if rec := doBearerJSON(t, srv, http.MethodPut, "/api/v1/keys/bots/"+botID+"/devices", aliceTok, botList(t, aliceID, alice.ID, botID, 0, 1, d1), nil); rec.Code != http.StatusOK {
		t.Fatalf("vouch = %d %s", rec.Code, rec.Body.String())
	}
	if rec := adminDo(t, srv, admin, http.MethodPost, "/api/admin/agents/"+created.Agent.ID+"/rotate", nil); rec.Code != http.StatusOK {
		t.Fatalf("single-tenant rotate = %d %s", rec.Code, rec.Body.String())
	}
	var q botQuery
	decodeBody(t, doBearerJSON(t, srv, http.MethodPost, "/api/v1/keys/query", aliceTok, map[string]any{"user_ids": []string{botID}}, nil).Body.Bytes(), &q)
	if len(q.Devices[botID]) != 1 || q.BotDevices[botID].Epoch != 1 {
		t.Fatalf("single-tenant rotate altered bot devices: devices=%v bot_devices=%+v", q.Devices[botID], q.BotDevices)
	}
}

type renewingOnListStore struct {
	store.Store
	agents store.AgentStore
}

func (r *renewingOnListStore) Agents() store.AgentStore { return r.agents }

type renewingOnListAgents struct {
	store.AgentStore
	onList func()
	once   sync.Once
}

func (r *renewingOnListAgents) ListAgents(ctx context.Context) ([]*store.Agent, error) {
	list, err := r.AgentStore.ListAgents(ctx)
	if err == nil && r.onList != nil {
		r.once.Do(r.onList)
	}
	return list, err
}

// TestExpireIdleAgentsSkipsConcurrentlyRenewedToken verifies that when an admin renews an
// expired hosted bot token after ExpireIdleAgents reads its expired snapshot, the sweep reloads
// the renewed agent, rechecks its expiry, and leaves the fresh 90-day token active.
func TestExpireIdleAgentsSkipsConcurrentlyRenewedToken(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	_, st, cfg := setupTestServer(t)
	cfg.Tenancy = config.TenancyConfig{Mode: config.TenancyMulti, StaffOrgID: testStaffOrg}
	cfg.Security.SessionTTL = config.SingleTenantSessionTTL
	cfg.Security.CookieSecure = true
	admitOrg(t, st, testStaffOrg)

	now := time.Now().UTC().Truncate(time.Second)
	owner := &store.User{
		ID: "usr_sweep_ren", Username: "sweeprenowner", Role: "user", Status: "active",
		SSOProvider: "kyidentity", SSOSubject: "sub-sweep-ren", OrgID: testStaffOrg,
	}
	bot := &store.User{
		ID: "bot_sweep_ren", Username: "agent-sweep-ren", Role: "bot", Status: "active",
		SSOProvider: "bot", OrgID: testStaffOrg,
	}
	for _, u := range []*store.User{owner, bot} {
		if err := st.Users().CreateUser(ctx, u); err != nil {
			t.Fatal(err)
		}
	}
	expiredAt := now.Add(-time.Hour)
	oldHash := crypto.SHA256Hex([]byte("kybot_expired_before_sweep"))
	newHash := crypto.SHA256Hex([]byte("kybot_renewed_during_sweep"))
	if err := st.Agents().CreateAgent(ctx, &store.Agent{
		ID: "agt_sweep_ren", UserID: bot.ID, Username: bot.Username, DisplayName: "Sweep Renew Bot",
		OwnerUserID: owner.ID, TokenHash: oldHash, TokenState: store.AgentTokenActive,
		ExpiresAt: &expiredAt, CreatedBy: "admin", CreatedAt: now.Add(-91 * 24 * time.Hour),
	}); err != nil {
		t.Fatal(err)
	}

	// Simulate an admin renewing the bot immediately after ExpireIdleAgents calls ListAgents.
	freshExp := now.Add(config.HostedAgentTokenMaxTTL)
	wrapped := &renewingOnListStore{
		Store: st,
		agents: &renewingOnListAgents{
			AgentStore: st.Agents(),
			onList: func() {
				_ = st.Agents().SetAgentToken(ctx, "agt_sweep_ren", store.AgentTokenExpect{
					TokenHash: oldHash, State: store.AgentTokenActive, Revision: 0,
				}, newHash, store.AgentTokenActive, &freshExp, true, store.AgentIssuer{})
			},
		},
	}
	srv := api.NewServer(cfg, wrapped)
	srv.SetClock(func() time.Time { return now })

	if err := srv.ExpireIdleAgents(ctx, now); err != nil {
		t.Fatalf("ExpireIdleAgents: %v", err)
	}
	got, err := st.Agents().GetAgent(ctx, "agt_sweep_ren")
	if err != nil {
		t.Fatal(err)
	}
	if got.TokenState != store.AgentTokenActive || got.TokenHash != newHash {
		t.Fatalf("sweep expired concurrently renewed token: %+v", got)
	}
	if _, err := st.Audit().LatestAuditRecord(ctx, "agent.expire"); !errors.Is(err, store.ErrNotFound) {
		t.Fatalf("unexpected agent.expire audit for concurrently renewed token: %v", err)
	}
}
