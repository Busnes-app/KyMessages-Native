package api_test

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/Busnes-app/ky_server_base/internal/api"
	"github.com/Busnes-app/ky_server_base/internal/chat"
	"github.com/Busnes-app/ky_server_base/internal/crypto"
	"github.com/Busnes-app/ky_server_base/internal/sso"
	"github.com/coder/websocket"
)

// An organization directory gone stale is no sign-out. Live sockets close as unavailable (an
// "unavailable" event, close code 1013), never with auth.revoked; running calls end (the seats
// go at the next call reconciliation, as for a revocation); the sessions stay, and new sockets
// and call joins are refused with 503 while it lasts. Once a sync succeeds, the same session connects
// again (no new sign-in, so no new device), and an org KyIdentity suspended meanwhile gets the
// definite answer.
func TestStaleTenancyClosesSocketsAsUnavailableNotRevoked(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	e := newSyncEnv(t)
	suspended, kept := syncOrgID(0), syncOrgID(1)
	orgs := []listedOrg{
		{ID: suspended, Status: "active", Enabled: true, Revision: 10},
		{ID: kept, Status: "active", Enabled: true, Revision: 11},
	}
	e.dir.list(orgs...)
	if err := e.kyid.StartupSync(ctx); err != nil {
		t.Fatal(err)
	}
	_, suspendedTok := createOrgUser(t, e.st, "usr_stalews_susp", "stalewssusp", "user", suspended)
	_, keptTok := createOrgUser(t, e.st, "usr_stalews_kept", "stalewskept", "user", kept)
	room := roomOf(t, doBearerJSON(t, e.srv, http.MethodPost, "/api/v1/rooms", keptTok, map[string]any{"kind": "channel", "name": "stale call"}, nil))
	joinCall := func() *httptest.ResponseRecorder {
		return doBearerJSON(t, e.srv, http.MethodPost, "/api/v1/rooms/"+room+"/calls/join", keptTok, map[string]any{"direct_rules": 1, "audio": true}, nil)
	}
	inCall := func() bool {
		state := api.CallStateForTest(e.srv, room)
		return state != nil && len(state.Peers) > 0
	}
	if err := e.srv.EnforceTenancyFreshness(ctx); err != nil {
		t.Fatal(err)
	}
	if r := joinCall(); r.Code != http.StatusOK || !inCall() {
		t.Fatalf("call join before the outage: %d %s", r.Code, r.Body)
	}
	hub := api.ChatHubForTest(e.srv)
	hub.SetPingIntervalForTest(time.Hour) // only the sweeps this test runs
	ts := httptest.NewServer(e.srv)
	t.Cleanup(ts.Close)
	wsURL := "ws" + strings.TrimPrefix(ts.URL, "http") + "/api/v1/ws"
	readCtx, readCancel := context.WithCancel(ctx)
	t.Cleanup(readCancel)

	type socket struct {
		events chan string
		closed chan error
	}
	dial := func(tok string) (*socket, int, error) {
		dctx, dcancel := context.WithTimeout(ctx, 5*time.Second)
		defer dcancel()
		conn, resp, err := websocket.Dial(dctx, wsURL, &websocket.DialOptions{HTTPHeader: http.Header{"Authorization": {"Bearer " + tok}}})
		if err != nil {
			code := 0
			if resp != nil {
				code = resp.StatusCode
			}
			return nil, code, err
		}
		t.Cleanup(func() { _ = conn.CloseNow() })
		s := &socket{events: make(chan string, 64), closed: make(chan error, 1)}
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
		if got := <-s.events; got != chat.EventHello {
			t.Fatalf("first frame %q, want hello", got)
		}
		return s, http.StatusSwitchingProtocols, nil
	}
	sockets := map[string]*socket{}
	for name, tok := range map[string]string{"suspended": suspendedTok, "kept": keptTok} {
		s, _, err := dial(tok)
		if err != nil {
			t.Fatalf("dial %s: %v", name, err)
		}
		sockets[name] = s
	}

	// KyIdentity suspends one org, then cannot be reached; the last sync ages past the limit.
	orgs[0] = listedOrg{ID: suspended, Status: "suspended", Enabled: true, Revision: 12}
	e.dir.list(orgs[1], orgs[0])
	e.dir.mu.Lock()
	e.dir.down = true
	e.dir.mu.Unlock()
	if err := e.srv.SyncTenancy(ctx, false); err == nil {
		t.Fatal("sync succeeded with KyIdentity down")
	}
	e.setSyncedAt(t, time.Now().Add(-sso.StartupSyncMaxAge-time.Minute))
	api.ExpireTenancyFreshnessCacheForTest(e.srv)
	hub.SweepSessionsForTest(ctx)
	for name, s := range sockets {
		var seen []string
		deadline := time.After(3 * time.Second)
	read:
		for {
			select {
			case ev := <-s.events:
				seen = append(seen, ev)
			case err := <-s.closed:
				var ce websocket.CloseError
				if !errors.As(err, &ce) || ce.Code != websocket.StatusTryAgainLater || ce.Reason != chat.CloseReasonUnavailable {
					t.Fatalf("%s socket closed with %v, want 1013 %q", name, err, chat.CloseReasonUnavailable)
				}
				for len(s.events) > 0 { // the reader queues every frame before the close
					seen = append(seen, <-s.events)
				}
				break read
			case <-deadline:
				t.Fatalf("%s socket still open on a stale directory", name)
			}
		}
		if len(seen) != 1 || seen[0] != chat.EventUnavailable {
			t.Fatalf("%s socket got %v before closing, want only %q (never auth.revoked)", name, seen, chat.EventUnavailable)
		}
	}
	// Meeting guests get the same undecided answer: their sockets close as unavailable and
	// their sessions stay. A guest closed that way is held, not departed, and the shared sweep
	// keeps idle guest sessions.
	if ok, err := api.MeetingGuestsAllowedForTest(e.srv, ctx, kept); ok || !errors.Is(err, chat.ErrUnavailable) {
		t.Fatalf("meeting guest policy while stale: %v %v, want ErrUnavailable", ok, err)
	}
	api.GuestDisconnectedForTest(e.srv, "gst_unavailable", true)
	api.GuestDisconnectedForTest(e.srv, "gst_left", false)
	if !api.GuestHeldForTest(e.srv, "gst_unavailable") || api.GuestHeldForTest(e.srv, "gst_left") {
		t.Fatal("only the guest closed as unavailable must be held")
	}
	if !e.srv.KeepIdleGuests(ctx) {
		t.Fatal("the shared sweep would remove idle guest sessions while stale")
	}
	api.ReconcileCallsForTest(e.srv, ctx)
	if inCall() {
		t.Fatal("a call still holds its seats on a stale directory")
	}
	if r := joinCall(); r.Code != http.StatusServiceUnavailable || !strings.Contains(r.Body.String(), "tenancy_stale") {
		t.Fatalf("call join while stale: %d %s, want 503 tenancy_stale", r.Code, r.Body)
	}
	for name, tok := range map[string]string{"suspended": suspendedTok, "kept": keptTok} {
		if _, err := e.st.Sessions().GetSession(ctx, crypto.SHA256Hex([]byte(tok))); err != nil {
			t.Fatalf("%s session after the stale sweep: %v, want it kept", name, err)
		}
		if _, code, err := dial(tok); err == nil || code != http.StatusServiceUnavailable {
			t.Fatalf("%s reconnect while stale: %d %v, want 503", name, code, err)
		}
	}

	// KyIdentity answers again: the same session reconnects; the suspended org is refused.
	e.dir.mu.Lock()
	e.dir.down = false
	e.dir.mu.Unlock()
	if err := e.srv.SyncTenancy(ctx, false); err != nil {
		t.Fatal(err)
	}
	if _, _, err := dial(keptTok); err != nil {
		t.Fatalf("the kept org's session did not reconnect after the sync: %v", err)
	}
	// Idle guest sessions stay a little longer, so each replica refreshes its held guests first.
	if !e.srv.KeepIdleGuests(ctx) {
		t.Fatal("idle guest sessions swept right after the recovery")
	}
	api.AgeGuestsUnservedForTest(e.srv, api.GuestKeepAfterOutageForTest)
	if e.srv.KeepIdleGuests(ctx) {
		t.Fatal("idle guest sessions kept after the recovery period")
	}
	if r := joinCall(); r.Code != http.StatusOK || !inCall() {
		t.Fatalf("call join after the sync: %d %s", r.Code, r.Body)
	}
	_, code, err := dial(suspendedTok)
	if err == nil || (code != http.StatusUnauthorized && code != http.StatusForbidden) {
		t.Fatalf("org suspended during the outage: %d %v, want 401 or 403", code, err)
	}
	if ok, err := api.IsTenantActiveForTest(e.srv, ctx, suspended); ok || err != nil {
		t.Fatalf("suspended org after the sync: %v %v, want a definite inactive", ok, err)
	}
}
