package store

import (
	"context"
	"crypto/rand"
	"database/sql"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"strings"
	"time"

	"github.com/Busnes-app/ky_server_base/internal/crypto"
)

// Push ringing (spec 2026-12-11 §4.3-§4.6). One call_rings row per rung device (session)
// and one push_wakes outbox row per wake. Every state change is a compare-and-set on
// call_rings.state, so whichever transaction commits first wins; final states are never
// rewritten.

const (
	RingPending   = "pending"
	RingRinging   = "ringing"
	RingAnswered  = "answered"
	RingDeclined  = "declined"
	RingCancelled = "cancelled"
	RingExpired   = "expired"

	WakeKindRing    = "ring"
	WakeKindRingEnd = "ring_end"
)

const (
	wakeSealLabel     = "kymessages/push_wakes.wake/v1"
	snapshotSealLabel = "kymessages/push_wakes.target_snapshot/v1"

	ringTTL         = 45_000     // ms a ring rings
	ringEndTTL      = 60_000     // ms an end wake may be sent, and a final ring claimed
	wakeLeaseTTL    = 15_000     // ms a worker holds a wake
	wakeRetention   = 600_000    // wakes go 10 min after expires_at
	ringRetention   = 86_400_000 // final rings go 24 h after ended_at
	ringRoomMax     = 25         // larger rooms never ring
	ringDevicesMax  = 5          // newest live targets per target user
	ringDeclineHold = 2 * time.Minute
)

// §4.5 limits (an hour unless noted). Counters live in attempt_counters on both engines.
const (
	ringCallerStarts   = 30
	ringCallerTarget   = 6
	ringTargetTotal    = 20
	ringTargetCallers  = 8
	ringTargetRepeats  = 10
	ringOrgWakes       = 1000
	ringOrgCallerWakes = 100
	ringOrgReserve     = 200
	ringOrgLightCaller = 20
)

const openRingSQL = `state IN ('pending','ringing')`

var (
	// ErrRingEnded: a calls/join with ring_id whose ring or generation is over (409 ring_ended).
	ErrRingEnded = errors.New("ring ended")
	// ErrWakeLeaseLost: another worker holds the wake, or it was sent or dropped.
	ErrWakeLeaseLost = errors.New("wake lease lost")
	// ErrWakeDropped: the send guard refused; the wake was dropped unsent.
	ErrWakeDropped = errors.New("wake dropped")
)

// userOrgActiveSQL holds for users row u whose org serves (multi mode); org-less single-mode
// accounts always pass, as the session middleware's orgRefusal does.
var userOrgActiveSQL = `(u.org_id = '' OR EXISTS (SELECT 1 FROM tenants t WHERE t.id = u.org_id AND t.status = 'active' AND ` +
	directoryReady("t") + ` AND NOT EXISTS (SELECT 1 FROM tenant_pending_revocations p WHERE p.tenant_id = t.id)))`

// ringRoleSQL is who may call or be rung: the accounts that can hold a seat. Single mode
// (seats set) seats users and admins; multi mode (nil seats: routed calls) seats only
// role=user, as calls/join and PutCallSeat admit, so it never rings an account that
// could not answer.
func ringRoleSQL(seats RingSeats) string {
	if seats == nil {
		return `u.role = 'user'`
	}
	return `u.role IN ('user', 'admin')`
}

const userTenantSQL = `CASE WHEN u.org_id = '' THEN '` + DefaultTenantID + `' ELSE u.org_id END`

// RingSeats answers whether userID (with sessionHash, or any session when "") holds a seat
// in callID. Multi mode passes nil: the guards then read call_seats in their transaction.
// Single mode keeps peers in memory only and passes the CallManager's facts; it also ends
// rings itself on caller leave, target join and call end (CancelCallRings, RingTargetJoined).
// A nil in single mode sees no seats, so it fails closed.
type RingSeats func(callID, userID, sessionHash string) bool

// WakePayload is the whole push body: exactly {"w":"<wake id>"}.
func WakePayload(w string) []byte { return []byte(`{"w":"` + w + `"}`) }

func wakeAAD(column, id string) []byte { return []byte("push_wakes\x00" + column + "\x00" + id) }

func randomBytes(n int) []byte {
	b := make([]byte, n)
	_, _ = rand.Read(b)
	return b
}

// newRingID is an opaque 128-bit id; wake ids are 32 bytes base64url (43 characters).
func newRingID() string { return hex.EncodeToString(randomBytes(16)) }
func newWake() string   { return base64.RawURLEncoding.EncodeToString(randomBytes(32)) }

// hashWake is wake_hash: claims look a wake up by it; the raw id is only ever sealed.
func hashWake(w string) string { return crypto.SHA256Hex([]byte(w)) }

// liveCrossOrgContact stands in for #112's LiveCrossOrgContact, which does not exist yet:
// a ring whose caller or target org differs from the room's fails closed everywhere.
func liveCrossOrgContact(r *ringRow) bool {
	return r.callerTenant == r.roomTenant && r.targetTenant == r.roomTenant
}

type ringRow struct {
	id, roomID, gen, state                 string
	roomTenant, callerTenant, targetTenant string
	caller, target, session                string // session: the target session's hash
	video                                  bool
	expiresAt                              int64
	sentAt, endedAt                        sql.NullInt64
}

func (r *ringRow) open() bool { return r.state == RingPending || r.state == RingRinging }

// lockRingTx locks one ring (the SQLite writer, a PostgreSQL row lock) and reads it.
// match is an extra fixed predicate; no row is ErrNotFound.
func (s *SQLStore) lockRingTx(ctx context.Context, tx *sql.Tx, match string, args ...any) (*ringRow, error) {
	if err := oneRow(tx.ExecContext(ctx, s.rebind(`UPDATE call_rings SET state = state WHERE `+match), args...)); err != nil {
		return nil, err
	}
	var r ringRow
	var video int
	err := tx.QueryRowContext(ctx, s.rebind(`SELECT id, room_tenant_id, caller_tenant_id, target_tenant_id, room_id, call_generation,
		caller_user_id, target_user_id, target_session_token_hash, video, state, expires_at, sent_at, ended_at
		FROM call_rings WHERE `+match), args...).Scan(&r.id, &r.roomTenant, &r.callerTenant, &r.targetTenant, &r.roomID,
		&r.gen, &r.caller, &r.target, &r.session, &video, &r.state, &r.expiresAt, &r.sentAt, &r.endedAt)
	r.video = video != 0
	return &r, err
}

// lockRingGroupTx is lockRingTx for a writer that may end the target's other rings of the
// call too (decline, answer): on PostgreSQL it first locks all of them in id order, as
// endRingsTx does, so two devices of one user acting at once queue instead of deadlocking.
// A ring's generation and target never change, so the unlocked read is safe.
func (s *SQLStore) lockRingGroupTx(ctx context.Context, tx *sql.Tx, match string, args ...any) (*ringRow, error) {
	if s.driver == "postgres" {
		var gen, target string
		err := tx.QueryRowContext(ctx, s.rebind(`SELECT call_generation, target_user_id FROM call_rings WHERE `+match), args...).Scan(&gen, &target)
		if errors.Is(err, sql.ErrNoRows) {
			return nil, ErrNotFound
		}
		if err != nil {
			return nil, err
		}
		if err := s.lockRingIDsTx(ctx, tx, `call_generation = ? AND target_user_id = ?`, gen, target); err != nil {
			return nil, err
		}
	}
	return s.lockRingTx(ctx, tx, match, args...)
}

// lockRingIDsTx locks the rings matching where in id order (PostgreSQL; SQLite has one writer).
func (s *SQLStore) lockRingIDsTx(ctx context.Context, tx *sql.Tx, where string, args ...any) error {
	if s.driver != "postgres" {
		return nil
	}
	rows, err := tx.QueryContext(ctx, s.rebind(`SELECT id FROM call_rings WHERE `+where+` ORDER BY id FOR UPDATE`), args...)
	if err != nil {
		return err
	}
	_, err = scanStrings(rows)
	return err
}

func (s *SQLStore) nowTx(ctx context.Context, q execQuerier) (int64, error) {
	var now int64
	err := q.QueryRowContext(ctx, `SELECT `+s.dbNowMillis()).Scan(&now)
	return now, err
}

func (s *SQLStore) existsTx(ctx context.Context, tx *sql.Tx, q string, args ...any) (bool, error) {
	var ok bool
	err := tx.QueryRowContext(ctx, s.rebind(`SELECT EXISTS(`+q+`)`), args...).Scan(&ok)
	return ok, err
}

func (s *SQLStore) seatedTx(ctx context.Context, tx *sql.Tx, seats RingSeats, callID, userID, sessionHash string) (bool, error) {
	if seats != nil {
		return seats(callID, userID, sessionHash), nil
	}
	q, args := `SELECT 1 FROM call_seats WHERE call_id = ? AND user_id = ?`, []any{callID, userID}
	if sessionHash != "" {
		q, args = q+` AND session_hash = ?`, append(args, sessionHash)
	}
	return s.existsTx(ctx, tx, q, args...)
}

// generationActiveTx: the call row exists, has not ended, its room is open, and no other
// open call of the room is as new (it is the room's active call).
func (s *SQLStore) generationActiveTx(ctx context.Context, tx *sql.Tx, r *ringRow) (bool, error) {
	return s.existsTx(ctx, tx, `SELECT 1 FROM call_sessions c JOIN rooms m ON m.id = c.room_id AND m.tenant_id = c.tenant_id
		WHERE c.id = ? AND c.tenant_id = ? AND c.room_id = ? AND c.ended_at IS NULL AND m.closed_at IS NULL
		AND NOT EXISTS (SELECT 1 FROM call_sessions n WHERE n.tenant_id = c.tenant_id AND n.room_id = c.room_id
			AND n.ended_at IS NULL AND n.id <> c.id AND n.started_at >= c.started_at)`, r.gen, r.roomTenant, r.roomID)
}

// targetMemberTx: still an active member of the room in its own org who can hold a seat
// (ringRoleSQL), not muted.
func (s *SQLStore) targetMemberTx(ctx context.Context, tx *sql.Tx, r *ringRow, seats RingSeats) (bool, error) {
	return s.existsTx(ctx, tx, `SELECT 1 FROM room_members m JOIN users u ON u.id = m.user_id
		WHERE m.tenant_id = ? AND m.room_id = ? AND m.user_id = ? AND m.notify_mode <> 'mute'
		AND u.status = 'active' AND `+ringRoleSQL(seats)+` AND NOT u.must_change_password AND `+userTenantSQL+` = ?`,
		r.roomTenant, r.roomID, r.target, r.targetTenant)
}

// sessionLiveTx runs the bearer middleware's acceptance: the row exists unexpired and
// untombstoned, and its user (and org, in multi mode) is active.
func (s *SQLStore) sessionLiveTx(ctx context.Context, tx *sql.Tx, sessionHash, userID string, now int64) (bool, error) {
	var expires time.Time
	err := tx.QueryRowContext(ctx, s.rebind(`SELECT s.expires_at FROM sessions s JOIN users u ON u.id = s.user_id
		WHERE s.token_hash = ? AND s.user_id = ? AND u.status = 'active' AND NOT u.must_change_password AND `+userOrgActiveSQL+`
		AND NOT EXISTS (SELECT 1 FROM session_revocations v WHERE v.token_hash = s.token_hash)`), sessionHash, userID).Scan(&expires)
	if errors.Is(err, sql.ErrNoRows) {
		return false, nil
	}
	return err == nil && expires.After(time.UnixMilli(now)), err
}

func hasRingCapability(caps string) bool {
	for _, c := range strings.FieldsFunc(caps, func(r rune) bool { return r == ',' || r == ' ' }) {
		if c == NativeCapabilityRing {
			return true
		}
	}
	return false
}

// liveTargetTx opens the session's ring.v1 target; nil when there is none or it won't open.
func (s *SQLStore) liveTargetTx(ctx context.Context, tx *sql.Tx, sessionHash string) (*NativePushTarget, error) {
	var t NativePushTarget
	var tokenSealed, authSealed string
	err := tx.QueryRowContext(ctx, s.rebind(`SELECT id, user_id, transport, token_sealed, p256dh, auth_sealed, capabilities, generation
		FROM native_push_targets WHERE session_token_hash = ?`), sessionHash).Scan(
		&t.ID, &t.UserID, &t.Transport, &tokenSealed, &t.P256DH, &authSealed, &t.Capabilities, &t.Generation)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	if t.Token, err = openValue(s.nativeToken, nativeAAD("token_sealed", t.ID), tokenSealed); err != nil {
		return nil, nil
	}
	if authSealed != "" {
		if t.Auth, err = openValue(s.nativeAuth, nativeAAD("auth_sealed", t.ID), authSealed); err != nil {
			return nil, nil
		}
	}
	t.SessionHash = sessionHash
	return &t, nil
}

// ringVerdict re-runs §4.3's active checks (not the session check) on an open ring: ""
// when it may ring, else the final state to give it.
func (s *SQLStore) ringVerdict(ctx context.Context, tx *sql.Tx, r *ringRow, seats RingSeats, now int64) (string, error) {
	if now >= r.expiresAt {
		return RingExpired, nil
	}
	if !liveCrossOrgContact(r) {
		return RingCancelled, nil
	}
	for _, check := range []func() (bool, error){
		func() (bool, error) { return s.generationActiveTx(ctx, tx, r) },
		func() (bool, error) { return s.seatedTx(ctx, tx, seats, r.gen, r.caller, "") },
		func() (bool, error) {
			joined, err := s.seatedTx(ctx, tx, seats, r.gen, r.target, "")
			return !joined, err
		},
		func() (bool, error) { return s.targetMemberTx(ctx, tx, r, seats) },
	} {
		if ok, err := check(); err != nil || !ok {
			return RingCancelled, err
		}
	}
	return "", nil
}

// ringEnd says how endRingsTx finalizes.
type ringEnd struct {
	state    string
	ends     bool            // queue a ring_end for each ring that was sent
	skip     string          // a ring that gets no end (the device answering)
	snapshot string          // plaintext delivery snapshot sealed into every end, or ""
	gens     map[string]bool // when set, collects the ended rings' call_generation
}

// endRingsTx moves every open ring matching where to e.state, drops their unsent ring wakes
// and queues ends for those already sent.
func (s *SQLStore) endRingsTx(ctx context.Context, tx *sql.Tx, now int64, e ringEnd, where string, args ...any) error {
	// Lock in id order first: every multi-ring writer does, so none waits in a cycle.
	if err := s.lockRingIDsTx(ctx, tx, openRingSQL+` AND (`+where+`)`, args...); err != nil {
		return err
	}
	rows, err := tx.QueryContext(ctx, s.rebind(`UPDATE call_rings SET state = ?, ended_at = ? WHERE `+openRingSQL+` AND (`+where+`)
		RETURNING id, target_session_token_hash, sent_at, call_generation`), append([]any{e.state, now}, args...)...)
	if err != nil {
		return err
	}
	type ended struct {
		id, session string
		sent        bool
	}
	var done []ended
	// An expiry outside the timer and the sweep (which collect gens) is recorded for the
	// next ExpireDueRings to report.
	var expired map[string]bool
	gens := e.gens
	if gens == nil && e.state == RingExpired && s.recordNoAnswer(tx, nil) {
		expired = map[string]bool{}
		gens = expired
	}
	for rows.Next() {
		var d ended
		var sent sql.NullInt64
		var gen string
		if err := rows.Scan(&d.id, &d.session, &sent, &gen); err != nil {
			_ = rows.Close()
			return err
		}
		d.sent = sent.Valid
		if gens != nil {
			gens[gen] = true
		}
		done = append(done, d)
	}
	if err := errors.Join(rows.Err(), rows.Close()); err != nil {
		return err
	}
	if len(expired) > 0 {
		found, err := s.noAnswerTx(ctx, tx, expired)
		if err != nil {
			return err
		}
		s.recordNoAnswer(tx, found)
	}
	for _, d := range done {
		if _, err := tx.ExecContext(ctx, s.rebind(`UPDATE push_wakes SET wake_sealed = NULL, target_snapshot_sealed = NULL
			WHERE ring_id = ? AND kind = 'ring' AND sent_at IS NULL`), d.id); err != nil {
			return err
		}
		if e.ends && d.sent && d.id != e.skip {
			if err := s.queueEndTx(ctx, tx, now, d.id, d.session, e.snapshot); err != nil {
				return err
			}
		}
	}
	return nil
}

// queueEndTx queues the one ring_end of a ring. Without a key nothing can be sealed and no
// ring could have been created, so there is nothing to end.
func (s *SQLStore) queueEndTx(ctx context.Context, tx *sql.Tx, now int64, ringID, sessionHash, snapshot string) error {
	if s.wakeSeal == nil {
		return nil
	}
	return s.insertWakeTx(ctx, tx, now, ringID, sessionHash, WakeKindRingEnd, snapshot, now+ringEndTTL)
}

// insertWakeTx queues one wake with a fresh sealed wake id; a ring has at most one of each kind.
func (s *SQLStore) insertWakeTx(ctx context.Context, tx *sql.Tx, now int64, ringID, sessionHash, kind, snapshot string, expiresAt int64) error {
	id, w := newRingID(), newWake()
	wake, err := sealValue(s.wakeSeal, wakeAAD("wake", id), w)
	if err != nil {
		return err
	}
	var snap any
	if snapshot != "" {
		if snap, err = sealValue(s.snapSeal, wakeAAD("target_snapshot", id), snapshot); err != nil {
			return err
		}
	}
	_, err = tx.ExecContext(ctx, s.rebind(`INSERT INTO push_wakes (id, wake_hash, wake_sealed, target_snapshot_sealed, ring_id,
		target_session_token_hash, kind, send_after, expires_at) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?)
		ON CONFLICT (ring_id, kind) DO NOTHING`), id, hashWake(w), wake, snap, ringID, sessionHash, kind, now, expiresAt)
	return err
}

// deliverySnapshot is the one-time delivery data sealed into an end queued by a target's
// deletion (§4.2).
type deliverySnapshot struct {
	Transport string `json:"transport"`
	Token     string `json:"token"`
	P256DH    string `json:"p256dh,omitempty"`
	Auth      string `json:"auth,omitempty"`
}

// finalizeTargetRingsTx runs in the transaction that deletes a session or its target, before
// the delete (§4.2): open rings to that session become cancelled; with ends, sent ones (and
// any unsent end already queued) carry a sealed delivery snapshot, so the end still reaches
// the device once its target row is gone. A target that won't open finalizes without ends.
func (s *SQLStore) finalizeTargetRingsTx(ctx context.Context, tx *sql.Tx, sessionHash string, ends bool) error {
	// Lock order everywhere: users, sessions, native_push_targets, call_rings, push_wakes. A write
	// first also takes SQLite's writer before any read.
	if _, err := tx.ExecContext(ctx, s.rebind(`UPDATE native_push_targets SET generation = generation WHERE session_token_hash = ?`), sessionHash); err != nil {
		return err
	}
	now, err := s.nowTx(ctx, tx)
	if err != nil {
		return err
	}
	snapshot := ""
	if ends {
		t, err := s.liveTargetTx(ctx, tx, sessionHash)
		if err != nil {
			return err
		}
		if t != nil {
			raw, _ := json.Marshal(deliverySnapshot{Transport: t.Transport, Token: t.Token, P256DH: t.P256DH, Auth: t.Auth})
			snapshot = string(raw)
		}
	}
	if err := s.endRingsTx(ctx, tx, now, ringEnd{state: RingCancelled, ends: snapshot != "", snapshot: snapshot},
		`target_session_token_hash = ?`, sessionHash); err != nil || snapshot == "" || s.snapSeal == nil {
		return err
	}
	rows, err := tx.QueryContext(ctx, s.rebind(`SELECT id FROM push_wakes WHERE target_session_token_hash = ? AND kind = 'ring_end'
		AND sent_at IS NULL AND wake_sealed IS NOT NULL AND target_snapshot_sealed IS NULL`), sessionHash)
	if err != nil {
		return err
	}
	ids, err := scanStrings(rows)
	if err != nil {
		return err
	}
	for _, id := range ids {
		sealed, err := sealValue(s.snapSeal, wakeAAD("target_snapshot", id), snapshot)
		if err != nil {
			return err
		}
		if _, err := tx.ExecContext(ctx, s.rebind(`UPDATE push_wakes SET target_snapshot_sealed = ? WHERE id = ?`), sealed, id); err != nil {
			return err
		}
	}
	return nil
}

// finalizeSessionRingsTx calls finalizeTargetRingsTx for every session matching where (an
// unqualified predicate over sessions) that has an open ring or an unsent end. Every path
// that deletes sessions runs it first, in its own transaction.
func (s *SQLStore) finalizeSessionRingsTx(ctx context.Context, tx *sql.Tx, ends bool, where string, args ...any) error {
	if _, err := tx.ExecContext(ctx, s.rebind(`UPDATE sessions SET token_hash = token_hash WHERE `+where), args...); err != nil {
		return err
	}
	rows, err := tx.QueryContext(ctx, s.rebind(`SELECT token_hash FROM sessions WHERE (`+where+`) AND (
		EXISTS (SELECT 1 FROM call_rings r WHERE r.target_session_token_hash = sessions.token_hash AND r.state IN ('pending','ringing'))
		OR EXISTS (SELECT 1 FROM push_wakes w WHERE w.target_session_token_hash = sessions.token_hash AND w.kind = 'ring_end'
			AND w.sent_at IS NULL AND w.wake_sealed IS NOT NULL)) ORDER BY token_hash`), args...)
	if err != nil {
		return err
	}
	hashes, err := scanStrings(rows)
	if err != nil {
		return err
	}
	if len(hashes) > 1 && s.driver == "postgres" {
		// Several sessions: take their targets, then their rings, each in id order, as every
		// other multi-row writer does, before finalizing one session at a time.
		in := strings.TrimSuffix(strings.Repeat("?,", len(hashes)), ",")
		hashArgs := make([]any, len(hashes))
		for i, h := range hashes {
			hashArgs[i] = h
		}
		trows, err := tx.QueryContext(ctx, s.rebind(`SELECT id FROM native_push_targets WHERE session_token_hash IN (`+in+`) ORDER BY id FOR UPDATE`), hashArgs...)
		if err != nil {
			return err
		}
		if _, err := scanStrings(trows); err != nil {
			return err
		}
		if err := s.lockRingIDsTx(ctx, tx, openRingSQL+` AND target_session_token_hash IN (`+in+`)`, hashArgs...); err != nil {
			return err
		}
	}
	for _, h := range hashes {
		if err := s.finalizeTargetRingsTx(ctx, tx, h, ends); err != nil {
			return err
		}
	}
	return nil
}

func scanStrings(rows *sql.Rows) ([]string, error) {
	var out []string
	for rows.Next() {
		var v string
		if err := rows.Scan(&v); err != nil {
			_ = rows.Close()
			return nil, err
		}
		out = append(out, v)
	}
	return out, errors.Join(rows.Err(), rows.Close())
}

// endCallRingsTx ends the open rings matching where at the database's now, queueing ends.
func (s *SQLStore) endCallRingsTx(ctx context.Context, tx *sql.Tx, state, where string, args ...any) error {
	now, err := s.nowTx(ctx, tx)
	if err != nil {
		return err
	}
	return s.endRingsTx(ctx, tx, now, ringEnd{state: state, ends: true}, where, args...)
}
