package store

import (
	"context"
	"time"
)

// BlockedCallsDay is how many calls had a pair of people whose direct link never worked on one
// day (UTC, YYYY-MM-DD), and how many such pairs there were.
type BlockedCallsDay struct {
	Day          string
	Calls, Pairs int64
}

func (c *chatStore) CountBlockedPair(ctx context.Context, now time.Time, firstOfCall bool) error {
	_, err := c.store.db.ExecContext(ctx, c.store.rebind(`INSERT INTO blocked_calls (day, calls, pairs) VALUES (?, ?, 1)
ON CONFLICT (day) DO UPDATE SET calls = blocked_calls.calls + excluded.calls, pairs = blocked_calls.pairs + 1`), now.UTC().Format(time.DateOnly), boolToInt(firstOfCall))
	return err
}

func (c *chatStore) BlockedCalls(ctx context.Context, since time.Time) ([]BlockedCallsDay, error) {
	rows, err := c.store.db.QueryContext(ctx, c.store.rebind(`SELECT day, calls, pairs FROM blocked_calls WHERE day >= ? ORDER BY day`), since.UTC().Format(time.DateOnly))
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []BlockedCallsDay
	for rows.Next() {
		var d BlockedCallsDay
		if err := rows.Scan(&d.Day, &d.Calls, &d.Pairs); err != nil {
			return nil, err
		}
		out = append(out, d)
	}
	return out, rows.Err()
}
