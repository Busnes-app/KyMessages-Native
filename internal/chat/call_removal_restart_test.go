package chat

import (
	"context"
	"errors"
	"testing"

	"github.com/Busnes-app/ky_server_base/internal/store"
)

// Council round 3 on call key rotation v2 (Q4): nothing records which tokens were handed out, so
// a removal retires the current room of the chat room's active call, a restart retires every
// room from before it, and an account revocation covers every room the user belongs to.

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
