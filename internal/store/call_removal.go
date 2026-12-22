package store

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"errors"
	"strings"
)

// Single-mode call removal (call key rotation v2, Q4). A removal retires the LiveKit room of the
// chat room's active call: its pending_call_evictions room row (peer_id '') is the durable
// retirement, and a block row next to it, keyed by the same LiveKit room with peer_id
// CallRemovalMarker(roomID, userID), keeps the removed user out of that chat room's calls until
// the room is deleted. ClearCallEviction of the room row clears its block rows with it, so a
// block never outlives its retirement. Block rows are never handed to the drain.

// callRemovalPrefix starts a block row's peer_id. Real peer IDs start with "peer_".
const callRemovalPrefix = "removal:"

// callRemovalMarkerSQL matches block rows.
const callRemovalMarkerSQL = `peer_id LIKE 'removal:%'`

// CallRemovalMarker is the peer_id of the block row that keeps userID out of roomID's calls. It
// fits peer_id's 64 characters whatever the IDs' length.
func CallRemovalMarker(roomID, userID string) string {
	sum := sha256.Sum256([]byte(roomID + "\x00" + userID))
	return callRemovalPrefix + hex.EncodeToString(sum[:24])
}

// IsCallRemovalMarker reports whether peerID names a block row rather than a participant.
func IsCallRemovalMarker(peerID string) bool { return strings.HasPrefix(peerID, callRemovalPrefix) }

// QueueCallRemoval durably records, in one transaction, the retirement of e.LiveKitRoom and the
// block that keeps e.UserID out of roomID's calls until that room is deleted.
func (c *chatStore) QueueCallRemoval(ctx context.Context, e CallEviction, roomID string) error {
	if e.LiveKitRoom == "" || e.UserID == "" || roomID == "" {
		return nil
	}
	tenantID := normalizeTenant(e.TenantID)
	tx, err := c.store.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback() }()
	insert := c.store.rebind(`INSERT INTO pending_call_evictions(tenant_id,livekit_room,peer_id,user_id) VALUES(?,?,?,?) ON CONFLICT DO NOTHING`)
	if _, err := tx.ExecContext(ctx, insert, tenantID, e.LiveKitRoom, "", e.UserID); err != nil {
		return err
	}
	if _, err := tx.ExecContext(ctx, insert, tenantID, e.LiveKitRoom, CallRemovalMarker(roomID, e.UserID), e.UserID); err != nil {
		return err
	}
	return tx.Commit()
}

// CallRemovalsPending reports which of userIDs a pending removal keeps out of roomID's calls.
func (c *chatStore) CallRemovalsPending(ctx context.Context, tenantID, roomID string, userIDs []string) (map[string]bool, error) {
	out := map[string]bool{}
	if roomID == "" || len(userIDs) == 0 {
		return out, nil
	}
	byMarker := make(map[string]string, len(userIDs))
	args := []any{normalizeTenant(tenantID)}
	for _, uid := range userIDs {
		if uid == "" {
			continue
		}
		mk := CallRemovalMarker(roomID, uid)
		if _, dup := byMarker[mk]; dup {
			continue
		}
		byMarker[mk] = uid
		args = append(args, mk)
	}
	if len(byMarker) == 0 {
		return out, nil
	}
	q := `SELECT DISTINCT peer_id FROM pending_call_evictions WHERE tenant_id=? AND peer_id IN (` +
		strings.TrimSuffix(strings.Repeat("?,", len(byMarker)), ",") + `)`
	rows, err := c.store.db.QueryContext(ctx, c.store.rebind(q), args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	for rows.Next() {
		var mk string
		if err := rows.Scan(&mk); err != nil {
			return nil, err
		}
		out[byMarker[mk]] = true
	}
	return out, rows.Err()
}

// RecordCallIssuedRoom durably records that userIDs are about to be handed join tokens for
// r.LiveKitRoom. Single mode writes it before minting, so a removal that reads the record after
// fencing the user finds every room a token it let through names. The rows go only when the
// room is confirmed deleted (ClearCallEviction of its room row) or with the org.
func (c *chatStore) RecordCallIssuedRoom(ctx context.Context, r CallIssuedRoom, userIDs []string) error {
	if r.LiveKitRoom == "" || len(userIDs) == 0 {
		return nil
	}
	tenantID := normalizeTenant(r.TenantID)
	tx, err := c.store.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback() }()
	insert := c.store.rebind(`INSERT INTO call_issued_rooms(tenant_id,livekit_room,user_id,room_id,call_id,sfu_server) VALUES(?,?,?,?,?,?) ON CONFLICT DO NOTHING`)
	for _, uid := range userIDs {
		if uid == "" {
			continue
		}
		if _, err := tx.ExecContext(ctx, insert, tenantID, r.LiveKitRoom, uid, r.RoomID, r.CallID, r.Server); err != nil {
			return err
		}
	}
	return tx.Commit()
}

// CallIssuedRooms lists, across orgs, the LiveKit rooms userID was handed a token for that are
// not yet confirmed deleted.
func (c *chatStore) CallIssuedRooms(ctx context.Context, userID string) ([]CallIssuedRoom, error) {
	if userID == "" {
		return nil, nil
	}
	rows, err := c.store.db.QueryContext(ctx, c.store.rebind(`SELECT tenant_id,livekit_room,room_id,call_id,sfu_server FROM call_issued_rooms WHERE user_id=? ORDER BY tenant_id,livekit_room`), userID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []CallIssuedRoom
	for rows.Next() {
		var r CallIssuedRoom
		if err := rows.Scan(&r.TenantID, &r.LiveKitRoom, &r.RoomID, &r.CallID, &r.Server); err != nil {
			return nil, err
		}
		out = append(out, r)
	}
	return out, rows.Err()
}

// queueIssuedRemovalsTx queues, in tx, the retirement of every call_issued_rooms room matching
// where, with the block keeping its user out of that chat room's calls until the room is deleted
// (as QueueCallRemoval does for one room).
func (c *chatStore) queueIssuedRemovalsTx(ctx context.Context, tx *sql.Tx, where string, args ...any) error {
	rows, err := tx.QueryContext(ctx, c.store.rebind(`SELECT tenant_id,livekit_room,room_id,user_id FROM call_issued_rooms WHERE `+where), args...)
	if err != nil {
		return err
	}
	type issued struct{ tenant, lk, room, user string }
	var found []issued
	for rows.Next() {
		var r issued
		if err := rows.Scan(&r.tenant, &r.lk, &r.room, &r.user); err != nil {
			rows.Close()
			return err
		}
		found = append(found, r)
	}
	if err := errors.Join(rows.Err(), rows.Close()); err != nil {
		return err
	}
	insert := c.store.rebind(`INSERT INTO pending_call_evictions(tenant_id,livekit_room,peer_id,user_id) VALUES(?,?,?,?) ON CONFLICT DO NOTHING`)
	for _, r := range found {
		if _, err := tx.ExecContext(ctx, insert, r.tenant, r.lk, "", r.user); err != nil {
			return err
		}
		if _, err := tx.ExecContext(ctx, insert, r.tenant, r.lk, CallRemovalMarker(r.room, r.user), r.user); err != nil {
			return err
		}
	}
	return nil
}

// QueueUserCallRemovals durably queues, in one transaction, the retirement of every LiveKit room
// userID was handed a token for, across orgs and chat rooms, with the blocks keeping the user out
// of those calls until each room is deleted (an account revocation).
func (c *chatStore) QueueUserCallRemovals(ctx context.Context, userID string) error {
	if userID == "" {
		return nil
	}
	tx, err := c.store.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback() }()
	if err := c.queueIssuedRemovalsTx(ctx, tx, `user_id=?`, userID); err != nil {
		return err
	}
	return tx.Commit()
}

// EndCallSessionRetiringRooms is EndCallSession for a single-mode call that ended: in the same
// transaction every LiveKit room of the call that tokens were handed out for is queued for
// retirement (a room row in pending_call_evictions). It returns those rooms; the caller deletes
// them, and the drain retries any it could not.
func (c *chatStore) EndCallSessionRetiringRooms(ctx context.Context, tenantID, callID string, endedAt int64) ([]string, error) {
	tenantID = normalizeTenant(tenantID)
	if endedAt == 0 {
		endedAt = nowMilli()
	}
	tx, err := c.store.db.BeginTx(ctx, nil)
	if err != nil {
		return nil, err
	}
	defer func() { _ = tx.Rollback() }()
	rows, err := tx.QueryContext(ctx, c.store.rebind(`SELECT DISTINCT livekit_room FROM call_issued_rooms WHERE tenant_id=? AND call_id=? ORDER BY livekit_room`), tenantID, callID)
	if err != nil {
		return nil, err
	}
	var rooms []string
	for rows.Next() {
		var lk string
		if err := rows.Scan(&lk); err != nil {
			rows.Close()
			return nil, err
		}
		rooms = append(rooms, lk)
	}
	if err := errors.Join(rows.Err(), rows.Close()); err != nil {
		return nil, err
	}
	insert := c.store.rebind(`INSERT INTO pending_call_evictions(tenant_id,livekit_room,peer_id,user_id) VALUES(?,?,'','') ON CONFLICT DO NOTHING`)
	for _, lk := range rooms {
		if _, err := tx.ExecContext(ctx, insert, tenantID, lk); err != nil {
			return nil, err
		}
	}
	if _, err := tx.ExecContext(ctx, c.store.rebind(`UPDATE call_sessions SET ended_at=? WHERE tenant_id=? AND id=? AND ended_at IS NULL`), endedAt, tenantID, callID); err != nil {
		return nil, err
	}
	if err := c.store.endCallRingsTx(ctx, tx, RingCancelled, `call_generation = ?`, callID); err != nil {
		return nil, err
	}
	return rooms, tx.Commit()
}

// EndOrphanedCallSessions is single mode's startup step: no call survives a restart there (the
// call manager holds them in memory), so every call session still open is ended with its
// rings. In the same transaction, each one's LiveKit room and every room in call_issued_rooms are
// queued for retirement, so a token handed out before the restart reaches no live room once its
// server has retired it. With server (the LiveKit server now configured, rtc.ServerID), records
// an older version wrote without a server are stamped with it first (an upgrade that also
// changes the server cannot tell them apart: upgrade first). It returns how many sessions it
// ended. Never call it in multi mode, where other replicas own open calls.
func (c *chatStore) EndOrphanedCallSessions(ctx context.Context, server string) (int64, error) {
	tx, err := c.store.db.BeginTx(ctx, nil)
	if err != nil {
		return 0, err
	}
	defer func() { _ = tx.Rollback() }()
	if server != "" {
		if _, err := tx.ExecContext(ctx, c.store.rebind(`UPDATE call_issued_rooms SET sfu_server=? WHERE sfu_server=''`), server); err != nil {
			return 0, err
		}
	}
	if _, err := tx.ExecContext(ctx, `INSERT INTO pending_call_evictions(tenant_id,livekit_room,peer_id,user_id)
 SELECT DISTINCT tenant_id,livekit_room,'','' FROM call_sessions
 WHERE ended_at IS NULL AND livekit_room IS NOT NULL AND livekit_room<>''
 ON CONFLICT DO NOTHING`); err != nil {
		return 0, err
	}
	// Every room any token was handed out for, not only each session's latest one.
	if _, err := tx.ExecContext(ctx, `INSERT INTO pending_call_evictions(tenant_id,livekit_room,peer_id,user_id)
 SELECT DISTINCT tenant_id,livekit_room,'','' FROM call_issued_rooms WHERE livekit_room<>''
 ON CONFLICT DO NOTHING`); err != nil {
		return 0, err
	}
	if err := c.store.endCallRingsTx(ctx, tx, RingCancelled,
		`call_generation IN (SELECT id FROM call_sessions WHERE ended_at IS NULL)`); err != nil {
		return 0, err
	}
	res, err := tx.ExecContext(ctx, c.store.rebind(`UPDATE call_sessions SET ended_at=? WHERE ended_at IS NULL`), nowMilli())
	if err != nil {
		return 0, err
	}
	n, _ := res.RowsAffected()
	return n, tx.Commit()
}
