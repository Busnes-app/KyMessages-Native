package store

import (
	"context"
	"reflect"
	"sync"
	"testing"
	"time"
)

func TestCountDirectCalls(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	s := openRevokeTestStore(t)
	chat := s.Chat()
	day := time.Date(2026, 12, 23, 0, 59, 59, 0, time.FixedZone("CET", 3600)) // the 22nd in UTC
	want := func(days ...BlockedCallsDay) {
		t.Helper()
		got, err := chat.BlockedCalls(ctx, day.AddDate(0, 0, -5))
		if err != nil || !reflect.DeepEqual(got, days) {
			t.Fatalf("days %+v, %v; want %+v", got, err, days)
		}
	}
	var wg sync.WaitGroup // several replicas at once
	for i := range 8 {
		wg.Go(func() {
			n := DirectCalls{Tried: 1}
			if i%2 == 1 {
				n.Blocked, n.Pairs = 1, 3
			}
			if err := chat.CountDirectCalls(ctx, day, n); err != nil {
				t.Error(err)
			}
		})
	}
	wg.Wait()
	first := BlockedCallsDay{Day: "2026-12-22", DirectCalls: DirectCalls{Tried: 8, Blocked: 4, Pairs: 12}, Whole: true}
	want(first)
	if err := chat.CountDirectCalls(ctx, day.AddDate(0, 0, 1), DirectCalls{Tried: 2, Blocked: 1, Pairs: 1}); err != nil {
		t.Fatal(err)
	}
	want(first, BlockedCallsDay{Day: "2026-12-23", DirectCalls: DirectCalls{Tried: 2, Blocked: 1, Pairs: 1}, Whole: true})
	// The version before counts next to this one.
	for _, day := range []string{"2026-12-21", "2026-12-23"} {
		if _, err := s.db.ExecContext(ctx, s.rebind(`INSERT INTO blocked_calls (day, calls, pairs) VALUES (?, ?, 1)
ON CONFLICT (day) DO UPDATE SET calls = blocked_calls.calls + excluded.calls, pairs = blocked_calls.pairs + 1`), day, 1); err != nil {
			t.Fatal(err)
		}
	}
	want(BlockedCallsDay{Day: "2026-12-21", DirectCalls: DirectCalls{Blocked: 1, Pairs: 1}}, first, BlockedCallsDay{Day: "2026-12-23", DirectCalls: DirectCalls{Tried: 2, Blocked: 2, Pairs: 2}})
}
