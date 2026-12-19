package chat

import (
	"context"
	"errors"
	"sync"
	"testing"
	"time"

	"github.com/Busnes-app/ky_server_base/internal/store"
)

// Council round 3 on call key rotation v2 (Q4): a removal retires the current room of the chat
// room's active call, a restart retires every room from before it, and an account revocation
// covers every room the user belongs to (and, call_removal_issued_test.go, every room it holds a
// token for).

// addRoom creates another chat room in c's org with members and seats joiners on its SFU call.
func (c *sfuCall) addRoom(t *testing.T, name string, members []string, joiners ...string) (string, map[string]*JoinCallResponse) {
	t.Helper()
	ctx := context.Background()
	room := &store.Room{TenantID: "org-a", Kind: store.RoomKindChannel, Name: name, CreatedBy: members[0]}
	if err := c.st.Chat().CreateRoom(ctx, room, members); err != nil {
		t.Fatal(err)
	}
	joins := map[string]*JoinCallResponse{}
	for _, u := range joiners {
		resp, err := c.m.Join(ctx, JoinCallRequest{TenantID: "org-a", RoomID: room.ID, UserID: u, DisplayName: u, Audio: true, ProtectIP: true})
		if err != nil || resp.LiveKitToken == "" {
			t.Fatalf("join %s to %s = %+v, %v", u, name, resp, err)
		}
		joins[u] = resp
	}
	return room.ID, joins
}

func liveKitRoomOf(t *testing.T, m *CallManager, roomID string) string {
	t.Helper()
	m.mu.Lock()
	defer m.mu.Unlock()
	if c := m.calls[roomID]; c != nil {
		return c.session.LiveKitRoom
	}
	t.Fatalf("no active call in %s", roomID)
	return ""
}

// A restart loses single mode's in-memory calls. The call manager is rebuilt from persisted
// state between a token being issued and the removal: the startup step ends the calls left open
// and retires their rooms, so the kept token reaches nothing, and the removal then retires the
// room of the call started after the restart.
func TestSingleRemovalAfterRestartRetiresRoom(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	c := newSFUCall(t, "host", "u2", "u3")
	before := c.session(t)
	kept := c.joins["u3"].LiveKitToken
	if !c.lk.connect(t, kept) {
		t.Fatal("test setup: the token should reach its room")
	}
	if active, err := c.st.Chat().GetActiveCallSession(ctx, "org-a", c.room); err != nil || active.LiveKitRoom != before.LiveKitRoom || active.Epoch != before.Epoch {
		t.Fatalf("persisted call session %+v, %v; want room %q epoch %d", active, err, before.LiveKitRoom, before.Epoch)
	}

	// Restart: a new call manager on the same database, then the startup steps.
	m2 := NewCallManager(c.st.Chat(), NewHub(c.bus), c.lk.client, nil)
	t.Cleanup(func() { stopRetirements(m2) })
	if err := m2.EndOrphanedCalls(ctx); err != nil {
		t.Fatal(err)
	}
	if err := m2.DrainAllCleanup(ctx); err != nil {
		t.Fatal(err)
	}
	if c.lk.live(before.LiveKitRoom) || c.lk.connect(t, kept) {
		t.Fatal("a room from before the restart is still live")
	}
	if _, err := c.st.Chat().GetActiveCallSession(ctx, "org-a", c.room); !errors.Is(err, store.ErrNotFound) {
		t.Fatalf("a call session left open by the restart is still active: %v", err)
	}

	// The members come back to a new call, then u3 is removed.
	rejoined := map[string]*JoinCallResponse{}
	for _, u := range []string{"host", "u2", "u3"} {
		resp, err := m2.Join(ctx, JoinCallRequest{TenantID: "org-a", RoomID: c.room, UserID: u, DisplayName: u, Audio: true, ProtectIP: true})
		if err != nil || resp.LiveKitToken == "" {
			t.Fatalf("rejoin %s = %+v, %v", u, resp, err)
		}
		rejoined[u] = resp
	}
	current := liveKitRoomOf(t, m2, c.room)
	if current == before.LiveKitRoom {
		t.Fatal("the call after the restart reuses a room from before it")
	}
	if err := m2.Remove(ctx, c.room, "u3"); err != nil {
		t.Fatal(err)
	}
	if c.lk.live(current) || c.lk.connect(t, rejoined["u3"].LiveKitToken) || c.lk.connect(t, kept) {
		t.Fatal("a token u3 holds still reaches a live room after the removal")
	}
}

// An account revocation retires the active call of every chat room the user belongs to, seated
// or not, and leaves calls in rooms they are not in alone.
func TestSingleRemoveUserRetiresEveryRoomTheyBelongTo(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	c := newSFUCall(t, "host", "u2", "u3")
	roomA, tokA := c.room, c.joins["u3"].LiveKitToken
	oldA := c.session(t).LiveKitRoom
	roomB, joinsB := c.addRoom(t, "planning", []string{"host", "u2", "u3"}, "host", "u2", "u3")
	oldB := liveKitRoomOf(t, c.m, roomB)
	if err := c.m.LeaveCall(ctx, roomB, "u3"); err != nil { // u3 keeps its room B token
		t.Fatal(err)
	}
	roomC, _ := c.addRoom(t, "other", []string{"host", "u2"}, "host", "u2")
	oldC := liveKitRoomOf(t, c.m, roomC)

	if err := c.m.RemoveUser(ctx, "u3"); err != nil {
		t.Fatal(err)
	}
	if c.lk.live(oldA) || c.lk.connect(t, tokA) {
		t.Fatal("room A (u3 seated) kept its SFU room")
	}
	if c.lk.live(oldB) || c.lk.connect(t, joinsB["u3"].LiveKitToken) {
		t.Fatal("room B (u3 had left the call) kept its SFU room")
	}
	if liveKitRoomOf(t, c.m, roomA) == oldA || liveKitRoomOf(t, c.m, roomB) == oldB {
		t.Fatal("a call stayed on its retired room")
	}
	if !c.lk.live(oldC) || liveKitRoomOf(t, c.m, roomC) != oldC {
		t.Fatal("a call in a room u3 is not in was retired")
	}
}

// A retired LiveKit room's name is never created again. Each round: a member escalates the call
// to SFU (keeping its token), leaves, the call steps down to P2P, a moderator removes that member
// (retiring the room while the call is P2P), and the next escalation sets up SFU again. Setup
// must never recreate a deleted name, and no removed member's token may reach a live room.
func TestSingleRetiredRoomNameNeverRecreated(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	const org = "org-a"
	st := openChatTestStore(t)
	if _, err := st.Chat().EnsureTenant(ctx, org); err != nil {
		t.Fatal(err)
	}
	members := []string{"host", "u2", "r1", "r2", "r3", "late"}
	room := &store.Room{TenantID: org, Kind: store.RoomKindChannel, Name: "standup", CreatedBy: "host"}
	if err := st.Chat().CreateRoom(ctx, room, members); err != nil {
		t.Fatal(err)
	}
	lk := newFakeLiveKit(t)
	var mu sync.Mutex
	deleted := map[string]bool{}
	var recreated []string
	lk.onRequest = func(method, name, _ string) {
		mu.Lock()
		defer mu.Unlock()
		switch method {
		case "DeleteRoom":
			deleted[name] = true
		case "CreateRoom":
			if deleted[name] {
				recreated = append(recreated, name)
			}
		}
	}
	m := NewCallManager(st.Chat(), NewHub(&captureBus{}), lk.client, nil)
	m.SetStepDownDelay(10 * time.Millisecond)
	t.Cleanup(func() { stopRetirements(m) })
	join := func(u string, protect bool) *JoinCallResponse {
		t.Helper()
		resp, err := m.Join(ctx, JoinCallRequest{TenantID: org, RoomID: room.ID, UserID: u, DisplayName: u, Audio: true, ProtectIP: protect})
		if err != nil {
			t.Fatalf("join %s: %v", u, err)
		}
		return resp
	}
	mode := func() string {
		m.mu.Lock()
		defer m.mu.Unlock()
		if c := m.calls[room.ID]; c != nil {
			return c.session.Mode
		}
		return ""
	}

	join("host", false)
	join("u2", false)
	if mode() != store.CallModeP2PMesh {
		t.Fatalf("test setup: mode %q, want P2P", mode())
	}
	var kept []string
	for _, removed := range []string{"r1", "r2", "r3"} {
		resp := join(removed, true) // ProtectIP forces the relay: P2P -> SFU
		if resp.Mode != store.CallModeSFULiveKit || resp.LiveKitToken == "" {
			t.Fatalf("%s: mode %q, want an SFU seat with a token", removed, resp.Mode)
		}
		kept = append(kept, resp.LiveKitToken)
		if err := m.LeaveCall(ctx, room.ID, removed); err != nil {
			t.Fatal(err)
		}
		waitFor(t, 5*time.Second, func() bool { return mode() == store.CallModeP2PMesh })
		if err := m.Remove(ctx, room.ID, removed); err != nil {
			t.Fatal(err)
		}
		for i, tok := range kept {
			if lk.connect(t, tok) {
				t.Fatalf("after removing %s, token %d of a removed member reaches a live room", removed, i)
			}
		}
	}
	// One more escalation after the last removal.
	if resp := join("late", true); resp.LiveKitToken == "" {
		t.Fatal("final escalation handed out no token")
	}
	for i, tok := range kept {
		if lk.connect(t, tok) {
			t.Fatalf("a removed member's token %d reaches a live room", i)
		}
	}
	mu.Lock()
	defer mu.Unlock()
	if len(recreated) != 0 {
		t.Fatalf("SFU setup recreated retired rooms %v", recreated)
	}
}
