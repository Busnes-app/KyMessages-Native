package chat

import (
	"context"
	"testing"
	"time"

	"github.com/Busnes-app/ky_server_base/internal/store"
)

// Single mode records which LiveKit rooms each user was handed tokens for until the room is
// deleted or its call ends, so an account revocation also retires a room the user left after
// leaving its chat room too, while the rest of the call stays.

// issuedTo lists the LiveKit rooms m records userID as holding a token for.
func issuedTo(m *CallManager, userID string) []string {
	m.mu.Lock()
	defer m.mu.Unlock()
	var out []string
	for lk := range m.issuedByUser[userID] {
		out = append(out, lk)
	}
	return out
}

func issuedCount(m *CallManager) (rooms, users int) {
	m.mu.Lock()
	defer m.mu.Unlock()
	return len(m.issued), len(m.issuedByUser)
}

func TestSingleRemoveUserRetiresRoomTheyLeft(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	c := newSFUCall(t, "host", "u2", "u3")
	before := c.session(t)
	oldRoom := before.LiveKitRoom
	kept := c.joins["u3"].LiveKitToken

	// u3 leaves the call and then the chat room: neither a seat nor a membership remains.
	c.m.Leave(ctx, c.room, "u3")
	if _, err := c.st.Chat().RemoveRoomMember(ctx, "org-a", c.room, "u3"); err != nil {
		t.Fatal(err)
	}
	if got := c.session(t); got.LiveKitRoom != oldRoom || !c.lk.live(oldRoom) || !c.lk.connect(t, kept) {
		t.Fatal("test setup: a voluntary leave moved the call")
	}
	if got := issuedTo(c.m, "u3"); len(got) != 1 || got[0] != oldRoom {
		t.Fatalf("rooms issued to u3 = %v, want [%s]", got, oldRoom)
	}

	if err := c.m.RemoveUser(ctx, "u3"); err != nil {
		t.Fatal(err)
	}

	after := c.session(t)
	if after.Epoch != before.Epoch+1 || after.LiveKitRoom == oldRoom || after.LiveKitRoom == "" {
		t.Fatalf("epoch %d room %q after revocation, want epoch %d and a new room", after.Epoch, after.LiveKitRoom, before.Epoch+1)
	}
	if c.lk.live(oldRoom) || c.lk.connect(t, kept) {
		t.Fatal("a revoked user's kept token still reaches the call it left")
	}
	migs := c.migrations()
	if _, ok := migs["u3"]; ok {
		t.Fatal("the revoked user got a migration")
	}
	for _, u := range []string{"host", "u2"} {
		mig, ok := migs[u]
		if !ok || mig.Reason != "member_removed" || mig.Epoch != after.Epoch || !c.lk.connect(t, mig.LiveKitToken) {
			t.Fatalf("survivor %s migration = %+v (present %v)", u, mig, ok)
		}
	}
	if pending, err := c.st.Chat().PendingCallEvictions(ctx, "", "", 200); err != nil || len(pending) != 0 {
		t.Fatalf("pending evictions after a completed retirement: %+v, %v", pending, err)
	}
	// The deleted room is no longer tracked; the survivors' new room is.
	if got := issuedTo(c.m, "u3"); len(got) != 0 {
		t.Fatalf("rooms still issued to u3 after its room was deleted: %v", got)
	}
	for _, u := range []string{"host", "u2"} {
		if got := issuedTo(c.m, u); len(got) != 1 || got[0] != after.LiveKitRoom {
			t.Fatalf("rooms issued to %s = %v, want [%s]", u, got, after.LiveKitRoom)
		}
	}

	// The tracking ends with the call.
	c.m.Leave(ctx, c.room, "host")
	c.m.Leave(ctx, c.room, "u2")
	if rooms, users := issuedCount(c.m); rooms != 0 || users != 0 {
		t.Fatalf("issued rooms %d, users %d after the call ended", rooms, users)
	}
}

// A room the call left over a step-down (it is kept, not deleted) is retired too when a user
// who held a token for it is revoked after leaving.
func TestSingleRemoveUserRetiresEarlierRoomTheyHeld(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	const org = "org-a"
	st := openChatTestStore(t)
	if _, err := st.Chat().EnsureTenant(ctx, org); err != nil {
		t.Fatal(err)
	}
	room := &store.Room{TenantID: org, Kind: store.RoomKindChannel, Name: "standup", CreatedBy: "host"}
	if err := st.Chat().CreateRoom(ctx, room, []string{"host", "u2", "gone", "late"}); err != nil {
		t.Fatal(err)
	}
	lk := newFakeLiveKit(t)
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
	session := func() store.CallSession {
		m.mu.Lock()
		defer m.mu.Unlock()
		return m.calls[room.ID].session
	}

	join("host", false)
	join("u2", false)
	resp := join("gone", true) // ProtectIP forces the relay: P2P -> SFU
	if resp.Mode != store.CallModeSFULiveKit || resp.LiveKitToken == "" {
		t.Fatalf("test setup: mode %q, want an SFU seat with a token", resp.Mode)
	}
	earlier, kept := session().LiveKitRoom, resp.LiveKitToken

	m.Leave(ctx, room.ID, "gone")
	if _, err := st.Chat().RemoveRoomMember(ctx, org, room.ID, "gone"); err != nil {
		t.Fatal(err)
	}
	deadline := time.Now().Add(5 * time.Second)
	for session().Mode != store.CallModeP2PMesh {
		if time.Now().After(deadline) {
			t.Fatal("test setup: the call never stepped down")
		}
		time.Sleep(5 * time.Millisecond)
	}
	if join("late", true).Mode != store.CallModeSFULiveKit {
		t.Fatal("test setup: the call did not return to SFU")
	}
	current := session().LiveKitRoom
	if current == earlier || !lk.live(earlier) || !lk.connect(t, kept) {
		t.Fatalf("test setup: earlier room %q live=%v, current %q", earlier, lk.live(earlier), current)
	}

	if err := m.RemoveUser(ctx, "gone"); err != nil {
		t.Fatal(err)
	}
	if lk.live(earlier) || lk.connect(t, kept) {
		t.Fatal("a revoked user's kept token still reaches the earlier room it held")
	}
	if got := issuedTo(m, "gone"); len(got) != 0 {
		t.Fatalf("rooms still issued to the revoked user: %v", got)
	}
	if pending, err := st.Chat().PendingCallEvictions(ctx, "", "", 200); err != nil || len(pending) != 0 {
		t.Fatalf("pending evictions after a completed retirement: %+v, %v", pending, err)
	}
}
