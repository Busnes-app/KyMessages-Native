package store

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"strings"
	"time"
)

// Single-mode rooms and their queued retirements name the LiveKit server they are on
// (migration 86), so a retirement is confirmed only by that server: a server switched off, or
// replaced by another URL, leaves its rooms queued instead of letting another server's 404 clear
// them. A room an older version recorded names no server. Nobody knows where it is, so a "not
// found" from the configured server proves nothing for it, however often it is repeated: it
// stays queued, with its removal blocks, until the configured server confirms its deletion or an
// operator drops it (ForgetCallRooms with Unrecorded). Each "not found" defers its next try by a
// pause that doubles, so it costs one request per room per pause and blocks nothing else.

// Unrecorded rooms are retried after unrecordedRetryMin, doubling with each "not found" up to
// unrecordedRetryMax.
const (
	unrecordedRetryMin = time.Minute
	unrecordedRetryMax = 24 * time.Hour
)

// roomServerSQL is the server the room of row alias (a pending_call_evictions or
// call_issued_rooms row) is on: the one any of its queued or recorded rows names, else empty.
func roomServerSQL(alias string) string {
	q := `COALESCE((SELECT MAX(q.sfu_server) FROM pending_call_evictions q WHERE q.tenant_id=` + alias + `.tenant_id AND q.livekit_room=` + alias + `.livekit_room),'')`
	i := `COALESCE((SELECT MAX(i.sfu_server) FROM call_issued_rooms i WHERE i.tenant_id=` + alias + `.tenant_id AND i.livekit_room=` + alias + `.livekit_room),'')`
	return `(CASE WHEN ` + q + `>=` + i + ` THEN ` + q + ` ELSE ` + i + ` END)`
}

// callServerSQL is roomServerSQL of the pending_call_evictions row p.
var callServerSQL = roomServerSQL("p")

// CallEvictionQueue is the single-mode drain's view of the queue with one LiveKit server
// configured (PendingCallEvictionsOn).
type CallEvictionQueue struct {
	// Work is what the configured server may retire now: its own rooms, and rooms whose server
	// nobody knows that are due for another try.
	Work []CallEviction
	// Other counts the rows in scope on another server (every recorded server when none is
	// configured): only that server can retire them.
	Other int
	// Unrecorded counts the rows in scope whose server nobody knows that wait: deferred after a
	// "not found", or every one when no server is configured.
	Unrecorded int
}

// Held is every row in scope that waits.
func (q CallEvictionQueue) Held() int { return q.Other + q.Unrecorded }

// PendingCallEvictionsOn is PendingCallEvictions for single mode with server configured (empty
// for none). With roomIDs it sees only the rows of those chat rooms' calls (callRoomsSQL).
func (c *chatStore) PendingCallEvictionsOn(ctx context.Context, server, tenantID, userID string, limit int, roomIDs ...string) (CallEvictionQueue, error) {
	var q CallEvictionQueue
	where, args := pendingCallEvictionsScope(tenantID, userID)
	if len(roomIDs) > 0 {
		rooms, roomArgs := callRoomsSQL(roomIDs)
		where += ` AND ` + rooms
		args = append(args, roomArgs...)
	}
	now := c.store.dbNowMillis()
	if server != "" {
		var err error
		q.Work, err = c.pendingCallEvictions(ctx, where+` AND (`+callServerSQL+`=? OR (`+callServerSQL+`='' AND p.retry_at<=`+now+`))`, append(args, server), limit)
		if err != nil {
			return q, err
		}
	}
	err := c.store.db.QueryRowContext(ctx, c.store.rebind(`SELECT
 COALESCE(SUM(CASE WHEN `+callServerSQL+` NOT IN ('', ?) THEN 1 ELSE 0 END), 0),
 COALESCE(SUM(CASE WHEN `+callServerSQL+`='' AND (?='' OR p.retry_at>`+now+`) THEN 1 ELSE 0 END), 0)
 FROM pending_call_evictions p WHERE `+where), append([]any{server, server}, args...)...).Scan(&q.Other, &q.Unrecorded)
	return q, err
}

// callRoomsSQL matches a pending_call_evictions row p whose LiveKit room belongs to a call of
// one of roomIDs: a room recorded for it, or one named for one of its call sessions (ky_<call>,
// or ky_<call>_e<epoch>, which covers every epoch).
func callRoomsSQL(roomIDs []string) (string, []any) {
	in := `?` + strings.Repeat(`,?`, len(roomIDs)-1)
	args := make([]any, 0, 2*len(roomIDs))
	for _, id := range roomIDs {
		args = append(args, id)
	}
	for _, id := range roomIDs {
		args = append(args, id)
	}
	return `(EXISTS(SELECT 1 FROM call_issued_rooms i WHERE i.tenant_id=p.tenant_id AND i.livekit_room=p.livekit_room AND i.room_id IN (` + in + `))
 OR EXISTS(SELECT 1 FROM call_sessions cs WHERE cs.tenant_id=p.tenant_id AND cs.room_id IN (` + in + `)
 AND (p.livekit_room='ky_'||cs.id OR substr(p.livekit_room,1,length(cs.id)+5)='ky_'||cs.id||'_e')))`, args
}

// DeferUnrecordedCallRoom notes that the configured server answered "not found" for e, a queued
// row whose room's server nobody knows: that proves nothing (the room may be on another
// server), so the row stays and its next try waits a pause that doubles with each such answer.
func (c *chatStore) DeferUnrecordedCallRoom(ctx context.Context, e CallEviction) error {
	tenantID := normalizeTenant(e.TenantID)
	var retries int
	err := c.store.db.QueryRowContext(ctx, c.store.rebind(`SELECT retries FROM pending_call_evictions WHERE tenant_id=? AND livekit_room=? AND peer_id=?`), tenantID, e.LiveKitRoom, e.PeerID).Scan(&retries)
	if errors.Is(err, sql.ErrNoRows) {
		return nil // cleared meanwhile
	}
	if err != nil {
		return err
	}
	pause := unrecordedRetryMax
	if retries < 20 && unrecordedRetryMin<<retries < unrecordedRetryMax {
		pause = unrecordedRetryMin << retries
	}
	_, err = c.store.db.ExecContext(ctx, c.store.rebind(`UPDATE pending_call_evictions SET retries=retries+1, retry_at=`+c.store.dbNowMillis()+`+? WHERE tenant_id=? AND livekit_room=? AND peer_id=? AND retries=?`),
		pause.Milliseconds(), tenantID, e.LiveKitRoom, e.PeerID, retries)
	return err
}

// CallServerSettingKey is the server_settings key under which each single-mode start records
// the LiveKit server it retires rooms on (rtc.ServerID; empty without LiveKit).
const CallServerSettingKey = "calls.sfu_server"

// CallRoomSet names the rooms ForgetCallRooms drops: those on Server, or, with Unrecorded,
// those whose server nobody knows (recorded by an older version). Exactly one of the two.
type CallRoomSet struct {
	Server     string
	Unrecorded bool
}

// LeaseHold is a job lease the caller holds; ForgetCallRooms renews it as its transaction's
// first statement and gives up when it is no longer held.
type LeaseHold struct {
	Name, Holder string
	TTL          time.Duration
}

// ErrLeaseLost reports a lease that was no longer held when a transaction depending on it began.
var ErrLeaseLost = errors.New("store: lease no longer held")

// CallServerRecords is what ForgetCallRooms drops: the queued and recorded rooms, and the people
// recorded or blocked on them.
type CallServerRecords struct{ Rooms, People int }

// ForgetCallRooms drops, in one transaction, every queued retirement, block and token record of
// the rooms in set, with an audit record (action call.server_forgotten): an operator's statement
// that the server they are on is shut down for good (with Unrecorded: every server the install
// used other than the configured one), so no token for them can still be used. The transaction
// first renews lease and stops if it is no longer held, so no instance can have started since
// the caller checked. Without apply it only counts, and changes nothing.
func (c *chatStore) ForgetCallRooms(ctx context.Context, set CallRoomSet, lease LeaseHold, actor string, apply bool) (CallServerRecords, error) {
	var n CallServerRecords
	if (set.Server == "") == !set.Unrecorded {
		return n, ErrInvalidInput
	}
	tx, err := c.store.db.BeginTx(ctx, nil)
	if err != nil {
		return n, err
	}
	defer func() { _ = tx.Rollback() }()
	now := c.store.dbNowMillis()
	res, err := tx.ExecContext(ctx, c.store.rebind(`UPDATE job_leases SET expires_at=`+now+`+? WHERE name=? AND holder=? AND expires_at>=`+now), lease.TTL.Milliseconds(), lease.Name, lease.Holder)
	if err != nil {
		return n, err
	}
	if rows, err := res.RowsAffected(); err != nil || rows != 1 {
		return n, errors.Join(err, ErrLeaseLost)
	}
	// Every row takes its room's server first, so each statement below reads only its own row
	// (rolled back without apply). Filling in only empty ones, row by row, gives every order the
	// same result.
	for _, q := range []string{
		`UPDATE pending_call_evictions SET sfu_server=` + roomServerSQL("pending_call_evictions") + ` WHERE sfu_server=''`,
		`UPDATE call_issued_rooms SET sfu_server=` + roomServerSQL("call_issued_rooms") + ` WHERE sfu_server=''`,
	} {
		if _, err := tx.ExecContext(ctx, q); err != nil {
			return n, err
		}
	}
	server := set.Server // "" with Unrecorded
	if err := tx.QueryRowContext(ctx, c.store.rebind(`SELECT COUNT(*) FROM (
 SELECT tenant_id,livekit_room FROM call_issued_rooms WHERE sfu_server=?
 UNION SELECT tenant_id,livekit_room FROM pending_call_evictions WHERE sfu_server=?) r`), server, server).Scan(&n.Rooms); err != nil {
		return n, err
	}
	if err := tx.QueryRowContext(ctx, c.store.rebind(`SELECT COUNT(*) FROM (
 SELECT user_id FROM call_issued_rooms WHERE sfu_server=?
 UNION SELECT user_id FROM pending_call_evictions WHERE sfu_server=? AND user_id<>'') x`), server, server).Scan(&n.People); err != nil {
		return n, err
	}
	if !apply || n.Rooms == 0 {
		return n, nil
	}
	for _, q := range []string{`DELETE FROM pending_call_evictions WHERE sfu_server=?`, `DELETE FROM call_issued_rooms WHERE sfu_server=?`} {
		if _, err := tx.ExecContext(ctx, c.store.rebind(q), server); err != nil {
			return n, err
		}
	}
	resource := set.Server
	if set.Unrecorded {
		resource = "unrecorded"
	}
	if _, err := tx.ExecContext(ctx, c.store.rebind(`INSERT INTO audit_records(user_id,action,resource,details,ip_address,created_at) VALUES(?,?,?,?,?,?)`),
		actor, "call.server_forgotten", resource, fmt.Sprintf("rooms=%d people=%d", n.Rooms, n.People), "", time.Now().UTC()); err != nil {
		return n, err
	}
	if err := tx.Commit(); err != nil {
		return n, err
	}
	return n, c.ClearPendingBlobDeletes(ctx, nil)
}
