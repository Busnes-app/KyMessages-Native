package chat

import (
	"context"
	"encoding/json"
	"errors"
	"sync/atomic"
	"testing"
)

// Once the serving check reports false (cmd/server: the single-instance lease is lost), no call
// is admitted and no LiveKit token leaves: not from a join, an escalation or a migration.
func TestCallsRefusedOnceNotServing(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	c := newSFUCall(t, "u1", "u2")
	var serving atomic.Bool
	serving.Store(true)
	c.m.SetServingCheck(serving.Load)

	// Control: while serving, a migration carries a token.
	migrationTokens := func() int {
		c.m.mu.Lock()
		call := c.m.calls[c.room]
		session := call.session
		targets := []*callPeer{call.peers[c.joins["u2"].PeerID]}
		c.m.mu.Unlock()
		before := len(c.bus.snapshot())
		c.m.sendMigrations(ctx, c.room, session, "test", nil, targets)
		n := 0
		for _, ev := range c.bus.snapshot()[before:] {
			if ev.Type != EventCallMigrate {
				continue
			}
			var mig CallMigratePayload
			_ = json.Unmarshal(ev.Data, &mig)
			if mig.LiveKitToken != "" {
				n++
			}
		}
		return n
	}
	if n := migrationTokens(); n != 1 {
		t.Fatalf("serving: %d migration tokens, want 1", n)
	}

	serving.Store(false)
	if n := migrationTokens(); n != 0 {
		t.Fatalf("not serving: %d migration tokens minted, want none", n)
	}
	if _, err := c.m.Join(ctx, JoinCallRequest{TenantID: "org-a", RoomID: c.room, UserID: "u3", DisplayName: "u3", Audio: true, ProtectIP: true}); !errors.Is(err, ErrNotServing) {
		t.Fatalf("join while not serving = %v, want ErrNotServing", err)
	}
	if _, err := c.m.ForceEscalate(ctx, c.room, "u1", "test"); !errors.Is(err, ErrNotServing) {
		t.Fatalf("escalate while not serving = %v, want ErrNotServing", err)
	}
	if err := c.m.EndOrphanedCalls(ctx); !errors.Is(err, ErrNotServing) {
		t.Fatalf("startup sweep while not serving = %v, want ErrNotServing", err)
	}
}

// The lease can be lost while a join is under way: a join that passed the first check is still
// refused at the token mint, and one that minted its token is refused when admitted (admitSeat).
// Either way the seat is taken back out and no token is returned.
func TestJoinLosingServiceMidwayGetsNoToken(t *testing.T) {
	t.Parallel()
	// The serving check runs at the join's start, before its token is minted, and in admitSeat:
	// failAt picks which of those sees the loss.
	for _, tc := range []struct {
		name   string
		failAt int32
	}{{"before mint", 2}, {"at admission", 3}} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			ctx := context.Background()
			c := newSFUCall(t, "u1")
			var calls atomic.Int32
			c.m.SetServingCheck(func() bool { return calls.Add(1) < tc.failAt })
			resp, err := c.m.Join(ctx, JoinCallRequest{TenantID: "org-a", RoomID: c.room, UserID: "u2", DisplayName: "u2", Audio: true, ProtectIP: true})
			if !errors.Is(err, ErrNotServing) || resp != nil {
				t.Fatalf("join = %+v, %v; want ErrNotServing and no token", resp, err)
			}
			c.m.mu.Lock()
			seats := len(c.m.userCalls["u2"])
			c.m.mu.Unlock()
			if seats != 0 {
				t.Fatal("the refused join kept its seat")
			}
		})
	}
}
