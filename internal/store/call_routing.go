package store

import (
	"context"
	"database/sql"
	"errors"
	"slices"
	"sort"
	"strings"
	"time"
)

// AcquireCallRoom claims the room selected by edge affinity. A wrong replica cannot create
// another call. Every expired/released lease gets a new generation, even for the same holder.
func (c *chatStore) AcquireCallRoom(ctx context.Context, tenantID, roomID, holder string, ttl time.Duration) (CallLease, error) {
	lease := CallLease{TenantID: tenantID, RoomID: roomID, Holder: holder}
	if holder == "" || ttl < time.Millisecond || ttl > 5*time.Minute {
		return lease, ErrInvalidInput
	}
	tx, err := c.store.db.BeginTx(ctx, nil)
	if err != nil {
		return lease, err
	}
	defer tx.Rollback()
	if err := c.lockAttachmentQuotaTx(ctx, tx, tenantID); err != nil {
		return lease, err
	}
	if _, err := c.directoryQuotaTx(ctx, tx, tenantID, AttachmentQuotaLimits{}); err != nil {
		return lease, err
	}
	now := c.store.dbNowMillis()
	err = tx.QueryRowContext(ctx, c.store.rebind(`INSERT INTO call_room_owners(room_id,tenant_id,holder,generation,expires_at)
 SELECT id,tenant_id,?,1,`+now+`+? FROM rooms WHERE tenant_id=? AND id=? AND closed_at IS NULL
 ON CONFLICT(room_id) DO UPDATE SET holder=excluded.holder,
 generation=CASE WHEN call_room_owners.expires_at<=`+now+` THEN call_room_owners.generation+1 ELSE call_room_owners.generation END,
 expires_at=excluded.expires_at WHERE call_room_owners.tenant_id=excluded.tenant_id
 AND (call_room_owners.expires_at<=`+now+` OR call_room_owners.holder=excluded.holder)
 RETURNING generation`), holder, ttl.Milliseconds(), tenantID, roomID).Scan(&lease.Generation)
	if errors.Is(err, sql.ErrNoRows) {
		return lease, ErrCallOwnerLost
	}
	if err != nil {
		return lease, err
	}
	return lease, tx.Commit()
}

func (c *chatStore) CallRoomHeld(ctx context.Context, l CallLease) (bool, error) {
	var held bool
	err := c.store.db.QueryRowContext(ctx, c.store.rebind(`SELECT EXISTS(SELECT 1 FROM call_room_owners WHERE tenant_id=? AND room_id=? AND holder=? AND generation=? AND expires_at>`+c.store.dbNowMillis()+`)`), l.TenantID, l.RoomID, l.Holder, l.Generation).Scan(&held)
	return held, err
}

// renewPortion bounds one renewal statement: each lease takes four of its parameters.
const renewPortion = 1000

// RenewCallRooms extends, in one statement per renewPortion leases, those of leases that still
// stand, and returns their rooms. One that ran out, went to another holder or has another
// generation is left alone: only AcquireCallRoom takes a lease, in a new generation. A room
// locked by another transaction is skipped (PostgreSQL), so the renewal waits for nobody; its
// lease has two more passes. A portion that fails is reported and does not stop the others.
func (c *chatStore) RenewCallRooms(ctx context.Context, leases []CallLease, ttl time.Duration) ([]string, error) {
	return c.renewCallRooms(ctx, leases, ttl, renewPortion)
}

func (c *chatStore) renewCallRooms(ctx context.Context, leases []CallLease, ttl time.Duration, portion int) (kept []string, err error) {
	if ttl < time.Millisecond || ttl > 5*time.Minute {
		return nil, ErrInvalidInput
	}
	for some := range slices.Chunk(leases, portion) {
		rooms, perr := c.renewCallPortion(ctx, some, ttl)
		kept, err = append(kept, rooms...), errors.Join(err, perr)
	}
	return kept, err
}

func (c *chatStore) renewCallPortion(ctx context.Context, leases []CallLease, ttl time.Duration) ([]string, error) {
	args := []any{ttl.Milliseconds()}
	for _, l := range leases {
		args = append(args, l.TenantID, l.RoomID, l.Holder, l.Generation)
	}
	lock := ""
	if c.store.driver == "postgres" {
		lock = ` FOR UPDATE SKIP LOCKED`
	}
	now := c.store.dbNowMillis()
	rows, err := c.store.db.QueryContext(ctx, c.store.rebind(`UPDATE call_room_owners SET expires_at=`+now+`+? WHERE room_id IN (
 SELECT room_id FROM call_room_owners WHERE expires_at>`+now+` AND (tenant_id,room_id,holder,generation) IN (VALUES (?,?,?,CAST(? AS BIGINT))`+strings.Repeat(",(?,?,?,CAST(? AS BIGINT))", len(leases)-1)+`)`+lock+`)
 RETURNING room_id`), args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var kept []string
	for rows.Next() {
		var id string
		if err := rows.Scan(&id); err != nil {
			return kept, err
		}
		kept = append(kept, id)
	}
	return kept, rows.Err()
}

func (c *chatStore) ReleaseCallRoom(ctx context.Context, l CallLease) error {
	_, err := c.store.db.ExecContext(ctx, c.store.rebind(`UPDATE call_room_owners SET expires_at=0 WHERE tenant_id=? AND room_id=? AND holder=? AND generation=?`), l.TenantID, l.RoomID, l.Holder, l.Generation)
	return err
}

func (c *chatStore) callLeaseTx(ctx context.Context, tx *sql.Tx, cs *CallSession) error {
	res, err := tx.ExecContext(ctx, c.store.rebind(`UPDATE call_room_owners SET holder=holder WHERE tenant_id=? AND room_id=? AND holder=? AND generation=? AND expires_at>`+c.store.dbNowMillis()), cs.TenantID, cs.RoomID, cs.OwnerID, cs.OwnerGeneration)
	if err != nil {
		return err
	}
	n, err := res.RowsAffected()
	if err != nil {
		return err
	}
	if n != 1 {
		return ErrCallOwnerLost
	}
	return nil
}

// PutCallSeat binds SFU credentials to a durable opaque account/peer link before they leave
// the server. User/guest locks serialize it with revocation; the owner generation fences it.
func (c *chatStore) PutCallSeat(ctx context.Context, cs *CallSession, seat CallSeat) error {
	return c.putCallSeat(ctx, cs, seat, false, nil, nil)
}

// UpdateCallForSeat is UpdateCallSession and PutCallSeat in one transaction: a refused seat
// leaves the call as it is, for the people already in it.
func (c *chatStore) UpdateCallForSeat(ctx context.Context, cs *CallSession, seat CallSeat) error {
	return c.putCallSeat(ctx, cs, seat, false, func(tx *sql.Tx) error { return c.updateCallSessionTx(ctx, tx, cs) }, nil)
}

// CreateOwnedCallSession commits a new call and its first authorized seat together.
// Failed admission cannot leave an orphan for a later join to recover as already started.
func (c *chatStore) CreateOwnedCallSession(ctx context.Context, cs *CallSession, seat CallSeat) error {
	if cs.OwnerID == "" {
		return ErrInvalidInput
	}
	prepareCallSession(cs)
	return c.putCallSeat(ctx, cs, seat, true, nil, nil)
}

// before runs under the owner fence ahead of any call or seat write; ErrRingEnded from it
// still commits (a refused answer keeps its ring's finalization). after runs once the seat
// is in. A human seat answers that user's rings for this call in the same transaction.
func (c *chatStore) putCallSeat(ctx context.Context, cs *CallSession, seat CallSeat, create bool, before, after func(*sql.Tx) error) error {
	userID, peerID, guest := seat.UserID, seat.PeerID, seat.Guest
	if !guest && seat.SessionHash == "" {
		return ErrInvalidInput
	}
	tx, err := c.store.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	if err := c.shareCallServerTx(ctx, tx, cs); err != nil {
		return err
	}
	var res sql.Result
	if guest {
		res, err = tx.ExecContext(ctx, c.store.rebind(`UPDATE meeting_guest_sessions SET guest_id=guest_id WHERE guest_id=? AND tenant_id=? AND room_id=? AND status='admitted' AND expires_at>`+c.store.dbNowMillis()+` AND `+c.store.liveGuestInviteSQL("meeting_guest_sessions")), userID, cs.TenantID, cs.RoomID)
	} else {
		res, err = tx.ExecContext(ctx, c.store.rebind(`UPDATE users SET id=id WHERE id=? AND org_id=? AND status='active' AND role='user' AND NOT must_change_password`), userID, cs.TenantID)
	}
	if err := oneRow(res, err); err != nil {
		return err
	}
	if !guest {
		if err := oneRow(tx.ExecContext(ctx, c.store.rebind(`UPDATE sessions SET token_hash=token_hash WHERE token_hash=? AND user_id=?`), seat.SessionHash, userID)); err != nil {
			return err
		}
		var expires time.Time
		var hardExpires sql.NullTime
		if err := tx.QueryRowContext(ctx, c.store.rebind(`SELECT expires_at, hard_expires_at FROM sessions WHERE token_hash=? AND user_id=?`), seat.SessionHash, userID).Scan(&expires, &hardExpires); err != nil {
			return err
		}
		now := c.store.now()
		if !expires.After(now) || (hardExpires.Valid && !hardExpires.Time.After(now)) {
			return ErrNotFound
		}
	}
	if err := c.lockAttachmentQuotaTx(ctx, tx, cs.TenantID); err != nil {
		return err
	}
	if _, err := c.directoryQuotaTx(ctx, tx, cs.TenantID, AttachmentQuotaLimits{}); err != nil {
		return err
	}
	if err := c.callLeaseTx(ctx, tx, cs); err != nil {
		return err
	}
	if err := c.callServerOpenTx(ctx, tx, cs); err != nil {
		return err
	}
	if cs.Mode == CallModeSFULiveKit {
		// With several call servers, only rooms this call's own server still has to end matter.
		q, args := `SELECT COUNT(*) FROM pending_call_evictions p WHERE p.tenant_id=?`, []any{cs.TenantID}
		if cs.SFUServer != "" {
			q, args = q+` AND p.sfu_server=? AND NOT `+callRoomGoneSQL, append(args, cs.SFUServer)
		}
		var pending int
		if err := tx.QueryRowContext(ctx, c.store.rebind(q), args...).Scan(&pending); err != nil {
			return err
		}
		if pending != 0 {
			return ErrCallCleanupPending
		}
	}
	if before != nil {
		if err := before(tx); err != nil {
			if errors.Is(err, ErrRingEnded) {
				if cerr := tx.Commit(); cerr != nil {
					return cerr
				}
			}
			return err
		}
	}
	if create {
		if err := c.insertCallSession(ctx, tx, cs); err != nil {
			return err
		}
	}
	membership := `AND EXISTS(SELECT 1 FROM room_members m WHERE m.tenant_id=call_sessions.tenant_id AND m.room_id=call_sessions.room_id AND m.user_id=?)`
	args := []any{userID, peerID, seat.SessionHash, cs.ID, cs.TenantID, cs.RoomID, cs.Epoch, userID}
	if guest {
		membership = ""
		args = args[:7]
	}
	res, err = tx.ExecContext(ctx, c.store.rebind(`INSERT INTO call_seats(room_id,tenant_id,user_id,peer_id,session_hash,livekit_room,sfu_server,sfu_generation,media_epoch,call_id)
 SELECT room_id,tenant_id,?,?,?,CASE WHEN mode='sfu_livekit' THEN COALESCE(livekit_room,'') ELSE '' END,sfu_server,sfu_generation,epoch,id FROM call_sessions WHERE id=? AND tenant_id=? AND room_id=? AND ended_at IS NULL AND epoch=? `+membership+`
 ON CONFLICT(room_id,user_id) DO UPDATE SET peer_id=excluded.peer_id,session_hash=excluded.session_hash,livekit_room=excluded.livekit_room,sfu_server=excluded.sfu_server,sfu_generation=excluded.sfu_generation,media_epoch=excluded.media_epoch,call_id=excluded.call_id
 WHERE call_seats.peer_id=excluded.peer_id AND call_seats.session_hash=excluded.session_hash AND call_seats.call_id=excluded.call_id AND call_seats.media_epoch<=excluded.media_epoch`), args...)
	if err != nil {
		return err
	}
	if n, err := res.RowsAffected(); err != nil {
		return err
	} else if n != 1 {
		return ErrCallStateStale
	}
	if !guest {
		if err := c.store.endCallRingsTx(ctx, tx, RingAnswered, `call_generation = ? AND target_user_id = ?`, cs.ID, userID); err != nil {
			return err
		}
	}
	if after != nil {
		if err := after(tx); err != nil {
			return err
		}
	}
	return tx.Commit()
}

// queueCallSeatsTx retains cleanup before the seat/account/room can disappear. where is a
// fixed internal SQL predicate, never wire data. Empty SFU rooms need no external cleanup.
func queueCallSeatsTx(ctx context.Context, st *SQLStore, tx *sql.Tx, where string, args ...any) error {
	// DELETE RETURNING is the target snapshot. Re-evaluating a clock/status predicate in
	// separate SELECT/DELETE statements could discard a newly expired seat without cleanup.
	rows, err := tx.QueryContext(ctx, st.rebind(`DELETE FROM call_seats WHERE `+where+` RETURNING tenant_id,room_id,call_id,user_id,peer_id,livekit_room,sfu_server,sfu_generation`), args...)
	if err != nil {
		return err
	}
	type removed struct {
		tenant, room, call, user, peer, media, server string
		generation                                    int64
	}
	var seats []removed
	for rows.Next() {
		var p removed
		if err := rows.Scan(&p.tenant, &p.room, &p.call, &p.user, &p.peer, &p.media, &p.server, &p.generation); err != nil {
			rows.Close()
			return err
		}
		seats = append(seats, p)
	}
	if err := errors.Join(rows.Err(), rows.Close()); err != nil {
		return err
	}
	sort.Slice(seats, func(i, j int) bool { return seats[i].call < seats[j].call })
	lastCall := ""
	for _, p := range seats {
		if p.media != "" {
			if _, err := tx.ExecContext(ctx, st.rebind(`INSERT INTO pending_call_evictions(tenant_id,livekit_room,peer_id,user_id,sfu_server,sfu_generation)
 VALUES(?,?,?,?,?,?) ON CONFLICT DO NOTHING`), p.tenant, p.media, p.peer, p.user, p.server, p.generation); err != nil {
				return err
			}
		}
		if p.call == lastCall {
			continue
		}
		lastCall = p.call
		if _, err := tx.ExecContext(ctx, st.rebind(`UPDATE call_sessions SET epoch=epoch+1,livekit_room='ky_' || id || '_e' || CAST(epoch+1 AS TEXT)
 WHERE id=? AND tenant_id=? AND room_id=? AND ended_at IS NULL AND mode='sfu_livekit' AND livekit_room IS NOT NULL AND livekit_room<>''
 AND EXISTS(SELECT 1 FROM tenants WHERE id=? AND status<>'deleted')`), p.call, p.tenant, p.room, p.tenant); err != nil {
			return err
		}
	}
	return nil
}

func (c *chatStore) QueueCallSeatRemoval(ctx context.Context, roomID, userID string) error {
	tx, err := c.store.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	if err := queueCallSeatsTx(ctx, c.store, tx, `call_seats.room_id=? AND call_seats.user_id=?`, roomID, userID); err != nil {
		return err
	}
	return tx.Commit()
}

func (c *chatStore) QueueCallRoomRemoval(ctx context.Context, tenantID, livekitRoom string) error {
	_, err := c.store.db.ExecContext(ctx, c.store.rebind(`INSERT INTO pending_call_evictions(tenant_id,livekit_room,peer_id,user_id,sfu_server,sfu_generation)
 SELECT DISTINCT c.tenant_id,c.livekit_room,'','',c.sfu_server,c.sfu_generation FROM call_sessions c JOIN tenants t ON t.id=c.tenant_id
 WHERE c.tenant_id=? AND c.livekit_room=? AND t.purged_at IS NULL ON CONFLICT DO NOTHING`), tenantID, livekitRoom)
	return err
}

func (c *chatStore) QueueCallEviction(ctx context.Context, e CallEviction) error {
	if e.LiveKitRoom == "" {
		return nil
	}
	tenantID := normalizeTenant(e.TenantID)
	_, err := c.store.db.ExecContext(ctx, c.store.rebind(`INSERT INTO pending_call_evictions(tenant_id,livekit_room,peer_id,user_id)
 VALUES(?,?,?,?) ON CONFLICT DO NOTHING`), tenantID, e.LiveKitRoom, e.PeerID, e.UserID)
	return err
}

// RetireStaleCallMedia fences external media setup. A LiveKit room name embeds the call
// epoch, and every seat removal (the guest switch turning off included) bumps that epoch
// in its own transaction, so a room is live only while its call is open at that epoch and,
// when seat.UserID is set, that exact seat survives (a guest seat also needs the switch on).
// A room that fails this is queued for deletion even though CreateRoom may just have
// recreated it, and the caller must not issue a token for it. opened says that CreateRoom
// answered: its call server then had the room just now, so only a fence after this one counts the
// room as gone, whatever generation the call is of. It returns the queued retirement, nil for a
// live room.
func (c *chatStore) RetireStaleCallMedia(ctx context.Context, cs *CallSession, seat CallSeat, opened bool) (*CallEviction, error) {
	if cs.LiveKitRoom == "" {
		return nil, nil
	}
	tx, err := c.store.db.BeginTx(ctx, nil)
	if err != nil {
		return nil, err
	}
	defer tx.Rollback()
	q := `SELECT COUNT(*) FROM call_sessions cs WHERE cs.id=? AND cs.tenant_id=? AND cs.room_id=? AND cs.ended_at IS NULL AND cs.epoch=? AND cs.livekit_room=? AND cs.sfu_server=? AND cs.sfu_generation=?
 AND (cs.sfu_server='' OR EXISTS(SELECT 1 FROM call_server_state o WHERE o.state='open' AND o.server=cs.sfu_server AND o.generation=cs.sfu_generation))`
	args := []any{cs.ID, cs.TenantID, cs.RoomID, cs.Epoch, cs.LiveKitRoom, cs.SFUServer, cs.SFUGeneration}
	if seat.UserID != "" {
		q += ` AND EXISTS(SELECT 1 FROM call_seats s WHERE s.call_id=cs.id AND s.user_id=? AND s.peer_id=? AND s.session_hash=? AND s.media_epoch=?)`
		args = append(args, seat.UserID, seat.PeerID, seat.SessionHash, cs.Epoch)
		if seat.Guest {
			q += ` AND EXISTS(SELECT 1 FROM tenants t WHERE t.id=cs.tenant_id AND t.allow_meeting_guests=1)`
		}
	}
	var live int
	if err := tx.QueryRowContext(ctx, c.store.rebind(q), args...).Scan(&live); err != nil {
		return nil, err
	}
	if live != 0 {
		return nil, nil
	}
	e := &CallEviction{TenantID: cs.TenantID, LiveKitRoom: cs.LiveKitRoom, Server: cs.SFUServer, Generation: cs.SFUGeneration}
	if opened && cs.SFUServer != "" {
		if err := tx.QueryRowContext(ctx, `SELECT generation FROM call_server_state WHERE id=1`).Scan(&e.Generation); err != nil {
			return nil, err
		}
	}
	if _, err := tx.ExecContext(ctx, c.store.rebind(`INSERT INTO pending_call_evictions(tenant_id,livekit_room,peer_id,user_id,sfu_server,sfu_generation)
 VALUES(?,?,'','',?,?)
 ON CONFLICT(tenant_id,livekit_room,peer_id) DO UPDATE SET sfu_server=excluded.sfu_server,sfu_generation=excluded.sfu_generation
 WHERE pending_call_evictions.sfu_generation<excluded.sfu_generation`), e.TenantID, e.LiveKitRoom, e.Server, e.Generation); err != nil {
		return nil, err
	}
	return e, tx.Commit()
}

func (c *chatStore) PendingCallEvictions(ctx context.Context, tenantID, userID string, limit int) ([]CallEviction, error) {
	where, args := pendingCallEvictionsScope(tenantID, userID)
	return c.pendingCallEvictions(ctx, where, args, limit)
}

// pendingCallEvictionsScope is the condition on pending_call_evictions p for the work of
// tenantID and userID ("" for any): never block rows (call_removal.go), which go with their
// room's retirement.
func pendingCallEvictionsScope(tenantID, userID string) (string, []any) {
	where := `NOT p.` + callRemovalMarkerSQL
	var args []any
	if tenantID != "" {
		where += ` AND p.tenant_id=?`
		args = append(args, tenantID)
	}
	if userID != "" {
		where += ` AND (p.user_id=? OR p.user_id IN(SELECT a.user_id FROM user_erasure_actors a WHERE a.tenant_id=p.tenant_id AND a.owner_user_id=?))`
		args = append(args, userID, userID)
	}
	return where, args
}

// pendingCallEvictions lists up to limit (at most 200) rows matching where, in random order; with
// several call servers, first the rooms known to be gone and those of the open one, so that a server
// that takes nobody and may not answer holds up no other.
func (c *chatStore) pendingCallEvictions(ctx context.Context, where string, args []any, limit int) ([]CallEviction, error) {
	if limit < 1 || limit > 200 {
		limit = 200
	}
	rows, err := c.store.db.QueryContext(ctx, c.store.rebind(`SELECT p.tenant_id,p.livekit_room,p.peer_id,p.user_id,`+callServerSQL+`,p.sfu_generation,CASE WHEN `+callRoomGoneSQL+` THEN 1 ELSE 0 END FROM pending_call_evictions p WHERE `+where+`
 ORDER BY CASE WHEN `+callRoomGoneSQL+` OR EXISTS(SELECT 1 FROM call_server_state o WHERE o.state='open' AND o.server=p.sfu_server) THEN 0 ELSE 1 END,random() LIMIT ?`), append(args, limit)...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []CallEviction
	for rows.Next() {
		var e CallEviction
		if err := rows.Scan(&e.TenantID, &e.LiveKitRoom, &e.PeerID, &e.UserID, &e.Server, &e.Generation, &e.Gone); err != nil {
			return nil, err
		}
		out = append(out, e)
	}
	return out, rows.Err()
}

// ClearCallEviction removes a completed eviction. Clearing a room retirement (no PeerID) also
// clears, in the same transaction, the removal blocks waiting on that room and its record of
// token holders (call_removal.go): the room is confirmed deleted. A retirement queued again
// meanwhile, for a room opened in a later generation than e's, stays with all of these.
func (c *chatStore) ClearCallEviction(ctx context.Context, e CallEviction) error {
	tenantID := normalizeTenant(e.TenantID)
	if e.PeerID != "" {
		q := `DELETE FROM pending_call_evictions WHERE tenant_id=? AND livekit_room=? AND peer_id=? AND sfu_generation<=?`
		if _, err := c.store.db.ExecContext(ctx, c.store.rebind(q), tenantID, e.LiveKitRoom, e.PeerID, e.Generation); err != nil {
			return err
		}
		return c.ClearPendingBlobDeletes(ctx, nil)
	}
	tx, err := c.store.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback() }()
	if _, err := tx.ExecContext(ctx, c.store.rebind(`DELETE FROM pending_call_evictions WHERE tenant_id=? AND livekit_room=? AND peer_id='' AND sfu_generation<=?`), tenantID, e.LiveKitRoom, e.Generation); err != nil {
		return err
	}
	var later bool
	if err := tx.QueryRowContext(ctx, c.store.rebind(`SELECT EXISTS(SELECT 1 FROM pending_call_evictions WHERE tenant_id=? AND livekit_room=? AND peer_id='')`), tenantID, e.LiveKitRoom).Scan(&later); err != nil || later {
		return err
	}
	if _, err := tx.ExecContext(ctx, c.store.rebind(`DELETE FROM pending_call_evictions WHERE tenant_id=? AND livekit_room=? AND `+callRemovalMarkerSQL), tenantID, e.LiveKitRoom); err != nil {
		return err
	}
	if _, err := tx.ExecContext(ctx, c.store.rebind(`DELETE FROM call_issued_rooms WHERE tenant_id=? AND livekit_room=?`), tenantID, e.LiveKitRoom); err != nil {
		return err
	}
	if err := tx.Commit(); err != nil {
		return err
	}
	return c.ClearPendingBlobDeletes(ctx, nil)
}

func (c *chatStore) EndOwnedCallSession(ctx context.Context, cs *CallSession, endedAt int64) error {
	tx, err := c.store.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	if err := c.callLeaseTx(ctx, tx, cs); err != nil {
		return err
	}
	if err := queueCallSeatsTx(ctx, c.store, tx, `call_seats.call_id=? AND call_seats.tenant_id=? AND call_seats.room_id=?`, cs.ID, cs.TenantID, cs.RoomID); err != nil {
		return err
	}
	if endedAt == 0 {
		endedAt = nowMilli()
	}
	if err := oneRow(tx.ExecContext(ctx, c.store.rebind(`UPDATE call_sessions SET ended_at=COALESCE(ended_at,?),direct_counted=0 WHERE tenant_id=? AND room_id=? AND id=?`), endedAt, cs.TenantID, cs.RoomID, cs.ID)); err != nil {
		return err
	}
	if err := c.store.endCallRingsTx(ctx, tx, RingCancelled, `call_generation = ?`, cs.ID); err != nil {
		return err
	}
	return tx.Commit()
}

// The empty owner keeps the original single-mode write path exactly as before.
func (c *chatStore) withCallLease(ctx context.Context, cs *CallSession, write func(execQuerier) error) error {
	if cs.OwnerID == "" {
		return write(c.store.db)
	}
	tx, err := c.store.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	if err := c.shareCallServerTx(ctx, tx, cs); err != nil {
		return err
	}
	if err := c.lockAttachmentQuotaTx(ctx, tx, cs.TenantID); err != nil {
		return err
	}
	if _, err := c.directoryQuotaTx(ctx, tx, cs.TenantID, AttachmentQuotaLimits{}); err != nil {
		return err
	}
	if err := c.callLeaseTx(ctx, tx, cs); err != nil {
		return err
	}
	if err := c.callServerOpenTx(ctx, tx, cs); err != nil {
		return err
	}
	if err := write(tx); err != nil {
		return err
	}
	return tx.Commit()
}

// PruneCallSeats catches a notification missed while an owner was down. Polling/connected
// guests keep seen_at fresh; only a definite primary database answer queues their removal.
func (c *chatStore) PruneCallSeats(ctx context.Context, guestLive time.Duration) error {
	tx, err := c.store.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	where := `NOT EXISTS(SELECT 1 FROM call_room_owners o WHERE o.room_id=call_seats.room_id AND o.tenant_id=call_seats.tenant_id AND o.expires_at>` + c.store.dbNowMillis() + `)
 OR NOT EXISTS(SELECT 1 FROM tenants WHERE id=call_seats.tenant_id AND status='active' AND ` + directoryReadySQL + ` AND NOT EXISTS(SELECT 1 FROM tenant_pending_revocations p WHERE p.tenant_id=tenants.id))
 OR (NOT EXISTS(SELECT 1 FROM users u JOIN room_members m ON m.user_id=u.id
 WHERE u.id=call_seats.user_id AND u.org_id=call_seats.tenant_id AND u.status='active' AND u.role<>'bot' AND m.tenant_id=call_seats.tenant_id AND m.room_id=call_seats.room_id)
 AND NOT EXISTS(SELECT 1 FROM meeting_guest_sessions g WHERE g.guest_id=call_seats.user_id AND g.tenant_id=call_seats.tenant_id AND g.room_id=call_seats.room_id AND g.status='admitted'
 AND ` + c.store.liveGuestInviteSQL("g") + ` AND g.expires_at>` + c.store.dbNowMillis() + ` AND g.seen_at>` + c.store.dbNowMillis() + `-?))`
	// Parenthesize the disjunction before the queue helper appends its SFU predicate.
	if err := queueCallSeatsTx(ctx, c.store, tx, `(`+where+`)`, guestLive.Milliseconds()); err != nil {
		return err
	}
	return tx.Commit()
}

func (c *chatStore) QueueTenantCallSeatRemoval(ctx context.Context, tenantID string) error {
	tx, err := c.store.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	if err := queueCallSeatsTx(ctx, c.store, tx, `call_seats.tenant_id=?`, tenantID); err != nil {
		return err
	}
	return tx.Commit()
}
