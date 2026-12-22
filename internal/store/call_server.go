package store

import (
	"context"
	"errors"
	"fmt"
	"time"
)

// Single-mode rooms and their queued retirements name the LiveKit server they are on
// (migration 86), so a retirement is confirmed only by that server: a server switched off, or
// replaced by another URL, leaves its rooms queued instead of letting another server's 404 clear
// them.

// callServerSQL is the server a pending_call_evictions row p's room is on: its own, else the
// one its room's token record names, else empty (no token was ever recorded for the room).
const callServerSQL = `COALESCE(NULLIF(p.sfu_server,''), (SELECT MAX(i.sfu_server) FROM call_issued_rooms i WHERE i.tenant_id=p.tenant_id AND i.livekit_room=p.livekit_room), '')`

// PendingCallEvictionsOn is PendingCallEvictions for single mode with server configured (empty
// for none): work is the rows that server can confirm (its own rooms, and rooms no token was
// recorded for, which a start stamps or which the configured server issued), held counts the
// other rows in scope, which wait for their own server. Without a server everything is held.
func (c *chatStore) PendingCallEvictionsOn(ctx context.Context, server, tenantID, userID string, limit int) (work []CallEviction, held int, err error) {
	where, args := pendingCallEvictionsScope(tenantID, userID)
	if server == "" {
		err = c.store.db.QueryRowContext(ctx, c.store.rebind(`SELECT COUNT(*) FROM pending_call_evictions p WHERE `+where), args...).Scan(&held)
		return nil, held, err
	}
	work, err = c.pendingCallEvictions(ctx, where+` AND `+callServerSQL+` IN ('', ?)`, append(args, server), limit)
	if err != nil {
		return nil, 0, err
	}
	err = c.store.db.QueryRowContext(ctx, c.store.rebind(`SELECT COUNT(*) FROM pending_call_evictions p WHERE `+where+` AND `+callServerSQL+` NOT IN ('', ?)`), append(args, server)...).Scan(&held)
	return work, held, err
}

// CallServerRecords is what ForgetCallServer would drop for server: the queued and recorded
// rooms on it, and the people recorded or blocked on them.
type CallServerRecords struct{ Rooms, People int }

// callServerRoomsSQL lists (tenant_id, livekit_room) of every room on a server (one parameter
// each side of the UNION, both the server).
const callServerRoomsSQL = `SELECT tenant_id,livekit_room FROM call_issued_rooms WHERE sfu_server=?
 UNION SELECT p.tenant_id,p.livekit_room FROM pending_call_evictions p WHERE ` + callServerSQL + `=?`

// ForgetCallServer drops, in one transaction, every queued retirement, block and token record
// of the rooms on server, with an audit record (action call.server_forgotten): an operator's
// statement that the server is shut down for good, so no token for its rooms can still be used.
// With unrecorded, rooms with no server recorded count as on it too (they are stamped with it
// first): with LiveKit switched off, no start stamps the rows an older version wrote with the
// server they are on. Without apply it only counts. Never for a server that may still be running.
func (c *chatStore) ForgetCallServer(ctx context.Context, server, actor string, apply, unrecorded bool) (CallServerRecords, error) {
	var n CallServerRecords
	if server == "" {
		return n, ErrInvalidInput
	}
	tx, err := c.store.db.BeginTx(ctx, nil)
	if err != nil {
		return n, err
	}
	defer func() { _ = tx.Rollback() }()
	if unrecorded {
		for _, q := range []string{`UPDATE call_issued_rooms SET sfu_server=? WHERE sfu_server=''`,
			`UPDATE pending_call_evictions SET sfu_server=? WHERE sfu_server='' AND NOT EXISTS (SELECT 1 FROM call_issued_rooms i WHERE i.tenant_id=pending_call_evictions.tenant_id AND i.livekit_room=pending_call_evictions.livekit_room)`} {
			if _, err := tx.ExecContext(ctx, c.store.rebind(q), server); err != nil {
				return n, err
			}
		}
	}
	rooms := `(` + callServerRoomsSQL + `)`
	if err := tx.QueryRowContext(ctx, c.store.rebind(`SELECT COUNT(*) FROM `+rooms+` r`), server, server).Scan(&n.Rooms); err != nil {
		return n, err
	}
	if err := tx.QueryRowContext(ctx, c.store.rebind(`SELECT COUNT(DISTINCT u) FROM (
 SELECT i.user_id AS u FROM call_issued_rooms i JOIN `+rooms+` r ON r.tenant_id=i.tenant_id AND r.livekit_room=i.livekit_room
 UNION SELECT p.user_id FROM pending_call_evictions p JOIN `+rooms+` r ON r.tenant_id=p.tenant_id AND r.livekit_room=p.livekit_room WHERE p.user_id<>'') x`),
		server, server, server, server).Scan(&n.People); err != nil {
		return n, err
	}
	if !apply || n.Rooms == 0 {
		return n, nil
	}
	// The rooms first: the delete of the records below changes which rows callServerSQL names.
	type room struct{ tenant, lk string }
	var found []room
	rows, err := tx.QueryContext(ctx, c.store.rebind(callServerRoomsSQL), server, server)
	if err != nil {
		return n, err
	}
	for rows.Next() {
		var r room
		if err := rows.Scan(&r.tenant, &r.lk); err != nil {
			rows.Close()
			return n, err
		}
		found = append(found, r)
	}
	if err := errors.Join(rows.Err(), rows.Close()); err != nil {
		return n, err
	}
	for _, r := range found {
		for _, q := range []string{`DELETE FROM pending_call_evictions WHERE tenant_id=? AND livekit_room=?`, `DELETE FROM call_issued_rooms WHERE tenant_id=? AND livekit_room=?`} {
			if _, err := tx.ExecContext(ctx, c.store.rebind(q), r.tenant, r.lk); err != nil {
				return n, err
			}
		}
	}
	if _, err := tx.ExecContext(ctx, c.store.rebind(`INSERT INTO audit_records(user_id,action,resource,details,ip_address,created_at) VALUES(?,?,?,?,?,?)`),
		actor, "call.server_forgotten", server, fmt.Sprintf("rooms=%d people=%d", n.Rooms, n.People), "", time.Now().UTC()); err != nil {
		return n, err
	}
	if err := tx.Commit(); err != nil {
		return n, err
	}
	return n, c.ClearPendingBlobDeletes(ctx, nil)
}
