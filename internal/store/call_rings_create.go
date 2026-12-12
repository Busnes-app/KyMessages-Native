package store

import (
	"context"
	"database/sql"
	"errors"
	"time"
)

// CreateCallRings rings the room for a Started call (§4.3 Create) in one transaction: it
// verifies in the transaction that the caller is an active, non-bot member of the room in
// the room's org and holds a seat in cs, which is the room's active call; picks targets
// (§4.3 step 1); applies the §4.5 limits, charging only rings it creates; and inserts each
// target device's pending ring with its sealed ring wake. Refused targets are just not rung
// and it returns nil: nothing of who was rung reaches the caller. With cs.OwnerID set it
// writes under the owner lease (ErrCallOwnerLost). Guests and bots never call this.
func (c *chatStore) CreateCallRings(ctx context.Context, cs *CallSession, callerID string, video bool, seats RingSeats) error {
	tx, err := c.store.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback() }()
	if cs.OwnerID != "" {
		if err := c.callLeaseTx(ctx, tx, cs); err != nil {
			return err
		}
	}
	if err := c.store.createRingsTx(ctx, tx, cs, callerID, video, seats); err != nil {
		return err
	}
	return tx.Commit()
}

// CreateOwnedCallSessionRinging is CreateOwnedCallSession that also rings, in the same
// transaction as the call and its first seat (multi mode). A guest's seat rings nobody.
func (c *chatStore) CreateOwnedCallSessionRinging(ctx context.Context, cs *CallSession, seat CallSeat, video bool) error {
	if cs.OwnerID == "" {
		return ErrInvalidInput
	}
	prepareCallSession(cs)
	return c.putCallSeat(ctx, cs, seat, true, nil, func(tx *sql.Tx) error {
		if seat.Guest {
			return nil
		}
		return c.store.createRingsTx(ctx, tx, cs, seat.UserID, video, nil)
	})
}

type ringCandidate struct {
	session string
	expires time.Time
	caps    string
}

func (s *SQLStore) createRingsTx(ctx context.Context, tx *sql.Tx, cs *CallSession, callerID string, video bool, seats RingSeats) error {
	if s.wakeSeal == nil || callerID == "" {
		return nil // without a key no wake can be sealed: nothing rings
	}
	roomTenant := normalizeTenant(cs.TenantID)
	// Lock the caller first: SQLite takes its writer before the budget reads.
	if _, err := tx.ExecContext(ctx, s.rebind(`UPDATE users SET id = id WHERE id = ?`), callerID); err != nil {
		return err
	}
	var callerOrg string
	err := tx.QueryRowContext(ctx, s.rebind(`SELECT u.org_id FROM users u JOIN room_members m ON m.user_id = u.id
		WHERE u.id = ? AND m.tenant_id = ? AND m.room_id = ? AND u.status = 'active' AND u.role IN ('user', 'admin')
		AND NOT u.must_change_password AND `+userOrgActiveSQL), callerID, roomTenant, cs.RoomID).Scan(&callerOrg)
	if errors.Is(err, sql.ErrNoRows) {
		return nil
	}
	if err != nil {
		return err
	}
	callerTenant := normalizeTenant(callerOrg)
	if s.driver == "postgres" {
		// Budgets are per caller org (targets share it until #112): one ring writer at a time.
		if _, err := tx.ExecContext(ctx, `SELECT pg_advisory_xact_lock(hashtext('kymessages:rings:' || $1))`, callerTenant); err != nil {
			return err
		}
	}
	now, err := s.nowTx(ctx, tx)
	if err != nil {
		return err
	}
	base := ringRow{roomTenant: roomTenant, callerTenant: callerTenant, roomID: cs.RoomID, gen: cs.ID, caller: callerID}
	if callerTenant != roomTenant {
		return nil // cross-org caller: fails closed until #112
	}
	if ok, err := s.generationActiveTx(ctx, tx, &base); err != nil || !ok {
		return err
	}
	if ok, err := s.seatedTx(ctx, tx, seats, cs.ID, callerID, ""); err != nil || !ok {
		return err
	}
	var members int
	if err := tx.QueryRowContext(ctx, s.rebind(`SELECT COUNT(*) FROM room_members WHERE tenant_id = ? AND room_id = ?`), roomTenant, cs.RoomID).Scan(&members); err != nil {
		return err
	}
	if members > ringRoomMax {
		return nil
	}
	if starts, _, err := s.attemptStateTx(ctx, tx, ringKeyStarts(callerID)); err != nil || starts >= ringCallerStarts {
		return err
	}

	rows, err := tx.QueryContext(ctx, s.rebind(`SELECT u.id, `+userTenantSQL+`, t.session_token_hash, t.capabilities, s.expires_at
		FROM room_members m JOIN users u ON u.id = m.user_id
		JOIN native_push_targets t ON t.user_id = u.id
		JOIN sessions s ON s.token_hash = t.session_token_hash AND s.user_id = u.id
		WHERE m.tenant_id = ? AND m.room_id = ? AND m.user_id <> ? AND m.notify_mode <> 'mute'
		AND u.status = 'active' AND u.role IN ('user', 'admin') AND NOT u.must_change_password AND `+userOrgActiveSQL+`
		AND NOT EXISTS (SELECT 1 FROM session_revocations v WHERE v.token_hash = s.token_hash)
		AND NOT EXISTS (SELECT 1 FROM call_rings r WHERE r.call_generation = ? AND r.target_user_id = u.id)
		ORDER BY u.id, t.last_ok_at DESC, t.id DESC`), roomTenant, cs.RoomID, callerID, cs.ID)
	if err != nil {
		return err
	}
	type target struct {
		user, tenant string
		devices      []string
	}
	var targets []*target
	for rows.Next() {
		var user, tenant string
		var c ringCandidate
		if err := rows.Scan(&user, &tenant, &c.session, &c.caps, &c.expires); err != nil {
			_ = rows.Close()
			return err
		}
		if !c.expires.After(time.UnixMilli(now)) || !hasRingCapability(c.caps) {
			continue
		}
		if len(targets) == 0 || targets[len(targets)-1].user != user {
			targets = append(targets, &target{user: user, tenant: tenant})
		}
		if t := targets[len(targets)-1]; len(t.devices) < ringDevicesMax {
			t.devices = append(t.devices, c.session)
		}
	}
	if err := errors.Join(rows.Err(), rows.Close()); err != nil {
		return err
	}

	created := false
	for _, t := range targets {
		r := base
		r.target, r.targetTenant = t.user, t.tenant
		if !liveCrossOrgContact(&r) {
			continue
		}
		if joined, err := s.seatedTx(ctx, tx, seats, cs.ID, t.user, ""); err != nil {
			return err
		} else if joined { // already in the call: nothing to ring, nothing to charge
			continue
		}
		ok, err := s.chargeRingTx(ctx, tx, callerTenant, callerID, t.user, int64(len(t.devices)))
		if err != nil {
			return err
		}
		if !ok {
			continue
		}
		for _, session := range t.devices {
			id := newRingID()
			if _, err := tx.ExecContext(ctx, s.rebind(`INSERT INTO call_rings (id, room_tenant_id, caller_tenant_id, target_tenant_id,
				room_id, call_generation, caller_user_id, target_user_id, target_session_token_hash, video, state, expires_at, created_at)
				VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, 'pending', ?, ?)`), id, roomTenant, callerTenant, t.tenant, cs.RoomID, cs.ID,
				callerID, t.user, session, boolToInt(video), now+ringTTL, now); err != nil {
				return err
			}
			if err := s.insertWakeTx(ctx, tx, now, id, session, WakeKindRing, "", now+ringTTL); err != nil {
				return err
			}
		}
		created = true
	}
	if created {
		if _, err := s.bumpAttemptTx(ctx, tx, ringKeyStarts(callerID), time.Hour, 1); err != nil {
			return err
		}
	}
	return nil
}

func ringKeyStarts(caller string) string          { return "ring:start:" + caller }
func ringKeyDecline(caller, target string) string { return "ring:decline:" + caller + ":" + target }
func ringKeyPair(caller, target string) string    { return "ring:pair:" + caller + ":" + target }
func ringKeyTarget(target string) string          { return "ring:target:" + target }
func ringKeyTargetCallers(target string) string   { return "ring:target-callers:" + target }
func ringKeyTargetRepeats(target string) string   { return "ring:target-repeats:" + target }
func ringKeyOrg(tenant string) string             { return "ring:org:" + tenant }
func ringKeyOrgCaller(tenant, caller string) string {
	return "ring:org-caller:" + tenant + ":" + caller
}

// chargeRingTx applies the §4.5 per-target and org rows to ringing one target on n devices
// and, if every row allows it, charges them all. It runs after createRingsTx serialized ring
// writers for the org, so read-then-bump cannot overshoot.
func (s *SQLStore) chargeRingTx(ctx context.Context, tx *sql.Tx, tenant, caller, target string, n int64) (bool, error) {
	var err error
	count := func(key string) int64 {
		if err != nil {
			return 0
		}
		var v int64
		v, _, err = s.attemptStateTx(ctx, tx, key)
		return v
	}
	declined := count(ringKeyDecline(caller, target))
	pair := count(ringKeyPair(caller, target))
	total := count(ringKeyTarget(target))
	callers := count(ringKeyTargetCallers(target))
	repeats := count(ringKeyTargetRepeats(target))
	org := count(ringKeyOrg(tenant))
	own := count(ringKeyOrgCaller(tenant, caller))
	if err != nil {
		return false, err
	}
	orgLimit := int64(ringOrgWakes)
	if own >= ringOrgLightCaller {
		orgLimit -= ringOrgReserve // the last 200 are for callers under 20 wakes this hour
	}
	if declined > 0 || pair >= ringCallerTarget || total >= ringTargetTotal ||
		(pair == 0 && callers >= ringTargetCallers) || (pair > 0 && repeats >= ringTargetRepeats) ||
		own+n > ringOrgCallerWakes || org+n > orgLimit {
		return false, nil
	}
	share := ringKeyTargetCallers(target) // a first ring takes a caller slot, a repeat a repeat slot
	if pair > 0 {
		share = ringKeyTargetRepeats(target)
	}
	bumps := map[string]int64{ringKeyPair(caller, target): 1, ringKeyTarget(target): 1, share: 1,
		ringKeyOrg(tenant): n, ringKeyOrgCaller(tenant, caller): n}
	for key, by := range bumps {
		if _, err := s.bumpAttemptTx(ctx, tx, key, time.Hour, by); err != nil {
			return false, err
		}
	}
	return true, nil
}
