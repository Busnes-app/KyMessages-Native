package chat

import (
	"context"
	"errors"
	"fmt"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/Busnes-app/ky_server_base/internal/store"
)

// Single mode records durably (call_issued_rooms) which LiveKit rooms each user was handed
// tokens for, until the room is confirmed deleted, so a removal or account revocation retires a
// room the user left (with its chat room), a call's end deletes every room it handed out, and
// neither a restart nor a call moving on to a new room loses one.

// issuedTo lists the LiveKit rooms st records userID as holding a token for.
func issuedTo(t *testing.T, st store.Store, userID string) []string {
	t.Helper()
	rows, err := st.Chat().CallIssuedRooms(context.Background(), userID)
	if err != nil {
		t.Fatal(err)
	}
	var out []string
	for _, r := range rows {
		out = append(out, r.LiveKitRoom)
	}
	return out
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
	if got := issuedTo(t, c.st, "u3"); len(got) != 1 || got[0] != oldRoom {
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
	// The deleted room's record went with it; the survivors' new room is recorded.
	if got := issuedTo(t, c.st, "u3"); len(got) != 0 {
		t.Fatalf("rooms still issued to u3 after its room was deleted: %v", got)
	}
	for _, u := range []string{"host", "u2"} {
		if got := issuedTo(t, c.st, u); len(got) != 1 || got[0] != after.LiveKitRoom {
			t.Fatalf("rooms issued to %s = %v, want [%s]", u, got, after.LiveKitRoom)
		}
	}

	// The call's end deletes its room and the record with it.
	c.m.Leave(ctx, c.room, "host")
	c.m.Leave(ctx, c.room, "u2")
	if c.lk.live(after.LiveKitRoom) {
		t.Fatal("an ended call's room is still live")
	}
	for _, u := range []string{"host", "u2"} {
		if got := issuedTo(t, c.st, u); len(got) != 0 {
			t.Fatalf("rooms still issued to %s after the call ended: %v", u, got)
		}
	}
	if pending, err := c.st.Chat().PendingCallEvictions(ctx, "", "", 200); err != nil || len(pending) != 0 {
		t.Fatalf("pending evictions after the call ended: %+v, %v", pending, err)
	}
}

// twoRoomCall moves one single-mode call through two SFU rooms: "gone" joins (P2P -> SFU, the
// first room), leaves the call and its chat room, the call steps down to P2P (the first room is
// kept, not deleted), and "late" takes it back to SFU in a second room.
type twoRoomCall struct {
	st                  store.Store
	lk                  *fakeLiveKit
	m                   *CallManager
	room                string
	first, second, kept string
	failDelete          func(room string) bool
	mu                  sync.Mutex
}

func newTwoRoomCall(t *testing.T) *twoRoomCall {
	t.Helper()
	ctx := context.Background()
	const org = "org-a"
	c := &twoRoomCall{st: openChatTestStore(t), lk: newFakeLiveKit(t)}
	if _, err := c.st.Chat().EnsureTenant(ctx, org); err != nil {
		t.Fatal(err)
	}
	room := &store.Room{TenantID: org, Kind: store.RoomKindChannel, Name: "standup", CreatedBy: "host"}
	if err := c.st.Chat().CreateRoom(ctx, room, []string{"host", "u2", "gone", "late"}); err != nil {
		t.Fatal(err)
	}
	c.room = room.ID
	c.lk.fail = func(method, name string) bool {
		c.mu.Lock()
		defer c.mu.Unlock()
		return method == "DeleteRoom" && c.failDelete != nil && c.failDelete(name)
	}
	c.m = c.manager(t)
	c.m.SetStepDownDelay(10 * time.Millisecond)
	join := func(u string, protect bool) *JoinCallResponse {
		t.Helper()
		resp, err := c.m.Join(ctx, JoinCallRequest{TenantID: org, RoomID: room.ID, UserID: u, DisplayName: u, Audio: true, ProtectIP: protect})
		if err != nil {
			t.Fatalf("join %s: %v", u, err)
		}
		return resp
	}
	session := func() store.CallSession {
		c.m.mu.Lock()
		defer c.m.mu.Unlock()
		return c.m.calls[room.ID].session
	}
	join("host", false)
	join("u2", false)
	resp := join("gone", true) // ProtectIP forces the relay: P2P -> SFU
	if resp.Mode != store.CallModeSFULiveKit || resp.LiveKitToken == "" {
		t.Fatalf("test setup: mode %q, want an SFU seat with a token", resp.Mode)
	}
	c.first, c.kept = session().LiveKitRoom, resp.LiveKitToken
	c.m.Leave(ctx, room.ID, "gone")
	if _, err := c.st.Chat().RemoveRoomMember(ctx, org, room.ID, "gone"); err != nil {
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
	c.second = session().LiveKitRoom
	if c.second == c.first || !c.lk.live(c.first) || !c.lk.connect(t, c.kept) {
		t.Fatalf("test setup: first room %q live=%v, second %q", c.first, c.lk.live(c.first), c.second)
	}
	return c
}

func (c *twoRoomCall) manager(t *testing.T) *CallManager {
	m := NewCallManager(c.st.Chat(), NewHub(&captureBus{}), c.lk.client, nil)
	t.Cleanup(func() { stopRetirements(m) })
	return m
}

func (c *twoRoomCall) setFailDelete(fn func(room string) bool) {
	c.mu.Lock()
	c.failDelete = fn
	c.mu.Unlock()
}

// A room the call left over a step-down (kept, not deleted) is retired when a user who held a
// token for it is revoked after leaving it and its chat room.
func TestSingleRemoveUserRetiresEarlierRoomTheyHeld(t *testing.T) {
	t.Parallel()
	c := newTwoRoomCall(t)
	if err := c.m.RemoveUser(context.Background(), "gone"); err != nil {
		t.Fatal(err)
	}
	if c.lk.live(c.first) || c.lk.connect(t, c.kept) {
		t.Fatal("a revoked user's kept token still reaches the earlier room it held")
	}
	if got := issuedTo(t, c.st, "gone"); len(got) != 0 {
		t.Fatalf("rooms still issued to the revoked user: %v", got)
	}
	if pending, err := c.st.Chat().PendingCallEvictions(context.Background(), "", "", 200); err != nil || len(pending) != 0 {
		t.Fatalf("pending evictions after a completed retirement: %+v, %v", pending, err)
	}
}

// The record survives a restart: a process that never saw the call revokes a holder of the
// first room's token, and that room is deleted.
func TestSingleRemoveUserAfterRestartRetiresEarlierRoom(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	c := newTwoRoomCall(t)

	restarted := c.manager(t)
	if err := restarted.RemoveUser(ctx, "gone"); err != nil {
		t.Fatal(err)
	}
	if c.lk.live(c.first) || c.lk.connect(t, c.kept) {
		t.Fatal("after a restart a revoked user's kept token still reaches the first room")
	}
	if got := issuedTo(t, c.st, "gone"); len(got) != 0 {
		t.Fatalf("rooms still issued to the revoked user: %v", got)
	}
}

// Startup retires every recorded room, not only each open session's latest one, and keeps a
// room whose deletion failed recorded (and queued) until it succeeds.
func TestSingleStartupRetiresEveryIssuedRoom(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	c := newTwoRoomCall(t)

	// The first start cannot delete the first room: startup fails closed and it stays recorded.
	c.setFailDelete(func(room string) bool { return room == c.first })
	restarted := c.manager(t)
	if err := restarted.EndOrphanedCalls(ctx); err != nil {
		t.Fatal(err)
	}
	if err := restarted.DrainAllCleanup(ctx); err == nil {
		t.Fatal("startup drain succeeded with a room it could not delete")
	}
	if !c.lk.live(c.first) || c.lk.live(c.second) {
		t.Fatalf("first room live=%v (deletion failing), second live=%v", c.lk.live(c.first), c.lk.live(c.second))
	}
	if got := issuedTo(t, c.st, "gone"); len(got) != 1 || got[0] != c.first {
		t.Fatalf("rooms issued to gone = %v, want the first room kept on record", got)
	}

	// The next start succeeds and nothing stays recorded.
	c.setFailDelete(nil)
	again := c.manager(t)
	if err := again.EndOrphanedCalls(ctx); err != nil {
		t.Fatal(err)
	}
	if err := again.DrainAllCleanup(ctx); err != nil {
		t.Fatal(err)
	}
	if c.lk.live(c.first) || c.lk.connect(t, c.kept) {
		t.Fatal("after startup a kept token still reaches the first room")
	}
	for _, u := range []string{"host", "u2", "gone", "late"} {
		if got := issuedTo(t, c.st, u); len(got) != 0 {
			t.Fatalf("rooms still issued to %s after startup: %v", u, got)
		}
	}
}

// A call's end deletes every room it handed tokens for, including one it left over a step-down.
func TestSingleCallEndRetiresEveryIssuedRoom(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	c := newTwoRoomCall(t)
	for _, u := range []string{"host", "u2", "late"} {
		c.m.Leave(ctx, c.room, u)
	}
	if c.lk.live(c.first) || c.lk.live(c.second) || c.lk.connect(t, c.kept) {
		t.Fatalf("after the call ended first live=%v second live=%v", c.lk.live(c.first), c.lk.live(c.second))
	}
	for _, u := range []string{"host", "u2", "gone", "late"} {
		if got := issuedTo(t, c.st, u); len(got) != 0 {
			t.Fatalf("rooms still issued to %s after the call ended: %v", u, got)
		}
	}
	if pending, err := c.st.Chat().PendingCallEvictions(ctx, "", "", 200); err != nil || len(pending) != 0 {
		t.Fatalf("pending evictions after the call ended: %+v, %v", pending, err)
	}
}

// countingStore counts the record reads a revocation makes.
type countingStore struct {
	store.ChatStore
	mu     sync.Mutex
	issued int
}

func (s *countingStore) CallIssuedRooms(ctx context.Context, userID string) ([]store.CallIssuedRoom, error) {
	s.mu.Lock()
	s.issued++
	s.mu.Unlock()
	return s.ChatStore.CallIssuedRooms(ctx, userID)
}

// A revocation reads the issued-room record once and visits only rooms with a call or a record:
// a member of many rooms without calls takes none of their retirement locks.
func TestSingleRemoveUserVisitsOnlyRoomsWithWork(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	c := newSFUCall(t, "host", "u2", "u3")
	idle := make([]string, 0, 30)
	for i := range 30 {
		room := &store.Room{TenantID: "org-a", Kind: store.RoomKindChannel, Name: fmt.Sprintf("idle-%d", i), CreatedBy: "host"}
		if err := c.st.Chat().CreateRoom(ctx, room, []string{"host", "u3"}); err != nil {
			t.Fatal(err)
		}
		idle = append(idle, room.ID)
	}
	// Hold every idle room's retirement lock: a revocation that visits one would block on it.
	for _, rid := range idle {
		unlock := c.m.lockRetirement(rid)
		t.Cleanup(unlock)
	}
	counting := &countingStore{ChatStore: c.st.Chat()}
	c.m.chatStore = counting
	oldRoom := c.session(t).LiveKitRoom
	kept := c.joins["u3"].LiveKitToken

	done := make(chan error, 1)
	go func() { done <- c.m.RemoveUser(ctx, "u3") }()
	select {
	case err := <-done:
		if err != nil {
			t.Fatal(err)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("the revocation waited on a room with no call and no issued token")
	}
	if counting.issued != 1 {
		t.Fatalf("issued-room record read %d times, want once", counting.issued)
	}
	if c.lk.live(oldRoom) || c.lk.connect(t, kept) {
		t.Fatal("the revoked user's call kept its SFU room")
	}
}

// failingIssuedStore fails every read of the issued-room record.
type failingIssuedStore struct{ store.ChatStore }

func (failingIssuedStore) CallIssuedRooms(context.Context, string) ([]store.CallIssuedRoom, error) {
	return nil, errors.New("injected issued-room read failure")
}

// When the issued-room record cannot be read, a removal of a member who left the call (and an
// account revocation of one who also left the chat room) still retires the call's room: the
// retained token reaches no live room, the survivors move on, and the error is reported.
func TestSingleRemovalRetiresRoomWhenIssuedLookupFails(t *testing.T) {
	t.Parallel()
	for name, remove := range map[string]func(c *sfuCall) error{
		"remove": func(c *sfuCall) error { return c.m.Remove(context.Background(), c.room, "u3") },
		"remove_user": func(c *sfuCall) error {
			if _, err := c.st.Chat().RemoveRoomMember(context.Background(), "org-a", c.room, "u3"); err != nil {
				t.Fatal(err)
			}
			return c.m.RemoveUser(context.Background(), "u3")
		},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			ctx := context.Background()
			c := newSFUCall(t, "host", "u2", "u3")
			before := c.session(t)
			kept := c.joins["u3"].LiveKitToken
			c.m.Leave(ctx, c.room, "u3")
			c.m.chatStore = failingIssuedStore{c.st.Chat()}

			if err := remove(c); err == nil {
				t.Fatal("a removal that could not read the issued-room record reported success")
			}
			after := c.session(t)
			if after.Epoch != before.Epoch+1 || after.LiveKitRoom == before.LiveKitRoom {
				t.Fatalf("the call stayed on %q after the removal", after.LiveKitRoom)
			}
			if c.lk.live(before.LiveKitRoom) || c.lk.connect(t, kept) {
				t.Fatal("a removed user's kept token still reaches the call's room")
			}
			for _, u := range []string{"host", "u2"} {
				if mig, ok := c.migrations()[u]; !ok || mig.Reason != "member_removed" || !c.lk.connect(t, mig.LiveKitToken) {
					t.Fatalf("survivor %s migration %+v (present %v)", u, mig, ok)
				}
			}
			if pending, err := c.st.Chat().PendingCallEvictions(ctx, "", "", 200); err != nil || len(pending) != 0 {
				t.Fatalf("pending evictions after the retirement: %+v, %v", pending, err)
			}
		})
	}
}

// twoTokenCall seats host and u2 on one call and moves it through two SFU rooms that both stay
// live, with "gone" handed a token for each: gone joins (P2P -> SFU, the first room) and leaves,
// the call steps down to P2P keeping that room, gone joins again (a second room) and leaves, and
// the call steps down again. gone stays a member of the chat room.
type twoTokenCall struct {
	st            store.Store
	lk            *fakeLiveKit
	m             *CallManager
	room          string
	rooms, tokens [2]string
	failIssued    atomic.Bool // CallIssuedRooms and QueueUserCallRemovals fail
}

type flakyIssuedStore struct {
	store.ChatStore
	c *twoTokenCall
}

func (s flakyIssuedStore) CallIssuedRooms(ctx context.Context, userID string) ([]store.CallIssuedRoom, error) {
	if s.c.failIssued.Load() {
		return nil, errors.New("injected issued-room read failure")
	}
	return s.ChatStore.CallIssuedRooms(ctx, userID)
}

func (s flakyIssuedStore) QueueUserCallRemovals(ctx context.Context, userID string) error {
	if s.c.failIssued.Load() {
		return errors.New("injected issued-room read failure")
	}
	return s.ChatStore.QueueUserCallRemovals(ctx, userID)
}

func newTwoTokenCall(t *testing.T) *twoTokenCall {
	t.Helper()
	ctx := context.Background()
	const org = "org-a"
	c := &twoTokenCall{st: openChatTestStore(t), lk: newFakeLiveKit(t)}
	if _, err := c.st.Chat().EnsureTenant(ctx, org); err != nil {
		t.Fatal(err)
	}
	// The removing moderator: the room's owner, an active account.
	if err := c.st.Users().CreateUser(ctx, &store.User{ID: "host", Username: "host", OrgID: org, Role: "user", Status: "active"}); err != nil {
		t.Fatal(err)
	}
	room := &store.Room{TenantID: org, Kind: store.RoomKindChannel, Name: "standup", CreatedBy: "host"}
	if err := c.st.Chat().CreateRoom(ctx, room, []string{"host", "u2", "gone"}); err != nil {
		t.Fatal(err)
	}
	c.room = room.ID
	c.m = NewCallManager(flakyIssuedStore{ChatStore: c.st.Chat(), c: c}, NewHub(&captureBus{}), c.lk.client, nil)
	c.m.SetStepDownDelay(10 * time.Millisecond)
	t.Cleanup(func() { stopRetirements(c.m) })
	join := func(u string, protect bool) *JoinCallResponse {
		t.Helper()
		resp, err := c.m.Join(ctx, JoinCallRequest{TenantID: org, RoomID: room.ID, UserID: u, DisplayName: u, Audio: true, ProtectIP: protect})
		if err != nil {
			t.Fatalf("join %s: %v", u, err)
		}
		return resp
	}
	waitP2P := func() {
		t.Helper()
		deadline := time.Now().Add(5 * time.Second)
		for {
			c.m.mu.Lock()
			mode := c.m.calls[room.ID].session.Mode
			c.m.mu.Unlock()
			if mode == store.CallModeP2PMesh {
				return
			}
			if time.Now().After(deadline) {
				t.Fatal("test setup: the call never stepped down")
			}
			time.Sleep(5 * time.Millisecond)
		}
	}
	join("host", false)
	join("u2", false)
	for i := range 2 {
		resp := join("gone", true) // ProtectIP forces the relay: P2P -> SFU in a new room
		if resp.Mode != store.CallModeSFULiveKit || resp.LiveKitToken == "" {
			t.Fatalf("test setup: mode %q, want an SFU seat with a token", resp.Mode)
		}
		c.tokens[i] = resp.LiveKitToken
		c.m.mu.Lock()
		c.rooms[i] = c.m.calls[room.ID].session.LiveKitRoom
		c.m.mu.Unlock()
		c.m.Leave(ctx, room.ID, "gone")
		waitP2P()
	}
	if c.rooms[0] == c.rooms[1] {
		t.Fatal("test setup: the call did not move to a second room")
	}
	for i := range 2 {
		if !c.lk.live(c.rooms[i]) || !c.lk.connect(t, c.tokens[i]) {
			t.Fatalf("test setup: room %d %q is not live for gone's token", i, c.rooms[i])
		}
	}
	return c
}

func (c *twoTokenCall) assertRetired(t *testing.T) {
	t.Helper()
	for i := range 2 {
		if c.lk.live(c.rooms[i]) || c.lk.connect(t, c.tokens[i]) {
			t.Fatalf("gone's token for room %d %q still reaches a live room", i, c.rooms[i])
		}
	}
	if got := issuedTo(t, c.st, "gone"); len(got) != 0 {
		t.Fatalf("rooms still recorded for gone: %v", got)
	}
}

// A removal by a moderator queues both rooms in the membership removal's transaction: even when
// the live lookup after it fails, the drain retires the earlier room too.
func TestSingleRemovalQueuesEveryIssuedRoomWithTheMembership(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	c := newTwoTokenCall(t)
	if _, err := c.st.Chat().RemoveRoomMemberRetiringCalls(ctx, "org-a", c.room, "host", "gone"); err != nil {
		t.Fatal(err)
	}
	c.failIssued.Store(true)
	if err := c.m.Remove(ctx, c.room, "gone"); err == nil {
		t.Fatal("a removal whose lookup failed reported success")
	}
	c.failIssued.Store(false)
	if err := c.m.DrainCleanup(ctx, "", ""); err != nil { // the reconciliation drain
		t.Fatal(err)
	}
	c.assertRetired(t)

	// With the lookup working the removal alone retires both.
	d := newTwoTokenCall(t)
	if _, err := d.st.Chat().RemoveRoomMemberRetiringCalls(ctx, "org-a", d.room, "host", "gone"); err != nil {
		t.Fatal(err)
	}
	if err := d.m.Remove(ctx, d.room, "gone"); err != nil {
		t.Fatal(err)
	}
	d.assertRetired(t)
}

// A revocation whose durable queueing fails reports it and retries until it is written, then
// retires every room the user was handed, the earlier one included.
func TestSingleRevocationRetriesQueueingEveryIssuedRoom(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	c := newTwoTokenCall(t)
	c.failIssued.Store(true)
	if err := c.m.RemoveUser(ctx, "gone"); err == nil {
		t.Fatal("a revocation whose queueing failed reported success")
	}
	c.failIssued.Store(false)
	// The retry deletes each room and then clears its record: wait for both, not only the rooms.
	deadline := time.Now().Add(10 * time.Second)
	for c.lk.live(c.rooms[0]) || c.lk.live(c.rooms[1]) || len(issuedTo(t, c.st, "gone")) != 0 {
		if time.Now().After(deadline) {
			t.Fatalf("after the retry: rooms live %v %v, still recorded %v", c.lk.live(c.rooms[0]), c.lk.live(c.rooms[1]), issuedTo(t, c.st, "gone"))
		}
		time.Sleep(20 * time.Millisecond)
	}
	c.assertRetired(t)
}
