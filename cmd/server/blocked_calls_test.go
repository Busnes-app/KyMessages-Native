package main

import (
	"bytes"
	"context"
	"testing"
	"time"

	"github.com/Busnes-app/ky_server_base/internal/store"
	"github.com/Busnes-app/ky_server_base/internal/testdb"
)

func TestBlockedCallsPrintsTheDays(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	st, err := store.Open(ctx, testdb.Config(t))
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	now := time.Date(2026, 12, 23, 1, 0, 0, 0, time.FixedZone("CET", 3600))
	room := &store.Room{Kind: store.RoomKindChannel, Name: "calls", CreatedBy: "u1"}
	if err := st.Chat().CreateRoom(ctx, room, []string{"u1"}); err != nil {
		t.Fatal(err)
	}
	for _, c := range []struct{ ago, pairs int }{{40, 1}, {1, 2}, {1, 0}, {1, 0}, {0, 0}} {
		cs := &store.CallSession{RoomID: room.ID, StartedBy: "u1", StartedAt: now.AddDate(0, 0, -c.ago).UnixMilli()}
		if err := st.Chat().CreateCallSession(ctx, cs); err != nil {
			t.Fatal(err)
		}
		for i := range c.pairs + 1 { // the first says only that two people tried
			if err := st.Chat().CountDirectCall(ctx, cs.TenantID, cs.ID, i > 0); err != nil {
				t.Fatal(err)
			}
		}
		if err := st.Chat().EndCallSession(ctx, cs.TenantID, cs.ID, 0); err != nil {
			t.Fatal(err)
		}
	}
	const head = "day          calls blocked   share   pairs\n"
	for days, want := range map[int]string{
		30: head + "2026-12-22       3       1   33.3%       2\n2026-12-23       1       0    0.0%       0\ntotal            4       1   25.0%       2\n",
		1:  head + "2026-12-23       1       0    0.0%       0\ntotal            1       0    0.0%       0\n",
	} {
		var out bytes.Buffer
		if err := printBlockedCalls(ctx, st, now, days, &out); err != nil || out.String() != want {
			t.Errorf("%d days: %q, %v; want %q", days, out.String(), err, want)
		}
	}
	for _, args := range [][]string{{"-days", "0"}, {"x"}, {"-nope"}} {
		if err := runBlockedCalls(args, &bytes.Buffer{}); err == nil {
			t.Errorf("%q accepted", args)
		}
	}
}

// A day that a version without the total counted, also in part, has no share, and neither has the total.
func TestBlockedCallsWithoutATotal(t *testing.T) {
	t.Parallel()
	var out bytes.Buffer
	if err := writeBlockedCalls(&out, []store.BlockedCallsDay{{Day: "2026-12-21", Blocked: 1, Pairs: 3}, {Day: "2026-12-22", Tried: 1, Blocked: 2, Pairs: 2}, {Day: "2026-12-23", Tried: 2, Blocked: 2, Pairs: 2, Whole: true}}); err != nil {
		t.Fatal(err)
	}
	if want := "day          calls blocked   share   pairs\n2026-12-21       -       1       -       3\n2026-12-22       -       2       -       2\n2026-12-23       2       2  100.0%       2\ntotal            -       5       -       7\n"; out.String() != want {
		t.Errorf("%q, want %q", out.String(), want)
	}
	out.Reset()
	if err := writeBlockedCalls(&out, nil); err != nil || out.String() != "day          calls blocked   share   pairs\ntotal            -       0       -       0\n" {
		t.Errorf("no days: %q, %v", out.String(), err)
	}
}
