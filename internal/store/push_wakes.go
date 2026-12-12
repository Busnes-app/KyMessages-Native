package store

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"time"
)

// The push_wakes outbox worker API (§4.3 Send): DueWakes → LeaseWake → GuardWake → send
// (renewing with RenewWakeLease) → MarkWakeSent, RetryWake or DropWake. A worker whose lease
// is gone gets ErrWakeLeaseLost and stops.

// WakeLease is one worker's hold on one wake; Gen fences every later write. Attempts counts
// leases taken so far, this one included, so a worker can give up.
type WakeLease struct {
	ID       string
	Gen      int64
	Attempts int
}

// WakeDelivery is what to send for a leased wake that passed its guard.
type WakeDelivery struct {
	Lease     WakeLease
	Kind      string // WakeKindRing (FCM HIGH, urgency high) or WakeKindRingEnd (NORMAL, normal)
	Wake      string // raw wake id; the body is WakePayload(Wake)
	RingID    string
	ExpiresAt int64 // Unix ms; the TTL is the time left
	Transport string
	Token     string
	P256DH    string
	Auth      string
	// TargetID and TargetGeneration fence DeleteNativePushTargetIfGeneration and
	// MarkNativePushTargetOK. Both are empty for an end sent from a deletion snapshot, which
	// must never write back to native_push_targets.
	TargetID         string
	TargetGeneration int64
}

// DueWake is a wake ready to lease, with the org and user of the device it goes to.
type DueWake struct{ ID, Tenant, User string }

// DueWakes lists up to limit wakes ready to lease, oldest first: at most perUser per target
// user, then at most perTenant per target org, so neither one member's devices nor one org's
// backlog fill a batch. 0 means no cap.
func (c *chatStore) DueWakes(ctx context.Context, limit, perTenant, perUser int) ([]DueWake, error) {
	st := c.store
	if limit < 1 || limit > 500 {
		limit = 500
	}
	if perTenant < 1 {
		perTenant = limit
	}
	if perUser < 1 {
		perUser = limit
	}
	now := st.dbNowMillis()
	rows, err := st.db.QueryContext(ctx, st.rebind(`SELECT id, tenant, target FROM (
		SELECT id, tenant, target, send_after, ROW_NUMBER() OVER (PARTITION BY tenant ORDER BY send_after, id) AS tn FROM (
			SELECT w.id, COALESCE(r.target_tenant_id, '') AS tenant, COALESCE(r.target_user_id, '') AS target, w.send_after,
				ROW_NUMBER() OVER (PARTITION BY COALESCE(r.target_tenant_id, ''), COALESCE(r.target_user_id, '') ORDER BY w.send_after, w.id) AS un
			FROM push_wakes w LEFT JOIN call_rings r ON r.id = w.ring_id
			WHERE w.sent_at IS NULL AND w.wake_sealed IS NOT NULL AND w.send_after <= `+now+` AND w.expires_at > `+now+`
				AND (w.lease_until IS NULL OR w.lease_until < `+now+`)) u
		WHERE un <= ?) d
		WHERE tn <= ? ORDER BY send_after, id LIMIT ?`), perUser, perTenant, limit)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []DueWake
	for rows.Next() {
		var w DueWake
		if err := rows.Scan(&w.ID, &w.Tenant, &w.User); err != nil {
			return nil, err
		}
		out = append(out, w)
	}
	return out, rows.Err()
}

// LeaseWake takes an unsent wake for 15 s if nobody holds it (ErrWakeLeaseLost otherwise).
func (c *chatStore) LeaseWake(ctx context.Context, id, holder string) (WakeLease, error) {
	st := c.store
	l := WakeLease{ID: id}
	now := st.dbNowMillis()
	err := st.db.QueryRowContext(ctx, st.rebind(`UPDATE push_wakes SET lease_holder = ?, lease_until = `+now+` + ?,
		lease_gen = lease_gen + 1, attempts = attempts + 1
		WHERE id = ? AND sent_at IS NULL AND wake_sealed IS NOT NULL AND (lease_until IS NULL OR lease_until < `+now+`)
		RETURNING lease_gen, attempts`), holder, wakeLeaseTTL, id).Scan(&l.Gen, &l.Attempts)
	if errors.Is(err, sql.ErrNoRows) {
		return l, ErrWakeLeaseLost
	}
	return l, err
}

// RenewWakeLease extends a live lease by 15 s (every 5 s while sending).
func (c *chatStore) RenewWakeLease(ctx context.Context, l WakeLease) error {
	now := c.store.dbNowMillis()
	return leaseWrite(c.store.db.ExecContext(ctx, c.store.rebind(`UPDATE push_wakes SET lease_until = `+now+` + ?
		WHERE id = ? AND lease_gen = ? AND lease_until > `+now+` AND sent_at IS NULL AND wake_sealed IS NOT NULL`), wakeLeaseTTL, l.ID, l.Gen))
}

// MarkWakeSent records the send and drops the sealed wake id and snapshot.
func (c *chatStore) MarkWakeSent(ctx context.Context, l WakeLease) error {
	return leaseWrite(c.store.db.ExecContext(ctx, c.store.rebind(`UPDATE push_wakes SET sent_at = `+c.store.dbNowMillis()+`,
		wake_sealed = NULL, target_snapshot_sealed = NULL, lease_until = NULL WHERE id = ? AND lease_gen = ? AND sent_at IS NULL`), l.ID, l.Gen))
}

// DropWake gives a wake up for good (a dead token, exhausted attempts): its sealed values go
// and it is never sent.
func (c *chatStore) DropWake(ctx context.Context, l WakeLease) error {
	return leaseWrite(c.store.db.ExecContext(ctx, c.store.rebind(`UPDATE push_wakes SET wake_sealed = NULL,
		target_snapshot_sealed = NULL, lease_until = NULL WHERE id = ? AND lease_gen = ? AND sent_at IS NULL`), l.ID, l.Gen))
}

// RetryWake releases the lease and makes the wake due again after a transient failure.
func (c *chatStore) RetryWake(ctx context.Context, l WakeLease, after time.Duration) error {
	return leaseWrite(c.store.db.ExecContext(ctx, c.store.rebind(`UPDATE push_wakes SET lease_until = NULL,
		send_after = `+c.store.dbNowMillis()+` + ? WHERE id = ? AND lease_gen = ? AND sent_at IS NULL AND wake_sealed IS NOT NULL`),
		after.Milliseconds(), l.ID, l.Gen))
}

func leaseWrite(res sql.Result, err error) error {
	if err := oneRow(res, err); errors.Is(err, ErrNotFound) {
		return ErrWakeLeaseLost
	} else {
		return err
	}
}

// GuardWake runs the send guard of the leased wake's kind in one transaction (§4.3) and
// returns what to send. A ring wake is sent only if its ring is open and every active
// check and the target session's authentication pass; the ring is then claimed ringing.
// Otherwise the ring is finalized (cancelled or expired, an end queued only if it had
// been sent) and the wake dropped: ErrWakeDropped. A ring_end wake is sent only for a final
// ring that was sent, to the ring's own session, before the wake's expiry, through the live
// target, or through its deletion snapshot when the target is gone on purpose.
func (c *chatStore) GuardWake(ctx context.Context, l WakeLease, seats RingSeats) (*WakeDelivery, error) {
	st := c.store
	var out *WakeDelivery
	err := c.ringTx(ctx, func(tx *sql.Tx, now int64) error {
		// Ring before wake, like every other writer; this write also takes SQLite's writer.
		r, err := st.lockRingTx(ctx, tx, `id = (SELECT ring_id FROM push_wakes WHERE id = ?)`, l.ID)
		if err != nil && !errors.Is(err, ErrNotFound) {
			return err
		}
		if err := oneRow(tx.ExecContext(ctx, st.rebind(`UPDATE push_wakes SET lease_holder = lease_holder
			WHERE id = ? AND lease_gen = ? AND lease_until > ? AND sent_at IS NULL AND wake_sealed IS NOT NULL`), l.ID, l.Gen, now)); err != nil {
			if errors.Is(err, ErrNotFound) {
				return ErrWakeLeaseLost
			}
			return err
		}
		var kind, ringID, session, wakeSealed string
		var snapshot sql.NullString
		var expiresAt int64
		if err := tx.QueryRowContext(ctx, st.rebind(`SELECT kind, ring_id, target_session_token_hash, wake_sealed, target_snapshot_sealed, expires_at
			FROM push_wakes WHERE id = ?`), l.ID).Scan(&kind, &ringID, &session, &wakeSealed, &snapshot, &expiresAt); err != nil {
			return err
		}
		wake, werr := openValue(st.wakeSeal, wakeAAD("wake", l.ID), wakeSealed)
		switch {
		case err != nil || r.session != session:
		case werr != nil: // the key changed: this wake can never be sent
			if kind == WakeKindRing {
				err = st.endRingsTx(ctx, tx, now, ringEnd{state: RingCancelled, ends: true}, `id = ?`, ringID)
			}
		case kind == WakeKindRing:
			out, err = st.guardRingTx(ctx, tx, now, r, seats)
		default:
			out, err = st.guardEndTx(ctx, tx, now, r, l.ID, snapshot, expiresAt)
		}
		if err != nil && !errors.Is(err, ErrNotFound) {
			return err
		}
		if out != nil {
			out.Lease, out.Kind, out.Wake, out.RingID = l, kind, wake, ringID
			return nil
		}
		if _, err := tx.ExecContext(ctx, st.rebind(`UPDATE push_wakes SET wake_sealed = NULL, target_snapshot_sealed = NULL,
			lease_until = NULL WHERE id = ? AND lease_gen = ?`), l.ID, l.Gen); err != nil {
			return err
		}
		return ErrWakeDropped
	})
	if err != nil {
		return nil, err
	}
	return out, nil
}

func (s *SQLStore) guardRingTx(ctx context.Context, tx *sql.Tx, now int64, r *ringRow, seats RingSeats) (*WakeDelivery, error) {
	if !r.open() {
		return nil, nil
	}
	verdict, err := s.ringVerdict(ctx, tx, r, seats, now)
	if err != nil {
		return nil, err
	}
	var t *NativePushTarget
	if verdict == "" {
		live, err := s.sessionLiveTx(ctx, tx, r.session, r.target, now)
		if err != nil {
			return nil, err
		}
		if live {
			if t, err = s.liveTargetTx(ctx, tx, r.session); err != nil {
				return nil, err
			}
		}
		if t == nil || t.UserID != r.target || !hasRingCapability(t.Capabilities) {
			verdict = RingCancelled
		}
	}
	if verdict != "" {
		return nil, s.endRingsTx(ctx, tx, now, ringEnd{state: verdict, ends: true}, `id = ?`, r.id)
	}
	if err := oneRow(tx.ExecContext(ctx, s.rebind(`UPDATE call_rings SET state = 'ringing', sent_at = ? WHERE id = ? AND `+openRingSQL), now, r.id)); err != nil {
		return nil, err
	}
	return &WakeDelivery{ExpiresAt: r.expiresAt, Transport: t.Transport, Token: t.Token, P256DH: t.P256DH, Auth: t.Auth,
		TargetID: t.ID, TargetGeneration: t.Generation}, nil
}

func (s *SQLStore) guardEndTx(ctx context.Context, tx *sql.Tx, now int64, r *ringRow, wakeID string, snapshot sql.NullString, expiresAt int64) (*WakeDelivery, error) {
	if r.open() || !r.sentAt.Valid || now >= expiresAt {
		return nil, nil
	}
	d := &WakeDelivery{ExpiresAt: expiresAt}
	if snapshot.Valid { // the target was deleted on purpose: send from the snapshot, no write-back
		plain, err := openValue(s.snapSeal, wakeAAD("target_snapshot", wakeID), snapshot.String)
		var snap deliverySnapshot
		if err != nil || json.Unmarshal([]byte(plain), &snap) != nil || snap.Token == "" {
			return nil, nil
		}
		d.Transport, d.Token, d.P256DH, d.Auth = snap.Transport, snap.Token, snap.P256DH, snap.Auth
		return d, nil
	}
	live, err := s.sessionLiveTx(ctx, tx, r.session, r.target, now)
	if err != nil || !live {
		return nil, err
	}
	t, err := s.liveTargetTx(ctx, tx, r.session)
	if err != nil || t == nil || t.UserID != r.target {
		return nil, err
	}
	d.Transport, d.Token, d.P256DH, d.Auth, d.TargetID, d.TargetGeneration = t.Transport, t.Token, t.P256DH, t.Auth, t.ID, t.Generation
	return d, nil
}

// DeleteNativePushTargetIfGeneration removes a target the provider called dead (FCM
// UNREGISTERED, UnifiedPush 404/410) only if it was not re-registered since: a send to an
// old token never removes its replacement. Its open rings are cancelled without ends (the
// token is dead). Never call it for a snapshot send.
func (c *chatStore) DeleteNativePushTargetIfGeneration(ctx context.Context, id string, generation int64) error {
	st := c.store
	tx, err := st.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback() }()
	var session string
	if err := oneRow(tx.ExecContext(ctx, st.rebind(`UPDATE native_push_targets SET generation = generation WHERE id = ? AND generation = ?`), id, generation)); errors.Is(err, ErrNotFound) {
		return nil
	} else if err != nil {
		return err
	}
	if err := tx.QueryRowContext(ctx, st.rebind(`SELECT session_token_hash FROM native_push_targets WHERE id = ?`), id).Scan(&session); err != nil {
		return err
	}
	if err := st.finalizeTargetRingsTx(ctx, tx, session, false); err != nil {
		return err
	}
	if _, err := tx.ExecContext(ctx, st.rebind(`DELETE FROM native_push_targets WHERE id = ? AND generation = ?`), id, generation); err != nil {
		return err
	}
	return tx.Commit()
}

// MarkNativePushTargetOK records a successful send, only on the generation it went to.
func (c *chatStore) MarkNativePushTargetOK(ctx context.Context, id string, generation int64) error {
	_, err := c.store.db.ExecContext(ctx, c.store.rebind(`UPDATE native_push_targets SET last_ok_at = ? WHERE id = ? AND generation = ?`), nowMilli(), id, generation)
	return err
}
