package api_test

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/Busnes-app/ky_server_base/internal/api"
	"github.com/Busnes-app/ky_server_base/internal/auth"
	"github.com/Busnes-app/ky_server_base/internal/crypto"
	"github.com/Busnes-app/ky_server_base/internal/store"
	"github.com/Busnes-app/ky_server_base/internal/testdb"
	"github.com/coder/websocket"
)

// Every statement the authentication of a request makes is failed in turn (not only the first):
// each failure answers as the fault-free request did or 503 unavailable, never as signed out or
// revoked or a plain 500, and never ends the session, on any path:
// cookie and bearer sessions, a bot token, /api/auth/me, the WebSocket upgrade, /api/settings,
// sign-out, and the live socket's periodic check.
func TestEveryFailedAuthLookupIsUnavailable(t *testing.T) {
	db := testdb.Config(t)
	if db.Driver != "sqlite" {
		t.Skip("statement faults wrap the SQLite driver")
	}
	registerFaultyDriver()
	cfg := newTestConfig(t, db)
	cfg.Database.SQLiteDriver = faultyDriver
	st := openTestStore(t, cfg.Database)
	srv := api.NewServer(cfg, st)
	t.Cleanup(srv.Close)
	ctx := context.Background()
	user, _ := createChatTestUser(t, st, "usr_faults", "faultsuser", "user")
	admin, _ := createChatTestUser(t, st, "usr_faults_admin", "faultsadmin", "admin")
	botTok := createChatTestBot(t, st, "usr_faults_bot", "faultsbot", admin.ID)
	newSession := func(u *store.User) string {
		raw := "tok_" + crypto.RandomHex(24)
		if err := st.Sessions().CreateSession(ctx, &store.Session{TokenHash: crypto.SHA256Hex([]byte(raw)), UserID: u.ID, IPAddress: "127.0.0.1", UserAgent: "test", ExpiresAt: time.Now().Add(time.Hour)}, u.PasswordHash); err != nil {
			t.Fatal(err)
		}
		return raw
	}
	valid := func(tok string) bool {
		return doBearerJSON(t, srv, http.MethodGet, "/api/v1/rooms", tok, nil, nil).Code == http.StatusOK
	}
	cookie := func(method, path, tok string) *httptest.ResponseRecorder {
		req := httptest.NewRequest(method, path, strings.NewReader(`{}`))
		req.Header.Set("Content-Type", "application/json")
		req.AddCookie(&http.Cookie{Name: auth.SessionCookieName, Value: tok})
		req.AddCookie(&http.Cookie{Name: auth.CSRFCookieName, Value: "csrf-faults"})
		req.Header.Set("X-CSRF-Token", "csrf-faults")
		rec := httptest.NewRecorder()
		srv.ServeHTTP(rec, req)
		return rec
	}
	revoked, expired := newSession(user), newSession(user)
	if err := st.Sessions().RevokeSessionToken(ctx, crypto.SHA256Hex([]byte(revoked))); err != nil {
		t.Fatal(err)
	}
	if err := st.Sessions().ExpireSessionToken(ctx, crypto.SHA256Hex([]byte(expired))); err != nil {
		t.Fatal(err)
	}
	// answer is what a client acts on: the status and any code, or /me's authenticated flag.
	answer := func(rec *httptest.ResponseRecorder) string {
		var body struct {
			Code          string `json:"code"`
			Authenticated *bool  `json:"authenticated"`
		}
		_ = json.Unmarshal(rec.Body.Bytes(), &body)
		a := fmt.Sprintf("%d %s", rec.Code, body.Code)
		if body.Authenticated != nil {
			a += fmt.Sprintf(" authenticated=%v", *body.Authenticated)
		}
		return a
	}
	type probe func(tok string) *httptest.ResponseRecorder
	for _, c := range []struct {
		name   string
		token  func() string
		run    probe
		ending bool // a sign-out: success ends the session
		live   bool // the credential is valid: it must stay so
	}{
		{"cookie GET /api/v1/rooms", func() string { return newSession(user) }, func(tok string) *httptest.ResponseRecorder { return cookie(http.MethodGet, "/api/v1/rooms", tok) }, false, true},
		{"bearer GET /api/auth/me", func() string { return newSession(user) }, func(tok string) *httptest.ResponseRecorder {
			return doBearerJSON(t, srv, http.MethodGet, "/api/auth/me", tok, nil, nil)
		}, false, true},
		{"cookie GET /api/auth/me", func() string { return newSession(user) }, func(tok string) *httptest.ResponseRecorder { return cookie(http.MethodGet, "/api/auth/me", tok) }, false, true},
		{"bearer GET /api/v1/ws", func() string { return newSession(user) }, func(tok string) *httptest.ResponseRecorder {
			return doBearerJSON(t, srv, http.MethodGet, "/api/v1/ws", tok, nil, nil)
		}, false, true},
		{"cookie GET /api/settings", func() string { return newSession(user) }, func(tok string) *httptest.ResponseRecorder { return cookie(http.MethodGet, "/api/settings", tok) }, false, true},
		{"admin GET /api/backup/status", func() string { return newSession(admin) }, func(tok string) *httptest.ResponseRecorder { return cookie(http.MethodGet, "/api/backup/status", tok) }, false, true},
		{"bot GET /api/v1/rooms", func() string { return botTok }, func(tok string) *httptest.ResponseRecorder {
			return doBearerJSON(t, srv, http.MethodGet, "/api/v1/rooms", tok, nil, nil)
		}, false, true},
		{"cookie POST /api/auth/logout", func() string { return newSession(user) }, func(tok string) *httptest.ResponseRecorder { return cookie(http.MethodPost, "/api/auth/logout", tok) }, true, true},
		{"revoked bearer GET /api/v1/rooms", func() string { return revoked }, func(tok string) *httptest.ResponseRecorder {
			return doBearerJSON(t, srv, http.MethodGet, "/api/v1/rooms", tok, nil, nil)
		}, false, false},
		{"revoked cookie GET /api/auth/me", func() string { return revoked }, func(tok string) *httptest.ResponseRecorder { return cookie(http.MethodGet, "/api/auth/me", tok) }, false, false},
		{"expired bearer GET /api/v1/rooms", func() string { return expired }, func(tok string) *httptest.ResponseRecorder {
			return doBearerJSON(t, srv, http.MethodGet, "/api/v1/rooms", tok, nil, nil)
		}, false, false},
		{"unknown bearer GET /api/auth/me", func() string { return "tok_unknown_faults" }, func(tok string) *httptest.ResponseRecorder {
			return doBearerJSON(t, srv, http.MethodGet, "/api/auth/me", tok, nil, nil)
		}, false, false},
	} {
		tok := c.token()
		faults.arm(0)
		clean := answer(c.run(tok))
		total := faults.disarm()
		if total == 0 {
			t.Fatalf("%s: no statements counted (the faulty driver is not in use)", c.name)
		}
		for n := 1; n <= total; n++ {
			tok := c.token()
			faults.arm(n)
			rec := c.run(tok)
			faults.disarm()
			// A failed statement may cost the answer (503 unavailable, with Retry-After), never
			// change it into another one.
			if got := answer(rec); got != clean && (got != "503 unavailable" || rec.Header().Get("Retry-After") == "") {
				t.Errorf("%s, statement %d of %d failing: %s, want %q or 503 unavailable with Retry-After", c.name, n, total, got, clean)
				continue
			}
			if !c.live {
				continue
			}
			ended := !valid(tok)
			switch {
			case c.ending && rec.Code == http.StatusOK && !ended:
				t.Errorf("%s, statement %d failing: reported signed out but the session is still valid", c.name, n)
			case c.ending && rec.Code != http.StatusOK && ended:
				t.Errorf("%s, statement %d failing: %d but the session ended", c.name, n, rec.Code)
			case !c.ending && ended:
				t.Errorf("%s, statement %d failing: the session ended", c.name, n)
			}
		}
	}

	// The live socket's periodic check: a failed statement is an error, never "invalid".
	tok := newSession(user)
	hash := crypto.SHA256Hex([]byte(tok))
	faults.arm(0)
	_, _ = api.ChatSessionCheckForTest(srv, ctx, user.ID, hash)
	total := faults.disarm()
	for n := 1; n <= total; n++ {
		faults.arm(n)
		ok, err := api.ChatSessionCheckForTest(srv, ctx, user.ID, hash)
		faults.disarm()
		if !ok && err == nil {
			t.Errorf("socket session check, statement %d of %d failing: (false, nil), a revocation", n, total)
		}
	}
}

// The hub's real periodic sweep over open sockets: a member's (checked in a batch) and a bot's
// (checked on its own). Whichever statement of a sweep fails, neither gets auth.revoked or is
// closed. A revocation really on record still closes the member's socket.
func TestSocketSweepStoreFaultsNeverRevoke(t *testing.T) {
	db := testdb.Config(t)
	if db.Driver != "sqlite" {
		t.Skip("statement faults wrap the SQLite driver")
	}
	registerFaultyDriver()
	cfg := newTestConfig(t, db)
	cfg.Database.SQLiteDriver = faultyDriver
	st := openTestStore(t, cfg.Database)
	srv := api.NewServer(cfg, st)
	t.Cleanup(srv.Close)
	hub := api.ChatHubForTest(srv)
	hub.SetPingIntervalForTest(time.Hour) // only the sweeps this test runs
	ts := httptest.NewServer(srv)
	t.Cleanup(ts.Close)
	ctx := context.Background()
	_, tok := createChatTestUser(t, st, "usr_sweep_faults", "sweepfaults", "user")
	owner, _ := createChatTestUser(t, st, "usr_sweep_owner", "sweepowner", "admin")
	botTok := createChatTestBot(t, st, "usr_sweep_bot", "sweepbot", owner.ID)

	type socket struct {
		name   string
		conn   *websocket.Conn
		events chan string
		closed chan error
	}
	readCtx, readCancel := context.WithCancel(ctx)
	t.Cleanup(readCancel)
	dial := func(name, bearer string) *socket {
		dctx, dcancel := context.WithTimeout(ctx, 5*time.Second)
		conn, _, err := websocket.Dial(dctx, "ws"+strings.TrimPrefix(ts.URL, "http")+"/api/v1/ws", &websocket.DialOptions{
			HTTPHeader: http.Header{"Authorization": {"Bearer " + bearer}},
		})
		dcancel()
		if err != nil {
			t.Fatalf("dial %s: %v", name, err)
		}
		t.Cleanup(func() { _ = conn.CloseNow() })
		s := &socket{name: name, conn: conn, events: make(chan string, 64), closed: make(chan error, 1)}
		go func() {
			for {
				_, data, err := conn.Read(readCtx)
				if err != nil {
					s.closed <- err
					return
				}
				var ev struct {
					T string `json:"t"`
				}
				_ = json.Unmarshal(data, &ev)
				s.events <- ev.T
			}
		}()
		if got := <-s.events; got != "hello" {
			t.Fatalf("%s: first frame %q, want hello", name, got)
		}
		return s
	}
	sockets := []*socket{dial("member", tok), dial("bot", botTok)}
	alive := func(step string) {
		t.Helper()
		for _, s := range sockets {
			pctx, pcancel := context.WithTimeout(ctx, 2*time.Second)
			err := s.conn.Ping(pctx)
			pcancel()
			if err != nil {
				t.Fatalf("%s: the %s socket closed: %v", step, s.name, err)
			}
			for drained := false; !drained; {
				select {
				case got := <-s.events:
					if got == "auth.revoked" {
						t.Fatalf("%s: auth.revoked sent to the %s socket", step, s.name)
					}
				case err := <-s.closed:
					t.Fatalf("%s: the %s socket closed: %v", step, s.name, err)
				default:
					drained = true
				}
			}
		}
	}

	faults.arm(0)
	hub.SweepSessionsForTest(ctx)
	total := faults.disarm()
	if total < 2 {
		t.Fatalf("the sweep ran %d statements through the faulty driver, want the batch and the bot's own check", total)
	}
	alive("fault-free sweep")
	for n := 1; n <= total; n++ {
		faults.arm(n)
		hub.SweepSessionsForTest(ctx)
		faults.disarm()
		alive(fmt.Sprintf("sweep with statement %d of %d failing", n, total))
	}

	// The control: a revocation on record closes the member's socket with auth.revoked.
	if err := st.Sessions().RevokeSessionToken(ctx, crypto.SHA256Hex([]byte(tok))); err != nil {
		t.Fatal(err)
	}
	hub.SweepSessionsForTest(ctx)
	deadline := time.After(3 * time.Second)
	for {
		select {
		case got := <-sockets[0].events:
			if got == "auth.revoked" {
				return
			}
		case <-deadline:
			t.Fatal("a revoked session's socket got no auth.revoked")
		}
	}
}
