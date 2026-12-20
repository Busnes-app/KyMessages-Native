package chat

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/Busnes-app/ky_server_base/internal/store"
)

// Council round 2 on call key rotation v2 (Q4): a removal retires every LiveKit room the
// removed user can still reach, seated or not, and no failure along the way leaves them with
// old-room access or hands them a new-room token.

// faultChat fails chosen store calls.
type faultChat struct {
	store.ChatStore
	failQueue, failUpdate, failClear atomic.Bool
	// afterRemovalsCheck, when set, runs once a CallRemovalsPending call has read its answer and
	// before that answer is returned (a barrier between the check and what follows it).
	afterRemovalsCheck func(userIDs []string)
}

func (f *faultChat) CallRemovalsPending(ctx context.Context, tenantID, roomID string, userIDs []string) (map[string]bool, error) {
	got, err := f.ChatStore.CallRemovalsPending(ctx, tenantID, roomID, userIDs)
	if hook := f.afterRemovalsCheck; hook != nil {
		hook(userIDs)
	}
	return got, err
}

var errInjected = errors.New("injected store failure")

func (f *faultChat) QueueCallEviction(ctx context.Context, e store.CallEviction) error {
	if f.failQueue.Load() {
		return errInjected
	}
	return f.ChatStore.QueueCallEviction(ctx, e)
}

func (f *faultChat) QueueCallRemoval(ctx context.Context, e store.CallEviction, roomID string) error {
	if f.failQueue.Load() {
		return errInjected
	}
	return f.ChatStore.QueueCallRemoval(ctx, e, roomID)
}

func (f *faultChat) UpdateCallSession(ctx context.Context, s *store.CallSession) error {
	if f.failUpdate.Load() {
		return errInjected
	}
	return f.ChatStore.UpdateCallSession(ctx, s)
}

func (f *faultChat) ClearCallEviction(ctx context.Context, e store.CallEviction) error {
	if f.failClear.Load() {
		return errInjected
	}
	return f.ChatStore.ClearCallEviction(ctx, e)
}

// newFaultSFUCall is newSFUCall with a store that can fail.
func newFaultSFUCall(t *testing.T, users ...string) (*sfuCall, *faultChat) {
	t.Helper()
	c := newSFUCall(t, users...)
	fc := &faultChat{ChatStore: c.st.Chat()}
	c.m.chatStore = fc
	return c, fc
}

// assertRemovedHasNoAccess checks that user is out of the call, got no migration, and that its
// kept token reaches no live room.
func (c *sfuCall) assertRemovedHasNoAccess(t *testing.T, user, oldRoom string) {
	t.Helper()
	c.m.mu.Lock()
	if call := c.m.calls[c.room]; call != nil {
		for _, p := range call.peers {
			if p.UserID == user {
				c.m.mu.Unlock()
				t.Fatalf("%s is still seated", user)
			}
		}
	}
	c.m.mu.Unlock()
	if mig, ok := c.migrations()[user]; ok {
		t.Fatalf("%s got a migration: %+v", user, mig)
	}
	if c.lk.connect(t, c.joins[user].LiveKitToken) {
		t.Fatalf("%s's kept token still reaches %q", user, oldRoom)
	}
}

func TestSingleLeaveThenRemoveRetiresRoom(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	c := newSFUCall(t, "host", "u2", "u3")
	before := c.session(t)
	oldRoom := before.LiveKitRoom
	if err := c.m.LeaveCall(ctx, c.room, "u3"); err != nil {
		t.Fatal(err)
	}
	if c.session(t).LiveKitRoom != oldRoom || !c.lk.live(oldRoom) {
		t.Fatal("a voluntary leave retired the room")
	}
	// u3 left but kept its token: a moderator now removes u3 from the chat room.
	if err := c.m.Remove(ctx, c.room, "u3"); err != nil {
		t.Fatal(err)
	}
	after := c.session(t)
	if after.Epoch != before.Epoch+1 || after.LiveKitRoom == oldRoom || c.lk.live(oldRoom) {
		t.Fatalf("leave then remove: epoch %d room %q (old live %v), want epoch %d and the old room gone",
			after.Epoch, after.LiveKitRoom, c.lk.live(oldRoom), before.Epoch+1)
	}
	c.assertRemovedHasNoAccess(t, "u3", oldRoom)
	for _, u := range []string{"host", "u2"} {
		if mig, ok := c.migrations()[u]; !ok || mig.Reason != "member_removed" || !c.lk.connect(t, mig.LiveKitToken) {
			t.Fatalf("survivor %s migration %+v (present %v)", u, mig, ok)
		}
	}
}

func TestSingleRemoveUserAfterLeave(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	c := newSFUCall(t, "host", "u2", "u3")
	oldRoom := c.session(t).LiveKitRoom
	c.m.HandleDisconnect("u3", 0) // a closed socket: a voluntary leave
	if !c.lk.live(oldRoom) {
		t.Fatal("a closed socket retired the room")
	}
	if err := c.m.RemoveUser(ctx, "u3"); err != nil {
		t.Fatal(err)
	}
	if c.session(t).LiveKitRoom == oldRoom || c.lk.live(oldRoom) {
		t.Fatal("an account revocation after a leave kept the old room")
	}
	c.assertRemovedHasNoAccess(t, "u3", oldRoom)
}

// Removing a member who was never seated and was never handed a token for the call changes
// nothing in it: no rotation, no migration, no queued work. One who left after holding a token
// is still retired (call_removal_issued_test.go).
func TestSingleRemoveNeverJoinedMemberKeepsRoom(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	c := newSFUCall(t, "host", "u2")
	before := c.session(t)
	if err := c.m.Remove(ctx, c.room, "never-joined"); err != nil {
		t.Fatal(err)
	}
	after := c.session(t)
	if after.Epoch != before.Epoch || after.LiveKitRoom != before.LiveKitRoom || !c.lk.live(before.LiveKitRoom) {
		t.Fatalf("removing a never-joined member moved the call: %+v -> %+v", before, after)
	}
	if migs := c.migrations(); len(migs) != 0 {
		t.Fatalf("removing a never-joined member migrated survivors: %+v", migs)
	}
	if pending, err := c.st.Chat().PendingCallEvictions(ctx, "", "", 200); err != nil || len(pending) != 0 {
		t.Fatalf("removing a never-joined member queued work: %+v, %v", pending, err)
	}
	for _, u := range []string{"host", "u2"} {
		if !c.lk.connect(t, c.joins[u].LiveKitToken) {
			t.Fatalf("%s lost its room", u)
		}
	}
}

func TestSingleRemovalFailuresNeverLeaveAccess(t *testing.T) {
	t.Parallel()
	cases := map[string]struct {
		setup   func(c *sfuCall, fc *faultChat, oldRoom string)
		wantErr bool
	}{
		// Finding 2's case: the eviction queue and LiveKit's RemoveParticipant both fail.
		"queue_and_remove_participant": {setup: func(c *sfuCall, fc *faultChat, oldRoom string) {
			fc.failQueue.Store(true)
			c.lk.fail = func(method, _ string) bool { return method == "RemoveParticipant" }
		}, wantErr: true},
		"session_update": {setup: func(c *sfuCall, fc *faultChat, _ string) {
			fc.failUpdate.Store(true)
		}, wantErr: true},
		"create_new_room": {setup: func(c *sfuCall, fc *faultChat, _ string) {
			c.lk.fail = func(method, _ string) bool { return method == "CreateRoom" }
		}, wantErr: true},
		// The room is gone but the removed user's block stays until the entry clears.
		"clear_queue_entry": {setup: func(c *sfuCall, fc *faultChat, _ string) {
			fc.failClear.Store(true)
		}, wantErr: true},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			ctx := context.Background()
			c, fc := newFaultSFUCall(t, "host", "u2", "u3")
			oldRoom := c.session(t).LiveKitRoom
			tc.setup(c, fc, oldRoom)
			err := c.m.Remove(ctx, c.room, "u3")
			if (err != nil) != tc.wantErr {
				t.Fatalf("Remove = %v, want error %v", err, tc.wantErr)
			}
			if c.lk.live(oldRoom) {
				t.Fatal("the old room survived the removal")
			}
			c.assertRemovedHasNoAccess(t, "u3", oldRoom)
			if s := c.session(t); s.LiveKitRoom == oldRoom {
				t.Fatal("the epoch did not advance")
			}
		})
	}
}

// A failed DeleteRoom keeps the removed user out of the room's calls (no join, no token) until a
// prompt retry deletes the old room. Queued, the block is durable: the in-memory fence is gone
// and a call manager rebuilt on the same store refuses the join too. Unqueued (the queue write
// failed as well), the retry holds the in-memory fence.
func TestSingleRemovalFailedDeleteKeepsUserBlocked(t *testing.T) {
	t.Parallel()
	for name, failQueue := range map[string]bool{"queued": false, "unqueued": true} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			ctx := context.Background()
			c, fc := newFaultSFUCall(t, "host", "u2", "u3")
			oldRoom := c.session(t).LiveKitRoom
			fc.failQueue.Store(failQueue)
			var deleteDown atomic.Bool
			deleteDown.Store(true)
			c.lk.fail = func(method, room string) bool { return method == "DeleteRoom" && room == oldRoom && deleteDown.Load() }
			if err := c.m.Remove(ctx, c.room, "u3"); err == nil {
				t.Fatal("Remove reported success with the old room still live")
			}
			fc.failQueue.Store(false)
			if !c.lk.live(oldRoom) {
				t.Fatal("test setup: the old room should still be live")
			}
			if mig, ok := c.migrations()["u3"]; ok {
				t.Fatalf("u3 got a migration: %+v", mig)
			}
			rejoin := JoinCallRequest{TenantID: "org-a", RoomID: c.room, UserID: "u3", DisplayName: "u3", Audio: true, ProtectIP: true}
			if _, err := c.m.Join(ctx, rejoin); !errors.Is(err, ErrCallRetirementPending) {
				t.Fatalf("join while the retirement is pending = %v, want ErrCallRetirementPending", err)
			}
			// Token minting: a migration names u3 (a stale seat) and must not carry a token for it.
			c.assertNoMigrationToken(t, "u3")

			c.m.mu.Lock()
			fenced := c.m.fencedLocked(c.room, "u3")
			c.m.mu.Unlock()
			if fenced == !failQueue {
				t.Fatalf("in-memory fence held = %v with the queue failing %v", fenced, failQueue)
			}
			if !failQueue {
				// The block is durable: after a restart (no startup drain yet) u3 is still refused.
				m2 := NewCallManager(c.st.Chat(), NewHub(&captureBus{}), c.lk.client, nil)
				if _, err := m2.Join(ctx, rejoin); !errors.Is(err, ErrCallRetirementPending) {
					t.Fatalf("join on a rebuilt call manager = %v, want ErrCallRetirementPending", err)
				}
				if pending, err := c.st.Chat().PendingCallEvictions(ctx, "", "", 200); err != nil || len(pending) != 1 || pending[0].LiveKitRoom != oldRoom || pending[0].PeerID != "" {
					t.Fatalf("pending evictions %+v, %v: want the old room's retirement only", pending, err)
				}
			}

			// LiveKit recovers: the prompt retry (no reconciliation tick) deletes the room.
			deleteDown.Store(false)
			waitFor(t, 3*retirementRetryMax, func() bool {
				pending, err := c.st.Chat().CallRemovalsPending(ctx, "org-a", c.room, []string{"u3"})
				c.m.mu.Lock()
				defer c.m.mu.Unlock()
				return !c.lk.live(oldRoom) && err == nil && !pending["u3"] && len(c.m.retiring) == 0 && !c.m.fencedLocked(c.room, "u3")
			})
			c.assertRemovedHasNoAccess(t, "u3", oldRoom)
			if pending, err := c.st.Chat().PendingCallEvictions(ctx, "", "", 200); err != nil || len(pending) != 0 {
				t.Fatalf("pending evictions after the retry: %+v, %v", pending, err)
			}
			if resp, err := c.m.Join(ctx, rejoin); err != nil || resp.LiveKitToken == "" {
				t.Fatalf("join after the retirement completed = %+v, %v", resp, err)
			}
		})
	}
}

// Finding 4: between the peer leaving and the epoch advancing, the removed user can neither be
// seated nor get a token. The retirement is paused inside CreateRoom for the new room.
func TestSingleRemovalFencesJoinDuringRetirement(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	c := newSFUCall(t, "host", "u2", "u3")
	oldRoom := c.session(t).LiveKitRoom
	entered, release := make(chan struct{}), make(chan struct{})
	var once sync.Once
	c.lk.mu.Lock()
	c.lk.gate = func(room string) {
		if room != oldRoom && strings.HasPrefix(room, "ky_") {
			once.Do(func() { close(entered); <-release })
		}
	}
	c.lk.mu.Unlock()
	var releaseOnce sync.Once
	unblock := func() { releaseOnce.Do(func() { close(release) }) }
	t.Cleanup(unblock) // a failure below must not leave the retirement paused
	done := make(chan error, 1)
	go func() { done <- c.m.Remove(ctx, c.room, "u3") }()
	<-entered

	if _, err := c.m.Join(ctx, JoinCallRequest{TenantID: "org-a", RoomID: c.room, UserID: "u3", DisplayName: "u3", Audio: true, ProtectIP: true}); !errors.Is(err, ErrCallRetirementPending) {
		t.Fatalf("join during the removal = %v, want ErrCallRetirementPending", err)
	}
	unblock()
	if err := <-done; err != nil {
		t.Fatal(err)
	}
	c.assertRemovedHasNoAccess(t, "u3", oldRoom)
}

// assertNoMigrationToken seats a stale peer for user on the current call, sends a migration that
// names it, and checks no migration (so no LiveKit token) reached user.
func (c *sfuCall) assertNoMigrationToken(t *testing.T, user string) {
	t.Helper()
	c.m.mu.Lock()
	call := c.m.calls[c.room]
	if call == nil {
		c.m.mu.Unlock()
		t.Fatal("the call ended")
	}
	stale := &callPeer{CallPeerState: CallPeerState{PeerID: "peer_stale_" + user, UserID: user, DisplayName: user}}
	call.peers[stale.PeerID] = stale
	session := call.session
	c.m.mu.Unlock()
	defer func() {
		c.m.mu.Lock()
		delete(call.peers, stale.PeerID)
		c.m.mu.Unlock()
	}()
	before := len(c.bus.snapshot())
	c.m.sendMigrations(context.Background(), c.room, session, "test", nil, []*callPeer{stale})
	for _, ev := range c.bus.snapshot()[before:] {
		if ev.Type == EventCallMigrate && ev.UserID == user {
			t.Fatalf("%s was sent a migration (with a LiveKit token) while blocked", user)
		}
	}
}

func waitFor(t *testing.T, limit time.Duration, cond func() bool) {
	t.Helper()
	deadline := time.Now().Add(limit)
	for !cond() {
		if time.Now().After(deadline) {
			t.Fatalf("condition not met within %v", limit)
		}
		time.Sleep(20 * time.Millisecond)
	}
}

// Council round 4: a removal that commits between a migration's removal check and its token
// minting. The check said u3 was not blocked; the removal then fences u3, queues its block and
// (with DeleteRoom failing) leaves the old room live. The migration must not mint u3 a token.
func TestSingleMigrationRacingRemovalMintsNoToken(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	c, fc := newFaultSFUCall(t, "host", "u2", "u3")
	session := c.session(t)
	oldRoom := session.LiveKitRoom
	c.lk.fail = func(method, room string) bool { return method == "DeleteRoom" && room == oldRoom }

	var armed atomic.Bool
	armed.Store(true)
	removed := make(chan error, 1)
	fc.afterRemovalsCheck = func(ids []string) {
		for _, id := range ids {
			if id == "u3" && armed.CompareAndSwap(true, false) {
				removed <- c.m.Remove(ctx, c.room, "u3")
				return
			}
		}
	}
	c.m.mu.Lock()
	targets := make([]*callPeer, 0, 3)
	for _, p := range c.m.calls[c.room].peers {
		cp := *p
		targets = append(targets, &cp)
	}
	c.m.mu.Unlock()
	before := len(c.bus.snapshot())
	c.m.sendMigrations(ctx, c.room, session, "test", nil, targets)

	if armed.Load() {
		t.Fatal("test setup: the removal never ran between the check and the minting")
	}
	if err := <-removed; err == nil {
		t.Fatal("test setup: the removal should report its failed DeleteRoom")
	}
	if !c.lk.live(oldRoom) {
		t.Fatal("test setup: the old room should still be live")
	}
	for _, ev := range c.bus.snapshot()[before:] {
		if ev.Type == EventCallMigrate && ev.UserID == "u3" {
			var mig CallMigratePayload
			_ = json.Unmarshal(ev.Data, &mig)
			t.Fatalf("the removed user was minted a token for %q (epoch %d) after its removal", oldRoom, mig.Epoch)
		}
	}
}

// Overlapping removals while a replacement room is still being created. Removing u3 rotates the
// call to a new room and pauses in CreateRoom for it; meanwhile u4 rejoins and is handed a token
// for that pending room, and a second removal (of u4) starts. Once the paused creation is
// released and both removals finish, no removed user's token may reach a live room, and the
// survivors end on a live room of their own.
func TestSingleOverlappingRemovalsNeverRevivePendingRoom(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	c := newSFUCall(t, "host", "u2", "u3", "u4")
	first := c.session(t).LiveKitRoom
	tokens := map[string][]string{"u3": {c.joins["u3"].LiveKitToken}, "u4": {c.joins["u4"].LiveKitToken}}

	// Only the first replacement creation is held; later ones go straight through.
	entered, release := make(chan string, 1), make(chan struct{})
	var held atomic.Bool
	c.lk.mu.Lock()
	c.lk.gate = func(room string) {
		if room != first && held.CompareAndSwap(false, true) {
			entered <- room
			<-release
		}
	}
	c.lk.mu.Unlock()
	var releaseOnce sync.Once
	unblock := func() { releaseOnce.Do(func() { close(release) }) }
	t.Cleanup(unblock)

	done1 := make(chan error, 1)
	go func() { done1 <- c.m.Remove(ctx, c.room, "u3") }()
	pending := <-entered // the first removal's replacement room, not yet created

	// u4 rejoins while the replacement is pending and is handed a token for it.
	resp, err := c.m.Join(ctx, JoinCallRequest{TenantID: "org-a", RoomID: c.room, UserID: "u4", DisplayName: "u4", Audio: true, ProtectIP: true})
	if err != nil {
		t.Fatalf("u4 rejoin during the pending replacement: %v", err)
	}
	tokens["u4"] = append(tokens["u4"], resp.LiveKitToken)

	done2 := make(chan error, 1)
	go func() { done2 <- c.m.Remove(ctx, c.room, "u4") }()
	// Give the second removal every chance to run ahead of the paused creation.
	select {
	case err := <-done2:
		done2 <- err
	case <-time.After(300 * time.Millisecond):
	}
	unblock()
	for _, ch := range []chan error{done1, done2} {
		if err := <-ch; err != nil {
			t.Fatalf("removal: %v", err)
		}
	}

	for user, toks := range tokens {
		for i, tok := range toks {
			if c.lk.connect(t, tok) {
				t.Fatalf("%s's token %d reaches a live room after its removal (pending room %q)", user, i, pending)
			}
		}
	}
	final := c.session(t)
	if !c.lk.live(final.LiveKitRoom) || final.LiveKitRoom == pending || final.LiveKitRoom == first {
		t.Fatalf("survivors' room %q live=%v (first %q, pending %q)", final.LiveKitRoom, c.lk.live(final.LiveKitRoom), first, pending)
	}
	c.m.mu.Lock()
	for _, p := range c.m.calls[c.room].peers {
		if p.UserID == "u3" || p.UserID == "u4" {
			c.m.mu.Unlock()
			t.Fatalf("%s is still seated", p.UserID)
		}
	}
	c.m.mu.Unlock()
	for _, u := range []string{"host", "u2"} {
		mig, ok := c.migrations()[u]
		if !ok || mig.Epoch != final.Epoch || !c.lk.connect(t, mig.LiveKitToken) {
			t.Fatalf("survivor %s's latest migration %+v (present %v), want epoch %d on a live room", u, mig, ok, final.Epoch)
		}
	}
}
