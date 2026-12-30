package store

import (
	"context"
	"errors"
	"time"
)

// DirectCalls are numbers to add to a day: direct calls in which two people tried to connect, those
// of them with a pair of people whose direct link never worked, and such pairs.
type DirectCalls struct{ Tried, Blocked, Pairs int64 }

// BlockedCallsDay is what one day (UTC, YYYY-MM-DD) counted; a call is counted on the day two of its
// people first tried to connect.
type BlockedCallsDay struct {
	Day string
	DirectCalls
	// Whole says that Tried covers every blocked call. It does not on days when a version without
	// the total counted: those have no share.
	Whole bool
}

// ErrCountUnknown says that nobody knows whether a count was stored: don't add it again.
var ErrCountUnknown = errors.New("count may have been stored")

func (c *chatStore) CountDirectCalls(ctx context.Context, day time.Time, n DirectCalls) error {
	tx, err := c.store.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback() }()
	if _, err := tx.ExecContext(ctx, c.store.rebind(`INSERT INTO blocked_calls (day, tried, calls, tried_blocked, pairs) VALUES (?, ?, ?, ?, ?)
ON CONFLICT (day) DO UPDATE SET tried = blocked_calls.tried + excluded.tried, calls = blocked_calls.calls + excluded.calls,
 tried_blocked = blocked_calls.tried_blocked + excluded.tried_blocked, pairs = blocked_calls.pairs + excluded.pairs`),
		day.UTC().Format(time.DateOnly), n.Tried, n.Blocked, n.Blocked, n.Pairs); err != nil {
		return err
	}
	if err := tx.Commit(); err != nil {
		return errors.Join(ErrCountUnknown, err)
	}
	return nil
}

func (c *chatStore) BlockedCalls(ctx context.Context, since time.Time) ([]BlockedCallsDay, error) {
	rows, err := c.store.db.QueryContext(ctx, c.store.rebind(`SELECT day, tried, calls, pairs, tried_blocked FROM blocked_calls WHERE day >= ? ORDER BY day`), since.UTC().Format(time.DateOnly))
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []BlockedCallsDay
	for rows.Next() {
		var d BlockedCallsDay
		var triedBlocked int64
		if err := rows.Scan(&d.Day, &d.Tried, &d.Blocked, &d.Pairs, &triedBlocked); err != nil {
			return nil, err
		}
		d.Whole = d.Tried > 0 && d.Blocked == triedBlocked
		out = append(out, d)
	}
	return out, rows.Err()
}
