package store

import (
	"context"
	"database/sql"
	"errors"
	"time"
)

// BlockedCallsDay is what one day (UTC, YYYY-MM-DD, of the calls' start) counted: the direct calls
// in which two people tried to connect, those with a pair of people whose direct link never worked,
// and how many such pairs there were.
type BlockedCallsDay struct {
	Day                   string
	Tried, Blocked, Pairs int64
	// Whole says that Tried covers every blocked call. It does not on days when a version without
	// the total counted: those have no share.
	Whole bool
}

func (c *chatStore) CountDirectCall(ctx context.Context, tenantID, callID string, blockedPair bool) error {
	tenantID = normalizeTenant(tenantID)
	tx, err := c.store.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback() }()
	// mark moves the call's mark one step on, once, whichever replica asks.
	mark := func(from, to int) (int64, error) {
		res, err := tx.ExecContext(ctx, c.store.rebind(`UPDATE call_sessions SET direct_counted=? WHERE tenant_id=? AND id=? AND ended_at IS NULL AND direct_counted=?`), to, tenantID, callID, from)
		if err != nil {
			return 0, err
		}
		return res.RowsAffected()
	}
	tried, err := mark(0, 1)
	if err != nil {
		return err
	}
	var blocked int64
	if blockedPair {
		if blocked, err = mark(1, 2); err != nil {
			return err
		}
	} else if tried == 0 {
		return nil
	}
	// The day the call started, so that both of its counts are on one day.
	var startedAt int64
	if err := tx.QueryRowContext(ctx, c.store.rebind(`SELECT started_at FROM call_sessions WHERE tenant_id=? AND id=? AND ended_at IS NULL`), tenantID, callID).Scan(&startedAt); errors.Is(err, sql.ErrNoRows) {
		return nil // it ended
	} else if err != nil {
		return err
	}
	if _, err := tx.ExecContext(ctx, c.store.rebind(`INSERT INTO blocked_calls (day, tried, calls, tried_blocked, pairs) VALUES (?, ?, ?, ?, ?)
ON CONFLICT (day) DO UPDATE SET tried = blocked_calls.tried + excluded.tried, calls = blocked_calls.calls + excluded.calls,
 tried_blocked = blocked_calls.tried_blocked + excluded.tried_blocked, pairs = blocked_calls.pairs + excluded.pairs`),
		time.UnixMilli(startedAt).UTC().Format(time.DateOnly), tried, blocked, blocked, boolToInt(blockedPair)); err != nil {
		return err
	}
	return tx.Commit()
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
