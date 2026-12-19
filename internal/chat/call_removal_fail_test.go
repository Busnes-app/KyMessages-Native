package chat

import (
	"context"
	"errors"
	"strings"
	"sync"
	"sync/atomic"
	"testing"

	"github.com/Busnes-app/ky_server_base/internal/store"
)

// Council round 2 on call key rotation v2 (Q4): a removal retires every LiveKit room the
// removed user can still reach, seated or not, and no failure along the way leaves them with
// old-room access or hands them a new-room token.

// faultChat fails chosen store calls.
type faultChat struct {
	store.ChatStore
	failQueue, failUpdate, failClear atomic.Bool
}

var errInjected = errors.New("injected store failure")

func (f *faultChat) QueueCallEviction(ctx context.Context, e store.CallEviction) error {
	if f.failQueue.Load() {
		return errInjected
	}
	return f.ChatStore.QueueCallEviction(ctx, e)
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

// assertRemovedHasNoAccess checks that user is out of the call, got no migration, holds no grant
// for any room but the retired ones, and that its kept token reaches no live room.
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
	for lk := range c.m.grants[user] {
		if lk != oldRoom {
			c.m.mu.Unlock()
			t.Fatalf("%s holds a grant for %q, a room it was never given before the removal", user, lk)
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

// A removal of someone who was never given LiveKit access touches no room.
func TestSingleRemoveWithoutGrantKeepsRoom(t *testing.T) {
	t.Parallel()
	c := newSFUCall(t, "host", "u2")
	before := c.session(t)
	if err := c.m.Remove(context.Background(), c.room, "never-joined"); err != nil {
		t.Fatal(err)
	}
	if after := c.session(t); after.Epoch != before.Epoch || !c.lk.live(before.LiveKitRoom) {
		t.Fatalf("removing a user with no access moved the call: %+v -> %+v", before, after)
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
		"clear_queue_entry": {setup: func(c *sfuCall, fc *faultChat, _ string) {
			fc.failClear.Store(true)
		}},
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

// A failed DeleteRoom leaves the removed user out of the call and is retried until the old room
// is gone: from the durable queue, or (when queueing failed too) from reconciliation.
func TestSingleRemovalFailedDeleteIsRetried(t *testing.T) {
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
			if !c.lk.live(oldRoom) {
				t.Fatal("test setup: the old room should still be live")
			}
			// Even now u3 is out, got nothing new, and cannot rejoin while the room lives.
			if mig, ok := c.migrations()["u3"]; ok {
				t.Fatalf("u3 got a migration: %+v", mig)
			}
			pending, err := c.st.Chat().PendingCallEvictions(ctx, "", "", 200)
			if err != nil {
				t.Fatal(err)
			}
			if got := len(pending) == 1 && pending[0].LiveKitRoom == oldRoom && pending[0].PeerID == ""; got == failQueue {
				t.Fatalf("pending evictions %+v (queue failing %v)", pending, failQueue)
			}

			deleteDown.Store(false)
			fc.failQueue.Store(false)
			c.m.ReconcileTenants(ctx)
			if c.lk.live(oldRoom) {
				t.Fatal("the retry did not delete the old room")
			}
			c.assertRemovedHasNoAccess(t, "u3", oldRoom)
			if pending, err := c.st.Chat().PendingCallEvictions(ctx, "", "", 200); err != nil || len(pending) != 0 {
				t.Fatalf("pending evictions after the retry: %+v, %v", pending, err)
			}
			c.m.mu.Lock()
			held := len(c.m.heldRetire)
			c.m.mu.Unlock()
			if held != 0 {
				t.Fatalf("%d held retirements after the retry", held)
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

	if _, err := c.m.Join(ctx, JoinCallRequest{TenantID: "org-a", RoomID: c.room, UserID: "u3", DisplayName: "u3", Audio: true, ProtectIP: true}); !errors.Is(err, ErrCallSeatLost) {
		t.Fatalf("join during the removal = %v, want ErrCallSeatLost", err)
	}
	unblock()
	if err := <-done; err != nil {
		t.Fatal(err)
	}
	c.assertRemovedHasNoAccess(t, "u3", oldRoom)
}
