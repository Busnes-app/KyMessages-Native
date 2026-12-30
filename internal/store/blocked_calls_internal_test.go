package store

import (
	"context"
	"reflect"
	"sync"
	"testing"
	"time"
)

// However many replicas report a call, and in whatever order, it counts once, on the day it
// started, and never as blocked without being one of the tried.
func TestCountDirectCall(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	s := openRevokeTestStore(t)
	chat := s.Chat()
	room := &Room{Kind: RoomKindChannel, Name: "calls", CreatedBy: "u1"}
	if err := chat.CreateRoom(ctx, room, []string{"u1"}); err != nil {
		t.Fatal(err)
	}
	start := time.Date(2026, 12, 22, 23, 59, 59, 0, time.UTC)
	call := func(at time.Time) *CallSession {
		t.Helper()
		cs := &CallSession{RoomID: room.ID, StartedBy: "u1", StartedAt: at.UnixMilli()}
		if err := chat.CreateCallSession(ctx, cs); err != nil {
			t.Fatal(err)
		}
		return cs
	}
	count := func(cs *CallSession, blocked bool) {
		t.Helper()
		if err := chat.CountDirectCall(ctx, cs.TenantID, cs.ID, blocked); err != nil {
			t.Fatal(err)
		}
	}
	want := func(days ...BlockedCallsDay) {
		t.Helper()
		got, err := chat.BlockedCalls(ctx, start.AddDate(0, 0, -5))
		if err != nil || !reflect.DeepEqual(got, days) {
			t.Fatalf("days %+v, %v; want %+v", got, err, days)
		}
	}
	end := func(cs *CallSession) {
		t.Helper()
		if err := chat.EndCallSession(ctx, cs.TenantID, cs.ID, 0); err != nil {
			t.Fatal(err)
		}
	}
	cs := call(start)
	var wg sync.WaitGroup
	for i := range 8 {
		wg.Go(func() {
			if err := chat.CountDirectCall(ctx, cs.TenantID, cs.ID, i%2 == 1); err != nil {
				t.Error(err)
			}
		})
	}
	wg.Wait()
	first := BlockedCallsDay{Day: "2026-12-22", Tried: 1, Blocked: 1, Pairs: 4, Whole: true}
	want(first)
	end(cs)
	// Nothing after the end.
	count(cs, false)
	count(cs, true)
	want(first)
	cs = call(start.Add(time.Hour))
	count(cs, true) // the call's own count got lost
	want(first, BlockedCallsDay{Day: "2026-12-23", Tried: 1, Blocked: 1, Pairs: 1, Whole: true})
	end(cs)
	cs = call(start.Add(2 * time.Hour))
	count(cs, false)
	want(first, BlockedCallsDay{Day: "2026-12-23", Tried: 2, Blocked: 1, Pairs: 1, Whole: true})
	// The version before counts next to this one.
	for _, day := range []string{"2026-12-21", "2026-12-23"} {
		if _, err := s.db.ExecContext(ctx, s.rebind(`INSERT INTO blocked_calls (day, calls, pairs) VALUES (?, ?, 1)
ON CONFLICT (day) DO UPDATE SET calls = blocked_calls.calls + excluded.calls, pairs = blocked_calls.pairs + 1`), day, 1); err != nil {
			t.Fatal(err)
		}
	}
	want(BlockedCallsDay{Day: "2026-12-21", Blocked: 1, Pairs: 1}, first, BlockedCallsDay{Day: "2026-12-23", Tried: 2, Blocked: 2, Pairs: 2})
}

// Every way a call ends clears its mark: what is left names no room whose calls were blocked.
func TestAnEndedCallKeepsNoMark(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	s := openRevokeTestStore(t)
	c := s.Chat().(*chatStore)
	_, owned := seedCallRoom(t, s, "0a000000-0000-4000-8000-000000000009", "room-owned", "owner")
	room := &Room{Kind: RoomKindChannel, Name: "calls", CreatedBy: "u1"}
	if err := c.CreateRoom(ctx, room, []string{"u1"}); err != nil {
		t.Fatal(err)
	}
	for _, way := range []struct {
		name string
		end  func(cs *CallSession) error
	}{
		{"owned", func(cs *CallSession) error { return c.EndOwnedCallSession(ctx, cs, 0) }},
		{"ended", func(cs *CallSession) error { return c.EndCallSession(ctx, cs.TenantID, cs.ID, 0) }},
		{"retiring", func(cs *CallSession) error {
			_, err := c.EndCallSessionRetiringRooms(ctx, cs.TenantID, cs.ID, 0)
			return err
		}},
		{"orphaned", func(*CallSession) error { _, err := c.EndOrphanedCallSessions(ctx); return err }},
		{"room gone", func(cs *CallSession) error {
			tx, err := s.db.BeginTx(ctx, nil)
			if err != nil {
				return err
			}
			defer tx.Rollback()
			if err := c.endRoomCallsTx(ctx, tx, nowMilli(), cs.TenantID, `?`, cs.RoomID); err != nil {
				return err
			}
			return tx.Commit()
		}},
		{"restored", func(*CallSession) error { return s.InvalidateRestoredGrants(ctx) }},
	} {
		name, cs := way.name, owned
		if name != "owned" {
			cs = &CallSession{RoomID: room.ID, StartedBy: "u1"}
			if err := c.CreateCallSession(ctx, cs); err != nil {
				t.Fatalf("%s: %v", name, err)
			}
		}
		if err := c.CountDirectCall(ctx, cs.TenantID, cs.ID, true); err != nil {
			t.Fatalf("%s: %v", name, err)
		}
		if err := way.end(cs); err != nil {
			t.Fatalf("%s: %v", name, err)
		}
		var mark int
		var ended bool
		if err := s.db.QueryRowContext(ctx, s.rebind(`SELECT direct_counted, ended_at IS NOT NULL FROM call_sessions WHERE id = ?`), cs.ID).Scan(&mark, &ended); err != nil || mark != 0 || !ended {
			t.Errorf("%s: mark %d, ended %v, %v", name, mark, ended, err)
		}
	}
}
