package store

import (
	"context"
	"database/sql"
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

// CallEvictionQueue is the single-mode drain's view of the queue with one LiveKit server
// configured (PendingCallEvictionsOn).
type CallEvictionQueue struct {
	// Work is what the configured server may retire now: its own rooms, and rooms whose server
	// nobody knows that it has not yet answered "not found" for, or did a token lifetime ago.
	Work []CallEviction
	// Held counts the rows in scope that wait: rooms on another server (every room without a
	// configured server), and Waiting.
	Held int
	// Waiting counts rooms whose server nobody knows that the configured server answered "not
	// found" for less than a token lifetime ago (GoneFromUnknownServer).
	Waiting int
}

// PendingCallEvictionsOn is PendingCallEvictions for single mode with server configured (empty
// for none), for rooms whose server nobody knows waiting out unknownWait after the configured
// server first reports them gone.
func (c *chatStore) PendingCallEvictionsOn(ctx context.Context, server, tenantID, userID string, limit int, unknownWait time.Duration) (CallEvictionQueue, error) {
	var q CallEvictionQueue
	where, args := pendingCallEvictionsScope(tenantID, userID)
	if server == "" {
		err := c.store.db.QueryRowContext(ctx, c.store.rebind(`SELECT COUNT(*) FROM pending_call_evictions p WHERE `+where), args...).Scan(&q.Held)
		return q, err
	}
	waiting := `(` + callServerSQL + `='' AND p.gone_since>0 AND p.gone_since>` + c.store.dbNowMillis() + `-?)`
	var err error
	q.Work, err = c.pendingCallEvictions(ctx, where+` AND `+callServerSQL+` IN ('', ?) AND NOT `+waiting, append(args, server, unknownWait.Milliseconds()), limit)
	if err != nil {
		return q, err
	}
	err = c.store.db.QueryRowContext(ctx, c.store.rebind(`SELECT
 COALESCE(SUM(CASE WHEN `+callServerSQL+` NOT IN ('', ?) OR `+waiting+` THEN 1 ELSE 0 END), 0),
 COALESCE(SUM(CASE WHEN `+waiting+` THEN 1 ELSE 0 END), 0)
 FROM pending_call_evictions p WHERE `+where), append([]any{server, unknownWait.Milliseconds(), unknownWait.Milliseconds()}, args...)...).Scan(&q.Held, &q.Waiting)
	return q, err
}

// GoneFromUnknownServer records that the configured server answered "not found" for e, a queued
// room whose server nobody knows (an older version recorded it), and reports whether that answer
// may clear it now: only once the first such answer (gone_since, database clock) is wait old.
// "Not found" is what a server says both for a call that ended and for a room it never had, so
// it clears the record only when no token minted for the room before that answer can still be
// valid, whichever server issued it.
func (c *chatStore) GoneFromUnknownServer(ctx context.Context, e CallEviction, wait time.Duration) (bool, error) {
	now := c.store.dbNowMillis()
	tenantID := normalizeTenant(e.TenantID)
	if _, err := c.store.db.ExecContext(ctx, c.store.rebind(`UPDATE pending_call_evictions SET gone_since=`+now+` WHERE tenant_id=? AND livekit_room=? AND peer_id=? AND gone_since=0`), tenantID, e.LiveKitRoom, e.PeerID); err != nil {
		return false, err
	}
	var aged int
	err := c.store.db.QueryRowContext(ctx, c.store.rebind(`SELECT CASE WHEN gone_since<=`+now+`-? THEN 1 ELSE 0 END FROM pending_call_evictions WHERE tenant_id=? AND livekit_room=? AND peer_id=?`), wait.Milliseconds(), tenantID, e.LiveKitRoom, e.PeerID).Scan(&aged)
	if errors.Is(err, sql.ErrNoRows) {
		return false, nil // cleared meanwhile: nothing left to clear
	}
	return aged == 1, err
}

// CallServerSettingKey is the server_settings key under which each single-mode start records
// the LiveKit server it retires rooms on (rtc.ServerID; empty without LiveKit).
const CallServerSettingKey = "calls.sfu_server"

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
