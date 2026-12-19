package store

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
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

// EndOrphanedCallSessions is single mode's startup step: no call survives a restart there (the
// call manager holds them in memory), so every call session still open is ended with its
// rings. With queueMedia, each one's LiveKit room is queued for retirement first, in the same
// transaction, so a token handed out before the restart reaches no live room once the startup
// drain has run. It returns how many sessions it ended. Never call it in multi mode, where
// other replicas own open calls.
func (c *chatStore) EndOrphanedCallSessions(ctx context.Context, queueMedia bool) (int64, error) {
	tx, err := c.store.db.BeginTx(ctx, nil)
	if err != nil {
		return 0, err
	}
	defer func() { _ = tx.Rollback() }()
	if queueMedia {
		if _, err := tx.ExecContext(ctx, `INSERT INTO pending_call_evictions(tenant_id,livekit_room,peer_id,user_id)
 SELECT DISTINCT tenant_id,livekit_room,'','' FROM call_sessions
 WHERE ended_at IS NULL AND livekit_room IS NOT NULL AND livekit_room<>''
 ON CONFLICT DO NOTHING`); err != nil {
			return 0, err
		}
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
