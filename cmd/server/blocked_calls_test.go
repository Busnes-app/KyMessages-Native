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
	for _, c := range []struct {
		ago   int
		first bool
	}{{40, true}, {1, true}, {1, false}, {0, true}} {
		if err := st.Chat().CountBlockedPair(ctx, now.AddDate(0, 0, -c.ago), c.first); err != nil {
			t.Fatal(err)
		}
	}
	for days, want := range map[int]string{
		30: "day         calls  pairs\n2026-12-22      1      2\n2026-12-23      1      1\ntotal           2      3\n",
		1:  "day         calls  pairs\n2026-12-23      1      1\ntotal           1      1\n",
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
