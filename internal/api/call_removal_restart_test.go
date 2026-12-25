package api_test

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/Busnes-app/ky_server_base/internal/api"
	"github.com/Busnes-app/ky_server_base/internal/store"
)

// Council round 3 on call key rotation v2 (Q4), through the HTTP routes and the startup step.

// A restart: a second server on the same database runs the startup drain, which retires the
// room of every call the first one left open, so a token from before the restart reaches no
// live room; a removal on the new server retires the call started after the restart.
func TestStartupRetiresCallRoomsFromBeforeRestart(t *testing.T) {
	t.Parallel()
	f := newRemovalFixture(t, map[string]string{"bob": "member"}, nil)
	f.join("alice")
	before := f.join("bob")

	f.srv.CloseChat()
	srv2 := api.NewServer(f.cfg, f.st)
	t.Cleanup(srv2.Close)
	if err := srv2.StartupDrainCallEvictions(context.Background()); err != nil {
		t.Fatal(err)
	}
	if got := f.lk.deletedRooms(); !contains(got, before) {
		t.Fatalf("startup deleted %v, want the room from before the restart %s", got, before)
	}
	if _, err := f.st.Chat().GetActiveCallSession(context.Background(), store.DefaultTenantID, f.room[len("/api/v1/rooms/"):]); err == nil {
		t.Fatal("a call left open by the restart is still active")
	}

	startChatBus(t, srv2)
	t.Cleanup(srv2.CloseChat)
	f.srv = srv2
	f.join("alice")
	after := f.join("bob")
	if after == before {
		t.Fatal("the call after the restart reuses a room from before it")
	}
	if rec := f.remove("alice", "bob"); rec.Code != http.StatusOK {
		t.Fatalf("remove bob = %d (%s)", rec.Code, rec.Body)
	}
	if got := f.lk.deletedRooms(); !contains(got, after) {
		t.Fatalf("deleted %v after the removal, want %s", got, after)
	}
}

// raceStore runs hook (once, when armed) the first time a join checks for a pending removal:
// after the join route verified membership and before the call seats the caller.
type raceStore struct {
	store.Store
	chat *raceChat
}

func (r *raceStore) Chat() store.ChatStore { return r.chat }

type raceChat struct {
	store.ChatStore
	target string
	armed  atomic.Bool
	hook   func()
}

func (c *raceChat) CallRemovalsPending(ctx context.Context, tenantID, roomID string, userIDs []string) (map[string]bool, error) {
	if len(userIDs) == 1 && userIDs[0] == c.target && c.armed.CompareAndSwap(true, false) {
		c.hook()
	}
	return c.ChatStore.CallRemovalsPending(ctx, tenantID, roomID, userIDs)
}

// A removal that commits while bob's join is in flight (after the route checked membership,
// before the call seated him; bob holds no seat or token yet, so it leaves the call alone): the
// route re-reads membership after Join, takes the seat back out as a removal, which retires the
// room the join reached, and sends no token.
func TestCallJoinRacingRemovalIsTakenBackOut(t *testing.T) {
	t.Parallel()
	rc := &raceChat{}
	f := newRemovalFixtureWith(t, map[string]string{"bob": "member", "carol": "member"}, nil, func(st store.Store) store.Store {
		rc.ChatStore = st.Chat()
		return &raceStore{Store: st, chat: rc}
	})
	f.join("alice")
	first := f.join("carol")
	rc.target = f.ids["bob"]
	rc.hook = func() {
		if rec := f.remove("alice", "bob"); rec.Code != http.StatusOK {
			t.Errorf("remove bob during his join = %d (%s)", rec.Code, rec.Body)
		}
	}
	rc.armed.Store(true)

	rec := doBearerJSON(t, f.srv, http.MethodPost, f.room+"/calls/join", f.tok["bob"], map[string]any{"direct_rules": 1, "audio": true, "protect_ip": true}, nil)
	if rc.armed.Load() {
		t.Fatal("test setup: the race hook never ran")
	}
	if rec.Code != http.StatusNotFound || strings.Contains(rec.Body.String(), "livekit_token") {
		t.Fatalf("join racing a removal = %d (%s), want 404 without a token", rec.Code, rec.Body)
	}
	// The room bob's join reached is retired and the call moved on.
	deleted := f.lk.deletedRooms()
	if !contains(deleted, first) {
		t.Fatalf("deleted %v, want the room bob's join reached %s", deleted, first)
	}
	if now := f.join("alice"); now == first || contains(deleted, now) {
		t.Fatalf("call on %q, deleted %v: want bob's seat taken back out as a removal", now, deleted)
	}
	if issued, err := f.st.Chat().CallIssuedRooms(context.Background(), f.ids["bob"]); err != nil || len(issued) != 0 {
		t.Fatalf("rooms still recorded for bob: %+v, %v", issued, err)
	}
	state := doBearerJSON(t, f.srv, http.MethodGet, f.room+"/calls/state", f.tok["alice"], nil, nil)
	if state.Code != http.StatusOK || strings.Contains(state.Body.String(), f.ids["bob"]) {
		t.Fatalf("call state after bob's refused join = %d (%s), want bob not seated", state.Code, state.Body)
	}
}

// The escalate route's call state names the SFU room: ky_<call_id>_e<epoch> is the room the
// server created (web/browser/calls.spec.mjs joins it as an outside participant).
func TestEscalateStateNamesTheSFURoom(t *testing.T) {
	t.Parallel()
	f := newRemovalFixture(t, map[string]string{"bob": "member"}, nil)
	for _, n := range []string{"alice", "bob"} {
		if rec := doBearerJSON(t, f.srv, http.MethodPost, f.room+"/calls/join", f.tok[n], map[string]any{"direct_rules": 1, "audio": true}, nil); rec.Code != http.StatusOK {
			t.Fatalf("%s join = %d (%s)", n, rec.Code, rec.Body)
		}
	}
	rec := doBearerJSON(t, f.srv, http.MethodPost, f.room+"/calls/escalate", f.tok["alice"], map[string]any{"reason": "manual"}, nil)
	var resp struct {
		Call struct {
			CallID string `json:"call_id"`
			Mode   string `json:"mode"`
			Epoch  int    `json:"epoch"`
		} `json:"call"`
	}
	if rec.Code != http.StatusOK || json.Unmarshal(rec.Body.Bytes(), &resp) != nil || resp.Call.Mode != store.CallModeSFULiveKit {
		t.Fatalf("escalate = %d (%s)", rec.Code, rec.Body)
	}
	want := fmt.Sprintf("ky_%s_e%d", resp.Call.CallID, resp.Call.Epoch)
	f.lk.mu.Lock()
	created := append([]string(nil), f.lk.created...)
	f.lk.mu.Unlock()
	if !contains(created, want) {
		t.Fatalf("created rooms %v, want %s", created, want)
	}
	if now := f.join("alice"); now != want {
		t.Fatalf("a join's token names %q, want %s", now, want)
	}
}
