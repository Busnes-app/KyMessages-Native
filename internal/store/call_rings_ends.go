package store

import (
	"context"
	"database/sql"
	"errors"
)

// ringTx runs fn in one transaction at the database's now.
func (c *chatStore) ringTx(ctx context.Context, fn func(tx *sql.Tx, now int64) error) error {
	tx, err := c.store.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback() }()
	c.store.trackNoAnswer(tx)
	defer c.store.untrackNoAnswer(tx, false)
	now, err := c.store.nowTx(ctx, tx)
	if err != nil {
		return err
	}
	err = fn(tx, now)
	if err != nil && !errors.Is(err, ErrRingEnded) && !errors.Is(err, ErrWakeDropped) {
		return err
	}
	if cerr := tx.Commit(); cerr != nil {
		return cerr
	}
	c.store.untrackNoAnswer(tx, true)
	return err // these two keep the ring's finalization
}

func (s *SQLStore) trackNoAnswer(tx *sql.Tx) {
	s.noAnswerMu.Lock()
	defer s.noAnswerMu.Unlock()
	if s.noAnswerTxs == nil {
		s.noAnswerTxs = map[*sql.Tx][]string{}
	}
	s.noAnswerTxs[tx] = nil
}

// untrackNoAnswer forgets tx; committed, its reports join the queue.
func (s *SQLStore) untrackNoAnswer(tx *sql.Tx, committed bool) {
	s.noAnswerMu.Lock()
	defer s.noAnswerMu.Unlock()
	if committed {
		s.noAnswerQueue = append(s.noAnswerQueue, s.noAnswerTxs[tx]...)
	}
	delete(s.noAnswerTxs, tx)
}

// recordNoAnswer keeps call generations for tx when it is a tracked ring transaction; it
// reports whether it is.
func (s *SQLStore) recordNoAnswer(tx *sql.Tx, gens []string) bool {
	s.noAnswerMu.Lock()
	defer s.noAnswerMu.Unlock()
	pending, ok := s.noAnswerTxs[tx]
	if ok {
		s.noAnswerTxs[tx] = append(pending, gens...)
	}
	return ok
}

func (s *SQLStore) drainNoAnswer() []string {
	s.noAnswerMu.Lock()
	defer s.noAnswerMu.Unlock()
	out := s.noAnswerQueue
	s.noAnswerQueue = nil
	return out
}

func (s *SQLStore) requeueNoAnswer(gens []string) {
	s.noAnswerMu.Lock()
	defer s.noAnswerMu.Unlock()
	s.noAnswerQueue = append(s.noAnswerQueue, gens...)
}

// RingTargetJoined answers userID's rings for callID when they join it from any device
// (single mode; multi mode's PutCallSeat does this in the seat's transaction).
func (c *chatStore) RingTargetJoined(ctx context.Context, callID, userID string) error {
	return c.ringTx(ctx, func(tx *sql.Tx, now int64) error {
		return c.store.endRingsTx(ctx, tx, now, ringEnd{state: RingAnswered, ends: true}, `call_generation = ? AND target_user_id = ?`, callID, userID)
	})
}

// CancelCallRings cancels cs's rings when the call ends (callerID "") or its caller leaves
// (single mode; multi mode's EndOwnedCallSession, EndCallSession and
// QueueOwnedCallSeatRemoval do it in their own transactions). With cs.OwnerID set it is
// fenced on the owner lease.
func (c *chatStore) CancelCallRings(ctx context.Context, cs *CallSession, callerID string) error {
	return c.ringTx(ctx, func(tx *sql.Tx, now int64) error {
		if cs.OwnerID != "" {
			if err := c.callLeaseTx(ctx, tx, cs); err != nil {
				return err
			}
		}
		where, args := `call_generation = ?`, []any{cs.ID}
		if callerID != "" {
			where, args = where+` AND caller_user_id = ?`, append(args, callerID)
		}
		return c.store.endRingsTx(ctx, tx, now, ringEnd{state: RingCancelled, ends: true}, where, args...)
	})
}

// NoAnswerCall is a call whose rings all ended unanswered, the last by expiry.
type NoAnswerCall struct{ TenantID, RoomID, CallID string }

// ExpireDueRings marks every open ring past expires_at expired (the owner's ~1 s timer). It
// returns the calls this expiry left with no open and no answered ring: "No answer".
func (c *chatStore) ExpireDueRings(ctx context.Context) ([]NoAnswerCall, error) {
	var out []NoAnswerCall
	queued := c.store.drainNoAnswer()
	if len(queued) == 0 {
		// Fast read-only partial-index check so idle pods avoid a write transaction every second.
		var hasDue bool
		if err := c.store.db.QueryRowContext(ctx,
			`SELECT EXISTS(SELECT 1 FROM call_rings WHERE `+openRingSQL+` AND expires_at <= `+c.store.dbNowMillis()+`)`,
		).Scan(&hasDue); err != nil {
			return nil, err
		}
		if !hasDue {
			return nil, nil
		}
	}
	err := c.ringTx(ctx, func(tx *sql.Tx, now int64) error {
		gens := map[string]bool{}
		for _, gen := range queued {
			gens[gen] = true
		}
		if err := c.store.endRingsTx(ctx, tx, now, ringEnd{state: RingExpired, ends: true, gens: gens}, `expires_at <= ?`, now); err != nil {
			return err
		}
		found, err := c.store.noAnswerTx(ctx, tx, gens)
		out = found
		return err
	})
	if err != nil {
		c.store.requeueNoAnswer(queued)
		return nil, err // nothing committed: nothing to report
	}
	return out, nil
}

// CallNoAnswer reports whether callID's rings in tenantID all ended unanswered, at least one
// by expiry: a new call owner rebuilds "No answer" from it.
func (c *chatStore) CallNoAnswer(ctx context.Context, tenantID, callID string) (bool, error) {
	tenant := normalizeTenant(tenantID)
	var one int
	err := c.store.db.QueryRowContext(ctx, c.store.rebind(`SELECT 1 FROM call_rings WHERE call_generation = ? AND room_tenant_id = ?
		AND state = 'expired' AND NOT EXISTS (SELECT 1 FROM call_rings WHERE call_generation = ? AND room_tenant_id = ?
			AND state IN ('pending','ringing','answered')) LIMIT 1`), callID, tenant, callID, tenant).Scan(&one)
	if errors.Is(err, sql.ErrNoRows) {
		return false, nil
	}
	return err == nil, err
}

// noAnswerTx returns the calls among gens (call generations whose rings just expired) left
// with no open and no answered ring.
func (s *SQLStore) noAnswerTx(ctx context.Context, tx *sql.Tx, gens map[string]bool) ([]NoAnswerCall, error) {
	var out []NoAnswerCall
	for gen := range gens {
		n := NoAnswerCall{CallID: gen}
		err := tx.QueryRowContext(ctx, s.rebind(`SELECT room_tenant_id, room_id FROM call_rings WHERE call_generation = ?
			AND NOT EXISTS (SELECT 1 FROM call_rings WHERE call_generation = ? AND state IN ('pending','ringing','answered'))
			LIMIT 1`), gen, gen).Scan(&n.TenantID, &n.RoomID)
		if errors.Is(err, sql.ErrNoRows) {
			continue
		}
		if err != nil {
			return nil, err
		}
		out = append(out, n)
	}
	return out, nil
}

// SweepRings is the 30 s reconcile and retention pass (§4.3): open rings past expiry are
// expired; those whose generation is no longer active, whose caller holds no seat or whose
// target session is gone are cancelled (ends queued for sent ones); expired wakes lose their
// sealed values; wakes go 10 min after expiry and final rings 24 h after ending. It returns
// what its expiry reports as "No answer", as ExpireDueRings does.
func (c *chatStore) SweepRings(ctx context.Context, seats RingSeats) ([]NoAnswerCall, error) {
	st := c.store
	noAnswer, err := c.ExpireDueRings(ctx)
	if err != nil {
		return nil, err
	}
	rows, err := st.db.QueryContext(ctx, `SELECT id FROM call_rings WHERE `+openRingSQL+` LIMIT 1000`)
	if err != nil {
		return noAnswer, err
	}
	ids, err := scanStrings(rows)
	if err != nil {
		return noAnswer, err
	}
	for _, id := range ids {
		var expired []NoAnswerCall
		if err := c.ringTx(ctx, func(tx *sql.Tx, now int64) error {
			r, err := st.lockRingTx(ctx, tx, `id = ?`, id)
			if errors.Is(err, ErrNotFound) || (err == nil && !r.open()) {
				return nil
			}
			if err != nil {
				return err
			}
			state := ""
			if now >= r.expiresAt {
				state = RingExpired
			} else if active, err := st.generationActiveTx(ctx, tx, r); err != nil {
				return err
			} else if seated, err := st.seatedTx(ctx, tx, seats, r.gen, r.caller, ""); err != nil {
				return err
			} else if session, err := st.existsTx(ctx, tx, `SELECT 1 FROM sessions WHERE token_hash = ?`, r.session); err != nil {
				return err
			} else if !active || !seated || !session {
				state = RingCancelled
			}
			if state == "" {
				return nil
			}
			if state != RingExpired {
				return st.endRingsTx(ctx, tx, now, ringEnd{state: state, ends: true}, `id = ?`, r.id)
			}
			gens := map[string]bool{}
			if err := st.endRingsTx(ctx, tx, now, ringEnd{state: state, ends: true, gens: gens}, `id = ?`, r.id); err != nil {
				return err
			}
			expired, err = st.noAnswerTx(ctx, tx, gens)
			return err
		}); err != nil {
			return noAnswer, err
		}
		noAnswer = append(noAnswer, expired...)
	}
	now, err := st.nowTx(ctx, st.db)
	if err != nil {
		return noAnswer, err
	}
	for _, q := range []struct {
		sql  string
		args []any
	}{
		{`UPDATE push_wakes SET wake_sealed = NULL, target_snapshot_sealed = NULL
			WHERE expires_at <= ? AND (wake_sealed IS NOT NULL OR target_snapshot_sealed IS NOT NULL)`, []any{now}},
		{`DELETE FROM push_wakes WHERE expires_at < ?`, []any{now - wakeRetention}},
		{`DELETE FROM call_rings WHERE state NOT IN ('pending','ringing') AND ended_at < ?`, []any{now - ringRetention}},
	} {
		if _, err := st.db.ExecContext(ctx, st.rebind(q.sql), q.args...); err != nil {
			return noAnswer, err
		}
	}
	return noAnswer, nil
}

// RingClaim is POST /api/v1/wakes/{w}/claim's answer. The room and caller fields are set
// only when Live: a ring wake whose ring is ringing and passed every check just now.
type RingClaim struct {
	Kind, RingID, State string
	Live                bool
	RoomID              string
	CallerUserID        string
	CallerName          string
	Video               bool
	ExpiresAt           int64
}

// ClaimWake resolves raw wake w for sessionHash (§4.6). ErrNotFound for another session,
// an unknown wake, a session that would not authenticate, or 60 s after the ring ended. A
// final ring comes back unchanged; an open one is re-checked and, failing, finalized with
// its end queued. The handler adds guests from the call it runs.
func (c *chatStore) ClaimWake(ctx context.Context, w, sessionHash string, seats RingSeats) (*RingClaim, error) {
	st := c.store
	var out *RingClaim
	err := c.ringTx(ctx, func(tx *sql.Tx, now int64) error {
		r, err := st.lockRingTx(ctx, tx, `id = (SELECT ring_id FROM push_wakes WHERE wake_hash = ? AND target_session_token_hash = ?)
			AND target_session_token_hash = ?`, hashWake(w), sessionHash, sessionHash)
		if err != nil {
			return err
		}
		var kind string
		if err := tx.QueryRowContext(ctx, st.rebind(`SELECT kind FROM push_wakes WHERE wake_hash = ?`), hashWake(w)).Scan(&kind); err != nil {
			return err
		}
		if live, err := st.sessionLiveTx(ctx, tx, r.session, r.target, now); err != nil {
			return err
		} else if !live {
			return ErrNotFound
		}
		out = &RingClaim{Kind: kind, RingID: r.id, State: r.state}
		if !r.open() {
			if !r.endedAt.Valid || now >= r.endedAt.Int64+ringEndTTL {
				return ErrNotFound
			}
			return nil
		}
		verdict, err := st.ringVerdict(ctx, tx, r, seats, now)
		if err != nil {
			return err
		}
		if verdict != "" {
			out.State = verdict
			return st.endRingsTx(ctx, tx, now, ringEnd{state: verdict, ends: true}, `id = ?`, r.id)
		}
		if kind != WakeKindRing || r.state != RingRinging {
			return nil
		}
		if err := tx.QueryRowContext(ctx, st.rebind(`SELECT display_name FROM users WHERE id = ?`), r.caller).Scan(&out.CallerName); err != nil {
			return err
		}
		out.Live, out.RoomID, out.CallerUserID, out.Video, out.ExpiresAt = true, r.roomID, r.caller, r.video, r.expiresAt
		return nil
	})
	if err != nil {
		return nil, err
	}
	return out, nil
}

// DeclineRing is POST /api/v1/rings/{ring_id}/decline for the ring's own session, user and
// org (§4.6); anything else, or 60 s after the ring ended, is ErrNotFound. A final ring's
// state comes back unchanged; an open ring past expiry is expired; otherwise all of the
// user's open rings for the generation become declined (ends queued to the devices rung)
// and the 2-minute (caller, target) cooldown starts.
func (c *chatStore) DeclineRing(ctx context.Context, ringID, sessionHash, userID, tenantID string) (string, error) {
	st := c.store
	state := ""
	err := c.ringTx(ctx, func(tx *sql.Tx, now int64) error {
		r, err := st.lockRingGroupTx(ctx, tx, `id = ? AND target_session_token_hash = ? AND target_user_id = ? AND target_tenant_id = ?`,
			ringID, sessionHash, userID, normalizeTenant(tenantID))
		if err != nil {
			return err
		}
		if live, err := st.sessionLiveTx(ctx, tx, r.session, r.target, now); err != nil {
			return err
		} else if !live {
			return ErrNotFound
		}
		mine := `call_generation = ? AND target_user_id = ?`
		switch {
		case !r.open():
			if !r.endedAt.Valid || now >= r.endedAt.Int64+ringEndTTL {
				return ErrNotFound
			}
			state = r.state
			return nil
		case now >= r.expiresAt:
			state = RingExpired
			return st.endRingsTx(ctx, tx, now, ringEnd{state: RingExpired, ends: true}, mine+` AND expires_at <= ?`, r.gen, r.target, now)
		}
		state = RingDeclined
		if err := st.endRingsTx(ctx, tx, now, ringEnd{state: RingDeclined, ends: true}, mine, r.gen, r.target); err != nil {
			return err
		}
		_, err = st.bumpAttemptTx(ctx, tx, ringKeyDecline(r.caller, r.target), ringDeclineHold, 1)
		return err
	})
	if err != nil {
		return "", err
	}
	return state, nil
}

// RingAnswer binds a calls/join to one ring (§4.6): the joining session, its user and org,
// and the room of the request.
type RingAnswer struct {
	RingID, SessionHash, UserID, UserTenantID, RoomID, RoomTenantID string
}

// RingJoin says which call generation to admit the seat into. AlreadySeated: the ring
// was answered by this very session, which still holds its seat there (a retry after a lost
// response): return the current grant, admit nothing new.
type RingJoin struct {
	CallID        string
	AlreadySeated bool
}

// AnswerRing is single mode's ring_id join: on success admit the seat into exactly CallID
// (and nothing if AlreadySeated). ErrNotFound (404) unless the ring is this session's,
// user's, org's and room's; ErrRingEnded (409 ring_ended, no seat, no new call) when it is
// over, the generation ended or was replaced, or it was answered elsewhere; that ring is
// finalized and its end queued in the same transaction. Multi mode uses PutCallSeatForRing.
func (c *chatStore) AnswerRing(ctx context.Context, a RingAnswer, seats RingSeats) (RingJoin, error) {
	var out RingJoin
	err := c.ringTx(ctx, func(tx *sql.Tx, now int64) error {
		var err error
		out, err = c.store.answerRingTx(ctx, tx, now, a, seats, "")
		return err
	})
	return out, err
}

// CheckRingAnswer runs AnswerRing's checks without answering, so single mode can admit
// the seat first and only then commit AnswerRing. A ring found ended is still finalized.
func (c *chatStore) CheckRingAnswer(ctx context.Context, a RingAnswer, seats RingSeats) (RingJoin, error) {
	tx, err := c.store.db.BeginTx(ctx, nil)
	if err != nil {
		return RingJoin{}, err
	}
	defer func() { _ = tx.Rollback() }()
	now, err := c.store.nowTx(ctx, tx)
	if err != nil {
		return RingJoin{}, err
	}
	out, err := c.store.answerRingTx(ctx, tx, now, a, seats, "")
	if errors.Is(err, ErrRingEnded) {
		if cerr := tx.Commit(); cerr != nil {
			return out, cerr
		}
	}
	return out, err // success rolls back: nothing is answered yet
}

// PutCallSeatForRing is UpdateCallSession plus PutCallSeat for a calls/join with ring_id
// (multi mode): the ring check, the answer (its other devices' ends queued), cs's mode and
// epoch, and the seat commit together, under the owner lease, into cs only; a refused
// answer changes nothing. AlreadySeated (a retry from the seated session) still
// writes the seat as PutCallSeat would, so it must name the seat's own peer: another peer
// gets ErrCallStateStale and the stored seat is left as it was.
func (c *chatStore) PutCallSeatForRing(ctx context.Context, cs *CallSession, seat CallSeat, a RingAnswer) (RingJoin, error) {
	var out RingJoin
	if seat.Guest || seat.UserID != a.UserID || seat.SessionHash != a.SessionHash {
		return out, ErrInvalidInput
	}
	err := c.putCallSeat(ctx, cs, seat, false, func(tx *sql.Tx) error {
		now, err := c.store.nowTx(ctx, tx)
		if err != nil {
			return err
		}
		if out, err = c.store.answerRingTx(ctx, tx, now, a, nil, cs.ID); err != nil {
			return err
		}
		return c.updateCallSessionTx(ctx, tx, cs)
	}, nil)
	return out, err
}

// answerRingTx: callID, when set, is the only generation the seat may join.
func (s *SQLStore) answerRingTx(ctx context.Context, tx *sql.Tx, now int64, a RingAnswer, seats RingSeats, callID string) (RingJoin, error) {
	r, err := s.lockRingGroupTx(ctx, tx, `id = ? AND target_session_token_hash = ? AND target_user_id = ? AND target_tenant_id = ?
		AND room_id = ? AND room_tenant_id = ?`, a.RingID, a.SessionHash, a.UserID, normalizeTenant(a.UserTenantID),
		a.RoomID, normalizeTenant(a.RoomTenantID))
	if err != nil {
		return RingJoin{}, err
	}
	out := RingJoin{CallID: r.gen}
	active, err := s.generationActiveTx(ctx, tx, r)
	if err != nil {
		return out, err
	}
	active = active && (callID == "" || callID == r.gen) && liveCrossOrgContact(r)
	if active && r.open() && now < r.expiresAt {
		// The caller must still be in the call: a ring outliving its caller ends cancelled.
		if active, err = s.seatedTx(ctx, tx, seats, r.gen, r.caller, ""); err != nil {
			return out, err
		}
	}
	switch {
	case active && r.open() && now < r.expiresAt:
		return out, s.endRingsTx(ctx, tx, now, ringEnd{state: RingAnswered, ends: true, skip: r.id},
			`call_generation = ? AND target_user_id = ?`, r.gen, r.target)
	case active && r.state == RingAnswered:
		seated, err := s.seatedTx(ctx, tx, seats, r.gen, r.target, a.SessionHash)
		if err != nil {
			return out, err
		}
		if seated {
			out.AlreadySeated = true
			return out, nil
		}
	}
	if r.open() {
		state := RingCancelled
		if now >= r.expiresAt {
			state = RingExpired
		}
		if err := s.endRingsTx(ctx, tx, now, ringEnd{state: state, ends: true}, `id = ?`, r.id); err != nil {
			return out, err
		}
	}
	return RingJoin{}, ErrRingEnded
}
