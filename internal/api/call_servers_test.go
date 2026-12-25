package api_test

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/Busnes-app/ky_server_base/internal/config"
	"github.com/Busnes-app/ky_server_base/internal/store"
)

// beforeCall runs run before a new call and its first seat are written.
type beforeCall struct {
	store.Store
	run *atomic.Pointer[func()]
}

func (s beforeCall) Chat() store.ChatStore { return beforeCallChat{s.Store.Chat(), s.run} }

type beforeCallChat struct {
	store.ChatStore
	run *atomic.Pointer[func()]
}

func (c beforeCallChat) CreateOwnedCallSessionRinging(ctx context.Context, cs *store.CallSession, seat store.CallSeat, video bool) error {
	if run := c.run.Load(); run != nil {
		(*run)()
	}
	return c.ChatStore.CreateOwnedCallSessionRinging(ctx, cs, seat, video)
}

// A hosted cell with call servers: the monitor's test call, with its own secret, lets a server
// open; until then people read that calls are interrupted, and the browser may reach every
// server of the file.
func TestCallServerEndpoints(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	lk := &removalLiveKit{}
	var opening atomic.Pointer[func()] // runs while a room is opened
	var seating atomic.Pointer[func()] // runs before a call's first seat is taken
	answers := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if lk.missing.Load() {
			http.Error(w, "unavailable", http.StatusServiceUnavailable)
			return
		}
		if run := opening.Load(); run != nil && strings.HasSuffix(r.URL.Path, "/CreateRoom") {
			(*run)()
		}
		_, _ = w.Write([]byte(`{}`))
	}))
	t.Cleanup(answers.Close)
	secret := strings.Repeat("t", 32)
	srv, _, st, _ := newReplicasWithStore(t, func(s store.Store) store.Store { return beforeCall{s, &seating} }, func(c *config.Config) {
		c.RTC.CallServers = []config.CallServer{
			{ID: "a", URL: "https://calls-a.example.test", AdminURL: answers.URL, Key: "key-a", Secret: strings.Repeat("a", 32)},
			{ID: "b", URL: "https://calls-b.example.test", AdminURL: "https://admin-b.example.test", Key: "key-b", Secret: strings.Repeat("b", 32)},
		}
		c.RTC.CallServerTestSecret = secret
	})
	user, tok := createOrgUser(t, st, "cs-user", "csuser", "user", replicaOrgA)
	room := &store.Room{TenantID: replicaOrgA, Kind: store.RoomKindChannel, CreatedBy: user.ID, Name: "Calls"}
	if err := st.Chat().CreateRoom(ctx, room, nil); err != nil {
		t.Fatal(err)
	}
	post := func(path, bearer string, body any, status int, holds string) *httptest.ResponseRecorder {
		t.Helper()
		w := doBearerJSON(t, srv, http.MethodPost, path, bearer, body, nil)
		if w.Code != status || !strings.Contains(w.Body.String(), holds) {
			t.Fatalf("POST %s = %d %s; want %d %s", path, w.Code, w.Body, status, holds)
		}
		return w
	}
	command := func(cmd store.CallServerCommand) {
		t.Helper()
		if _, _, err := st.Chat().SwitchCallServer(ctx, cmd); err != nil {
			t.Fatal(err)
		}
	}
	const test, passed = "/api/call-servers/test", "/api/call-servers/test/passed"
	generation := func(n int) map[string]any { return map[string]any{"generation": n} }

	for _, bearer := range []string{"", tok, secret + "x", strings.Repeat("a", 32)} {
		post(test, bearer, nil, http.StatusUnauthorized, "")
		post(passed, bearer, generation(1), http.StatusUnauthorized, "")
	}
	if w := doBearerJSON(t, srv, http.MethodPost, test, "", nil, map[string]string{"Authorization": secret}); w.Code != http.StatusUnauthorized {
		t.Errorf("the secret without Bearer = %d", w.Code)
	}
	post(test, secret, nil, http.StatusConflict, "call_server_closed")
	post(passed, secret, generation(1), http.StatusConflict, "call_server_closed")

	command(store.CallServerCommand{Op: "prepare", Server: "a"})
	join := "/api/v1/rooms/" + room.ID + "/calls/join"
	w := post(join, tok, map[string]any{"direct_rules": 1, "protect_ip": true}, http.StatusServiceUnavailable, `"error":"Calls are interrupted. Please try again shortly."`)
	if w.Header().Get("Retry-After") == "" || !strings.Contains(w.Body.String(), "sfu_unavailable") {
		t.Errorf("%v %s", w.Header(), w.Body)
	}
	csp := w.Header().Get("Content-Security-Policy")
	for _, host := range []string{"calls-a", "calls-b"} {
		if !strings.Contains(csp, " https://"+host+".example.test wss://"+host+".example.test") {
			t.Errorf("CSP without %s: %s", host, csp)
		}
	}
	if strings.Contains(csp, "admin-b") {
		t.Errorf("CSP names an admin address: %s", csp)
	}

	lk.missing.Store(true)
	post(test, secret, nil, http.StatusBadGateway, "call_server_unreachable")
	lk.missing.Store(false)
	w = post(test, secret, nil, http.StatusOK, `"server":"a","generation":1,"url":"wss://calls-a.example.test","tickets":["`)
	if w.Header().Get("Cache-Control") != "no-store" {
		t.Errorf("tickets may be cached: %v", w.Header())
	}
	for _, bad := range []any{nil, generation(0), map[string]any{"generation": "1"}} {
		post(passed, secret, bad, http.StatusBadRequest, "generation is required")
	}
	post(passed, secret, generation(2), http.StatusConflict, "call_server_closed")
	post(passed, secret, generation(1), http.StatusNoContent, "")
	command(store.CallServerCommand{Op: "open", Server: "a", From: 1})
	post(join, tok, map[string]any{"direct_rules": 1, "protect_ip": true}, http.StatusOK, `wss://calls-a.example.test`)
	post("/api/v1/rooms/"+room.ID+"/calls/leave", tok, nil, http.StatusOK, "")
	// Closed by the operator while someone joins: before their seat is taken, and while their
	// room is opened.
	closes := func(from int64) *func() {
		run := func() {
			seating.Store(nil)
			command(store.CallServerCommand{Op: "close", Server: "a", From: from})
		}
		return &run
	}
	seating.Store(closes(2))
	post(join, tok, map[string]any{"direct_rules": 1, "protect_ip": true}, http.StatusServiceUnavailable, "Calls are interrupted")
	command(store.CallServerCommand{Op: "prepare", Server: "a", Restarted: true, From: 3})
	post(passed, secret, generation(4), http.StatusNoContent, "")
	command(store.CallServerCommand{Op: "open", Server: "a", From: 4})
	opening.Store(closes(5))
	post(join, tok, map[string]any{"direct_rules": 1, "protect_ip": true}, http.StatusConflict, "join again")
	post(join, tok, map[string]any{"direct_rules": 1, "protect_ip": true}, http.StatusServiceUnavailable, "Calls are interrupted")
}

// Without the file there is no such endpoint.
func TestNoCallServerEndpointsWithoutTheFile(t *testing.T) {
	t.Parallel()
	srv, _, _ := setupTestServer(t)
	for _, path := range []string{"/api/call-servers/test", "/api/call-servers/test/passed"} {
		if w := doBearerJSON(t, srv, http.MethodPost, path, "", map[string]any{"generation": 1}, nil); w.Code != http.StatusNotFound {
			t.Errorf("%s = %d %s", path, w.Code, w.Body)
		}
	}
}

// A cell without a secret, which the configuration refuses, admits nobody, and a single-tenant
// server has no such endpoint.
func TestCallServerTestNeedsASecretAndMultiMode(t *testing.T) {
	t.Parallel()
	servers := func(c *config.Config) {
		c.RTC.CallServers = []config.CallServer{{ID: "a", URL: "https://calls-a.example.test", AdminURL: "https://admin-a.example.test", Key: "key-a", Secret: strings.Repeat("a", 32)}}
	}
	multi, _, _, _ := newReplicasWithStore(t, func(s store.Store) store.Store { return s }, servers)
	single, _, _ := setupTestServer(t, servers)
	for _, path := range []string{"/api/call-servers/test", "/api/call-servers/test/passed"} {
		for _, header := range []string{"Bearer ", "Bearer", "Bearer x"} {
			if w := doBearerJSON(t, multi, http.MethodPost, path, "", map[string]any{"generation": 1}, map[string]string{"Authorization": header}); w.Code != http.StatusUnauthorized {
				t.Errorf("%s with %q = %d %s", path, header, w.Code, w.Body)
			}
		}
		if w := doBearerJSON(t, single, http.MethodPost, path, "", map[string]any{"generation": 1}, map[string]string{"Authorization": "Bearer "}); w.Code != http.StatusNotFound {
			t.Errorf("single tenant: %s = %d %s", path, w.Code, w.Body)
		}
	}
}
