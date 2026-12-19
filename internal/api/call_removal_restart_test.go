package api_test

import (
	"context"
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

// A removal that commits, and finishes retiring the call's room, while bob's join is in flight
// (after the route checked membership, before the call seated him): the route re-reads
// membership after Join, takes the seat back out as a removal and sends no token.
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

	rec := doBearerJSON(t, f.srv, http.MethodPost, f.room+"/calls/join", f.tok["bob"], map[string]any{"audio": true, "protect_ip": true}, nil)
	if rc.armed.Load() {
		t.Fatal("test setup: the race hook never ran")
	}
	if rec.Code != http.StatusNotFound || strings.Contains(rec.Body.String(), "livekit_token") {
		t.Fatalf("join racing a removal = %d (%s), want 404 without a token", rec.Code, rec.Body)
	}
	deleted := f.lk.deletedRooms()
	if !contains(deleted, first) {
		t.Fatalf("deleted %v, want the room from before the removal %s", deleted, first)
	}
	// The room bob's join reached (the one the removal moved the call to) is retired too.
	now := f.join("alice")
	if now == first || len(deleted) < 2 {
		t.Fatalf("call on %q, deleted %v: want bob's seat taken back out as a removal", now, deleted)
	}
	state := doBearerJSON(t, f.srv, http.MethodGet, f.room+"/calls/state", f.tok["alice"], nil, nil)
	if state.Code != http.StatusOK || strings.Contains(state.Body.String(), f.ids["bob"]) {
		t.Fatalf("call state after bob's refused join = %d (%s), want bob not seated", state.Code, state.Body)
	}
}
