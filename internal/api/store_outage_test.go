package api_test

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/Busnes-app/ky_server_base/internal/api"
	"github.com/Busnes-app/ky_server_base/internal/auth"
	"github.com/Busnes-app/ky_server_base/internal/crypto"
	"github.com/Busnes-app/ky_server_base/internal/store"
)

// errStoreDown is a database that does not answer.
var errStoreDown = errors.New("connect: connection timed out")

// outageStore fails the lookups authentication makes while down is set: sessions, bot tokens
// and the installer's ownership check.
type outageStore struct {
	store.Store
	down *atomic.Bool
	// ownerDown fails only the installer's ownership check, which runs after the session lookup.
	ownerDown *atomic.Bool
	// revokeDown fails only the write of a revocation record; failHash only for that token hash.
	revokeDown *atomic.Bool
	failHash   *atomic.Pointer[string]
}

func (o outageStore) Sessions() store.SessionStore {
	return outageSessions{SessionStore: o.Store.Sessions(), down: o.down, revokeDown: o.revokeDown, failHash: o.failHash}
}

func (o outageStore) Agents() store.AgentStore {
	return outageAgents{AgentStore: o.Store.Agents(), down: o.down}
}

func (o outageStore) InstallerUserAllowed(ctx context.Context, u *store.User) (bool, error) {
	if o.down.Load() || o.ownerDown != nil && o.ownerDown.Load() {
		return false, errStoreDown
	}
	return o.Store.InstallerUserAllowed(ctx, u)
}

// InstallerUserAllowedWith is the installer check of a request that read installer.config with
// its session (store.SQLStore), failed the same way.
func (o outageStore) InstallerUserAllowedWith(ctx context.Context, u *store.User, raw string, set bool) (bool, error) {
	if o.down.Load() || o.ownerDown != nil && o.ownerDown.Load() {
		return false, errStoreDown
	}
	return o.Store.(interface {
		InstallerUserAllowedWith(context.Context, *store.User, string, bool) (bool, error)
	}).InstallerUserAllowedWith(ctx, u, raw, set)
}

type outageSessions struct {
	store.SessionStore
	down, revokeDown *atomic.Bool
	failHash         *atomic.Pointer[string]
}

func (s outageSessions) RevokeSessionToken(ctx context.Context, tokenHash string) error {
	if s.down.Load() || s.revokeDown != nil && s.revokeDown.Load() {
		return errStoreDown
	}
	if s.failHash != nil {
		if h := s.failHash.Load(); h != nil && *h == tokenHash {
			return errStoreDown
		}
	}
	return s.SessionStore.RevokeSessionToken(ctx, tokenHash)
}

func (s outageSessions) GetSession(ctx context.Context, tokenHash string) (*store.Session, error) {
	if s.down.Load() {
		return nil, errStoreDown
	}
	return s.SessionStore.GetSession(ctx, tokenHash)
}

func (s outageSessions) GetSessionWithUser(ctx context.Context, tokenHash string) (*store.Session, *store.User, error) {
	if s.down.Load() {
		return nil, nil, errStoreDown
	}
	return s.SessionStore.(interface {
		GetSessionWithUser(context.Context, string) (*store.Session, *store.User, error)
	}).GetSessionWithUser(ctx, tokenHash)
}

func (s outageSessions) GetSessionForRequest(ctx context.Context, tokenHash string, withOrg bool) (*store.Session, *store.User, *store.RequestChecks, error) {
	if s.down.Load() {
		return nil, nil, nil, errStoreDown
	}
	return s.SessionStore.(interface {
		GetSessionForRequest(context.Context, string, bool) (*store.Session, *store.User, *store.RequestChecks, error)
	}).GetSessionForRequest(ctx, tokenHash, withOrg)
}

type outageAgents struct {
	store.AgentStore
	down *atomic.Bool
}

func (a outageAgents) GetAgentByTokenHash(ctx context.Context, tokenHash string) (*store.Agent, error) {
	if a.down.Load() {
		return nil, errStoreDown
	}
	return a.AgentStore.GetAgentByTokenHash(ctx, tokenHash)
}

// A database that does not answer is never "signed out": every authenticated route (the chat
// WebSocket, /api/auth/me, devices, bots, E2EE identity, keyring, backup, password, settings
// and sign-out itself) answers 503 without running its handler, and the session survives. A
// missing, expired or revoked session keeps its answer.
func TestStoreOutageIsUnavailableNotSignedOut(t *testing.T) {
	t.Parallel()
	_, st, cfg := setupTestServer(t)
	down, ownerDown, revokeDown := &atomic.Bool{}, &atomic.Bool{}, &atomic.Bool{}
	srv := api.NewServer(cfg, outageStore{Store: st, down: down, ownerDown: ownerDown, revokeDown: revokeDown})
	t.Cleanup(srv.Close)
	admin, adminTok := createChatTestUser(t, st, "usr_outage_admin", "outageadmin", "admin")
	_, userTok := createChatTestUser(t, st, "usr_outage_user", "outageuser", "user")
	botTok := createChatTestBot(t, st, "usr_outage_bot", "outagebot", admin.ID)

	down.Store(true)
	for _, c := range []struct {
		method, path, token string
		body                any
	}{
		{http.MethodGet, "/api/v1/ws", userTok, nil},
		{http.MethodGet, "/api/auth/me", userTok, nil},
		{http.MethodGet, "/api/v1/rooms", userTok, nil},
		{http.MethodPost, "/api/devices/pair/init", userTok, map[string]any{}},
		{http.MethodGet, "/api/v1/bots", userTok, nil},
		{http.MethodGet, "/api/v1/rooms", botTok, nil},
		{http.MethodGet, "/api/v1/keys/master", userTok, nil},
		{http.MethodGet, "/api/backup/status", adminTok, nil},
		{http.MethodPost, "/api/auth/totp/begin", adminTok, nil},
		{http.MethodPost, "/api/auth/change-password", userTok, map[string]any{"current_password": "TestPass123!", "new_password": "AnotherPass456!"}},
		{http.MethodGet, "/api/settings", userTok, nil},
		{http.MethodPost, "/api/auth/logout", userTok, nil},
	} {
		rec := doBearerJSON(t, srv, c.method, c.path, c.token, c.body, nil)
		if rec.Code != http.StatusServiceUnavailable || !strings.Contains(rec.Body.String(), `"unavailable"`) || rec.Header().Get("Retry-After") == "" {
			t.Errorf("%s %s with the database down = %d %s, want 503 unavailable", c.method, c.path, rec.Code, rec.Body)
		}
	}
	// A failed ownership lookup (after the session was found) must not revoke the session or
	// bot token it was checking.
	down.Store(false)
	ownerDown.Store(true)
	for _, tok := range []string{userTok, botTok} {
		if rec := doBearerJSON(t, srv, http.MethodGet, "/api/v1/rooms", tok, nil, nil); rec.Code != http.StatusServiceUnavailable {
			t.Errorf("with the ownership lookup failing = %d %s, want 503", rec.Code, rec.Body)
		}
	}
	ownerDown.Store(false)
	for _, tok := range []string{userTok, adminTok, botTok} {
		if rec := doBearerJSON(t, srv, http.MethodGet, "/api/v1/rooms", tok, nil, nil); rec.Code != http.StatusOK {
			t.Fatalf("after the outage = %d %s: the credential did not survive it", rec.Code, rec.Body)
		}
	}

	// A database that flaps (error, answer, error, answer) never reads as a sign-out in between.
	for i := range 3 {
		down.Store(true)
		if rec := doBearerJSON(t, srv, http.MethodGet, "/api/auth/me", userTok, nil, nil); rec.Code != http.StatusServiceUnavailable {
			t.Fatalf("flap %d, down: /api/auth/me = %d %s", i, rec.Code, rec.Body)
		}
		down.Store(false)
		if rec := doBearerJSON(t, srv, http.MethodGet, "/api/auth/me", userTok, nil, nil); rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), `"authenticated":true`) {
			t.Fatalf("flap %d, up: /api/auth/me = %d %s", i, rec.Code, rec.Body)
		}
	}

	// A suspended account's session is revoked, but session_revoked (on which clients delete
	// their data) is answered only once that revocation is on record: a failed write is 503.
	suspended, suspendedTok := createChatTestUser(t, st, "usr_outage_suspended", "outagesuspended", "user")
	suspended.Status = "suspended"
	if err := st.Users().UpdateUser(context.Background(), suspended); err != nil {
		t.Fatal(err)
	}
	revokeDown.Store(true)
	if rec := doBearerJSON(t, srv, http.MethodGet, "/api/v1/rooms", suspendedTok, nil, nil); rec.Code != http.StatusServiceUnavailable || strings.Contains(rec.Body.String(), "session_revoked") {
		t.Fatalf("revocation not written = %d %s, want 503", rec.Code, rec.Body)
	}
	revokeDown.Store(false)
	for range 2 { // written, then read back from the record
		if rec := doBearerJSON(t, srv, http.MethodGet, "/api/v1/rooms", suspendedTok, nil, nil); rec.Code != http.StatusUnauthorized || !strings.Contains(rec.Body.String(), "session_revoked") {
			t.Fatalf("revoked = %d %s", rec.Code, rec.Body)
		}
	}

	// Without a database outage the answers are as before.
	if rec := doBearerJSON(t, srv, http.MethodGet, "/api/v1/rooms", "", nil, nil); rec.Code != http.StatusUnauthorized {
		t.Fatalf("no credential = %d", rec.Code)
	}
	if rec := doBearerJSON(t, srv, http.MethodGet, "/api/v1/rooms", "tok_unknown", nil, nil); rec.Code != http.StatusUnauthorized {
		t.Fatalf("an unknown token = %d", rec.Code)
	}
	me := httptest.NewRecorder()
	srv.ServeHTTP(me, httptest.NewRequest(http.MethodGet, "/api/auth/me", nil))
	if me.Code != http.StatusOK || !strings.Contains(me.Body.String(), `"authenticated":false`) {
		t.Fatalf("/api/auth/me signed out = %d %s", me.Code, me.Body)
	}
	if rec := doBearerJSON(t, srv, http.MethodGet, "/api/settings", "", nil, nil); rec.Code != http.StatusOK {
		t.Fatalf("public settings = %d", rec.Code)
	}
	// Expired and revoked sessions.
	_, expiredTok := createChatTestUser(t, st, "usr_outage_expired", "outageexpired", "user")
	if err := st.Sessions().ExpireSessionToken(context.Background(), crypto.SHA256Hex([]byte(expiredTok))); err != nil {
		t.Fatal(err)
	}
	if rec := doBearerJSON(t, srv, http.MethodGet, "/api/v1/rooms", expiredTok, nil, nil); rec.Code != http.StatusUnauthorized {
		t.Fatalf("an expired session = %d %s", rec.Code, rec.Body)
	}
	if err := st.Sessions().RevokeSessionToken(context.Background(), crypto.SHA256Hex([]byte(userTok))); err != nil {
		t.Fatal(err)
	}
	if rec := doBearerJSON(t, srv, http.MethodGet, "/api/v1/rooms", userTok, nil, nil); rec.Code != http.StatusUnauthorized {
		t.Fatalf("a revoked session = %d %s", rec.Code, rec.Body)
	}
}

// The same in multi mode, where the keyring binding route exists: a hosted member's session is
// never read as signed out over an outage.
func TestStoreOutageIsUnavailableNotSignedOutHosted(t *testing.T) {
	t.Parallel()
	down := &atomic.Bool{}
	a, _, st, _ := newReplicasWithStore(t, func(s store.Store) store.Store { return outageStore{Store: s, down: down} })
	_, tok := createOrgUser(t, st, "usr_outage_hosted", "outagehosted", "user", replicaOrgA)
	down.Store(true)
	for _, c := range []struct{ method, path string }{
		{http.MethodPost, "/api/auth/sso/keyring-binding"},
		{http.MethodGet, "/api/auth/me"},
		{http.MethodGet, "/api/v1/ws"},
	} {
		rec := doBearerJSON(t, a, c.method, c.path, tok, map[string]any{}, nil)
		if rec.Code != http.StatusServiceUnavailable {
			t.Errorf("%s %s with the database down = %d %s, want 503", c.method, c.path, rec.Code, rec.Body)
		}
	}
	down.Store(false)
	if rec := doBearerJSON(t, a, http.MethodGet, "/api/auth/me", tok, nil, nil); rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), `"authenticated":true`) {
		t.Fatalf("after the outage = %d %s", rec.Code, rec.Body)
	}
}

// Sign-out whose session delete fails (the store went away after the session was read) is not
// reported done: 503, the cookies are kept and the session stays valid, so the retry after the
// store is back really ends it.
func TestSignOutThatCannotDeleteTheSessionIsNotDone(t *testing.T) {
	t.Parallel()
	_, st, cfg := setupTestServer(t)
	down, revokeDown := &atomic.Bool{}, &atomic.Bool{}
	srv := api.NewServer(cfg, outageStore{Store: st, down: down, revokeDown: revokeDown})
	t.Cleanup(srv.Close)
	_, tok := createChatTestUser(t, st, "usr_signout_outage", "signoutoutage", "user")
	logout := func() *httptest.ResponseRecorder {
		req := httptest.NewRequest(http.MethodPost, "/api/auth/logout", strings.NewReader(`{}`))
		req.Header.Set("Content-Type", "application/json")
		req.AddCookie(&http.Cookie{Name: auth.SessionCookieName, Value: tok})
		req.AddCookie(&http.Cookie{Name: auth.CSRFCookieName, Value: "csrf-outage"})
		req.Header.Set("X-CSRF-Token", "csrf-outage")
		rec := httptest.NewRecorder()
		srv.ServeHTTP(rec, req)
		return rec
	}
	revokeDown.Store(true)
	rec := logout()
	if rec.Code != http.StatusServiceUnavailable || strings.Contains(rec.Body.String(), "logged_out") {
		t.Fatalf("sign-out with the delete failing = %d %s, want 503", rec.Code, rec.Body)
	}
	if cookies := rec.Result().Cookies(); len(cookies) != 0 {
		t.Fatalf("cookies cleared by a sign-out that did not happen: %v", cookies)
	}
	if rec := doBearerJSON(t, srv, http.MethodGet, "/api/v1/rooms", tok, nil, nil); rec.Code != http.StatusOK {
		t.Fatalf("session after the failed sign-out = %d, want it still valid", rec.Code)
	}
	revokeDown.Store(false)
	rec = logout()
	if rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), `"logged_out":true`) {
		t.Fatalf("retried sign-out = %d %s", rec.Code, rec.Body)
	}
	cleared := false
	for _, c := range rec.Result().Cookies() {
		if c.Name == auth.SessionCookieName && c.Value == "" {
			cleared = true
		}
	}
	if !cleared {
		t.Fatalf("retried sign-out kept the session cookie: %v", rec.Result().Cookies())
	}
	if rec := doBearerJSON(t, srv, http.MethodGet, "/api/v1/rooms", tok, nil, nil); rec.Code != http.StatusUnauthorized {
		t.Fatalf("session after the retried sign-out = %d, want 401", rec.Code)
	}
}

// A browser that lost its CSRF cookie is not stuck on a sign-out the CSRF check refuses: its
// cookie session gets a new CSRF cookie from /api/auth/me, and the retried sign-out goes
// through. Sign-out itself is never exempt from the check.
func TestLostCSRFCookieDoesNotTrapSignOut(t *testing.T) {
	t.Parallel()
	srv, st, _ := setupTestServer(t)
	_, tok := createChatTestUser(t, st, "usr_csrf_lost", "csrflost", "user")
	session := &http.Cookie{Name: auth.SessionCookieName, Value: tok}
	logout := func(csrf string) *httptest.ResponseRecorder {
		req := httptest.NewRequest(http.MethodPost, "/api/auth/logout", strings.NewReader(`{}`))
		req.Header.Set("Content-Type", "application/json")
		req.AddCookie(session)
		if csrf != "" {
			req.AddCookie(&http.Cookie{Name: auth.CSRFCookieName, Value: csrf})
			req.Header.Set("X-CSRF-Token", csrf)
		}
		rec := httptest.NewRecorder()
		srv.ServeHTTP(rec, req)
		return rec
	}
	if rec := logout(""); rec.Code != http.StatusForbidden {
		t.Fatalf("sign-out without a CSRF cookie = %d, want 403 (never exempt)", rec.Code)
	}
	req := httptest.NewRequest(http.MethodGet, "/api/auth/me", nil)
	req.AddCookie(session)
	me := httptest.NewRecorder()
	srv.ServeHTTP(me, req)
	var csrf string
	for _, c := range me.Result().Cookies() {
		if c.Name == auth.CSRFCookieName && c.Value != "" {
			csrf = c.Value
		}
	}
	if me.Code != http.StatusOK || csrf == "" {
		t.Fatalf("/api/auth/me = %d with cookies %v, want a new CSRF cookie", me.Code, me.Result().Cookies())
	}
	if rec := logout(csrf); rec.Code != http.StatusOK {
		t.Fatalf("retried sign-out = %d %s", rec.Code, rec.Body)
	}
	if rec := doBearerJSON(t, srv, http.MethodGet, "/api/v1/rooms", tok, nil, nil); rec.Code != http.StatusUnauthorized {
		t.Fatalf("session after sign-out = %d", rec.Code)
	}
	// A request with its CSRF cookie gets no new one.
	_, tok2 := createChatTestUser(t, st, "usr_csrf_kept", "csrfkept", "user")
	req = httptest.NewRequest(http.MethodGet, "/api/auth/me", nil)
	req.AddCookie(&http.Cookie{Name: auth.SessionCookieName, Value: tok2})
	req.AddCookie(&http.Cookie{Name: auth.CSRFCookieName, Value: "kept"})
	me = httptest.NewRecorder()
	srv.ServeHTTP(me, req)
	if len(me.Result().Cookies()) != 0 {
		t.Fatalf("CSRF cookie replaced although present: %v", me.Result().Cookies())
	}
}

// A sign-out carrying a bearer token and a session cookie ends both sessions before it clears
// the cookies or reports success; if one cannot be deleted, neither is reported done.
func TestSignOutEndsBearerAndCookieSessions(t *testing.T) {
	t.Parallel()
	_, st, cfg := setupTestServer(t)
	down, revokeDown := &atomic.Bool{}, &atomic.Bool{}
	srv := api.NewServer(cfg, outageStore{Store: st, down: down, revokeDown: revokeDown})
	t.Cleanup(srv.Close)
	_, bearer := createChatTestUser(t, st, "usr_both_bearer", "bothbearer", "user")
	_, cookie := createChatTestUser(t, st, "usr_both_cookie", "bothcookie", "user")
	logout := func() *httptest.ResponseRecorder {
		req := httptest.NewRequest(http.MethodPost, "/api/auth/logout", strings.NewReader(`{}`))
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("Authorization", "Bearer "+bearer)
		req.AddCookie(&http.Cookie{Name: auth.SessionCookieName, Value: cookie})
		req.AddCookie(&http.Cookie{Name: auth.CSRFCookieName, Value: "csrf-both"})
		req.Header.Set("X-CSRF-Token", "csrf-both")
		rec := httptest.NewRecorder()
		srv.ServeHTTP(rec, req)
		return rec
	}
	revokeDown.Store(true)
	if rec := logout(); rec.Code != http.StatusServiceUnavailable || len(rec.Result().Cookies()) != 0 {
		t.Fatalf("sign-out with deletes failing = %d, cookies %v", rec.Code, rec.Result().Cookies())
	}
	revokeDown.Store(false)
	if rec := logout(); rec.Code != http.StatusOK {
		t.Fatalf("sign-out = %d %s", rec.Code, rec.Body)
	}
	for name, tok := range map[string]string{"bearer": bearer, "cookie": cookie} {
		if rec := doBearerJSON(t, srv, http.MethodGet, "/api/v1/rooms", tok, nil, nil); rec.Code != http.StatusUnauthorized {
			t.Fatalf("%s session after sign-out = %d, want 401", name, rec.Code)
		}
	}
}

// A two-session sign-out where only one delete works is not done: 503, the cookies stay, the
// session whose delete failed still works, and the retry ends it.
func TestSignOutWithOneOfTwoDeletesFailing(t *testing.T) {
	t.Parallel()
	_, st, cfg := setupTestServer(t)
	down, failHash := &atomic.Bool{}, &atomic.Pointer[string]{}
	srv := api.NewServer(cfg, outageStore{Store: st, down: down, failHash: failHash})
	t.Cleanup(srv.Close)
	_, bearer := createChatTestUser(t, st, "usr_half_bearer", "halfbearer", "user")
	_, cookie := createChatTestUser(t, st, "usr_half_cookie", "halfcookie", "user")
	logout := func() *httptest.ResponseRecorder {
		req := httptest.NewRequest(http.MethodPost, "/api/auth/logout", strings.NewReader(`{}`))
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("Authorization", "Bearer "+bearer)
		req.AddCookie(&http.Cookie{Name: auth.SessionCookieName, Value: cookie})
		req.AddCookie(&http.Cookie{Name: auth.CSRFCookieName, Value: "csrf-half"})
		req.Header.Set("X-CSRF-Token", "csrf-half")
		rec := httptest.NewRecorder()
		srv.ServeHTTP(rec, req)
		return rec
	}
	h := crypto.SHA256Hex([]byte(cookie))
	failHash.Store(&h)
	if rec := logout(); rec.Code != http.StatusServiceUnavailable || len(rec.Result().Cookies()) != 0 {
		t.Fatalf("sign-out with the cookie session's delete failing = %d, cookies %v", rec.Code, rec.Result().Cookies())
	}
	if rec := doBearerJSON(t, srv, http.MethodGet, "/api/v1/rooms", cookie, nil, nil); rec.Code != http.StatusOK {
		t.Fatalf("the session whose delete failed = %d, want it still valid", rec.Code)
	}
	failHash.Store(nil)
	if rec := logout(); rec.Code != http.StatusOK {
		t.Fatalf("retried sign-out = %d %s", rec.Code, rec.Body)
	}
	for name, tok := range map[string]string{"bearer": bearer, "cookie": cookie} {
		if rec := doBearerJSON(t, srv, http.MethodGet, "/api/v1/rooms", tok, nil, nil); rec.Code != http.StatusUnauthorized {
			t.Fatalf("%s session after the retried sign-out = %d", name, rec.Code)
		}
	}
}
