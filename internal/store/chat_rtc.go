package store

import (
	"context"
	"database/sql"
	"errors"
	"strings"

	"github.com/google/uuid"
)

// ---------------------------------------------------------------------
// Tenant Media Policy
// ---------------------------------------------------------------------

func (c *chatStore) UpdateTenantMediaPolicy(ctx context.Context, tenantID, policy string, maxVideo, maxAudio int, guestForceSFU bool) (*Tenant, error) {
	t, _, err := c.UpdateTenantPolicy(ctx, tenantID, policy, maxVideo, maxAudio, guestForceSFU, nil)
	return t, err
}

func (c *chatStore) UpdateTenantPolicy(ctx context.Context, tenantID, policy string, maxVideo, maxAudio int, guestForceSFU bool, allowMeetingGuests *bool) (*Tenant, []string, error) {
	tenantID = normalizeTenant(tenantID)
	if policy != P2PPolicyHybrid && policy != P2PPolicySFUOnly {
		return nil, nil, errors.New("p2p_policy must be hybrid or sfu_only")
	}
	if maxVideo < 2 {
		maxVideo = 2
	}
	if maxVideo > 6 {
		maxVideo = 6
	}
	if maxAudio < 2 {
		maxAudio = 2
	}
	if maxAudio > 8 {
		maxAudio = 8
	}
	tx, err := c.store.db.BeginTx(ctx, nil)
	if err != nil {
		return nil, nil, err
	}
	defer func() { _ = tx.Rollback() }()

	var res sql.Result
	if allowMeetingGuests != nil {
		res, err = tx.ExecContext(ctx, c.store.rebind(`
			UPDATE tenants
			SET p2p_policy = ?, p2p_max_video = ?, p2p_max_audio = ?, guest_force_sfu = ?, allow_meeting_guests = ?
			WHERE id = ? AND status <> 'deleted'`),
			policy, maxVideo, maxAudio, boolToInt(guestForceSFU), boolToInt(*allowMeetingGuests), tenantID,
		)
	} else {
		res, err = tx.ExecContext(ctx, c.store.rebind(`
			UPDATE tenants
			SET p2p_policy = ?, p2p_max_video = ?, p2p_max_audio = ?, guest_force_sfu = ?
			WHERE id = ? AND status <> 'deleted'`),
			policy, maxVideo, maxAudio, boolToInt(guestForceSFU), tenantID,
		)
	}
	if err != nil {
		return nil, nil, err
	}
	if n, _ := res.RowsAffected(); n == 0 {
		return nil, nil, ErrNotFound
	}
	var revokedGuestIDs []string
	if allowMeetingGuests != nil {
		if *allowMeetingGuests {
			if err := c.requireNoPendingCallEvictionsTx(ctx, tx, tenantID); err != nil {
				return nil, nil, err
			}
		} else {
			revokedGuestIDs, err = c.revokeTenantGuestsTx(ctx, tx, tenantID, nowMilli())
			if err != nil {
				return nil, nil, err
			}
		}
	}
	if err := tx.Commit(); err != nil {
		return nil, nil, err
	}
	updated, err := c.GetTenant(ctx, tenantID)
	return updated, revokedGuestIDs, err
}

func (c *chatStore) SetTenantAllowMeetingGuests(ctx context.Context, tenantID string, allow bool) (*Tenant, []string, error) {
	tenantID = normalizeTenant(tenantID)
	tx, err := c.store.db.BeginTx(ctx, nil)
	if err != nil {
		return nil, nil, err
	}
	defer func() { _ = tx.Rollback() }()

	res, err := tx.ExecContext(ctx, c.store.rebind(`
		UPDATE tenants SET allow_meeting_guests = ? WHERE id = ? AND status <> 'deleted'`),
		boolToInt(allow), tenantID,
	)
	if err != nil {
		return nil, nil, err
	}
	if n, _ := res.RowsAffected(); n == 0 {
		return nil, nil, ErrNotFound
	}
	var revokedGuestIDs []string
	if allow {
		if err := c.requireNoPendingCallEvictionsTx(ctx, tx, tenantID); err != nil {
			return nil, nil, err
		}
	} else {
		revokedGuestIDs, err = c.revokeTenantGuestsTx(ctx, tx, tenantID, nowMilli())
		if err != nil {
			return nil, nil, err
		}
	}
	if err := tx.Commit(); err != nil {
		return nil, nil, err
	}
	updated, err := c.GetTenant(ctx, tenantID)
	return updated, revokedGuestIDs, err
}

// requireNoPendingCallEvictionsTx refuses enabling meeting guests while any durable
// SFU room/seat retirement remains queued for tenantID. Must be called inside the
// same row-locked transaction that updates tenants.allow_meeting_guests.
func (c *chatStore) requireNoPendingCallEvictionsTx(ctx context.Context, tx *sql.Tx, tenantID string) error {
	var pending int
	if err := tx.QueryRowContext(ctx, c.store.rebind(`
		SELECT COUNT(*) FROM pending_call_evictions WHERE tenant_id = ?`),
		tenantID,
	).Scan(&pending); err != nil {
		return err
	}
	if pending != 0 {
		return ErrCallCleanupPending
	}
	return nil
}

// revokeTenantGuestsTx permanently revokes every active guest invite link of tenantID,
// queues SFU room retirements for active meeting calls and guest call seats (session_hash=”),
// and removes shared guest sessions in the same transaction as turning allow_meeting_guests off.
func (c *chatStore) revokeTenantGuestsTx(ctx context.Context, tx *sql.Tx, tenantID string, now int64) ([]string, error) {
	// Queue retirement for unowned single-tenant active SFU calls in meeting rooms with active
	// guest links. Hosted/routed calls track seats in call_seats (handled by queueCallSeatsTx
	// below when a guest seat exists; hosted member-only calls without guest seats stay intact).
	if _, err := tx.ExecContext(ctx, c.store.rebind(`
		INSERT INTO pending_call_evictions(tenant_id, livekit_room, peer_id, user_id, sfu_server, sfu_generation)
		SELECT cs.tenant_id, cs.livekit_room, '', '', cs.sfu_server, cs.sfu_generation
		FROM call_sessions cs
		JOIN meetings m ON m.tenant_id = cs.tenant_id AND m.room_id = cs.room_id
		WHERE cs.tenant_id = ? AND cs.ended_at IS NULL
		  AND cs.livekit_room IS NOT NULL AND cs.livekit_room <> ''
		  AND EXISTS (
		      SELECT 1 FROM meeting_guests mg
		      WHERE mg.tenant_id = m.tenant_id AND mg.meeting_id = m.id AND mg.revoked_at IS NULL
		  )
		  AND NOT EXISTS (
		      SELECT 1 FROM call_seats s
		      WHERE s.call_id = cs.id
		  )
		  AND NOT EXISTS (
		      SELECT 1 FROM call_room_owners o
		      WHERE o.room_id = cs.room_id
		  )
		ON CONFLICT DO NOTHING`),
		tenantID,
	); err != nil {
		return nil, err
	}
	if _, err := tx.ExecContext(ctx, c.store.rebind(`
		UPDATE meeting_guests SET revoked_at = COALESCE(revoked_at, ?)
		WHERE tenant_id = ? AND revoked_at IS NULL`),
		now, tenantID,
	); err != nil {
		return nil, err
	}
	if err := queueCallSeatsTx(ctx, c.store, tx, `call_seats.tenant_id=? AND call_seats.session_hash=''`, tenantID); err != nil {
		return nil, err
	}
	rows, err := tx.QueryContext(ctx, c.store.rebind(`
		DELETE FROM meeting_guest_sessions WHERE tenant_id = ? RETURNING guest_id`),
		tenantID,
	)
	if err != nil {
		return nil, err
	}
	var ids []string
	for rows.Next() {
		var id string
		if err := rows.Scan(&id); err != nil {
			_ = rows.Close()
			return nil, err
		}
		ids = append(ids, id)
	}
	if err := errors.Join(rows.Err(), rows.Close()); err != nil {
		return nil, err
	}
	return ids, nil
}

// requireMeetingGuestsAllowedTx locks the tenant's switch against concurrent disable
// writes and returns ErrMeetingGuestsOff when outside meeting guests are disabled.
func (c *chatStore) requireMeetingGuestsAllowedTx(ctx context.Context, tx *sql.Tx, tenantID string) error {
	var allow int
	var err error
	if c.store.driver == "postgres" {
		err = tx.QueryRowContext(ctx, `SELECT allow_meeting_guests FROM tenants WHERE id = $1 AND status <> 'deleted' FOR SHARE`, tenantID).Scan(&allow)
	} else {
		// Acquire SQLite's writer lock before reading so a concurrent toggle-off cannot
		// interleave between this check and inserting meeting_guests.
		if _, err = tx.ExecContext(ctx, `UPDATE tenants SET allow_meeting_guests = allow_meeting_guests WHERE id = ? AND status <> 'deleted'`, tenantID); err != nil {
			return err
		}
		err = tx.QueryRowContext(ctx, `SELECT allow_meeting_guests FROM tenants WHERE id = ? AND status <> 'deleted'`, tenantID).Scan(&allow)
	}
	if errors.Is(err, sql.ErrNoRows) {
		return ErrNotFound
	}
	if err != nil {
		return err
	}
	if allow == 0 {
		return ErrMeetingGuestsOff
	}
	return nil
}

// ---------------------------------------------------------------------
// Call Sessions
// ---------------------------------------------------------------------

func (c *chatStore) CreateCallSession(ctx context.Context, cs *CallSession) error {
	prepareCallSession(cs)
	return c.withCallLease(ctx, cs, func(db execQuerier) error {
		return c.insertCallSession(ctx, db, cs)
	})
}

func prepareCallSession(cs *CallSession) {
	cs.TenantID = normalizeTenant(cs.TenantID)
	if cs.ID == "" {
		cs.ID = "call_" + uuid.Must(uuid.NewV7()).String()
	}
	if cs.Mode == "" {
		cs.Mode = CallModeP2PMesh
	}
	if cs.Epoch <= 0 {
		cs.Epoch = 1
	}
	if cs.StartedAt == 0 {
		cs.StartedAt = nowMilli()
	}
}

func (c *chatStore) insertCallSession(ctx context.Context, db execQuerier, cs *CallSession) error {
	_, err := db.ExecContext(ctx, c.store.rebind(`
	INSERT INTO call_sessions (id, tenant_id, room_id, mode, epoch, sfu_sticky, livekit_room, started_by, started_at, ended_at, sfu_server, sfu_generation)
	VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`),
		cs.ID, cs.TenantID, cs.RoomID, cs.Mode, cs.Epoch, boolToInt(cs.SFUSticky),
		nullString(cs.LiveKitRoom), cs.StartedBy, cs.StartedAt, cs.EndedAt, cs.SFUServer, cs.SFUGeneration,
	)
	return err
}

func (c *chatStore) GetActiveCallSession(ctx context.Context, tenantID, roomID string) (*CallSession, error) {
	tenantID = normalizeTenant(tenantID)
	row := c.store.db.QueryRowContext(ctx, c.store.rebind(`
		SELECT id, tenant_id, room_id, mode, epoch, sfu_sticky, livekit_room, started_by, started_at, ended_at, sfu_server, sfu_generation
		FROM call_sessions
		WHERE tenant_id = ? AND room_id = ? AND ended_at IS NULL
		ORDER BY started_at DESC
		LIMIT 1`),
		tenantID, roomID,
	)
	var cs CallSession
	var sticky int
	var lkRoom sql.NullString
	var endedAt sql.NullInt64
	if err := row.Scan(&cs.ID, &cs.TenantID, &cs.RoomID, &cs.Mode, &cs.Epoch, &sticky, &lkRoom, &cs.StartedBy, &cs.StartedAt, &endedAt, &cs.SFUServer, &cs.SFUGeneration); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return nil, ErrNotFound
		}
		return nil, err
	}
	cs.SFUSticky = sticky != 0
	if lkRoom.Valid {
		cs.LiveKitRoom = lkRoom.String
	}
	if endedAt.Valid {
		v := endedAt.Int64
		cs.EndedAt = &v
	}
	return &cs, nil
}

func (c *chatStore) ListActiveCallRoomIDs(ctx context.Context, tenantID string, roomIDs []string) ([]string, error) {
	if len(roomIDs) == 0 {
		return []string{}, nil
	}
	tenantID = normalizeTenant(tenantID)
	seen := make(map[string]struct{}, len(roomIDs))
	unique := make([]string, 0, len(roomIDs))
	for _, id := range roomIDs {
		if id == "" {
			continue
		}
		if _, dup := seen[id]; !dup {
			seen[id] = struct{}{}
			unique = append(unique, id)
		}
	}
	if len(unique) == 0 {
		return []string{}, nil
	}
	out := make([]string, 0)
	const chunkSize = 500
	for start := 0; start < len(unique); start += chunkSize {
		chunk := unique[start:min(start+chunkSize, len(unique))]
		placeholders := strings.Repeat("?,", len(chunk))
		placeholders = placeholders[:len(placeholders)-1]
		args := make([]any, 0, 1+len(chunk))
		args = append(args, tenantID)
		for _, id := range chunk {
			args = append(args, id)
		}
		q := c.store.rebind(`
			SELECT DISTINCT room_id
			FROM call_sessions
			WHERE tenant_id = ? AND ended_at IS NULL AND room_id IN (` + placeholders + `)
			ORDER BY room_id`)
		rows, err := c.store.db.QueryContext(ctx, q, args...)
		if err != nil {
			return nil, err
		}
		for rows.Next() {
			var rid string
			if err := rows.Scan(&rid); err != nil {
				_ = rows.Close()
				return nil, err
			}
			out = append(out, rid)
		}
		if err := rows.Err(); err != nil {
			_ = rows.Close()
			return nil, err
		}
		_ = rows.Close()
	}
	return out, nil
}

func (c *chatStore) UpdateCallSession(ctx context.Context, cs *CallSession) error {
	return c.withCallLease(ctx, cs, func(db execQuerier) error { return c.updateCallSessionTx(ctx, db, cs) })
}

func (c *chatStore) updateCallSessionTx(ctx context.Context, db execQuerier, cs *CallSession) error {
	// The epoch fence stops a stale setup from rolling a rotated call back.
	q := `UPDATE call_sessions SET mode=?,epoch=?,sfu_sticky=?,livekit_room=?,sfu_server=?,sfu_generation=? WHERE tenant_id=? AND id=? AND ended_at IS NULL AND epoch<=?`
	args := []any{cs.Mode, cs.Epoch, boolToInt(cs.SFUSticky), nullString(cs.LiveKitRoom), cs.SFUServer, cs.SFUGeneration, normalizeTenant(cs.TenantID), cs.ID, cs.Epoch}
	if cs.OwnerID != "" {
		q += ` AND room_id=?`
		args = append(args, cs.RoomID)
	}
	res, err := db.ExecContext(ctx, c.store.rebind(q), args...)
	if err != nil {
		return err
	}
	if n, _ := res.RowsAffected(); n == 0 {
		if cs.OwnerID != "" {
			return ErrCallStateStale
		}
		return ErrNotFound
	}
	return nil
}

func (c *chatStore) EndCallSession(ctx context.Context, tenantID, callID string, endedAt int64) error {
	tenantID = normalizeTenant(tenantID)
	if endedAt == 0 {
		endedAt = nowMilli()
	}
	tx, err := c.store.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback() }()
	if _, err := tx.ExecContext(ctx, c.store.rebind(`
		UPDATE call_sessions
		SET ended_at = ?
		WHERE tenant_id = ? AND id = ? AND ended_at IS NULL`),
		endedAt, tenantID, callID,
	); err != nil {
		return err
	}
	if err := c.store.endCallRingsTx(ctx, tx, RingCancelled, `call_generation = ?`, callID); err != nil {
		return err
	}
	return tx.Commit()
}

// ---------------------------------------------------------------------
// Native Meetings & External Guest Links
// ---------------------------------------------------------------------

// errMeetingGone is not ErrNotFound: asked again, both writers below make a new meeting.
var errMeetingGone = errors.New("meeting deleted meanwhile")

func (c *chatStore) UpsertMeeting(ctx context.Context, p UpsertMeetingParams) (*UpsertMeetingResult, error) {
	tenantID := normalizeTenant(p.TenantID)
	now := nowMilli()

	tx, err := c.store.db.BeginTx(ctx, nil)
	if err != nil {
		return nil, err
	}
	defer func() { _ = tx.Rollback() }()
	if c.store.driver == "postgres" {
		// Serialise writers of one org's meeting across replicas, keyed like the row, before the
		// read below: two creates would otherwise both insert, and two updates both apply.
		if _, err := tx.ExecContext(ctx, `SELECT pg_advisory_xact_lock(hashtext('kymessages:meeting:' || current_schema() || ':' || $1), hashtext($2))`, tenantID, p.ID); err != nil {
			return nil, err
		}
	}
	if len(p.NewGuestTokens) > 0 || len(p.KeepGuestKeys) > 0 {
		if err := c.requireMeetingGuestsAllowedTx(ctx, tx, tenantID); err != nil {
			return nil, err
		}
	}

	res := &UpsertMeetingResult{}

	// Check if meeting already exists.
	var existing Meeting
	var closedAt sql.NullInt64
	err = tx.QueryRowContext(ctx, c.store.rebind(`
		SELECT id, tenant_id, room_id, organizer_sub, title, closed_at, updated_at
		FROM meetings
		WHERE tenant_id = ? AND id = ?`),
		tenantID, p.ID,
	).Scan(&existing.ID, &existing.TenantID, &existing.RoomID, &existing.OrganizerSub, &existing.Title, &closedAt, &existing.UpdatedAt)

	if errors.Is(err, sql.ErrNoRows) {
		res.Created = true
		roomID := p.RoomID
		if roomID == "" {
			roomID = "rm_" + uuid.Must(uuid.NewV7()).String()
		}
		if _, err := tx.ExecContext(ctx, c.store.rebind(`
			INSERT INTO rooms (id, tenant_id, kind, dm_pair_key, name, topic, is_private, last_seq, created_by, created_at)
			VALUES (?, ?, ?, NULL, ?, '', 1, 0, ?, ?)`),
			roomID, tenantID, RoomKindMeeting, p.Title, p.OrganizerID, now,
		); err != nil {
			return nil, err
		}
		if _, err := tx.ExecContext(ctx, c.store.rebind(`
			INSERT INTO meetings (id, tenant_id, room_id, organizer_sub, title, closed_at, updated_at)
			VALUES (?, ?, ?, ?, ?, NULL, ?)`),
			p.ID, tenantID, roomID, p.OrganizerSub, p.Title, now,
		); err != nil {
			return nil, err
		}
		existing = Meeting{
			ID:           p.ID,
			TenantID:     tenantID,
			RoomID:       roomID,
			OrganizerSub: p.OrganizerSub,
			Title:        p.Title,
			UpdatedAt:    now,
		}
	} else if err != nil {
		return nil, err
	} else {
		if closedAt.Valid {
			v := closedAt.Int64
			existing.ClosedAt = &v
		}
		// Reopen/update title on active meeting. The room first, as an erasure locks them; one that
		// deleted the meeting since the read above ends this request, and a repeat makes a new one.
		if _, err := tx.ExecContext(ctx, c.store.rebind(`
			UPDATE rooms SET name = ?, closed_at = NULL WHERE tenant_id = ? AND id = ?`),
			p.Title, tenantID, existing.RoomID,
		); err != nil {
			return nil, err
		}
		if err := oneRow(tx.ExecContext(ctx, c.store.rebind(`
			UPDATE meetings SET organizer_sub = ?, title = ?, closed_at = NULL, updated_at = ?
			WHERE tenant_id = ? AND id = ?`),
			p.OrganizerSub, p.Title, now, tenantID, p.ID,
		)); errors.Is(err, ErrNotFound) {
			return nil, errMeetingGone
		} else if err != nil {
			return nil, err
		}
		existing.OrganizerSub = p.OrganizerSub
		existing.Title = p.Title
		existing.ClosedAt = nil
		existing.UpdatedAt = now
	}

	// Reconcile room members.
	desired := make(map[string]string, len(p.MemberUserIDs)+1)
	if p.OrganizerID != "" {
		desired[p.OrganizerID] = RoomRoleOwner
	}
	for _, uid := range p.MemberUserIDs {
		if uid == "" {
			continue
		}
		if _, ok := desired[uid]; !ok {
			desired[uid] = RoomRoleMember
		}
	}

	curMembers := make(map[string]string)
	mRows, err := tx.QueryContext(ctx, c.store.rebind(`
		SELECT user_id, role FROM room_members WHERE tenant_id = ? AND room_id = ?`),
		tenantID, existing.RoomID,
	)
	if err != nil {
		return nil, err
	}
	for mRows.Next() {
		var uid, role string
		if err := mRows.Scan(&uid, &role); err != nil {
			mRows.Close()
			return nil, err
		}
		curMembers[uid] = role
	}
	mRows.Close()

	for uid, role := range desired {
		if _, exists := curMembers[uid]; !exists {
			if _, err := tx.ExecContext(ctx, c.store.rebind(`
				INSERT INTO room_members (tenant_id, room_id, user_id, role, last_read_seq, notify_mode, joined_at)
				VALUES (?, ?, ?, ?, `+joinedReadSeq+`, 'all', ?)`),
				tenantID, existing.RoomID, uid, role, existing.RoomID, now,
			); err != nil {
				return nil, err
			}
			res.AddedMemberIDs = append(res.AddedMemberIDs, uid)
		}
	}
	for uid := range curMembers {
		if _, keep := desired[uid]; !keep {
			if _, err := tx.ExecContext(ctx, c.store.rebind(`
				DELETE FROM room_members WHERE tenant_id = ? AND room_id = ? AND user_id = ?`),
				tenantID, existing.RoomID, uid,
			); err != nil {
				return nil, err
			}
			res.RemovedMemberIDs = append(res.RemovedMemberIDs, uid)
		}
	}
	if len(res.AddedMemberIDs) > 0 || len(res.RemovedMemberIDs) > 0 {
		if _, err := tx.ExecContext(ctx, c.store.rebind(`
			UPDATE rooms SET membership_gen = membership_gen + 1 WHERE tenant_id = ? AND id = ?`),
			tenantID, existing.RoomID,
		); err != nil {
			return nil, err
		}
	}

	// Replace meeting windows.
	if _, err := tx.ExecContext(ctx, c.store.rebind(`DELETE FROM meeting_windows WHERE tenant_id = ? AND meeting_id = ?`), tenantID, p.ID); err != nil {
		return nil, err
	}
	for _, w := range p.Windows {
		if _, err := tx.ExecContext(ctx, c.store.rebind(`
			INSERT INTO meeting_windows (tenant_id, meeting_id, starts_at, ends_at)
			VALUES (?, ?, ?, ?)
			ON CONFLICT (tenant_id, meeting_id, starts_at, ends_at) DO NOTHING`),
			tenantID, p.ID, w.StartsAt, w.EndsAt,
		); err != nil {
			return nil, err
		}
	}

	// Reconcile guest links: keep active keys in KeepGuestKeys, revoke removed keys, insert or re-issue new keys.
	curGuests := make(map[string]*MeetingGuest)
	gRows, err := tx.QueryContext(ctx, c.store.rebind(`
		SELECT id, meeting_id, guest_key, token_hash, revoked_at, created_at
		FROM meeting_guests
		WHERE tenant_id = ? AND meeting_id = ?`),
		tenantID, p.ID,
	)
	if err != nil {
		return nil, err
	}
	for gRows.Next() {
		var g MeetingGuest
		var rev sql.NullInt64
		if err := gRows.Scan(&g.ID, &g.MeetingID, &g.GuestKey, &g.TokenHash, &rev, &g.CreatedAt); err != nil {
			gRows.Close()
			return nil, err
		}
		if rev.Valid {
			v := rev.Int64
			g.RevokedAt = &v
		}
		curGuests[g.GuestKey] = &g
	}
	gRows.Close()

	for key, g := range curGuests {
		if _, keep := p.KeepGuestKeys[key]; !keep && g.RevokedAt == nil {
			if _, err := tx.ExecContext(ctx, c.store.rebind(`
				UPDATE meeting_guests SET revoked_at = ? WHERE id = ?`),
				now, g.ID,
			); err != nil {
				return nil, err
			}
			res.RevokedGuestKeys = append(res.RevokedGuestKeys, key)
		}
	}
	if len(res.RevokedGuestKeys) > 0 {
		if _, err := tx.ExecContext(ctx, c.store.rebind(`UPDATE rooms SET membership_gen = membership_gen + 1 WHERE tenant_id = ? AND id = ?`), tenantID, existing.RoomID); err != nil {
			return nil, err
		}
	}

	for key, cand := range p.NewGuestTokens {
		existingGuest, found := curGuests[key]
		if !found {
			if cand.ID == "" {
				cand.ID = "gst_" + uuid.Must(uuid.NewV7()).String()
			}
			if cand.CreatedAt == 0 {
				cand.CreatedAt = now
			}
			if _, err := tx.ExecContext(ctx, c.store.rebind(`
				INSERT INTO meeting_guests (id, tenant_id, meeting_id, guest_key, token_hash, revoked_at, created_at)
				VALUES (?, ?, ?, ?, ?, NULL, ?)`),
				cand.ID, tenantID, p.ID, key, cand.TokenHash, cand.CreatedAt,
			); err != nil {
				return nil, err
			}
			res.IssuedGuestKeys = append(res.IssuedGuestKeys, key)
		} else if existingGuest.RevokedAt != nil {
			// Key was previously revoked and is now re-invited: rotate token hash and clear revoked_at.
			if _, err := tx.ExecContext(ctx, c.store.rebind(`
				UPDATE meeting_guests SET token_hash = ?, revoked_at = NULL, created_at = ? WHERE id = ?`),
				cand.TokenHash, now, existingGuest.ID,
			); err != nil {
				return nil, err
			}
			res.IssuedGuestKeys = append(res.IssuedGuestKeys, key)
		}
	}

	room, err := scanRoom(tx.QueryRowContext(ctx, c.store.rebind(`
		SELECT `+roomColumns+`
		FROM rooms WHERE tenant_id = ? AND id = ?`),
		tenantID, existing.RoomID,
	))
	if err != nil {
		return nil, err
	}

	if err := tx.Commit(); err != nil {
		return nil, err
	}
	res.Meeting = &existing
	res.Room = room
	return res, nil
}

func (c *chatStore) GetMeeting(ctx context.Context, tenantID, meetingID string) (*Meeting, []MeetingWindow, []MeetingGuest, error) {
	tenantID = normalizeTenant(tenantID)
	var m Meeting
	var closedAt sql.NullInt64
	err := c.store.db.QueryRowContext(ctx, c.store.rebind(`
		SELECT id, tenant_id, room_id, organizer_sub, title, closed_at, updated_at
		FROM meetings WHERE tenant_id = ? AND id = ?`),
		tenantID, meetingID,
	).Scan(&m.ID, &m.TenantID, &m.RoomID, &m.OrganizerSub, &m.Title, &closedAt, &m.UpdatedAt)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil, nil, ErrNotFound
	}
	if err != nil {
		return nil, nil, nil, err
	}
	if closedAt.Valid {
		v := closedAt.Int64
		m.ClosedAt = &v
	}

	windows, err := c.listMeetingWindows(ctx, m.TenantID, m.ID)
	if err != nil {
		return nil, nil, nil, err
	}
	guests, err := c.listMeetingGuests(ctx, m.TenantID, m.ID)
	if err != nil {
		return nil, nil, nil, err
	}
	return &m, windows, guests, nil
}

func (c *chatStore) GetMeetingByRoomID(ctx context.Context, tenantID, roomID string) (*Meeting, []MeetingWindow, error) {
	tenantID = normalizeTenant(tenantID)
	var m Meeting
	var closedAt sql.NullInt64
	err := c.store.db.QueryRowContext(ctx, c.store.rebind(`
		SELECT id, tenant_id, room_id, organizer_sub, title, closed_at, updated_at
		FROM meetings WHERE tenant_id = ? AND room_id = ?`),
		tenantID, roomID,
	).Scan(&m.ID, &m.TenantID, &m.RoomID, &m.OrganizerSub, &m.Title, &closedAt, &m.UpdatedAt)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil, ErrNotFound
	}
	if err != nil {
		return nil, nil, err
	}
	if closedAt.Valid {
		v := closedAt.Int64
		m.ClosedAt = &v
	}
	windows, err := c.listMeetingWindows(ctx, m.TenantID, m.ID)
	if err != nil {
		return nil, nil, err
	}
	return &m, windows, nil
}

func (c *chatStore) CreateMeetingGuest(ctx context.Context, g *MeetingGuest) error {
	tenantID := normalizeTenant(g.TenantID)
	if g.ID == "" {
		g.ID = "gst_" + uuid.Must(uuid.NewV7()).String()
	}
	if g.CreatedAt == 0 {
		g.CreatedAt = nowMilli()
	}
	tx, err := c.store.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback() }()
	if err := c.requireMeetingGuestsAllowedTx(ctx, tx, tenantID); err != nil {
		return err
	}
	if _, err := tx.ExecContext(ctx, c.store.rebind(`
		INSERT INTO meeting_guests (id, tenant_id, meeting_id, guest_key, token_hash, revoked_at, created_at)
		VALUES (?, ?, ?, ?, ?, NULL, ?)`),
		g.ID, tenantID, g.MeetingID, g.GuestKey, g.TokenHash, g.CreatedAt,
	); err != nil {
		return uniqueError(err)
	}
	return tx.Commit()
}

// CreateMeetingGuestCapped atomically checks that the meeting is open and holds fewer
// than maxActive unrevoked guest links before inserting g. grantor must still be a
// member of the meeting's room when the link is inserted.
func (c *chatStore) CreateMeetingGuestCapped(ctx context.Context, g *MeetingGuest, maxActive int, grantor string) error {
	tenantID := normalizeTenant(g.TenantID)
	if g.ID == "" {
		g.ID = "gst_" + uuid.Must(uuid.NewV7()).String()
	}
	if g.CreatedAt == 0 {
		g.CreatedAt = nowMilli()
	}
	tx, err := c.store.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback() }()
	if c.store.driver == "postgres" {
		if _, err := tx.ExecContext(ctx, `SELECT pg_advisory_xact_lock(hashtext('kymessages:meeting:' || current_schema() || ':' || $1), hashtext($2))`, tenantID, g.MeetingID); err != nil {
			return err
		}
	}
	if err := c.requireMeetingGuestsAllowedTx(ctx, tx, tenantID); err != nil {
		return err
	}
	// Invitations may be issued in advance, including between recurrences.
	var roomID string
	var closedAt, lastEnd sql.NullInt64
	if err := tx.QueryRowContext(ctx, c.store.rebind(`
		SELECT m.room_id, m.closed_at, (SELECT MAX(w.ends_at) FROM meeting_windows w
			WHERE w.tenant_id = m.tenant_id AND w.meeting_id = m.id)
		FROM meetings m WHERE m.tenant_id = ? AND m.id = ?`), tenantID, g.MeetingID).Scan(&roomID, &closedAt, &lastEnd); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return ErrNotFound
		}
		return err
	}
	if c.store.driver == "postgres" { // the lock room-member removal takes
		if _, err := tx.ExecContext(ctx, `SELECT 1 FROM rooms WHERE tenant_id = $1 AND id = $2 FOR NO KEY UPDATE`, tenantID, roomID); err != nil {
			return err
		}
	}
	if err := c.store.requireMemberTx(ctx, tx, tenantID, roomID, grantor); err != nil {
		return err
	}
	if closedAt.Valid {
		return ErrRoomClosed
	}
	if lastEnd.Valid && lastEnd.Int64 < nowMilli() {
		return ErrMeetingExpired
	}
	if maxActive > 0 {
		var active int
		if err := tx.QueryRowContext(ctx, c.store.rebind(`SELECT COUNT(*) FROM meeting_guests WHERE tenant_id = ? AND meeting_id = ? AND revoked_at IS NULL`), tenantID, g.MeetingID).Scan(&active); err != nil {
			return err
		}
		if active >= maxActive {
			return ErrMeetingGuestLimitReached
		}
	}
	if _, err := tx.ExecContext(ctx, c.store.rebind(`
		INSERT INTO meeting_guests (id, tenant_id, meeting_id, guest_key, token_hash, revoked_at, created_at)
		VALUES (?, ?, ?, ?, ?, NULL, ?)`),
		g.ID, tenantID, g.MeetingID, g.GuestKey, g.TokenHash, g.CreatedAt,
	); err != nil {
		return uniqueError(err)
	}
	return tx.Commit()
}

// EnsureChannelMeetingGuest atomically attaches a new guest link to a channel's single
// ad-hoc guest meeting (identified by p.MeetingID). If no meeting exists yet, or it was
// closed, or its bounded window has already elapsed, it creates/reopens that one meeting
// with a fresh window and revokes any expired/previous links so old links are never revived.
func (c *chatStore) EnsureChannelMeetingGuest(ctx context.Context, p ChannelMeetingGuestParams) (*ChannelMeetingGuestResult, error) {
	tenantID := normalizeTenant(p.TenantID)
	now := p.NowMs
	if now == 0 {
		now = nowMilli()
	}
	if p.Guest.ID == "" {
		p.Guest.ID = "gst_" + uuid.Must(uuid.NewV7()).String()
	}
	if p.Guest.CreatedAt == 0 {
		p.Guest.CreatedAt = now
	}
	tx, err := c.store.db.BeginTx(ctx, nil)
	if err != nil {
		return nil, err
	}
	defer func() { _ = tx.Rollback() }()
	if c.store.driver == "postgres" {
		if _, err := tx.ExecContext(ctx, `SELECT pg_advisory_xact_lock(hashtext('kymessages:meeting:' || current_schema() || ':' || $1), hashtext($2))`, tenantID, p.MeetingID); err != nil {
			return nil, err
		}
	}
	if err := c.requireMeetingGuestsAllowedTx(ctx, tx, tenantID); err != nil {
		return nil, err
	}

	// Serialize the membership check and the derived grant with channel removal.
	source := `SELECT id FROM rooms WHERE tenant_id = ? AND id = ? AND kind = 'channel' AND closed_at IS NULL`
	if c.store.driver == "postgres" {
		source += " FOR UPDATE"
	}
	var sourceID string
	if err := tx.QueryRowContext(ctx, c.store.rebind(source), tenantID, p.SourceRoomID).Scan(&sourceID); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return nil, ErrNotFound
		}
		return nil, err
	}
	if err := c.store.requireMemberTx(ctx, tx, tenantID, sourceID, p.OrganizerID); err != nil {
		return nil, err
	}

	var m Meeting
	var boundSource sql.NullString
	var closedAt sql.NullInt64
	err = tx.QueryRowContext(ctx, c.store.rebind(`
		SELECT id, tenant_id, room_id, organizer_sub, title, closed_at, updated_at, source_room_id
		FROM meetings WHERE tenant_id = ? AND id = ?`), tenantID, p.MeetingID,
	).Scan(&m.ID, &m.TenantID, &m.RoomID, &m.OrganizerSub, &m.Title, &closedAt, &m.UpdatedAt, &boundSource)

	res := &ChannelMeetingGuestResult{}
	needsOwner := false
	needResetWindow := false
	switch {
	case errors.Is(err, sql.ErrNoRows):
		needsOwner = true
		roomID := "rm_" + uuid.Must(uuid.NewV7()).String()
		if _, err := tx.ExecContext(ctx, c.store.rebind(`
			INSERT INTO rooms (id, tenant_id, kind, dm_pair_key, name, topic, is_private, last_seq, created_by, created_at)
			VALUES (?, ?, ?, NULL, ?, '', 1, 0, ?, ?)`),
			roomID, tenantID, RoomKindMeeting, p.Title, p.OrganizerID, now,
		); err != nil {
			return nil, err
		}
		if _, err := tx.ExecContext(ctx, c.store.rebind(`
			INSERT INTO meetings (id, tenant_id, room_id, organizer_sub, title, closed_at, updated_at, source_room_id)
			VALUES (?, ?, ?, ?, ?, NULL, ?, ?)`),
			p.MeetingID, tenantID, roomID, p.OrganizerID, p.Title, now, sourceID,
		); err != nil {
			return nil, err
		}
		m = Meeting{ID: p.MeetingID, TenantID: tenantID, RoomID: roomID, OrganizerSub: p.OrganizerID, Title: p.Title, UpdatedAt: now}
		needResetWindow = true
	case err != nil:
		return nil, err
	case boundSource.String != sourceID:
		return nil, ErrNotFound
	default:
		// The room before anything of the meeting, as an erasure locks them: one that committed
		// meanwhile took the meeting with it.
		if _, err := tx.ExecContext(ctx, c.store.rebind(`UPDATE rooms SET id = id WHERE tenant_id = ? AND id = ?`), tenantID, m.RoomID); err != nil {
			return nil, err
		}
		if err := tx.QueryRowContext(ctx, c.store.rebind(`SELECT closed_at FROM meetings WHERE tenant_id = ? AND id = ?`), tenantID, p.MeetingID).Scan(&closedAt); errors.Is(err, sql.ErrNoRows) {
			return nil, errMeetingGone
		} else if err != nil {
			return nil, err
		}
		if closedAt.Valid {
			needResetWindow = true
		} else {
			var inWindow int
			if err := tx.QueryRowContext(ctx, c.store.rebind(`SELECT COUNT(*) FROM meeting_windows WHERE tenant_id = ? AND meeting_id = ? AND starts_at <= ? AND ends_at >= ?`), tenantID, p.MeetingID, now, now).Scan(&inWindow); err != nil {
				return nil, err
			}
			if inWindow == 0 {
				needResetWindow = true
			}
		}
	}

	if needResetWindow {
		// In UpsertMeeting's order, and for its reason.
		if _, err := tx.ExecContext(ctx, c.store.rebind(`UPDATE rooms SET closed_at = NULL WHERE tenant_id = ? AND id = ?`), tenantID, m.RoomID); err != nil {
			return nil, err
		}
		if err := oneRow(tx.ExecContext(ctx, c.store.rebind(`UPDATE meetings SET closed_at = NULL, updated_at = ? WHERE tenant_id = ? AND id = ?`), now, tenantID, p.MeetingID)); errors.Is(err, ErrNotFound) {
			return nil, errMeetingGone
		} else if err != nil {
			return nil, err
		}
		m.ClosedAt = nil
		m.UpdatedAt = now
		// Revoke any unrevoked previous links before replacing the window so expired links are never revived.
		rRows, err := tx.QueryContext(ctx, c.store.rebind(`UPDATE meeting_guests SET revoked_at = ? WHERE tenant_id = ? AND meeting_id = ? AND revoked_at IS NULL RETURNING guest_key`), now, tenantID, p.MeetingID)
		if err != nil {
			return nil, err
		}
		for rRows.Next() {
			var gk string
			if err := rRows.Scan(&gk); err != nil {
				rRows.Close()
				return nil, err
			}
			res.RevokedGuestKeys = append(res.RevokedGuestKeys, gk)
		}
		if err := errors.Join(rRows.Err(), rRows.Close()); err != nil {
			return nil, err
		}
		if len(res.RevokedGuestKeys) > 0 {
			if _, err := tx.ExecContext(ctx, c.store.rebind(`UPDATE rooms SET membership_gen = membership_gen + 1 WHERE tenant_id = ? AND id = ?`), tenantID, m.RoomID); err != nil {
				return nil, err
			}
		}
		if tenantID != DefaultTenantID && len(res.RevokedGuestKeys) > 0 {
			sRows, err := tx.QueryContext(ctx, c.store.rebind(`DELETE FROM meeting_guest_sessions WHERE tenant_id = ? AND meeting_id = ? RETURNING guest_id`), tenantID, p.MeetingID)
			if err != nil {
				return nil, err
			}
			for sRows.Next() {
				var gid string
				if err := sRows.Scan(&gid); err != nil {
					sRows.Close()
					return nil, err
				}
				res.RevokedGuestIDs = append(res.RevokedGuestIDs, gid)
			}
			if err := errors.Join(sRows.Err(), sRows.Close()); err != nil {
				return nil, err
			}
			for _, gid := range res.RevokedGuestIDs {
				if err := queueCallSeatsTx(ctx, c.store, tx, `call_seats.tenant_id=? AND call_seats.user_id=?`, tenantID, gid); err != nil {
					return nil, err
				}
			}
		}
		if _, err := tx.ExecContext(ctx, c.store.rebind(`DELETE FROM meeting_windows WHERE tenant_id = ? AND meeting_id = ?`), tenantID, p.MeetingID); err != nil {
			return nil, err
		}
		if _, err := tx.ExecContext(ctx, c.store.rebind(`INSERT INTO meeting_windows (tenant_id, meeting_id, starts_at, ends_at) VALUES (?, ?, ?, ?)`), tenantID, p.MeetingID, p.Window.StartsAt, p.Window.EndsAt); err != nil {
			return nil, err
		}
		res.ExpiresAt = p.Window.EndsAt
	} else {
		var maxEnd sql.NullInt64
		if err := tx.QueryRowContext(ctx, c.store.rebind(`SELECT MAX(ends_at) FROM meeting_windows WHERE tenant_id = ? AND meeting_id = ?`), tenantID, p.MeetingID).Scan(&maxEnd); err != nil {
			return nil, err
		}
		if maxEnd.Valid {
			res.ExpiresAt = maxEnd.Int64
		}
	}

	// When the last moderator has left, the next host takes over, even if already a member.
	if !needsOwner {
		var hasModerator bool
		if err := tx.QueryRowContext(ctx, c.store.rebind(`SELECT EXISTS (SELECT 1 FROM room_members rm JOIN users u ON u.id = rm.user_id
			WHERE rm.tenant_id=? AND rm.room_id=? AND rm.role IN ('owner','admin') AND u.status='active' AND u.role <> 'bot')`), tenantID, m.RoomID).Scan(&hasModerator); err != nil {
			return nil, err
		}
		needsOwner = !hasModerator
		if needsOwner {
			if _, err := tx.ExecContext(ctx, c.store.rebind(`UPDATE meetings SET organizer_sub=? WHERE tenant_id=? AND id=?`),
				p.OrganizerID, tenantID, p.MeetingID); err != nil {
				return nil, err
			}
			m.OrganizerSub = p.OrganizerID
		}
	}
	memberRole := RoomRoleMember
	if needsOwner {
		memberRole = RoomRoleOwner
	}
	joined, err := tx.ExecContext(ctx, c.store.rebind(`
		INSERT INTO room_members (tenant_id, room_id, user_id, role, last_read_seq, notify_mode, joined_at)
		VALUES (?, ?, ?, ?, `+joinedReadSeq+`, 'all', ?)
		ON CONFLICT (room_id, user_id) DO UPDATE SET role = excluded.role
		WHERE excluded.role = 'owner'`),
		tenantID, m.RoomID, p.OrganizerID, memberRole, m.RoomID, now,
	)
	if err != nil {
		return nil, err
	}
	if n, err := joined.RowsAffected(); err != nil {
		return nil, err
	} else if n > 0 {
		res.OrganizerRole = memberRole
	}
	if _, err := tx.ExecContext(ctx, c.store.rebind(`
		UPDATE rooms SET membership_gen = membership_gen + 1 WHERE tenant_id = ? AND id = ?`),
		tenantID, m.RoomID,
	); err != nil {
		return nil, err
	}

	if p.MaxActive > 0 {
		var active int
		if err := tx.QueryRowContext(ctx, c.store.rebind(`SELECT COUNT(*) FROM meeting_guests WHERE tenant_id = ? AND meeting_id = ? AND revoked_at IS NULL`), tenantID, p.MeetingID).Scan(&active); err != nil {
			return nil, err
		}
		if active >= p.MaxActive {
			return nil, ErrMeetingGuestLimitReached
		}
	}

	if _, err := tx.ExecContext(ctx, c.store.rebind(`
		INSERT INTO meeting_guests (id, tenant_id, meeting_id, guest_key, token_hash, revoked_at, created_at)
		VALUES (?, ?, ?, ?, ?, NULL, ?)`),
		p.Guest.ID, tenantID, p.MeetingID, p.Guest.GuestKey, p.Guest.TokenHash, p.Guest.CreatedAt,
	); err != nil {
		return nil, uniqueError(err)
	}

	room, err := scanRoom(tx.QueryRowContext(ctx, c.store.rebind(`
		SELECT `+roomColumns+`
		FROM rooms WHERE tenant_id = ? AND id = ?`), tenantID, m.RoomID))
	if err != nil {
		return nil, err
	}
	if err := tx.Commit(); err != nil {
		return nil, err
	}
	res.Meeting = &m
	res.Room = room
	return res, nil
}

// lockMeetingForTx locks the rooms of a change to meetingID by actor, before anything of the meeting,
// and fails with ErrNotRoomModerator unless actor still manages it then: an active person, not a
// bot, currently a member of actor.RoomID (the meeting's room or its channel), who owns or
// administers that room, is an account admin, or organizes the meeting (the API's
// canManageRoomMeeting). It returns the meeting's room. The channel is locked before the meeting's
// room and both before the actor's users row, which PostgreSQL holds FOR SHARE until commit, in the
// order of requireModeratorTx and removeRoomMemberWithBots. It is tx's first statement, so SQLite
// has the writer lock before it reads the role.
func (c *chatStore) lockMeetingForTx(ctx context.Context, tx *sql.Tx, tenantID, meetingID string, actor MeetingActor) (string, error) {
	if actor.UserID == "" || actor.RoomID == "" {
		return "", ErrNotRoomModerator
	}
	if err := c.store.lockRoomWriterTx(ctx, tx, tenantID, actor.RoomID); err != nil {
		return "", err
	}
	var roomID string
	err := tx.QueryRowContext(ctx, c.store.rebind(`UPDATE rooms SET id = id WHERE tenant_id = ?
		AND id = (SELECT room_id FROM meetings WHERE tenant_id = ? AND id = ?) RETURNING id`),
		tenantID, tenantID, meetingID).Scan(&roomID)
	if errors.Is(err, sql.ErrNoRows) {
		return "", ErrNotFound
	}
	if err != nil {
		return "", err
	}
	lock := ""
	if c.store.driver == "postgres" {
		lock = ` FOR SHARE OF u`
	}
	var one int
	err = tx.QueryRowContext(ctx, c.store.rebind(`
		SELECT 1 FROM room_members rm JOIN users u ON u.id = rm.user_id
		JOIN meetings m ON m.tenant_id = rm.tenant_id AND m.id = ? AND m.room_id = ?
			AND (m.room_id = rm.room_id OR m.source_room_id = rm.room_id)
		WHERE rm.tenant_id = ? AND rm.room_id = ? AND rm.user_id = ? AND u.status = 'active' AND u.role <> 'bot'
		AND (u.role = 'admin' OR rm.role IN (?, ?) OR m.organizer_sub = u.id
			OR (u.sso_subject <> '' AND m.organizer_sub = u.sso_subject))
		AND `+currentMemberSQL("rm")+lock),
		meetingID, roomID, tenantID, actor.RoomID, actor.UserID, RoomRoleOwner, RoomRoleAdmin).Scan(&one)
	if errors.Is(err, sql.ErrNoRows) {
		return "", ErrNotRoomModerator
	}
	return roomID, err
}

// RevokeMeetingGuest revokes one guest link by guestKey, removes any shared guest sessions
// for it, and queues call seat cleanup for those guests in multi mode.
func (c *chatStore) RevokeMeetingGuest(ctx context.Context, tenantID, meetingID, guestKey string, actor MeetingActor) ([]string, error) {
	tenantID = normalizeTenant(tenantID)
	now := nowMilli()
	tx, err := c.store.db.BeginTx(ctx, nil)
	if err != nil {
		return nil, err
	}
	defer func() { _ = tx.Rollback() }()
	roomID, err := c.lockMeetingForTx(ctx, tx, tenantID, meetingID, actor)
	if err != nil {
		return nil, err
	}
	var existingID string
	if err := tx.QueryRowContext(ctx, c.store.rebind(`SELECT id FROM meeting_guests WHERE tenant_id = ? AND meeting_id = ? AND guest_key = ?`), tenantID, meetingID, guestKey).Scan(&existingID); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return nil, ErrNotFound
		}
		return nil, err
	}
	if _, err := tx.ExecContext(ctx, c.store.rebind(`UPDATE meeting_guests SET revoked_at = COALESCE(revoked_at, ?) WHERE id = ?`), now, existingID); err != nil {
		return nil, err
	}
	if _, err := tx.ExecContext(ctx, c.store.rebind(`UPDATE rooms SET membership_gen = membership_gen + 1 WHERE tenant_id = ? AND id = ?`), tenantID, roomID); err != nil {
		return nil, err
	}
	var revokedGuestIDs []string
	if tenantID != DefaultTenantID {
		rows, err := tx.QueryContext(ctx, c.store.rebind(`DELETE FROM meeting_guest_sessions WHERE tenant_id = ? AND meeting_id = ? AND guest_key = ? RETURNING guest_id`), tenantID, meetingID, guestKey)
		if err != nil {
			return nil, err
		}
		for rows.Next() {
			var gid string
			if err := rows.Scan(&gid); err != nil {
				rows.Close()
				return nil, err
			}
			revokedGuestIDs = append(revokedGuestIDs, gid)
		}
		if err := errors.Join(rows.Err(), rows.Close()); err != nil {
			return nil, err
		}
		for _, gid := range revokedGuestIDs {
			if err := queueCallSeatsTx(ctx, c.store, tx, `call_seats.tenant_id=? AND call_seats.user_id=?`, tenantID, gid); err != nil {
				return nil, err
			}
		}
	}
	if err := tx.Commit(); err != nil {
		return nil, err
	}
	return revokedGuestIDs, nil
}

// RevokeAllMeetingGuests revokes every active guest link for meetingID, removing any shared
// guest sessions and queueing call seat cleanup in multi mode.
func (c *chatStore) RevokeAllMeetingGuests(ctx context.Context, tenantID, meetingID string, actor MeetingActor) ([]string, []string, error) {
	tenantID = normalizeTenant(tenantID)
	now := nowMilli()
	tx, err := c.store.db.BeginTx(ctx, nil)
	if err != nil {
		return nil, nil, err
	}
	defer func() { _ = tx.Rollback() }()
	roomID, err := c.lockMeetingForTx(ctx, tx, tenantID, meetingID, actor)
	if err != nil {
		return nil, nil, err
	}
	kRows, err := tx.QueryContext(ctx, c.store.rebind(`UPDATE meeting_guests SET revoked_at = ? WHERE tenant_id = ? AND meeting_id = ? AND revoked_at IS NULL RETURNING guest_key`), now, tenantID, meetingID)
	if err != nil {
		return nil, nil, err
	}
	var revokedKeys []string
	for kRows.Next() {
		var gk string
		if err := kRows.Scan(&gk); err != nil {
			kRows.Close()
			return nil, nil, err
		}
		revokedKeys = append(revokedKeys, gk)
	}
	if err := errors.Join(kRows.Err(), kRows.Close()); err != nil {
		return nil, nil, err
	}
	if _, err := tx.ExecContext(ctx, c.store.rebind(`UPDATE rooms SET membership_gen = membership_gen + 1 WHERE tenant_id = ? AND id = ?`), tenantID, roomID); err != nil {
		return nil, nil, err
	}
	var revokedGuestIDs []string
	if tenantID != DefaultTenantID {
		sRows, err := tx.QueryContext(ctx, c.store.rebind(`DELETE FROM meeting_guest_sessions WHERE tenant_id = ? AND meeting_id = ? RETURNING guest_id`), tenantID, meetingID)
		if err != nil {
			return nil, nil, err
		}
		for sRows.Next() {
			var gid string
			if err := sRows.Scan(&gid); err != nil {
				sRows.Close()
				return nil, nil, err
			}
			revokedGuestIDs = append(revokedGuestIDs, gid)
		}
		if err := errors.Join(sRows.Err(), sRows.Close()); err != nil {
			return nil, nil, err
		}
		for _, gid := range revokedGuestIDs {
			if err := queueCallSeatsTx(ctx, c.store, tx, `call_seats.tenant_id=? AND call_seats.user_id=?`, tenantID, gid); err != nil {
				return nil, nil, err
			}
		}
	}
	if err := tx.Commit(); err != nil {
		return nil, nil, err
	}
	return revokedKeys, revokedGuestIDs, nil
}

func (c *chatStore) GetMeetingGuestByTokenHash(ctx context.Context, tokenHash string) (*MeetingGuest, *Meeting, []MeetingWindow, error) {
	var g MeetingGuest
	var rev sql.NullInt64
	err := c.store.db.QueryRowContext(ctx, c.store.rebind(`
		SELECT id, tenant_id, meeting_id, guest_key, token_hash, revoked_at, created_at
		FROM meeting_guests WHERE token_hash = ?`),
		tokenHash,
	).Scan(&g.ID, &g.TenantID, &g.MeetingID, &g.GuestKey, &g.TokenHash, &rev, &g.CreatedAt)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil, nil, ErrNotFound
	}
	if err != nil {
		return nil, nil, nil, err
	}
	if rev.Valid {
		v := rev.Int64
		g.RevokedAt = &v
	}

	var m Meeting
	var closedAt sql.NullInt64
	err = c.store.db.QueryRowContext(ctx, c.store.rebind(`
		SELECT id, tenant_id, room_id, organizer_sub, title, closed_at, updated_at
		FROM meetings WHERE tenant_id = ? AND id = ?`),
		g.TenantID, g.MeetingID,
	).Scan(&m.ID, &m.TenantID, &m.RoomID, &m.OrganizerSub, &m.Title, &closedAt, &m.UpdatedAt)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil, nil, ErrNotFound
	}
	if err != nil {
		return nil, nil, nil, err
	}
	if closedAt.Valid {
		v := closedAt.Int64
		m.ClosedAt = &v
	}

	windows, err := c.listMeetingWindows(ctx, m.TenantID, m.ID)
	if err != nil {
		return nil, nil, nil, err
	}
	return &g, &m, windows, nil
}

// endRoomCallsTx ends the calls of the rooms a fixed SQL list names, for good: every media room is
// queued for retirement before its call and seats go, and the replica that holds a call loses it.
func (c *chatStore) endRoomCallsTx(ctx context.Context, tx *sql.Tx, now int64, tenantID, rooms string, args ...any) error {
	args = append([]any{tenantID}, args...)
	if _, err := tx.ExecContext(ctx, c.store.rebind(`UPDATE call_room_owners SET expires_at=0,generation=generation+1 WHERE tenant_id=? AND room_id IN (`+rooms+`)`), args...); err != nil {
		return err
	}
	if _, err := tx.ExecContext(ctx, c.store.rebind(`INSERT INTO pending_call_evictions(tenant_id,livekit_room,peer_id,user_id,sfu_server,sfu_generation)
   SELECT tenant_id,livekit_room,'','',sfu_server,sfu_generation FROM call_sessions WHERE tenant_id=? AND room_id IN (`+rooms+`) AND ended_at IS NULL AND livekit_room IS NOT NULL AND livekit_room<>'' ON CONFLICT DO NOTHING`), args...); err != nil {
		return err
	}
	if err := queueCallSeatsTx(ctx, c.store, tx, `call_seats.tenant_id=? AND call_seats.room_id IN (`+rooms+`)`, args...); err != nil {
		return err
	}
	if _, err := tx.ExecContext(ctx, c.store.rebind(`UPDATE call_sessions SET ended_at=COALESCE(ended_at,?) WHERE tenant_id=? AND room_id IN (`+rooms+`)`), append([]any{now}, args...)...); err != nil {
		return err
	}
	return c.store.endCallRingsTx(ctx, tx, RingCancelled, `room_tenant_id = ? AND room_id IN (`+rooms+`)`, args...)
}

func (c *chatStore) CloseMeeting(ctx context.Context, tenantID, meetingID string) (*Meeting, error) {
	return c.closeMeeting(ctx, tenantID, meetingID, nil)
}

func (c *chatStore) CloseMeetingAs(ctx context.Context, tenantID, meetingID string, actor MeetingActor) (*Meeting, error) {
	return c.closeMeeting(ctx, tenantID, meetingID, &actor)
}

func (c *chatStore) closeMeeting(ctx context.Context, tenantID, meetingID string, actor *MeetingActor) (*Meeting, error) {
	tenantID = normalizeTenant(tenantID)
	now := nowMilli()

	tx, err := c.store.db.BeginTx(ctx, nil)
	if err != nil {
		return nil, err
	}
	defer func() { _ = tx.Rollback() }()
	// The room before its meeting, as an erasure locks them, and as the first statement: it takes
	// SQLite's writer before the read below and serializes repeat closures.
	if actor != nil {
		if _, err := c.lockMeetingForTx(ctx, tx, tenantID, meetingID, *actor); err != nil {
			return nil, err
		}
	} else if _, err := tx.ExecContext(ctx, c.store.rebind(`UPDATE rooms SET id = id WHERE tenant_id = ? AND id = (SELECT room_id FROM meetings WHERE tenant_id = ? AND id = ?)`), tenantID, tenantID, meetingID); err != nil {
		return nil, err
	}

	var m Meeting
	var closedAt sql.NullInt64
	err = tx.QueryRowContext(ctx, c.store.rebind(`
		SELECT id, tenant_id, room_id, organizer_sub, title, closed_at, updated_at
		FROM meetings WHERE tenant_id = ? AND id = ?`),
		tenantID, meetingID,
	).Scan(&m.ID, &m.TenantID, &m.RoomID, &m.OrganizerSub, &m.Title, &closedAt, &m.UpdatedAt)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, ErrNotFound
	}
	if err != nil {
		return nil, err
	}

	if _, err := tx.ExecContext(ctx, c.store.rebind(`
		UPDATE meetings SET closed_at = ?, updated_at = ? WHERE tenant_id = ? AND id = ?`),
		now, now, tenantID, meetingID,
	); err != nil {
		return nil, err
	}
	if _, err := tx.ExecContext(ctx, c.store.rebind(`
		UPDATE rooms SET closed_at = COALESCE(closed_at, ?), membership_gen = membership_gen + 1 WHERE tenant_id = ? AND id = ?`),
		now, tenantID, m.RoomID,
	); err != nil {
		return nil, err
	}
	if _, err := tx.ExecContext(ctx, c.store.rebind(`
		UPDATE meeting_guests SET revoked_at = COALESCE(revoked_at, ?) WHERE tenant_id = ? AND meeting_id = ?`),
		now, tenantID, meetingID,
	); err != nil {
		return nil, err
	}

	if tenantID != DefaultTenantID {
		// Closure is an authoritative revocation: retain every old media target before removing
		// seats/admissions and fencing the owner. Single mode retains its existing close path.
		rows, err := tx.QueryContext(ctx, c.store.rebind(`DELETE FROM meeting_guest_sessions WHERE tenant_id=? AND room_id=? RETURNING guest_id`), tenantID, m.RoomID)
		if err != nil {
			return nil, err
		}
		for rows.Next() {
			var id string
			if err := rows.Scan(&id); err != nil {
				rows.Close()
				return nil, err
			}
			m.RevokedGuestIDs = append(m.RevokedGuestIDs, id)
		}
		if err := errors.Join(rows.Err(), rows.Close()); err != nil {
			return nil, err
		}
		if err := c.endRoomCallsTx(ctx, tx, now, tenantID, `?`, m.RoomID); err != nil {
			return nil, err
		}
	}
	if err := tx.Commit(); err != nil {
		return nil, err
	}
	m.ClosedAt = &now
	m.UpdatedAt = now
	return &m, nil
}

func (c *chatStore) listMeetingWindows(ctx context.Context, tenantID, meetingID string) ([]MeetingWindow, error) {
	rows, err := c.store.db.QueryContext(ctx, c.store.rebind(`
		SELECT meeting_id, starts_at, ends_at FROM meeting_windows WHERE tenant_id = ? AND meeting_id = ? ORDER BY starts_at ASC`),
		tenantID, meetingID,
	)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := make([]MeetingWindow, 0)
	for rows.Next() {
		var w MeetingWindow
		if err := rows.Scan(&w.MeetingID, &w.StartsAt, &w.EndsAt); err != nil {
			return nil, err
		}
		out = append(out, w)
	}
	return out, rows.Err()
}

func (c *chatStore) listMeetingGuests(ctx context.Context, tenantID, meetingID string) ([]MeetingGuest, error) {
	rows, err := c.store.db.QueryContext(ctx, c.store.rebind(`
		SELECT id, meeting_id, guest_key, token_hash, revoked_at, created_at
		FROM meeting_guests WHERE tenant_id = ? AND meeting_id = ? ORDER BY created_at ASC`),
		tenantID, meetingID,
	)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := make([]MeetingGuest, 0)
	for rows.Next() {
		var g MeetingGuest
		var rev sql.NullInt64
		if err := rows.Scan(&g.ID, &g.MeetingID, &g.GuestKey, &g.TokenHash, &rev, &g.CreatedAt); err != nil {
			return nil, err
		}
		if rev.Valid {
			v := rev.Int64
			g.RevokedAt = &v
		}
		out = append(out, g)
	}
	return out, rows.Err()
}
