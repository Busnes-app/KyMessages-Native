package api_test

import (
	"encoding/json"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/Busnes-app/ky_server_base/internal/api"
	"github.com/Busnes-app/ky_server_base/internal/testdb"
)

// pausableLink forwards TCP to the database; paused, it drops every connection and refuses new
// ones, as a database that went away does.
type pausableLink struct {
	paused atomic.Bool
	mu     sync.Mutex
	conns  []net.Conn
}

func newPausableLink(t *testing.T, target string) (*pausableLink, string) {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	l := &pausableLink{}
	t.Cleanup(func() { _ = ln.Close(); l.dropAll() })
	go func() {
		for {
			c, err := ln.Accept()
			if err != nil {
				return
			}
			if l.paused.Load() {
				_ = c.Close()
				continue
			}
			s, err := net.Dial("tcp", target)
			if err != nil {
				_ = c.Close()
				continue
			}
			l.mu.Lock()
			l.conns = append(l.conns, c, s)
			l.mu.Unlock()
			go func() { _, _ = io.Copy(s, c); _ = s.Close() }()
			go func() { _, _ = io.Copy(c, s); _ = c.Close() }()
		}
	}()
	return l, ln.Addr().String()
}

func (l *pausableLink) dropAll() {
	l.mu.Lock()
	defer l.mu.Unlock()
	for _, c := range l.conns {
		_ = c.Close()
	}
	l.conns = nil
}

func (l *pausableLink) pause()  { l.paused.Store(true); l.dropAll() }
func (l *pausableLink) resume() { l.paused.Store(false) }

// appClient keeps what a signed-in client holds and applies today's client rules to each answer:
// the web app's (an authenticated:false from /api/auth/me clears the cached keyring key) and the
// hosted Android app's (401 session_revoked deletes the local stores and the key; any other
// 401 or a 403 on a session route drops the key; session_expired signs out keeping the key).
type appClient struct {
	signedIn, key, stores bool
}

func (c *appClient) web(rec *httptest.ResponseRecorder) {
	var me struct {
		Authenticated bool `json:"authenticated"`
	}
	if rec.Code == http.StatusOK && json.Unmarshal(rec.Body.Bytes(), &me) == nil && !me.Authenticated {
		c.signedIn, c.key = false, false
	}
}

func (c *appClient) android(rec *httptest.ResponseRecorder) {
	if rec.Code != http.StatusUnauthorized && rec.Code != http.StatusForbidden {
		return
	}
	var body struct {
		Code string `json:"code"`
	}
	_ = json.Unmarshal(rec.Body.Bytes(), &body)
	switch body.Code {
	case "session_revoked", "device_revoked":
		c.signedIn, c.key, c.stores = false, false, false
	case "session_expired", "device_expired":
		c.signedIn = false
	default:
		c.signedIn, c.key = false, false
	}
}

// End to end: the server's database goes away and comes back. Every request meanwhile answers
// 503, a web client and a client following the hosted Android app's rules both keep their
// session, key and local data, and everything works again once the database is back.
func TestDatabasePauseKeepsClientsSignedIn(t *testing.T) {
	t.Parallel()
	db := testdb.Config(t)
	if db.Driver != "postgres" {
		t.Skip("PostgreSQL through a pausable link")
	}
	u, err := url.Parse(db.DSN)
	if err != nil {
		t.Fatal(err)
	}
	link, addr := newPausableLink(t, u.Host)
	u.Host = addr
	db.DSN = u.String()
	cfg := newTestConfig(t, db)
	st := openTestStore(t, cfg.Database)
	srv := api.NewServer(cfg, st)
	t.Cleanup(srv.Close)
	_, webTok := createChatTestUser(t, st, "usr_pause_web", "pauseweb", "user")
	_, appTok := createChatTestUser(t, st, "usr_pause_app", "pauseapp", "user")
	web := &appClient{signedIn: true, key: true, stores: true}
	app := &appClient{signedIn: true, key: true, stores: true}

	link.pause()
	for i := range 3 {
		me := doBearerJSON(t, srv, http.MethodGet, "/api/auth/me", webTok, nil, nil)
		web.web(me)
		rooms := doBearerJSON(t, srv, http.MethodGet, "/api/v1/rooms", appTok, nil, nil)
		app.android(rooms)
		if me.Code != http.StatusServiceUnavailable || rooms.Code != http.StatusServiceUnavailable {
			t.Fatalf("paused, try %d: /api/auth/me %d %s, /api/v1/rooms %d %s; want 503", i, me.Code, me.Body, rooms.Code, rooms.Body)
		}
	}
	link.resume()
	deadline := time.Now().Add(15 * time.Second)
	for {
		me := doBearerJSON(t, srv, http.MethodGet, "/api/auth/me", webTok, nil, nil)
		web.web(me)
		rooms := doBearerJSON(t, srv, http.MethodGet, "/api/v1/rooms", appTok, nil, nil)
		app.android(rooms)
		if me.Code == http.StatusOK && rooms.Code == http.StatusOK {
			var body struct {
				Authenticated bool `json:"authenticated"`
			}
			if json.Unmarshal(me.Body.Bytes(), &body) != nil || !body.Authenticated {
				t.Fatalf("after the pause /api/auth/me = %s", me.Body)
			}
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("still failing after the pause: %d %s / %d %s", me.Code, me.Body, rooms.Code, rooms.Body)
		}
		time.Sleep(200 * time.Millisecond)
	}
	for name, c := range map[string]*appClient{"web": web, "android": app} {
		if !c.signedIn || !c.key || !c.stores {
			t.Fatalf("%s client after the pause: %+v, want signed in with its key and stores", name, *c)
		}
	}
}
