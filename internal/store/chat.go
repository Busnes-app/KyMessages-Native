package store

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"

	"github.com/google/uuid"
)

type chatStore struct {
	store *SQLStore
}

func nowMilli() int64 {
	return time.Now().UTC().UnixMilli()
}

func normalizeTenant(tenantID string) string {
	if tenantID == "" {
		return DefaultTenantID
	}
	return tenantID
}

func boolToInt(b bool) int {
	if b {
		return 1
	}
	return 0
}

func nullString(s string) sql.NullString {
	if s == "" {
		return sql.NullString{}
	}
	return sql.NullString{String: s, Valid: true}
}

func dmPairKey(userA, userB string) string {
	if userA <= userB {
		return userA + "|" + userB
	}
	return userB + "|" + userA
}

// ---------------------------------------------------------------------
// Tenants
// ---------------------------------------------------------------------

func (c *chatStore) CreateTenant(ctx context.Context, t *Tenant) error {
	if t.ID == "" {
		t.ID = "tnt_" + uuid.Must(uuid.NewV7()).String()
	}
	if t.Plan == "" {
		t.Plan = "business"
	}
	if t.Status == "" {
		t.Status = TenantStatusActive
	}
	if t.P2PPolicy == "" {
		t.P2PPolicy = P2PPolicyHybrid
	}
	if t.P2PMaxVideo <= 0 {
		t.P2PMaxVideo = 2
	}
	if t.P2PMaxAudio <= 0 {
		t.P2PMaxAudio = 4
	}
	if t.CreatedAt == 0 {
		t.CreatedAt = nowMilli()
	}
	q := c.store.rebind(`
		INSERT INTO tenants (id, slug, display_name, plan, status, p2p_policy, p2p_max_video, p2p_max_audio, guest_force_sfu, allow_meeting_guests, created_at)
		VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`)
	_, err := c.store.db.ExecContext(ctx, q,
		t.ID, t.Slug, t.DisplayName, t.Plan, t.Status, t.P2PPolicy,
		t.P2PMaxVideo, t.P2PMaxAudio, boolToInt(t.GuestForceSFU), boolToInt(t.AllowMeetingGuests), t.CreatedAt,
	)
	return uniqueError(err)
}

// EnsureTenant idempotently provisions a tenant row for a verified org_id and returns it.
func (c *chatStore) EnsureTenant(ctx context.Context, tenantID string) (*Tenant, error) {
	tenantID = strings.TrimSpace(tenantID)
	if tenantID == "" {
		return nil, errors.New("tenant id is required")
	}
	if existing, err := c.GetTenant(ctx, tenantID); err == nil {
		return existing, nil
	} else if !errors.Is(err, ErrNotFound) {
		return nil, err
	}
	t := &Tenant{
		ID:          tenantID,
		Slug:        tenantID,
		DisplayName: "",
		Plan:        "business",
		Status:      TenantStatusActive,
		P2PPolicy:   P2PPolicyHybrid,
		P2PMaxVideo: 2,
		P2PMaxAudio: 4,
		CreatedAt:   nowMilli(),
	}
	if err := c.CreateTenant(ctx, t); err != nil && !errors.Is(err, ErrAlreadyExists) {
		return nil, err
	}
	return c.GetTenant(ctx, tenantID)
}

// evalTenantStatus applies pending-revocation and multi-tenant directory-readiness rules
// identically to the historical SQL expression, without evaluating directoryReadySQL twice.
func evalTenantStatus(id, status string, lifecycleRev int64, pendingRev, hasDir bool, dirStatus string, dirEnabled, dirValid bool, dirRev int64, tenancyMode, staffOrgID string, cellServed bool) (effStatus string, dirReady bool) {
	served := hasDir && (cellServed || (staffOrgID != "" && id == staffOrgID))
	dirReady = hasDir && dirStatus == TenantStatusActive && dirEnabled && dirValid && dirRev >= lifecycleRev && served
	effStatus = status
	if effStatus == TenantStatusActive && (pendingRev || (tenancyMode == "multi" && !dirReady)) {
		effStatus = TenantStatusSuspended
	}
	if effStatus == "" {
		effStatus = TenantStatusActive
	}
	return effStatus, dirReady
}

// evalExportOpen answers Tenant.ExportOpen from the same row; exportOpenSQL is its SQL form.
func evalExportOpen(status string, lifecycleRev, dirRev, exportRev int64, cellServed bool) bool {
	return status != TenantStatusDeleted && exportRev > 0 && exportRev == dirRev && dirRev >= lifecycleRev && cellServed
}

// tenantStatusEvalColsSQL and tenantStatusFromSQL are shared by GetTenant and BatchActiveTenants
// so single-tenant and batched tenant-serving checks always evaluate the exact same primary state.
const tenantStatusEvalColsSQL = `
		       CASE WHEN p.tenant_id IS NOT NULL THEN 1 ELSE 0 END,
		       COALESCE(d.status, ''), COALESCE(d.enabled, 0), COALESCE(d.valid, 0), COALESCE(d.revision, 0), COALESCE(d.export_revision, 0),
		       CASE WHEN d.tenant_id IS NOT NULL THEN 1 ELSE 0 END,
		       COALESCE((SELECT value FROM server_settings WHERE key = 'tenancy.mode'), ''),
		       COALESCE((SELECT value FROM server_settings WHERE key = 'tenancy.staff_org_id'), ''),
		       CASE
		           WHEN d.tenant_id IS NULL THEN 0
		           WHEN d.home_region IN (SELECT cell FROM served_cells) THEN 1
		           WHEN NOT EXISTS (SELECT 1 FROM served_cells) THEN 1
		           ELSE 0
		       END`

const tenantStatusFromSQL = `
		FROM tenants t
		LEFT JOIN tenant_directory d ON d.tenant_id = t.id
		LEFT JOIN tenant_pending_revocations p ON p.tenant_id = t.id`

func (c *chatStore) GetTenant(ctx context.Context, tenantID string) (*Tenant, error) {
	tenantID = normalizeTenant(tenantID)
	q := c.store.rebind(`
		SELECT t.id, t.slug, t.display_name, t.plan, t.status, t.lifecycle_revision,
		       t.p2p_policy, t.p2p_max_video, t.p2p_max_audio, t.guest_force_sfu, t.allow_meeting_guests, t.created_at,` +
		tenantStatusEvalColsSQL + tenantStatusFromSQL + `
		WHERE t.id = ?`)
	var t Tenant
	var guestForce, allowGuests int
	var lifecycleRev, dirRev, exportRev int64
	var pendingRev, dirEnabled, dirValid, hasDir, cellServedInt int
	var dirStatus, tenancyMode, staffOrgID string
	// Tenant status gates access, so it is read from the primary, never a lagging replica.
	err := c.store.db.QueryRowContext(ctx, q, tenantID).Scan(
		&t.ID, &t.Slug, &t.DisplayName, &t.Plan, &t.Status, &lifecycleRev,
		&t.P2PPolicy, &t.P2PMaxVideo, &t.P2PMaxAudio, &guestForce, &allowGuests, &t.CreatedAt,
		&pendingRev, &dirStatus, &dirEnabled, &dirValid, &dirRev, &exportRev, &hasDir, &tenancyMode, &staffOrgID, &cellServedInt,
	)
	if errorsIs(err, sql.ErrNoRows) {
		return nil, ErrNotFound
	}
	if err != nil {
		return nil, err
	}
	t.ExportOpen = evalExportOpen(t.Status, lifecycleRev, dirRev, exportRev, cellServedInt != 0)
	t.Unlisted = hasDir == 0 && pendingRev == 0 && t.Status == TenantStatusActive
	t.Status, t.DirectoryReady = evalTenantStatus(
		t.ID, t.Status, lifecycleRev, pendingRev != 0, hasDir != 0,
		dirStatus, dirEnabled != 0, dirValid != 0, dirRev,
		tenancyMode, staffOrgID, cellServedInt != 0,
	)
	t.GuestForceSFU = guestForce != 0
	t.AllowMeetingGuests = allowGuests != 0
	return &t, nil
}

// BatchActiveTenants returns the subset of tenantIDs currently permitted to serve hosted traffic
// (effective status active AND directory ready, respecting pending revocations and served cells),
// evaluated in chunked queries on the primary using the exact same rules as GetTenant.
func (s *SQLStore) BatchActiveTenants(ctx context.Context, tenantIDs []string) (map[string]bool, error) {
	seen := make(map[string]struct{}, len(tenantIDs))
	ids := make([]string, 0, len(tenantIDs))
	for _, raw := range tenantIDs {
		id := strings.TrimSpace(raw)
		if id == "" {
			continue
		}
		if _, dup := seen[id]; dup {
			continue
		}
		seen[id] = struct{}{}
		ids = append(ids, id)
	}
	active := make(map[string]bool, len(ids))
	if len(ids) == 0 {
		return active, nil
	}
	const chunkSize = 500
	for start := 0; start < len(ids); start += chunkSize {
		end := min(start+chunkSize, len(ids))
		chunk := ids[start:end]
		placeholders := strings.Repeat("?,", len(chunk))
		placeholders = placeholders[:len(placeholders)-1]
		args := make([]any, len(chunk))
		for i, id := range chunk {
			args[i] = id
		}
		q := s.rebind(`
		SELECT t.id, t.status, t.lifecycle_revision,` +
			tenantStatusEvalColsSQL + tenantStatusFromSQL + `
		WHERE t.id IN (` + placeholders + `)`)
		rows, err := s.db.QueryContext(ctx, q, args...)
		if err != nil {
			return nil, err
		}
		for rows.Next() {
			var id, status, dirStatus, tenancyMode, staffOrgID string
			var lifecycleRev, dirRev, exportRev int64
			var pendingRev, dirEnabled, dirValid, hasDir, cellServedInt int
			if err := rows.Scan(&id, &status, &lifecycleRev, &pendingRev, &dirStatus, &dirEnabled, &dirValid, &dirRev, &exportRev, &hasDir, &tenancyMode, &staffOrgID, &cellServedInt); err != nil {
				_ = rows.Close()
				return nil, err
			}
			effStatus, dirReady := evalTenantStatus(
				id, status, lifecycleRev, pendingRev != 0, hasDir != 0,
				dirStatus, dirEnabled != 0, dirValid != 0, dirRev,
				tenancyMode, staffOrgID, cellServedInt != 0,
			)
			if effStatus == TenantStatusActive && dirReady {
				active[id] = true
			}
		}
		if err := rows.Err(); err != nil {
			_ = rows.Close()
			return nil, err
		}
		_ = rows.Close()
	}
	return active, nil
}

func (c *chatStore) ListTenants(ctx context.Context) ([]*Tenant, error) {
	q := `
		SELECT id, slug, display_name, plan,
 CASE WHEN status = 'active' AND (EXISTS (SELECT 1 FROM tenant_pending_revocations p WHERE p.tenant_id = tenants.id) OR (EXISTS (SELECT 1 FROM server_settings WHERE key = 'tenancy.mode' AND value = 'multi') AND NOT ` + directoryReadySQL + `)) THEN 'suspended' ELSE status END,
 p2p_policy, p2p_max_video, p2p_max_audio, guest_force_sfu, allow_meeting_guests, created_at, ` + directoryReadySQL + `
		FROM tenants WHERE status <> 'deleted' ORDER BY id ASC`
	rows, err := c.store.db.QueryContext(ctx, q)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := make([]*Tenant, 0)
	for rows.Next() {
		var t Tenant
		var guestForce, allowGuests int
		if err := rows.Scan(
			&t.ID, &t.Slug, &t.DisplayName, &t.Plan, &t.Status, &t.P2PPolicy,
			&t.P2PMaxVideo, &t.P2PMaxAudio, &guestForce, &allowGuests, &t.CreatedAt, &t.DirectoryReady,
		); err != nil {
			return nil, err
		}
		if t.Status == "" {
			t.Status = TenantStatusActive
		}
		t.GuestForceSFU = guestForce != 0
		t.AllowMeetingGuests = allowGuests != 0
		out = append(out, &t)
	}
	return out, rows.Err()
}

func (c *chatStore) SetTenantDisplayName(ctx context.Context, tenantID, displayName string) error {
	tenantID = strings.TrimSpace(tenantID)
	q := c.store.rebind(`UPDATE tenants SET display_name = ? WHERE id = ?`)
	return oneRow(c.store.db.ExecContext(ctx, q, strings.TrimSpace(displayName), tenantID))
}

func (c *chatStore) SetTenantStatus(ctx context.Context, tenantID, status string) error {
	tenantID = strings.TrimSpace(tenantID)
	switch status {
	case TenantStatusActive, TenantStatusSuspended, TenantStatusDeleted:
	default:
		return fmt.Errorf("invalid tenant status %q", status)
	}
	q := c.store.rebind(`UPDATE tenants SET status = ? WHERE id = ?`)
	return oneRow(c.store.db.ExecContext(ctx, q, status, tenantID))
}

// HoldsSingleTenantData reports whether the database already serves single-tenant use: any room,
// or any org-less account other than a local password one (directory-synced, SSO or bot). Local
// accounts are the bootstrap and recovery operators every fresh database has.
func (c *chatStore) HoldsSingleTenantData(ctx context.Context) (bool, error) {
	var one int
	err := c.store.db.QueryRowContext(ctx, `
		SELECT 1 WHERE EXISTS (SELECT 1 FROM rooms)
		   OR EXISTS (SELECT 1 FROM users WHERE org_id = '' AND sso_provider <> 'local')`).Scan(&one)
	if errorsIs(err, sql.ErrNoRows) {
		return false, nil
	}
	return err == nil, err
}

func (c *chatStore) OrgIDs(ctx context.Context) ([]string, error) {
	rows, err := c.store.db.QueryContext(ctx, c.store.rebind(`
		SELECT org_id FROM users WHERE org_id <> ''
		UNION SELECT id FROM tenants WHERE id <> ?`), DefaultTenantID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var ids []string
	for rows.Next() {
		var id string
		if err := rows.Scan(&id); err != nil {
			return nil, err
		}
		ids = append(ids, id)
	}
	return ids, rows.Err()
}

// ApplyTenantLifecycle sets an org's status from a KyIdentity lifecycle event carrying the org's
// revision. Only a revision above the last applied one changes status, so a delayed event never
// undoes a newer one; deletion applies whatever its revision and is never undone. A deletion also
// records that the org's sessions still have to end, and its purge waits for that. It reports
// whether the status changed.
func (c *chatStore) ApplyTenantLifecycle(ctx context.Context, tenantID, status string, revision int64) (bool, error) {
	var q string
	var args []any
	switch status {
	case TenantStatusActive, TenantStatusSuspended:
		q = `UPDATE tenants SET status = ?, lifecycle_revision = ?, missing_since = NULL WHERE id = ? AND lifecycle_revision < ? AND status <> ?`
		args = []any{status, revision, strings.TrimSpace(tenantID), revision, TenantStatusDeleted}
	case TenantStatusDeleted:
		protected, err := c.isProtectedTenant(ctx, c.store.db, strings.TrimSpace(tenantID))
		if err != nil {
			return false, err
		}
		if protected {
			return false, ErrForbidden
		}
		q = `UPDATE tenants SET status = ?, lifecycle_revision = CASE WHEN lifecycle_revision < ? THEN ? ELSE lifecycle_revision END, missing_since = NULL WHERE id = ? AND status <> ?`
		args = []any{status, revision, revision, strings.TrimSpace(tenantID), TenantStatusDeleted}
	default:
		return false, fmt.Errorf("invalid tenant status %q", status)
	}
	tx, err := c.store.db.BeginTx(ctx, nil)
	if err != nil {
		return false, err
	}
	defer func() { _ = tx.Rollback() }()
	res, err := tx.ExecContext(ctx, c.store.rebind(q), args...)
	if err != nil {
		return false, err
	}
	n, err := res.RowsAffected()
	if err != nil {
		return false, err
	}
	if n == 1 && status == TenantStatusDeleted {
		if _, err := tx.ExecContext(ctx, c.store.rebind(`INSERT INTO tenant_pending_revocations (tenant_id) VALUES (?) ON CONFLICT (tenant_id) DO NOTHING`), strings.TrimSpace(tenantID)); err != nil {
			return false, err
		}
	}
	return n == 1, commitKnown(ctx, tx)
}

// ---------------------------------------------------------------------
// Rooms & Membership
// ---------------------------------------------------------------------

const roomColumns = `id, tenant_id, kind, dm_pair_key, name, topic, is_private, last_seq, membership_gen, closed_at, created_by, created_at`

func scanRoom(row interface{ Scan(...any) error }) (*Room, error) {
	var r Room
	var pairKey sql.NullString
	var isPrivate int
	var closedAt sql.NullInt64
	err := row.Scan(
		&r.ID, &r.TenantID, &r.Kind, &pairKey, &r.Name, &r.Topic,
		&isPrivate, &r.LastSeq, &r.MembershipGen, &closedAt, &r.CreatedBy, &r.CreatedAt,
	)
	if err != nil {
		return nil, err
	}
	r.DMPairKey = pairKey.String
	r.IsPrivate = isPrivate != 0
	if closedAt.Valid {
		v := closedAt.Int64
		r.ClosedAt = &v
	}
	return &r, nil
}

func (c *chatStore) CreateRoom(ctx context.Context, r *Room, initialMemberIDs []string) error {
	r.TenantID = normalizeTenant(r.TenantID)
	if r.ID == "" {
		r.ID = "rm_" + uuid.Must(uuid.NewV7()).String()
	}
	if r.Kind == "" {
		r.Kind = RoomKindChannel
	}
	if r.CreatedAt == 0 {
		r.CreatedAt = nowMilli()
	}

	tx, err := c.store.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback() }()

	qRoom := c.store.rebind(`
		INSERT INTO rooms (id, tenant_id, kind, dm_pair_key, name, topic, is_private, last_seq, closed_at, created_by, created_at)
		VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`)
	var closedAt any
	if r.ClosedAt != nil {
		closedAt = *r.ClosedAt
	}
	if _, err := tx.ExecContext(ctx, qRoom,
		r.ID, r.TenantID, r.Kind, nullString(r.DMPairKey), r.Name, r.Topic,
		boolToInt(r.IsPrivate), r.LastSeq, closedAt, r.CreatedBy, r.CreatedAt,
	); err != nil {
		return uniqueError(err)
	}

	seen := make(map[string]struct{}, len(initialMemberIDs)+1)
	qMember := c.store.rebind(`
		INSERT INTO room_members (tenant_id, room_id, user_id, role, last_read_seq, notify_mode, joined_at)
		VALUES (?, ?, ?, ?, 0, 'all', ?)`)

	if r.CreatedBy != "" {
		seen[r.CreatedBy] = struct{}{}
		role := RoomRoleOwner
		if r.Kind == RoomKindDM {
			role = RoomRoleMember
		}
		if _, err := tx.ExecContext(ctx, qMember, r.TenantID, r.ID, r.CreatedBy, role, r.CreatedAt); err != nil {
			return uniqueError(err)
		}
	}

	for _, uid := range initialMemberIDs {
		if uid == "" {
			continue
		}
		if _, dup := seen[uid]; dup {
			continue
		}
		seen[uid] = struct{}{}
		if _, err := tx.ExecContext(ctx, qMember, r.TenantID, r.ID, uid, RoomRoleMember, r.CreatedAt); err != nil {
			return uniqueError(err)
		}
	}

	return tx.Commit()
}

func (c *chatStore) GetOrCreateDM(ctx context.Context, tenantID, userA, userB string) (*Room, bool, error) {
	tenantID = normalizeTenant(tenantID)
	pair := dmPairKey(userA, userB)

	getByPair := func() (*Room, error) {
		q := c.store.rebind(`SELECT ` + roomColumns + ` FROM rooms WHERE tenant_id = ? AND dm_pair_key = ?`)
		r, err := scanRoom(c.store.db.QueryRowContext(ctx, q, tenantID, pair))
		if errorsIs(err, sql.ErrNoRows) {
			return nil, ErrNotFound
		}
		return r, err
	}

	if existing, err := getByPair(); err == nil {
		return existing, false, nil
	} else if !errors.Is(err, ErrNotFound) {
		return nil, false, err
	}

	room := &Room{
		TenantID:  tenantID,
		Kind:      RoomKindDM,
		DMPairKey: pair,
		IsPrivate: true,
		CreatedBy: userA,
		CreatedAt: nowMilli(),
	}
	err := c.CreateRoom(ctx, room, []string{userB})
	if errors.Is(err, ErrAlreadyExists) {
		existing, fetchErr := getByPair()
		if fetchErr != nil {
			return nil, false, fetchErr
		}
		return existing, false, nil
	}
	if err != nil {
		return nil, false, err
	}
	return room, true, nil
}

func (c *chatStore) GetRoom(ctx context.Context, tenantID, roomID string) (*Room, error) {
	tenantID = normalizeTenant(tenantID)
	q := c.store.rebind(`SELECT ` + roomColumns + ` FROM rooms WHERE tenant_id = ? AND id = ?`)
	r, err := scanRoom(c.store.db.QueryRowContext(ctx, q, tenantID, roomID))
	if errorsIs(err, sql.ErrNoRows) {
		return nil, ErrNotFound
	}
	return r, err
}

// Membership in a channel meeting depends on current channel membership.
// A bot also needs its owner in the same room.
func currentMemberSQL(alias string) string {
	return `NOT EXISTS (SELECT 1 FROM meetings mt
		WHERE mt.tenant_id = ` + alias + `.tenant_id AND mt.room_id = ` + alias + `.room_id
		AND mt.source_room_id IS NOT NULL AND NOT EXISTS (SELECT 1 FROM room_members src
			WHERE src.tenant_id = mt.tenant_id AND src.room_id = mt.source_room_id AND src.user_id = ` + alias + `.user_id))
		AND NOT EXISTS (SELECT 1 FROM agents a WHERE a.user_id = ` + alias + `.user_id
			AND NOT EXISTS (SELECT 1 FROM room_members owner
				WHERE owner.tenant_id = ` + alias + `.tenant_id AND owner.room_id = ` + alias + `.room_id AND owner.user_id = a.owner_user_id))`
}

// requireMemberTx fails with ErrNotFound unless userID is a current member of
// roomID. Callers hold the room's row lock, which room-member removal takes too, so a grant
// is either decided before the removal commits or sees it.
func (s *SQLStore) requireMemberTx(ctx context.Context, tx *sql.Tx, tenantID, roomID, userID string) error {
	var one int
	err := tx.QueryRowContext(ctx, s.rebind(`
		SELECT 1 FROM room_members rm
		WHERE rm.tenant_id = ? AND rm.room_id = ? AND rm.user_id = ? AND `+currentMemberSQL("rm")),
		tenantID, roomID, userID).Scan(&one)
	if errorsIs(err, sql.ErrNoRows) {
		return ErrNotFound
	}
	return err
}

// requireModeratorTx fails with ErrNotRoomModerator unless actorID is still an active, current
// member of roomID who moderates it: a room owner or admin, or an account admin (the API's
// isRoomModerator). Callers hold the room's row lock, so a removal of the actor either committed
// before this check or waits for it. On PostgreSQL the actor's users row is held FOR SHARE until
// commit, after the room (rooms, then users: no writer takes them the other way round), so a
// change of the actor's role or status either committed before this check or waits for the
// member change; SQLite callers took the writer lock (lockRoomWriterTx) before reading anything.
func (s *SQLStore) requireModeratorTx(ctx context.Context, tx *sql.Tx, tenantID, roomID, actorID string) error {
	lock := ""
	if s.driver == "postgres" {
		lock = ` FOR SHARE OF u`
	}
	var one int
	err := tx.QueryRowContext(ctx, s.rebind(`
		SELECT 1 FROM room_members rm JOIN users u ON u.id = rm.user_id
		WHERE rm.tenant_id = ? AND rm.room_id = ? AND rm.user_id = ? AND u.status = 'active'
		AND (u.role = 'admin' OR rm.role IN (?, ?)) AND `+currentMemberSQL("rm")+lock),
		tenantID, roomID, actorID, RoomRoleOwner, RoomRoleAdmin).Scan(&one)
	if errorsIs(err, sql.ErrNoRows) {
		return ErrNotRoomModerator
	}
	return err
}

// lockRoomWriterTx takes SQLite's writer lock as tx's first statement, so a moderator change
// that reads the actor's role and then writes cannot be refused (SQLITE_BUSY) by a role change
// committed in between: that change waits instead. On PostgreSQL it locks the room's row.
func (s *SQLStore) lockRoomWriterTx(ctx context.Context, tx *sql.Tx, tenantID, roomID string) error {
	_, err := tx.ExecContext(ctx, s.rebind(`UPDATE rooms SET id = id WHERE tenant_id = ? AND id = ?`), tenantID, roomID)
	return err
}

// holdRoomTx keeps an erasure of a member of roomID from beginning until tx ends, and waits for one
// that began. With members it does the same for every change of membership. Two holders do not
// wait for each other. It is tx's first statement, as lockRoomWriterTx is.
func (s *SQLStore) holdRoomTx(ctx context.Context, tx *sql.Tx, tenantID, roomID string, members bool) error {
	if s.driver != "postgres" {
		return s.lockRoomWriterTx(ctx, tx, tenantID, roomID)
	}
	lock := ` FOR KEY SHARE`
	if members {
		lock = ` FOR SHARE`
	}
	_, err := tx.ExecContext(ctx, `SELECT 1 FROM rooms WHERE tenant_id = $1 AND id = $2`+lock, tenantID, roomID)
	return err
}

// WithRoomMember runs fn while userID is a member of roomID and the room's lock is held, so a
// concurrent removal or new message waits for fn or is seen by it: lastSeq, read under that lock,
// is still the room's last message when fn returns. fn must not use the database.
func (c *chatStore) WithRoomMember(ctx context.Context, tenantID, roomID, userID string, fn func(lastSeq int64) error) error {
	tenantID = normalizeTenant(tenantID)
	tx, err := c.store.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback() }()
	// A write as the first statement: the room's row lock on PostgreSQL, the writer lock on SQLite.
	var lastSeq int64
	err = tx.QueryRowContext(ctx, c.store.rebind(`UPDATE rooms SET id = id WHERE tenant_id = ? AND id = ? RETURNING last_seq`), tenantID, roomID).Scan(&lastSeq)
	if errorsIs(err, sql.ErrNoRows) {
		return ErrNotFound
	}
	if err != nil {
		return err
	}
	if err := c.store.requireMemberTx(ctx, tx, tenantID, roomID, userID); err != nil {
		return err
	}
	if err := fn(lastSeq); err != nil {
		return err
	}
	return tx.Commit()
}

func (c *chatStore) ListUserRooms(ctx context.Context, tenantID, userID string) ([]*RoomSummary, error) {
	tenantID = normalizeTenant(tenantID)
	q := c.store.rebind(`
		SELECT r.id, r.tenant_id, r.kind, r.dm_pair_key, r.name, r.topic, r.is_private,
		       r.last_seq, r.membership_gen, r.closed_at, r.created_by, r.created_at,
		       rm.role, rm.last_read_seq, rm.notify_mode
		FROM rooms r
		INNER JOIN room_members rm ON rm.room_id = r.id AND rm.tenant_id = r.tenant_id
		WHERE rm.tenant_id = ? AND rm.user_id = ? AND ` + currentMemberSQL("rm") + `
		ORDER BY r.created_at DESC, r.id ASC`)
	// The primary: the list decides which rooms a user sees, so replica lag must not keep
	// a removed member's room in it.
	rows, err := c.store.db.QueryContext(ctx, q, tenantID, userID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	out := make([]*RoomSummary, 0)
	for rows.Next() {
		var rs RoomSummary
		var pairKey sql.NullString
		var isPrivate int
		var closedAt sql.NullInt64
		if err := rows.Scan(
			&rs.ID, &rs.TenantID, &rs.Kind, &pairKey, &rs.Name, &rs.Topic, &isPrivate,
			&rs.LastSeq, &rs.MembershipGen, &closedAt, &rs.CreatedBy, &rs.CreatedAt,
			&rs.Role, &rs.LastReadSeq, &rs.NotifyMode,
		); err != nil {
			return nil, err
		}
		rs.DMPairKey = pairKey.String
		rs.IsPrivate = isPrivate != 0
		if closedAt.Valid {
			v := closedAt.Int64
			rs.ClosedAt = &v
		}
		if rs.LastSeq > rs.LastReadSeq {
			rs.UnreadCount = rs.LastSeq - rs.LastReadSeq
		}
		out = append(out, &rs)
	}
	return out, rows.Err()
}

func (c *chatStore) SharesRoom(ctx context.Context, tenantID, a, b string) (bool, error) {
	tenantID = normalizeTenant(tenantID)
	var one int
	err := c.store.db.QueryRowContext(ctx, c.store.rebind(`SELECT 1 FROM room_members x JOIN room_members y ON y.tenant_id = x.tenant_id AND y.room_id = x.room_id
		WHERE x.tenant_id = ? AND x.user_id = ? AND y.user_id = ? AND `+currentMemberSQL("x")+` AND `+currentMemberSQL("y")+` LIMIT 1`), tenantID, a, b).Scan(&one)
	if errorsIs(err, sql.ErrNoRows) {
		return false, nil
	}
	return err == nil, err
}

func (c *chatStore) SharesRoomWithUsers(ctx context.Context, tenantID, userID string, otherUserIDs []string) (map[string]bool, error) {
	out := make(map[string]bool, len(otherUserIDs))
	if len(otherUserIDs) == 0 {
		return out, nil
	}
	tenantID = normalizeTenant(tenantID)
	seen := make(map[string]struct{}, len(otherUserIDs))
	unique := make([]string, 0, len(otherUserIDs))
	for _, id := range otherUserIDs {
		if id == "" {
			continue
		}
		if _, dup := seen[id]; !dup {
			seen[id] = struct{}{}
			unique = append(unique, id)
		}
	}
	if len(unique) == 0 {
		return out, nil
	}
	const chunkSize = 500
	for start := 0; start < len(unique); start += chunkSize {
		chunk := unique[start:min(start+chunkSize, len(unique))]
		placeholders := strings.Repeat("?,", len(chunk))
		placeholders = placeholders[:len(placeholders)-1]
		args := make([]any, 0, 2+len(chunk))
		args = append(args, tenantID, userID)
		for _, id := range chunk {
			args = append(args, id)
		}
		q := c.store.rebind(`
			SELECT DISTINCT y.user_id
			FROM room_members x
			JOIN room_members y ON y.tenant_id = x.tenant_id AND y.room_id = x.room_id
			WHERE x.tenant_id = ? AND x.user_id = ? AND y.user_id IN (` + placeholders + `)
			  AND ` + currentMemberSQL("x") + ` AND ` + currentMemberSQL("y"))
		rows, err := c.store.db.QueryContext(ctx, q, args...)
		if err != nil {
			return nil, err
		}
		for rows.Next() {
			var uid string
			if err := rows.Scan(&uid); err != nil {
				_ = rows.Close()
				return nil, err
			}
			out[uid] = true
		}
		if err := rows.Err(); err != nil {
			_ = rows.Close()
			return nil, err
		}
		_ = rows.Close()
	}
	return out, nil
}

func (c *chatStore) ListUserRoomIDs(ctx context.Context, tenantID, userID string) ([]string, error) {
	tenantID = normalizeTenant(tenantID)
	q := c.store.rebind(`SELECT rm.room_id FROM room_members rm WHERE rm.tenant_id = ? AND rm.user_id = ? AND ` + currentMemberSQL("rm") + ` ORDER BY rm.room_id`)
	rows, err := c.store.db.QueryContext(ctx, q, tenantID, userID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	var ids []string
	for rows.Next() {
		var id string
		if err := rows.Scan(&id); err != nil {
			return nil, err
		}
		ids = append(ids, id)
	}
	return ids, rows.Err()
}

func (c *chatStore) ListUserRoomGens(ctx context.Context, tenantID, userID string) (map[string]int64, error) {
	tenantID = normalizeTenant(tenantID)
	q := c.store.rebind(`
		SELECT rm.room_id, r.membership_gen
		FROM room_members rm
		INNER JOIN rooms r ON r.id = rm.room_id AND r.tenant_id = rm.tenant_id
		WHERE rm.tenant_id = ? AND rm.user_id = ? AND ` + currentMemberSQL("rm"))
	rows, err := c.store.db.QueryContext(ctx, q, tenantID, userID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	out := make(map[string]int64)
	for rows.Next() {
		var rid string
		var gen int64
		if err := rows.Scan(&rid, &gen); err != nil {
			return nil, err
		}
		out[rid] = gen
	}
	return out, rows.Err()
}

func (c *chatStore) BatchListUserRoomGens(ctx context.Context, tenantID string, userIDs []string) (map[string]map[string]int64, error) {
	out := make(map[string]map[string]int64, len(userIDs))
	if len(userIDs) == 0 {
		return out, nil
	}
	tenantID = normalizeTenant(tenantID)
	seen := make(map[string]struct{}, len(userIDs))
	unique := make([]string, 0, len(userIDs))
	for _, id := range userIDs {
		if id == "" {
			continue
		}
		if _, dup := seen[id]; !dup {
			seen[id] = struct{}{}
			unique = append(unique, id)
		}
	}
	if len(unique) == 0 {
		return out, nil
	}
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
			SELECT rm.user_id, rm.room_id, r.membership_gen
			FROM room_members rm
			INNER JOIN rooms r ON r.id = rm.room_id AND r.tenant_id = rm.tenant_id
			WHERE rm.tenant_id = ? AND rm.user_id IN (` + placeholders + `) AND ` + currentMemberSQL("rm"))
		rows, err := c.store.db.QueryContext(ctx, q, args...)
		if err != nil {
			return nil, err
		}
		for rows.Next() {
			var uid, rid string
			var gen int64
			if err := rows.Scan(&uid, &rid, &gen); err != nil {
				_ = rows.Close()
				return nil, err
			}
			m := out[uid]
			if m == nil {
				m = make(map[string]int64)
				out[uid] = m
			}
			m[rid] = gen
		}
		if err := rows.Err(); err != nil {
			_ = rows.Close()
			return nil, err
		}
		_ = rows.Close()
	}
	return out, nil
}

func (c *chatStore) BatchListTenantUserRoomGens(ctx context.Context, users []TenantUser) (map[TenantUser]map[string]int64, error) {
	out := make(map[TenantUser]map[string]int64, len(users))
	if len(users) == 0 {
		return out, nil
	}
	seen := make(map[TenantUser]struct{}, len(users))
	unique := make([]TenantUser, 0, len(users))
	for _, u := range users {
		if u.UserID == "" {
			continue
		}
		norm := TenantUser{TenantID: normalizeTenant(u.TenantID), UserID: u.UserID}
		if _, dup := seen[norm]; !dup {
			seen[norm] = struct{}{}
			unique = append(unique, norm)
		}
	}
	if len(unique) == 0 {
		return out, nil
	}
	const chunkSize = 500
	for start := 0; start < len(unique); start += chunkSize {
		chunk := unique[start:min(start+chunkSize, len(unique))]
		var values strings.Builder
		args := make([]any, 0, len(chunk)*2)
		for i, u := range chunk {
			if i == 0 {
				values.WriteString("(CAST(? AS TEXT), CAST(? AS TEXT))")
			} else {
				values.WriteString(", (?, ?)")
			}
			args = append(args, u.TenantID, u.UserID)
		}
		q := c.store.rebind(`
			WITH q(tenant_id, user_id) AS (VALUES ` + values.String() + `)
			SELECT rm.tenant_id, rm.user_id, rm.room_id, r.membership_gen
			FROM q
			INNER JOIN room_members rm ON rm.tenant_id = q.tenant_id AND rm.user_id = q.user_id
			INNER JOIN rooms r ON r.id = rm.room_id AND r.tenant_id = rm.tenant_id
			WHERE ` + currentMemberSQL("rm"))
		rows, err := c.store.db.QueryContext(ctx, q, args...)
		if err != nil {
			return nil, err
		}
		for rows.Next() {
			var tid, uid, rid string
			var gen int64
			if err := rows.Scan(&tid, &uid, &rid, &gen); err != nil {
				_ = rows.Close()
				return nil, err
			}
			k := TenantUser{TenantID: tid, UserID: uid}
			m := out[k]
			if m == nil {
				m = make(map[string]int64)
				out[k] = m
			}
			m[rid] = gen
		}
		if err := rows.Err(); err != nil {
			_ = rows.Close()
			return nil, err
		}
		_ = rows.Close()
	}
	return out, nil
}

func (c *chatStore) GetRoomMembershipGen(ctx context.Context, roomID string) (int64, error) {
	if roomID == "" {
		return 0, ErrNotFound
	}
	var gen int64
	err := c.store.db.QueryRowContext(ctx, c.store.rebind(`SELECT membership_gen FROM rooms WHERE id = ?`), roomID).Scan(&gen)
	if errorsIs(err, sql.ErrNoRows) {
		return 0, ErrNotFound
	}
	return gen, err
}

func (c *chatStore) VerifyRoomMembers(ctx context.Context, tenantID, roomID string, userIDs []string) (int64, map[string]bool, error) {
	tenantID = normalizeTenant(tenantID)
	seen := make(map[string]struct{}, len(userIDs))
	unique := make([]string, 0, len(userIDs))
	for _, id := range userIDs {
		if id == "" {
			continue
		}
		if _, dup := seen[id]; !dup {
			seen[id] = struct{}{}
			unique = append(unique, id)
		}
	}
	active := make(map[string]bool, len(unique))
	if len(unique) == 0 {
		var gen int64
		err := c.store.db.QueryRowContext(ctx, c.store.rebind(`SELECT membership_gen FROM rooms WHERE tenant_id = ? AND id = ?`), tenantID, roomID).Scan(&gen)
		if errorsIs(err, sql.ErrNoRows) {
			return 0, nil, ErrNotFound
		}
		return gen, active, err
	}

	var roomGen int64
	foundRoom := false
	const chunkSize = 500
	for start := 0; start < len(unique); start += chunkSize {
		chunk := unique[start:min(start+chunkSize, len(unique))]
		placeholders := strings.Repeat("?,", len(chunk))
		placeholders = placeholders[:len(placeholders)-1]
		args := make([]any, 0, 2+len(chunk))
		for _, id := range chunk {
			args = append(args, id)
		}
		args = append(args, tenantID, roomID)
		q := c.store.rebind(`
			SELECT r.membership_gen, rm.user_id
			FROM rooms r
			LEFT JOIN room_members rm
			  ON rm.tenant_id = r.tenant_id
			 AND rm.room_id = r.id
			 AND rm.user_id IN (` + placeholders + `)
			 AND ` + currentMemberSQL("rm") + `
			WHERE r.tenant_id = ? AND r.id = ?`)
		rows, err := c.store.db.QueryContext(ctx, q, args...)
		if err != nil {
			return 0, nil, err
		}
		chunkFound := false
		for rows.Next() {
			var gen int64
			var uid sql.NullString
			if err := rows.Scan(&gen, &uid); err != nil {
				_ = rows.Close()
				return 0, nil, err
			}
			chunkFound = true
			if !foundRoom || gen < roomGen {
				// If multiple chunks observe a concurrent bump, use the earliest verified gen
				// so clients from earlier chunks never claim a newer generation than they checked.
				roomGen = gen
			}
			foundRoom = true
			if uid.Valid && uid.String != "" {
				active[uid.String] = true
			}
		}
		if err := rows.Err(); err != nil {
			_ = rows.Close()
			return 0, nil, err
		}
		_ = rows.Close()
		if !chunkFound {
			return 0, nil, ErrNotFound
		}
	}
	return roomGen, active, nil
}

func (c *chatStore) UpdateRoom(ctx context.Context, tenantID, roomID, name, topic string) (*Room, error) {
	tenantID = normalizeTenant(tenantID)
	q := c.store.rebind(`UPDATE rooms SET name = ?, topic = ? WHERE tenant_id = ? AND id = ?`)
	res, err := c.store.db.ExecContext(ctx, q, name, topic, tenantID, roomID)
	if err := oneRow(res, err); err != nil {
		return nil, err
	}
	return c.GetRoom(ctx, tenantID, roomID)
}

func (c *chatStore) CloseRoom(ctx context.Context, tenantID, roomID string) (*Room, error) {
	tenantID = normalizeTenant(tenantID)
	ts := nowMilli()
	q := c.store.rebind(`UPDATE rooms SET closed_at = COALESCE(closed_at, ?) WHERE tenant_id = ? AND id = ?`)
	res, err := c.store.db.ExecContext(ctx, q, ts, tenantID, roomID)
	if err := oneRow(res, err); err != nil {
		return nil, err
	}
	return c.GetRoom(ctx, tenantID, roomID)
}

func (c *chatStore) AddRoomMember(ctx context.Context, m *RoomMember, actorID string) error {
	m.TenantID = normalizeTenant(m.TenantID)
	if m.Role == "" {
		m.Role = RoomRoleMember
	}
	if m.NotifyMode == "" {
		m.NotifyMode = "all"
	}
	if m.JoinedAt == 0 {
		m.JoinedAt = nowMilli()
	}
	tx, err := c.store.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback() }()

	if c.store.driver == "postgres" {
		// Match RemoveRoomMemberWithBots lock order (source room before derived meeting room,
		// rooms before room_members) so concurrent add/remove never deadlocks.
		var sourceRoom sql.NullString
		err := tx.QueryRowContext(ctx,
			`SELECT source_room_id FROM meetings WHERE tenant_id = $1 AND room_id = $2`,
			m.TenantID, m.RoomID,
		).Scan(&sourceRoom)
		if err != nil && !errorsIs(err, sql.ErrNoRows) {
			return err
		}
		if sourceRoom.Valid && sourceRoom.String != "" && sourceRoom.String != m.RoomID {
			if _, err := tx.ExecContext(ctx,
				`SELECT 1 FROM rooms WHERE tenant_id = $1 AND id = $2 FOR NO KEY UPDATE`,
				m.TenantID, sourceRoom.String,
			); err != nil {
				return err
			}
		}
		var roomID string
		err = tx.QueryRowContext(ctx,
			`SELECT id FROM rooms WHERE tenant_id = $1 AND id = $2 FOR NO KEY UPDATE`,
			m.TenantID, m.RoomID,
		).Scan(&roomID)
		if errorsIs(err, sql.ErrNoRows) {
			return ErrNotFound
		}
		if err != nil {
			return err
		}
	} else {
		if actorID != "" {
			if err := c.store.lockRoomWriterTx(ctx, tx, m.TenantID, m.RoomID); err != nil {
				return err
			}
		}
		var roomID string
		err := tx.QueryRowContext(ctx,
			c.store.rebind(`SELECT id FROM rooms WHERE tenant_id = ? AND id = ?`),
			m.TenantID, m.RoomID,
		).Scan(&roomID)
		if errorsIs(err, sql.ErrNoRows) {
			return ErrNotFound
		}
		if err != nil {
			return err
		}
	}
	if actorID != "" {
		if err := c.store.requireModeratorTx(ctx, tx, m.TenantID, m.RoomID, actorID); err != nil {
			return err
		}
	}

	// SQLite serializes this write. PostgreSQL holds the room and source/owner
	// memberships through insertion. A concurrent DELETE either wins first
	// or waits and includes this grant in its cascade.
	lock := ""
	if c.store.driver == "postgres" {
		lock = " FOR KEY SHARE"
	}
	q := c.store.rebind(`
		INSERT INTO room_members (tenant_id, room_id, user_id, role, last_read_seq, notify_mode, joined_at)
		SELECT ?, ?, ?, ?, ` + joinedReadSeq + `, ?, ?
		WHERE NOT EXISTS (SELECT 1 FROM meetings m WHERE m.tenant_id = ? AND m.room_id = ?
			AND m.source_room_id IS NOT NULL AND NOT EXISTS (SELECT 1 FROM room_members src
				WHERE src.tenant_id = m.tenant_id AND src.room_id = m.source_room_id AND src.user_id = ?` + lock + `))
		AND NOT EXISTS (SELECT 1 FROM agents a WHERE a.user_id = ?
			AND NOT EXISTS (SELECT 1 FROM room_members owner
				WHERE owner.tenant_id = ? AND owner.room_id = ? AND owner.user_id = a.owner_user_id` + lock + `))`)
	res, err := tx.ExecContext(ctx, q,
		m.TenantID, m.RoomID, m.UserID, m.Role, m.RoomID, m.NotifyMode, m.JoinedAt,
		m.TenantID, m.RoomID, m.UserID, m.UserID, m.TenantID, m.RoomID)
	if err := oneRow(res, uniqueError(err)); err != nil {
		return err
	}
	if err := tx.QueryRowContext(ctx,
		c.store.rebind(`UPDATE rooms SET membership_gen = membership_gen + 1 WHERE tenant_id = ? AND id = ? RETURNING membership_gen`),
		m.TenantID, m.RoomID,
	).Scan(&m.RoomMembershipGen); err != nil {
		return err
	}
	return tx.Commit()
}

func (c *chatStore) RemoveRoomMember(ctx context.Context, tenantID, roomID, userID string) (string, error) {
	changes, err := c.RemoveRoomMemberWithBots(ctx, tenantID, roomID, userID)
	if err != nil {
		return "", err
	}
	return changes[0].Promoted, nil
}

func (c *chatStore) RemoveRoomMemberWithBots(ctx context.Context, tenantID, roomID, userID string) ([]RoomDeparture, error) {
	return c.removeRoomMemberWithBots(ctx, tenantID, roomID, "", userID, false)
}

func (c *chatStore) RemoveRoomMemberRetiringCalls(ctx context.Context, tenantID, roomID, actorID, userID string) ([]RoomDeparture, error) {
	if actorID == "" {
		return nil, ErrNotRoomModerator
	}
	return c.removeRoomMemberWithBots(ctx, tenantID, roomID, actorID, userID, true)
}

// removeRoomMemberWithBots removes userID from roomID and its derived meeting room. With actorID,
// the actor must still moderate roomID once its lock is held.
func (c *chatStore) removeRoomMemberWithBots(ctx context.Context, tenantID, roomID, actorID, userID string, retireCalls bool) ([]RoomDeparture, error) {
	tenantID = normalizeTenant(tenantID)
	tx, err := c.store.db.BeginTx(ctx, nil)
	if err != nil {
		return nil, err
	}
	defer tx.Rollback()
	source, err := c.removeRoomMemberTx(ctx, tx, tenantID, roomID, actorID, userID)
	if err != nil {
		return nil, err
	}
	changes := []RoomDeparture{source}
	var derived string
	err = tx.QueryRowContext(ctx, c.store.rebind(`
		SELECT m.room_id FROM meetings m JOIN room_members rm
		ON rm.tenant_id=m.tenant_id AND rm.room_id=m.room_id
		WHERE m.tenant_id=? AND m.source_room_id=? AND rm.user_id=?`), tenantID, roomID, userID).Scan(&derived)
	if err == nil {
		change, err := c.removeRoomMemberTx(ctx, tx, tenantID, derived, "", userID)
		if err != nil {
			return nil, err
		}
		// Rejoining the channel later must not restore a former organizer grant.
		if _, err := tx.ExecContext(ctx, c.store.rebind(`UPDATE meetings SET organizer_sub=?
			WHERE tenant_id=? AND room_id=? AND organizer_sub=?`), change.Promoted, tenantID, derived, userID); err != nil {
			return nil, err
		}
		changes = append(changes, change)
	} else if !errors.Is(err, sql.ErrNoRows) {
		return nil, err
	}
	if retireCalls {
		// Any failure here aborts the removal: the membership stays and the caller retries.
		for _, change := range changes {
			for _, id := range change.RemovedIDs {
				if err := c.queueIssuedRemovalsTx(ctx, tx, `tenant_id=? AND room_id=? AND user_id=?`, tenantID, change.RoomID, id); err != nil {
					return nil, err
				}
			}
		}
	}
	return changes, tx.Commit()
}

func (c *chatStore) removeRoomMemberTx(ctx context.Context, tx *sql.Tx, tenantID, roomID, actorID, userID string) (RoomDeparture, error) {
	// Serializes concurrent removals, so two moderators leaving at once cannot both
	// see the other one stay. Allow foreign-key checks on concurrent inserts
	// while waiting for a membership lock held by AddRoomMember.
	if c.store.driver == "postgres" {
		var id string
		err := tx.QueryRowContext(ctx, c.store.rebind(`SELECT id FROM rooms WHERE tenant_id = ? AND id = ? FOR NO KEY UPDATE`), tenantID, roomID).Scan(&id)
		if errorsIs(err, sql.ErrNoRows) {
			return RoomDeparture{}, ErrNotFound
		}
		if err != nil {
			return RoomDeparture{}, err
		}
	} else if actorID != "" {
		if err := c.store.lockRoomWriterTx(ctx, tx, tenantID, roomID); err != nil {
			return RoomDeparture{}, err
		}
	}
	if actorID != "" {
		if err := c.store.requireModeratorTx(ctx, tx, tenantID, roomID, actorID); err != nil {
			return RoomDeparture{}, err
		}
	}
	if err := queueCallSeatsTx(ctx, c.store, tx, `call_seats.tenant_id=? AND call_seats.room_id=? AND call_seats.user_id=?`, tenantID, roomID, userID); err != nil {
		return RoomDeparture{}, err
	}
	res, err := tx.ExecContext(ctx, c.store.rebind(`DELETE FROM room_members WHERE tenant_id = ? AND room_id = ? AND user_id = ?`), tenantID, roomID, userID)
	if err := oneRow(res, err); err != nil {
		return RoomDeparture{}, err
	}

	// Remove any bots owned by the departing user from this room in the same transaction,
	// before checking moderator succession so an owned bot can neither linger nor be promoted.
	botRows, err := tx.QueryContext(ctx, c.store.rebind(`
		DELETE FROM room_members
		WHERE tenant_id = ? AND room_id = ?
		  AND user_id IN (SELECT user_id FROM agents WHERE owner_user_id = ?)
		RETURNING user_id`), tenantID, roomID, userID)
	if err != nil {
		return RoomDeparture{}, err
	}
	var removedBots []string
	for botRows.Next() {
		var botID string
		if err := botRows.Scan(&botID); err != nil {
			botRows.Close()
			return RoomDeparture{}, err
		}
		removedBots = append(removedBots, botID)
	}
	if err := errors.Join(botRows.Err(), botRows.Close()); err != nil {
		return RoomDeparture{}, err
	}
	for _, botID := range removedBots {
		if err := queueCallSeatsTx(ctx, c.store, tx, `call_seats.tenant_id=? AND call_seats.room_id=? AND call_seats.user_id=?`, tenantID, roomID, botID); err != nil {
			return RoomDeparture{}, err
		}
	}

	// Only active humans count: a suspended admin cannot moderate and a bot cannot manage meetings.
	var moderators int
	if err := tx.QueryRowContext(ctx, c.store.rebind(`
		SELECT COUNT(*) FROM room_members m JOIN users u ON u.id = m.user_id
		WHERE m.tenant_id = ? AND m.room_id = ? AND m.role IN (?, ?) AND u.status = 'active' AND u.role <> 'bot'`),
		tenantID, roomID, RoomRoleOwner, RoomRoleAdmin,
	).Scan(&moderators); err != nil {
		return RoomDeparture{}, err
	}
	var promoted string
	if moderators == 0 {
		err := tx.QueryRowContext(ctx, c.store.rebind(`
			SELECT m.user_id FROM room_members m JOIN users u ON u.id = m.user_id
			WHERE m.tenant_id = ? AND m.room_id = ? AND u.status = 'active' AND u.role <> 'bot'
			ORDER BY m.joined_at, m.user_id LIMIT 1`),
			tenantID, roomID,
		).Scan(&promoted)
		if err != nil && !errorsIs(err, sql.ErrNoRows) {
			return RoomDeparture{}, err
		}
		if promoted != "" {
			if _, err := tx.ExecContext(ctx, c.store.rebind(`
				UPDATE room_members SET role = ? WHERE tenant_id = ? AND room_id = ? AND user_id = ?`),
				RoomRoleOwner, tenantID, roomID, promoted,
			); err != nil {
				return RoomDeparture{}, err
			}
		}
	}
	var membershipGen int64
	if err := tx.QueryRowContext(ctx,
		c.store.rebind(`UPDATE rooms SET membership_gen = membership_gen + 1 WHERE tenant_id = ? AND id = ? RETURNING membership_gen`),
		tenantID, roomID,
	).Scan(&membershipGen); err != nil {
		return RoomDeparture{}, err
	}
	return RoomDeparture{RoomID: roomID, RemovedIDs: append([]string{userID}, removedBots...), Promoted: promoted, MembershipGen: membershipGen}, nil
}

func (c *chatStore) GetRoomMember(ctx context.Context, tenantID, roomID, userID string) (*RoomMember, error) {
	tenantID = normalizeTenant(tenantID)
	q := c.store.rebind(`
		SELECT rm.tenant_id, rm.room_id, rm.user_id, rm.role, rm.last_read_seq, rm.notify_mode, rm.joined_at, r.membership_gen
		FROM room_members rm
		INNER JOIN rooms r ON r.id = rm.room_id AND r.tenant_id = rm.tenant_id
		WHERE rm.tenant_id = ? AND rm.room_id = ? AND rm.user_id = ? AND ` + currentMemberSQL("rm"))
	var m RoomMember
	err := c.store.db.QueryRowContext(ctx, q, tenantID, roomID, userID).Scan(
		&m.TenantID, &m.RoomID, &m.UserID, &m.Role, &m.LastReadSeq, &m.NotifyMode, &m.JoinedAt, &m.RoomMembershipGen,
	)
	if errorsIs(err, sql.ErrNoRows) {
		return nil, ErrNotFound
	}
	if err != nil {
		return nil, err
	}
	return &m, nil
}

func (c *chatStore) ListRoomMembers(ctx context.Context, tenantID, roomID string) ([]*RoomMember, error) {
	tenantID = normalizeTenant(tenantID)
	q := c.store.rebind(`
		SELECT tenant_id, room_id, user_id, role, last_read_seq, notify_mode, joined_at
		FROM room_members WHERE tenant_id = ? AND room_id = ?
		ORDER BY joined_at ASC, user_id ASC`)
	// The primary: the list decides whose devices get a room's keys, so a lagging replica must not
	// leave out someone just added or name someone just removed.
	rows, err := c.store.db.QueryContext(ctx, q, tenantID, roomID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	out := make([]*RoomMember, 0)
	for rows.Next() {
		var m RoomMember
		if err := rows.Scan(
			&m.TenantID, &m.RoomID, &m.UserID, &m.Role, &m.LastReadSeq, &m.NotifyMode, &m.JoinedAt,
		); err != nil {
			return nil, err
		}
		out = append(out, &m)
	}
	return out, rows.Err()
}

// ResolveDMRoomPeerNames returns a map of roomID -> peer display name (falling back to username,
// and to selfID for a self-DM) for all named DM rooms in one batched SQL query.
func (c *chatStore) ResolveDMRoomPeerNames(ctx context.Context, tenantID, selfID string, roomIDs []string) (map[string]string, error) {
	out := make(map[string]string, len(roomIDs))
	if len(roomIDs) == 0 {
		return out, nil
	}
	tenantID = normalizeTenant(tenantID)
	placeholders := strings.Repeat("?,", len(roomIDs))
	placeholders = placeholders[:len(placeholders)-1]
	args := make([]any, 0, 1+len(roomIDs))
	args = append(args, tenantID)
	for _, id := range roomIDs {
		args = append(args, id)
	}
	q := c.store.rebind(`
		SELECT rm.room_id, rm.user_id, u.display_name, u.username
		FROM room_members rm
		INNER JOIN users u ON u.id = rm.user_id
		WHERE rm.tenant_id = ? AND rm.room_id IN (` + placeholders + `) AND ` + currentMemberSQL("rm") + `
		ORDER BY rm.joined_at ASC, rm.user_id ASC`)
	rows, err := c.store.db.QueryContext(ctx, q, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	hasPeer := make(map[string]bool, len(roomIDs))
	for rows.Next() {
		var roomID, userID, displayName, username string
		if err := rows.Scan(&roomID, &userID, &displayName, &username); err != nil {
			return nil, err
		}
		if hasPeer[roomID] {
			continue
		}
		name := displayName
		if name == "" {
			name = username
		}
		if userID != selfID {
			out[roomID] = name
			hasPeer[roomID] = true
		} else if _, exists := out[roomID]; !exists {
			out[roomID] = name
		}
	}
	return out, rows.Err()
}

func (c *chatStore) UpdateReadCursor(ctx context.Context, tenantID, roomID, userID string, seq int64) (int64, bool, error) {
	tenantID = normalizeTenant(tenantID)
	if seq < 0 {
		seq = 0
	}
	if c.store.driver == "postgres" {
		var cur int64
		var advanced bool
		err := c.store.db.QueryRowContext(ctx, `
			WITH target AS (
				SELECT rm.room_id, rm.user_id,
				       GREATEST(rm.last_read_seq, LEAST($1::bigint, r.last_seq)) AS next_seq
				FROM room_members rm
				INNER JOIN rooms r ON r.id = rm.room_id AND r.tenant_id = rm.tenant_id
				WHERE rm.tenant_id = $2 AND rm.room_id = $3 AND rm.user_id = $4
			),
			upd AS (
				UPDATE room_members rm
				SET last_read_seq = GREATEST(rm.last_read_seq, t.next_seq)
				FROM target t
				WHERE rm.tenant_id = $2 AND rm.room_id = t.room_id AND rm.user_id = t.user_id
				  AND t.next_seq > rm.last_read_seq
				RETURNING rm.last_read_seq
			)
			SELECT COALESCE((SELECT last_read_seq FROM upd), t.next_seq),
			       EXISTS (SELECT 1 FROM upd)
			FROM target t
		`, seq, tenantID, roomID, userID).Scan(&cur, &advanced)
		if errorsIs(err, sql.ErrNoRows) {
			return 0, false, ErrNotFound
		}
		if err != nil {
			return 0, false, err
		}
		return cur, advanced, nil
	}

	var roomLastSeq, currentRead int64
	err := c.store.db.QueryRowContext(ctx, c.store.rebind(`
		SELECT r.last_seq, rm.last_read_seq
		FROM room_members rm
		INNER JOIN rooms r ON r.id = rm.room_id AND r.tenant_id = rm.tenant_id
		WHERE rm.tenant_id = ? AND rm.room_id = ? AND rm.user_id = ?
	`), tenantID, roomID, userID).Scan(&roomLastSeq, &currentRead)
	if errorsIs(err, sql.ErrNoRows) {
		return 0, false, ErrNotFound
	}
	if err != nil {
		return 0, false, err
	}
	if seq > roomLastSeq {
		seq = roomLastSeq
	}
	if seq <= currentRead {
		return currentRead, false, nil
	}
	res, err := c.store.db.ExecContext(ctx, c.store.rebind(`
		UPDATE room_members
		SET last_read_seq = ?
		WHERE tenant_id = ? AND room_id = ? AND user_id = ? AND last_read_seq < ?
	`), seq, tenantID, roomID, userID, seq)
	if err != nil {
		return 0, false, err
	}
	n, _ := res.RowsAffected()
	if n > 0 {
		return seq, true, nil
	}
	if err := c.store.db.QueryRowContext(ctx, c.store.rebind(`
		SELECT last_read_seq FROM room_members WHERE tenant_id = ? AND room_id = ? AND user_id = ?
	`), tenantID, roomID, userID).Scan(&currentRead); err != nil {
		if errorsIs(err, sql.ErrNoRows) {
			return 0, false, ErrNotFound
		}
		return 0, false, err
	}
	return currentRead, false, nil
}

// ---------------------------------------------------------------------
// Messages & Reactions
// ---------------------------------------------------------------------

const messageColumns = `id, tenant_id, room_id, seq, sender_id, sender_name, reply_to_id, encoding, body, original_body, edited_at, deleted_at, idempotency_key, created_at, ` + erasingMessage + ` AS erasing`

const messageColumnsM = `m.id, m.tenant_id, m.room_id, m.seq, m.sender_id, m.sender_name, m.reply_to_id, m.encoding, m.body, m.original_body, m.edited_at, m.deleted_at, m.idempotency_key, m.created_at, ` + erasingMessageM

func scanMessageWithRoomGen(row interface{ Scan(...any) error }) (*Message, error) {
	var m Message
	var replyTo, idemKey sql.NullString
	var editedAt, deletedAt, erasing sql.NullInt64
	err := row.Scan(
		&m.ID, &m.TenantID, &m.RoomID, &m.Seq, &m.SenderID, &m.SenderName,
		&replyTo, &m.Encoding, &m.Body, &m.OriginalBody, &editedAt, &deletedAt, &idemKey, &m.CreatedAt,
		&erasing, &m.RoomMembershipGen,
	)
	if err != nil {
		return nil, err
	}
	m.ReplyToID = replyTo.String
	m.IdempotencyKey = idemKey.String
	if editedAt.Valid {
		v := editedAt.Int64
		m.EditedAt = &v
	}
	if deletedAt.Valid {
		v := deletedAt.Int64
		m.DeletedAt = &v
	}
	m.hideErasing(erasing)
	return &m, nil
}

func scanMessage(row interface{ Scan(...any) error }) (*Message, error) {
	var m Message
	var replyTo, idemKey sql.NullString
	var editedAt, deletedAt, erasing sql.NullInt64
	err := row.Scan(
		&m.ID, &m.TenantID, &m.RoomID, &m.Seq, &m.SenderID, &m.SenderName,
		&replyTo, &m.Encoding, &m.Body, &m.OriginalBody, &editedAt, &deletedAt, &idemKey, &m.CreatedAt,
		&erasing,
	)
	if err != nil {
		return nil, err
	}
	m.ReplyToID = replyTo.String
	m.IdempotencyKey = idemKey.String
	if editedAt.Valid {
		v := editedAt.Int64
		m.EditedAt = &v
	}
	if deletedAt.Valid {
		v := deletedAt.Int64
		m.DeletedAt = &v
	}
	m.hideErasing(erasing)
	return &m, nil
}

func (c *chatStore) CreateMessage(ctx context.Context, p CreateMessageParams) (*Message, bool, error) {
	tenantID := normalizeTenant(p.TenantID)
	encoding := p.Encoding
	if encoding == "" {
		encoding = MessageEncodingPlainV1
	}
	msgID := p.ID
	if msgID == "" {
		msgID = "msg_" + uuid.Must(uuid.NewV7()).String()
	}

	// Deduplicate requested attachment IDs while preserving order.
	attIDs := make([]string, 0, len(p.AttachmentIDs))
	seenAtt := make(map[string]struct{}, len(p.AttachmentIDs))
	for _, rawID := range p.AttachmentIDs {
		id := strings.TrimSpace(rawID)
		if id == "" {
			continue
		}
		if _, dup := seenAtt[id]; dup {
			continue
		}
		seenAtt[id] = struct{}{}
		attIDs = append(attIDs, id)
	}

	// Fast path on PostgreSQL for standard messages without reply or attachments: lock the
	// rooms row first (FOR NO KEY UPDATE), verify active membership in a separate READ COMMITTED
	// statement snapshot, then collapse sequence bump, message insert, and sender read cursor
	// update into one CTE statement inside the same transaction.
	if c.store.driver == "postgres" && len(attIDs) == 0 && p.ReplyToID == "" && !p.SkipMemberCheck {
		return c.createMessageFastPG(ctx, tenantID, msgID, encoding, p)
	}

	tx, err := c.store.db.BeginTx(ctx, nil)
	if err != nil {
		return nil, false, err
	}
	defer func() { _ = tx.Rollback() }()

	// Lock the rooms row before checking membership so any concurrent RemoveRoomMemberWithBots
	// commits first and the subsequent membership query observes its deletions under READ COMMITTED.
	roomLockSQL := `SELECT closed_at FROM rooms WHERE tenant_id = ? AND id = ?`
	if c.store.driver == "postgres" {
		roomLockSQL += ` FOR NO KEY UPDATE`
	}
	var closedAt sql.NullInt64
	if err := tx.QueryRowContext(ctx, c.store.rebind(roomLockSQL), tenantID, p.RoomID).Scan(&closedAt); err != nil {
		if errorsIs(err, sql.ErrNoRows) {
			return nil, false, ErrNotFound
		}
		return nil, false, err
	}

	// Check membership before closed_at so non-members receive ErrNotFound rather than ErrRoomClosed.
	if !p.SkipMemberCheck {
		if err := c.store.requireMemberTx(ctx, tx, tenantID, p.RoomID, p.SenderID); err != nil {
			return nil, false, err
		}
	}
	if closedAt.Valid {
		return nil, false, ErrRoomClosed
	}

	// Idempotency deduplication before incrementing room sequence number.
	if p.IdempotencyKey != "" {
		existing, err := scanMessage(tx.QueryRowContext(ctx,
			c.store.rebind(`SELECT `+messageColumns+` FROM messages WHERE tenant_id = ? AND room_id = ? AND sender_id = ? AND idempotency_key = ?`),
			tenantID, p.RoomID, p.SenderID, p.IdempotencyKey,
		))
		if err == nil {
			if err := c.attachReactions(ctx, tx, []*Message{existing}); err != nil {
				return nil, false, err
			}
			if err := c.attachAttachments(ctx, tx, []*Message{existing}); err != nil {
				return nil, false, err
			}
			return existing, false, nil
		}
		if !errorsIs(err, sql.ErrNoRows) {
			return nil, false, err
		}
	}

	if p.ReplyToID != "" {
		var one int
		err := tx.QueryRowContext(ctx,
			c.store.rebind(`SELECT 1 FROM messages WHERE tenant_id = ? AND room_id = ? AND id = ?`),
			tenantID, p.RoomID, p.ReplyToID,
		).Scan(&one)
		if errorsIs(err, sql.ErrNoRows) {
			return nil, false, ErrReplyNotFound
		}
		if err != nil {
			return nil, false, err
		}
	}

	var seq, membershipGen int64
	if err := tx.QueryRowContext(ctx,
		c.store.rebind(`UPDATE rooms SET last_seq = last_seq + 1 WHERE tenant_id = ? AND id = ? RETURNING last_seq, membership_gen`),
		tenantID, p.RoomID,
	).Scan(&seq, &membershipGen); err != nil {
		return nil, false, err
	}

	createdAt := nowMilli()
	qInsert := c.store.rebind(`
		INSERT INTO messages (id, tenant_id, room_id, seq, sender_id, sender_name, reply_to_id, encoding, body, idempotency_key, created_at)
		VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`)
	if _, err := tx.ExecContext(ctx, qInsert,
		msgID, tenantID, p.RoomID, seq, p.SenderID, p.SenderName,
		nullString(p.ReplyToID), encoding, p.Body, nullString(p.IdempotencyKey), createdAt,
	); err != nil {
		return nil, false, uniqueError(err)
	}

	var linkedAttachments []Attachment
	if len(attIDs) > 0 {
		qLink := c.store.rebind(`
			UPDATE attachments
			SET message_id = ?
			WHERE tenant_id = ? AND room_id = ? AND uploader_id = ? AND message_id IS NULL AND id = ?`)
		qFetch := c.store.rebind(`SELECT ` + attachmentColumns + ` FROM attachments WHERE tenant_id = ? AND id = ?`)
		linkedAttachments = make([]Attachment, 0, len(attIDs))
		for _, attID := range attIDs {
			res, err := tx.ExecContext(ctx, qLink, msgID, tenantID, p.RoomID, p.SenderID, attID)
			if err != nil {
				return nil, false, err
			}
			n, err := res.RowsAffected()
			if err != nil {
				return nil, false, err
			}
			if n != 1 {
				return nil, false, ErrAttachmentInvalid
			}
			att, err := scanAttachment(tx.QueryRowContext(ctx, qFetch, tenantID, attID))
			if err != nil {
				return nil, false, err
			}
			linkedAttachments = append(linkedAttachments, *att)
		}
	}

	// Advance sender's own read cursor to the message they just sent.
	if !p.SkipMemberCheck {
		_, _ = tx.ExecContext(ctx,
			c.store.rebind(`UPDATE room_members SET last_read_seq = CASE WHEN last_read_seq < ? THEN ? ELSE last_read_seq END WHERE tenant_id = ? AND room_id = ? AND user_id = ?`),
			seq, seq, tenantID, p.RoomID, p.SenderID,
		)
	}

	if err := tx.Commit(); err != nil {
		return nil, false, err
	}

	return &Message{
		ID:                msgID,
		TenantID:          tenantID,
		RoomID:            p.RoomID,
		Seq:               seq,
		SenderID:          p.SenderID,
		SenderName:        p.SenderName,
		ReplyToID:         p.ReplyToID,
		Encoding:          encoding,
		Body:              p.Body,
		IdempotencyKey:    p.IdempotencyKey,
		RoomMembershipGen: membershipGen,
		CreatedAt:         createdAt,
		Attachments:       linkedAttachments,
	}, true, nil
}

func (c *chatStore) createMessageFastPG(ctx context.Context, tenantID, msgID, encoding string, p CreateMessageParams) (*Message, bool, error) {
	tx, err := c.store.db.BeginTx(ctx, nil)
	if err != nil {
		return nil, false, err
	}
	defer func() { _ = tx.Rollback() }()

	// Lock the rooms row first so any concurrent RemoveRoomMemberWithBots / EraseUser /
	// CloseMeeting commits before we take a fresh READ COMMITTED snapshot for membership.
	var closedAt sql.NullInt64
	if err := tx.QueryRowContext(ctx,
		`SELECT closed_at FROM rooms WHERE tenant_id = $1 AND id = $2 FOR NO KEY UPDATE`,
		tenantID, p.RoomID,
	).Scan(&closedAt); err != nil {
		if errorsIs(err, sql.ErrNoRows) {
			return nil, false, ErrNotFound
		}
		return nil, false, err
	}

	// Verify active membership in a separate statement after the room row lock is held.
	if err := c.store.requireMemberTx(ctx, tx, tenantID, p.RoomID, p.SenderID); err != nil {
		return nil, false, err
	}
	if closedAt.Valid {
		return nil, false, ErrRoomClosed
	}

	// Idempotency deduplication before incrementing room sequence number.
	if p.IdempotencyKey != "" {
		existing, err := scanMessage(tx.QueryRowContext(ctx,
			`SELECT `+messageColumns+` FROM messages WHERE tenant_id = $1 AND room_id = $2 AND sender_id = $3 AND idempotency_key = $4`,
			tenantID, p.RoomID, p.SenderID, p.IdempotencyKey,
		))
		if err == nil {
			if err := c.attachReactions(ctx, tx, []*Message{existing}); err != nil {
				return nil, false, err
			}
			if err := c.attachAttachments(ctx, tx, []*Message{existing}); err != nil {
				return nil, false, err
			}
			return existing, false, nil
		}
		if !errorsIs(err, sql.ErrNoRows) {
			return nil, false, err
		}
	}

	createdAt := nowMilli()
	var seq, membershipGen int64
	if err := tx.QueryRowContext(ctx, `
		WITH bumped AS (
			UPDATE rooms
			SET last_seq = last_seq + 1
			WHERE tenant_id = $1 AND id = $2
			RETURNING last_seq, membership_gen
		),
		inserted AS (
			INSERT INTO messages (id, tenant_id, room_id, seq, sender_id, sender_name, reply_to_id, encoding, body, idempotency_key, created_at)
			SELECT $4, $1, $2, b.last_seq, $3, $5, NULL, $6, $7, NULLIF($8, ''), $9
			FROM bumped b
			RETURNING seq
		),
		cursor_upd AS (
			UPDATE room_members
			SET last_read_seq = GREATEST(last_read_seq, (SELECT seq FROM inserted))
			WHERE tenant_id = $1 AND room_id = $2 AND user_id = $3
			  AND last_read_seq < (SELECT seq FROM inserted)
		)
		SELECT
			(SELECT seq FROM inserted),
			(SELECT membership_gen FROM bumped)
	`, tenantID, p.RoomID, p.SenderID, msgID, p.SenderName, encoding, p.Body, p.IdempotencyKey, createdAt).Scan(&seq, &membershipGen); err != nil {
		return nil, false, uniqueError(err)
	}

	if err := tx.Commit(); err != nil {
		return nil, false, err
	}

	return &Message{
		ID:                msgID,
		TenantID:          tenantID,
		RoomID:            p.RoomID,
		Seq:               seq,
		SenderID:          p.SenderID,
		SenderName:        p.SenderName,
		Encoding:          encoding,
		Body:              p.Body,
		IdempotencyKey:    p.IdempotencyKey,
		RoomMembershipGen: membershipGen,
		CreatedAt:         createdAt,
	}, true, nil
}

func (c *chatStore) MessageStates(ctx context.Context, tenantID, userID string, ids, rooms []string) ([]MessageState, error) {
	out := []MessageState{}
	if len(ids) == 0 {
		return out, nil
	}
	tenantID = normalizeTenant(tenantID)
	args := []any{tenantID, userID}
	for _, id := range ids {
		args = append(args, id)
	}
	q := c.store.rebind(`SELECT m.id, m.room_id, COALESCE(m.deleted_at, ` + erasingMessageM + `), m.edited_at FROM messages m
		JOIN room_members rm ON rm.tenant_id = m.tenant_id AND rm.room_id = m.room_id
		WHERE m.tenant_id = ? AND rm.user_id = ? AND ` + currentMemberSQL("rm") + ` AND m.id IN (?` + strings.Repeat(", ?", len(ids)-1) + `)`)
	rows, err := c.store.db.QueryContext(ctx, q, args...) // the primary: a lagging replica could vouch for a deleted message
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	for rows.Next() {
		var s MessageState
		var deleted, edited sql.NullInt64
		if err := rows.Scan(&s.ID, &s.RoomID, &deleted, &edited); err != nil {
			return nil, err
		}
		s.Deleted, s.EditedAt = deleted.Valid, edited.Int64
		out = append(out, s)
	}
	if err := errors.Join(rows.Err(), rows.Close()); err != nil || len(out) == len(ids) || len(rooms) != len(ids) {
		return out, err
	}
	lost, err := c.lostStates(ctx, tenantID, userID, ids, rooms, out)
	return append(out, lost...), err
}

func (c *chatStore) GetMessage(ctx context.Context, tenantID, roomID, messageID string) (*Message, error) {
	tenantID = normalizeTenant(tenantID)
	q := c.store.rebind(`SELECT ` + messageColumns + ` FROM messages WHERE tenant_id = ? AND room_id = ? AND id = ?`)
	m, err := scanMessage(c.store.db.QueryRowContext(ctx, q, tenantID, roomID, messageID))
	if errorsIs(err, sql.ErrNoRows) {
		return nil, ErrNotFound
	}
	if err != nil {
		return nil, err
	}
	if err := c.attachReactions(ctx, c.store.db, []*Message{m}); err != nil {
		return nil, err
	}
	if err := c.attachAttachments(ctx, c.store.db, []*Message{m}); err != nil {
		return nil, err
	}
	return m, nil
}

func (c *chatStore) ListMessages(ctx context.Context, q MessagePageQuery) ([]*Message, bool, error) {
	tenantID := normalizeTenant(q.TenantID)
	limit := q.Limit
	if limit <= 0 {
		limit = 50
	}
	if limit > 100 {
		limit = 100
	}
	fetchLimit := limit + 1

	var (
		db      *sql.DB
		sqlText string
		args    []any
		reverse bool
	)

	switch {
	case q.AfterSeq > 0:
		// Live reconnect catch-up hits the primary so replica lag never misses a just-notified message.
		db = c.store.db
		sqlText = `SELECT ` + messageColumns + ` FROM messages WHERE tenant_id = ? AND room_id = ? AND seq > ? ORDER BY seq ASC LIMIT ?`
		args = []any{tenantID, q.RoomID, q.AfterSeq, fetchLimit}
	case q.BeforeSeq > 0:
		// Historical scrollback hits the read replica when configured.
		db = c.store.read()
		sqlText = `SELECT ` + messageColumns + ` FROM messages WHERE tenant_id = ? AND room_id = ? AND seq < ? ORDER BY seq DESC LIMIT ?`
		args = []any{tenantID, q.RoomID, q.BeforeSeq, fetchLimit}
		reverse = true
	default:
		db = c.store.read()
		sqlText = `SELECT ` + messageColumns + ` FROM messages WHERE tenant_id = ? AND room_id = ? ORDER BY seq DESC LIMIT ?`
		args = []any{tenantID, q.RoomID, fetchLimit}
		reverse = true
	}
	if q.Primary {
		db = c.store.db
	}

	rows, err := db.QueryContext(ctx, c.store.rebind(sqlText), args...)
	if err != nil {
		return nil, false, err
	}
	defer rows.Close()

	msgs := make([]*Message, 0, limit)
	for rows.Next() {
		m, err := scanMessage(rows)
		if err != nil {
			return nil, false, err
		}
		msgs = append(msgs, m)
	}
	if err := rows.Err(); err != nil {
		return nil, false, err
	}

	hasMore := len(msgs) > limit
	if hasMore {
		msgs = msgs[:limit]
	}
	if reverse {
		slices.Reverse(msgs)
	}

	if err := c.attachReactions(ctx, db, msgs); err != nil {
		return nil, false, err
	}
	if err := c.attachAttachments(ctx, db, msgs); err != nil {
		return nil, false, err
	}
	return msgs, hasMore, nil
}

// ListMemberMessagesAfter is ListMessages for a live catch-up (q.AfterSeq > 0) by userID, with
// GetRoomMember's membership check in the same primary statement: ErrNotFound, and no message,
// unless userID is a current member of the room; a member with nothing new gets an empty list.
func (c *chatStore) ListMemberMessagesAfter(ctx context.Context, q MessagePageQuery, userID string) ([]*Message, bool, error) {
	if q.AfterSeq <= 0 {
		return nil, false, ErrInvalidInput
	}
	tenantID := normalizeTenant(q.TenantID)
	limit := q.Limit
	if limit <= 0 {
		limit = 50
	}
	if limit > 100 {
		limit = 100
	}
	// The membership row carries the page: none for a non-member, one with NULL message
	// columns for a member with nothing new. The page is limited before the join.
	rows, err := c.store.db.QueryContext(ctx, c.store.rebind(`
		SELECT `+messageColumnsM+`
		FROM room_members rm
		INNER JOIN rooms r ON r.id = rm.room_id AND r.tenant_id = rm.tenant_id
		LEFT JOIN (
			SELECT `+messageColumns+` FROM messages
			WHERE tenant_id = ? AND room_id = ? AND seq > ?
			ORDER BY seq ASC LIMIT ?
		) m ON 1 = 1
		WHERE rm.tenant_id = ? AND rm.room_id = ? AND rm.user_id = ? AND `+currentMemberSQL("rm")+`
		ORDER BY m.seq ASC`),
		tenantID, q.RoomID, q.AfterSeq, limit+1, tenantID, q.RoomID, userID)
	if err != nil {
		return nil, false, err
	}
	defer rows.Close()
	member := false
	msgs := make([]*Message, 0, limit)
	for rows.Next() {
		member = true
		m, err := scanMessageOrNone(rows)
		if err != nil {
			return nil, false, err
		}
		if m != nil {
			msgs = append(msgs, m)
		}
	}
	if err := rows.Err(); err != nil {
		return nil, false, err
	}
	if !member {
		return nil, false, ErrNotFound
	}
	hasMore := len(msgs) > limit
	if hasMore {
		msgs = msgs[:limit]
	}
	if err := c.attachReactions(ctx, c.store.db, msgs); err != nil {
		return nil, false, err
	}
	if err := c.attachAttachments(ctx, c.store.db, msgs); err != nil {
		return nil, false, err
	}
	return msgs, hasMore, nil
}

// scanMessageOrNone is scanMessage for a row whose message columns may all be NULL (an outer
// join that found none): then it returns nil.
func scanMessageOrNone(row interface{ Scan(...any) error }) (*Message, error) {
	var id, tenantID, roomID, senderID, senderName, replyTo, encoding, body, originalBody, idemKey sql.NullString
	var seq, editedAt, deletedAt, createdAt, erasing sql.NullInt64
	if err := row.Scan(&id, &tenantID, &roomID, &seq, &senderID, &senderName,
		&replyTo, &encoding, &body, &originalBody, &editedAt, &deletedAt, &idemKey, &createdAt, &erasing); err != nil {
		return nil, err
	}
	if !id.Valid {
		return nil, nil
	}
	m := &Message{ID: id.String, TenantID: tenantID.String, RoomID: roomID.String, Seq: seq.Int64,
		SenderID: senderID.String, SenderName: senderName.String, ReplyToID: replyTo.String,
		Encoding: encoding.String, Body: body.String, OriginalBody: originalBody.String,
		IdempotencyKey: idemKey.String, CreatedAt: createdAt.Int64}
	if editedAt.Valid {
		v := editedAt.Int64
		m.EditedAt = &v
	}
	if deletedAt.Valid {
		v := deletedAt.Int64
		m.DeletedAt = &v
	}
	m.hideErasing(erasing)
	return m, nil
}

// EditMessage replaces the sender's message body. An edit may change the encoding: a message
// sent before encryption is edited into an e2ee_room_v1 envelope.
func (c *chatStore) EditMessage(ctx context.Context, tenantID, roomID, messageID, actorID, newBody, encoding string, expected *int64) (*Message, error) {
	tenantID = normalizeTenant(tenantID)
	tx, err := c.store.db.BeginTx(ctx, nil)
	if err != nil {
		return nil, err
	}
	defer func() { _ = tx.Rollback() }()
	// From the commit of an erasure's first step the message below reads as deleted.
	if err := c.store.holdRoomTx(ctx, tx, tenantID, roomID, false); err != nil {
		return nil, err
	}

	m, err := scanMessageWithRoomGen(tx.QueryRowContext(ctx,
		c.store.rebind(`SELECT `+messageColumnsM+`, r.membership_gen FROM messages m INNER JOIN rooms r ON r.tenant_id = m.tenant_id AND r.id = m.room_id WHERE m.tenant_id = ? AND m.room_id = ? AND m.id = ?`),
		tenantID, roomID, messageID,
	))
	if errorsIs(err, sql.ErrNoRows) {
		return nil, ErrNotFound
	}
	if err != nil {
		return nil, err
	}
	if m.SenderID != actorID {
		return nil, ErrForbidden
	}
	if m.DeletedAt != nil {
		return nil, ErrNotFound
	}

	// One statement, so a concurrent delete or erase always wins: a tombstone is never written to.
	// The first envelope of an encrypted message with files keeps their keys (an edit replaces only
	// the text, so they are never sealed again for later room members). Only a genuine first
	// envelope is kept: never one of a message edited before, whose body is already an edit.
	// edited_at only moves forward, even for two edits in one millisecond, so clients can order
	// every version; the sender and the expected version are checked in the same statement.
	now := nowMilli()
	var editedAt int64
	args := []any{newBody, encoding, now, now, MessageEncodingE2EERoomV1, tenantID, roomID, messageID, actorID}
	unchanged := ""
	if expected != nil {
		unchanged = ` AND COALESCE(edited_at, 0) = ?`
		args = append(args, *expected)
	}
	err = tx.QueryRowContext(ctx, c.store.rebind(`UPDATE messages SET body = ?, encoding = ?,
		edited_at = CASE WHEN edited_at IS NOT NULL AND edited_at >= ? THEN edited_at + 1 ELSE ? END,
		original_body = CASE WHEN original_body = '' AND edited_at IS NULL AND encoding = ?
			AND EXISTS (SELECT 1 FROM attachments a WHERE a.tenant_id = messages.tenant_id AND a.room_id = messages.room_id AND a.message_id = messages.id)
			THEN body ELSE original_body END
		WHERE tenant_id = ? AND room_id = ? AND id = ? AND sender_id = ? AND deleted_at IS NULL`+unchanged+`
		RETURNING original_body, edited_at`),
		args...,
	).Scan(&m.OriginalBody, &editedAt)
	if errorsIs(err, sql.ErrNoRows) && expected != nil {
		// Edited meanwhile, or deleted: only a message still there can be another version.
		err = tx.QueryRowContext(ctx, c.store.rebind(`SELECT id FROM messages WHERE tenant_id = ? AND room_id = ? AND id = ? AND deleted_at IS NULL`),
			tenantID, roomID, messageID).Scan(new(string))
		if err == nil {
			return nil, ErrMessageChanged
		}
	}
	if errorsIs(err, sql.ErrNoRows) {
		return nil, ErrNotFound
	}
	if err != nil {
		return nil, err
	}
	if err := c.attachAttachments(ctx, tx, []*Message{m}); err != nil {
		return nil, err
	}
	if err := c.attachReactions(ctx, tx, []*Message{m}); err != nil {
		return nil, err
	}
	if err := tx.Commit(); err != nil {
		return nil, err
	}

	m.Body = newBody
	m.Encoding = encoding
	m.EditedAt = &editedAt
	return m, nil
}

func (c *chatStore) DeleteMessage(ctx context.Context, tenantID, roomID, messageID, actorID string, allowModerator bool) (*Message, error) {
	tenantID = normalizeTenant(tenantID)
	tx, err := c.store.db.BeginTx(ctx, nil)
	if err != nil {
		return nil, err
	}
	defer func() { _ = tx.Rollback() }()

	m, err := scanMessageWithRoomGen(tx.QueryRowContext(ctx,
		c.store.rebind(`SELECT `+messageColumnsM+`, r.membership_gen FROM messages m INNER JOIN rooms r ON r.tenant_id = m.tenant_id AND r.id = m.room_id WHERE m.tenant_id = ? AND m.room_id = ? AND m.id = ?`),
		tenantID, roomID, messageID,
	))
	if errorsIs(err, sql.ErrNoRows) {
		return nil, ErrNotFound
	}
	if err != nil {
		return nil, err
	}
	if m.SenderID != actorID && !allowModerator {
		return nil, ErrForbidden
	}

	deletedAt := nowMilli()
	if m.DeletedAt != nil {
		deletedAt = *m.DeletedAt
	} else {
		if _, err := tx.ExecContext(ctx,
			c.store.rebind(`UPDATE messages SET body = '', original_body = '', deleted_at = ? WHERE tenant_id = ? AND room_id = ? AND id = ?`),
			deletedAt, tenantID, roomID, messageID,
		); err != nil {
			return nil, err
		}
		if err := c.retainVersionsTx(ctx, tx, `a.tenant_id = ? AND a.room_id = ? AND a.message_id = ?`, tenantID, roomID, messageID); err != nil {
			return nil, err
		}
		// A file without an object version keeps no copy: its delete is queued with its row's
		// removal, so the sweep retries a failed one. A versioned file is only hidden, never queued.
		if _, err := tx.ExecContext(ctx,
			c.store.rebind(`INSERT INTO pending_blob_deletes (tenant_id, blob_key, user_id, not_before, uploader_id)
				SELECT tenant_id, blob_key, '', 0, uploader_id FROM attachments
				WHERE tenant_id = ? AND room_id = ? AND message_id = ? AND version_id = ''
				ON CONFLICT (tenant_id, blob_key) DO NOTHING`),
			tenantID, roomID, messageID,
		); err != nil {
			return nil, err
		}
		if _, err := tx.ExecContext(ctx,
			c.store.rebind(`DELETE FROM attachments WHERE tenant_id = ? AND room_id = ? AND message_id = ?`),
			tenantID, roomID, messageID,
		); err != nil {
			return nil, err
		}
	}
	if err := tx.Commit(); err != nil {
		return nil, err
	}

	m.Body = ""
	m.OriginalBody = ""
	m.DeletedAt = &deletedAt
	m.Attachments = nil
	return m, nil
}

// AddReaction refuses (ErrNotFound) somebody who is not a member any more: a reaction written after
// their erasure listed its work would stay for good.
func (c *chatStore) AddReaction(ctx context.Context, tenantID, roomID, messageID, userID, emoji string) error {
	tenantID = normalizeTenant(tenantID)
	tx, err := c.store.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback() }()
	if err := c.store.holdRoomTx(ctx, tx, tenantID, roomID, true); err != nil {
		return err
	}
	if err := c.store.requireMemberTx(ctx, tx, tenantID, roomID, userID); err != nil {
		return err
	}
	// Confirm message exists in this room & tenant and isn't deleted.
	var deletedAt sql.NullInt64
	err = tx.QueryRowContext(ctx,
		c.store.rebind(`SELECT COALESCE(deleted_at, `+erasingMessage+`) FROM messages WHERE tenant_id = ? AND room_id = ? AND id = ?`),
		tenantID, roomID, messageID,
	).Scan(&deletedAt)
	if errorsIs(err, sql.ErrNoRows) || deletedAt.Valid {
		return ErrNotFound
	}
	if err != nil {
		return err
	}

	q := c.store.rebind(`
		INSERT INTO message_reactions (message_id, user_id, emoji, created_at)
		VALUES (?, ?, ?, ?)
		ON CONFLICT (message_id, user_id, emoji) DO NOTHING`)
	if _, err := tx.ExecContext(ctx, q, messageID, userID, emoji, nowMilli()); err != nil {
		return err
	}
	return tx.Commit()
}

func (c *chatStore) RemoveReaction(ctx context.Context, tenantID, roomID, messageID, userID, emoji string) error {
	tenantID = normalizeTenant(tenantID)
	// Verify message belongs to room & tenant.
	var exists int
	if err := c.store.db.QueryRowContext(ctx,
		c.store.rebind(`SELECT 1 FROM messages WHERE tenant_id = ? AND room_id = ? AND id = ?`),
		tenantID, roomID, messageID,
	).Scan(&exists); err != nil {
		if errorsIs(err, sql.ErrNoRows) {
			return ErrNotFound
		}
		return err
	}

	q := c.store.rebind(`DELETE FROM message_reactions WHERE message_id = ? AND user_id = ? AND emoji = ?`)
	_, err := c.store.db.ExecContext(ctx, q, messageID, userID, emoji)
	return err
}

type rowQueryer interface {
	QueryContext(ctx context.Context, query string, args ...any) (*sql.Rows, error)
}

func (c *chatStore) attachReactions(ctx context.Context, db rowQueryer, msgs []*Message) error {
	if len(msgs) == 0 {
		return nil
	}
	byID := make(map[string]*Message, len(msgs))
	placeholders := make([]string, len(msgs))
	args := make([]any, len(msgs))
	for i, m := range msgs {
		byID[m.ID] = m
		placeholders[i] = "?"
		args[i] = m.ID
	}

	sqlText := fmt.Sprintf(
		`SELECT message_id, emoji, user_id FROM message_reactions WHERE message_id IN (%s) AND NOT EXISTS (SELECT 1 FROM user_erasure_rooms er WHERE er.actor_id = message_reactions.user_id AND er.room_id = '') ORDER BY created_at ASC`,
		strings.Join(placeholders, ","),
	)
	rows, err := db.QueryContext(ctx, c.store.rebind(sqlText), args...)
	if err != nil {
		return err
	}
	defer rows.Close()

	// message_id -> emoji -> ordered userIDs
	type emojiEntry struct {
		emoji string
		users []string
	}
	grouped := make(map[string][]*emojiEntry, len(msgs))
	index := make(map[string]map[string]*emojiEntry, len(msgs))

	for rows.Next() {
		var msgID, emoji, userID string
		if err := rows.Scan(&msgID, &emoji, &userID); err != nil {
			return err
		}
		mIdx := index[msgID]
		if mIdx == nil {
			mIdx = make(map[string]*emojiEntry)
			index[msgID] = mIdx
		}
		entry := mIdx[emoji]
		if entry == nil {
			entry = &emojiEntry{emoji: emoji}
			mIdx[emoji] = entry
			grouped[msgID] = append(grouped[msgID], entry)
		}
		entry.users = append(entry.users, userID)
	}
	if err := rows.Err(); err != nil {
		return err
	}

	for msgID, entries := range grouped {
		m := byID[msgID]
		m.Reactions = make([]ReactionSummary, 0, len(entries))
		for _, e := range entries {
			m.Reactions = append(m.Reactions, ReactionSummary{
				Emoji:   e.emoji,
				UserIDs: e.users,
				Count:   len(e.users),
			})
		}
	}
	return nil
}

// ---------------------------------------------------------------------
// Attachments
// ---------------------------------------------------------------------

const attachmentColumns = `id, tenant_id, room_id, message_id, uploader_id, blob_key, filename, mime_type, size_bytes, sha256_hex, created_at, version_id`

func scanAttachment(row interface{ Scan(...any) error }) (*Attachment, error) {
	var (
		a     Attachment
		msgID sql.NullString
	)
	if err := row.Scan(
		&a.ID, &a.TenantID, &a.RoomID, &msgID, &a.UploaderID,
		&a.BlobKey, &a.Filename, &a.MimeType, &a.SizeBytes, &a.SHA256Hex, &a.CreatedAt, &a.VersionID,
	); err != nil {
		return nil, err
	}
	a.MessageID = msgID.String
	return &a, nil
}

func (c *chatStore) CreateAttachment(ctx context.Context, a *Attachment) error {
	a.TenantID = normalizeTenant(a.TenantID)
	if a.ID == "" {
		a.ID = "att_" + uuid.Must(uuid.NewV7()).String()
	}
	if a.BlobKey == "" {
		a.BlobKey = a.ID
	}
	if a.CreatedAt == 0 {
		a.CreatedAt = nowMilli()
	}
	q := c.store.rebind(`
		INSERT INTO attachments (id, tenant_id, room_id, message_id, uploader_id, blob_key, filename, mime_type, size_bytes, sha256_hex, created_at, version_id)
		VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`)
	_, err := c.store.db.ExecContext(ctx, q,
		a.ID, a.TenantID, a.RoomID, nullString(a.MessageID), a.UploaderID,
		a.BlobKey, a.Filename, a.MimeType, a.SizeBytes, a.SHA256Hex, a.CreatedAt, a.VersionID,
	)
	return uniqueError(err)
}

func (c *chatStore) GetAttachment(ctx context.Context, tenantID, attachmentID string) (*Attachment, error) {
	tenantID = normalizeTenant(tenantID)
	q := c.store.rebind(`SELECT ` + attachmentColumns + ` FROM attachments WHERE tenant_id = ? AND id = ?` + notErasingUploader)
	a, err := scanAttachment(c.store.db.QueryRowContext(ctx, q, tenantID, attachmentID))
	if errorsIs(err, sql.ErrNoRows) {
		return nil, ErrNotFound
	}
	return a, err
}

func (c *chatStore) ListMessageAttachments(ctx context.Context, tenantID, roomID, messageID string) ([]Attachment, error) {
	return c.listAttachments(ctx, `message_id = ?`, normalizeTenant(tenantID), roomID, messageID)
}

// ListStagedAttachments lists uploaderID's unposted uploads in roomID, oldest first.
func (c *chatStore) ListStagedAttachments(ctx context.Context, tenantID, roomID, uploaderID string) ([]Attachment, error) {
	return c.listAttachments(ctx, `message_id IS NULL AND uploader_id = ?`, normalizeTenant(tenantID), roomID, uploaderID)
}

func (c *chatStore) listAttachments(ctx context.Context, where, tenantID, roomID, arg string) ([]Attachment, error) {
	q := c.store.rebind(`SELECT ` + attachmentColumns + ` FROM attachments WHERE tenant_id = ? AND room_id = ? AND ` + where + notErasingUploader + ` ORDER BY created_at ASC, id ASC`)
	rows, err := c.store.db.QueryContext(ctx, q, tenantID, roomID, arg)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	out := make([]Attachment, 0)
	for rows.Next() {
		a, err := scanAttachment(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, *a)
	}
	return out, rows.Err()
}

func (c *chatStore) DeleteAttachment(ctx context.Context, tenantID, attachmentID string) error {
	tenantID = normalizeTenant(tenantID)
	q := c.store.rebind(`DELETE FROM attachments WHERE tenant_id = ? AND id = ?`)
	_, err := c.store.db.ExecContext(ctx, q, tenantID, attachmentID)
	return err
}

func (c *chatStore) DeleteStagedAttachment(ctx context.Context, tenantID, attachmentID, uploaderID string) (string, error) {
	tenantID = normalizeTenant(tenantID)
	tx, err := c.store.db.BeginTx(ctx, nil)
	if err != nil {
		return "", err
	}
	defer func() { _ = tx.Rollback() }()

	var msgID sql.NullString
	var owner, blobKey string
	selQ := c.store.rebind(`SELECT message_id, uploader_id, blob_key FROM attachments WHERE tenant_id = ? AND id = ?`)
	if err := tx.QueryRowContext(ctx, selQ, tenantID, attachmentID).Scan(&msgID, &owner, &blobKey); err != nil {
		if errorsIs(err, sql.ErrNoRows) {
			return "", ErrNotFound
		}
		return "", err
	}
	if owner != uploaderID {
		return "", ErrNotFound
	}
	if msgID.Valid && msgID.String != "" {
		return "", ErrAttachmentInvalid
	}

	delQ := c.store.rebind(`DELETE FROM attachments WHERE tenant_id = ? AND id = ? AND uploader_id = ? AND message_id IS NULL`)
	res, err := tx.ExecContext(ctx, delQ, tenantID, attachmentID, uploaderID)
	if err != nil {
		return "", err
	}
	n, err := res.RowsAffected()
	if err != nil {
		return "", err
	}
	if n == 0 {
		return "", ErrAttachmentInvalid
	}
	// Queued with the row's removal, so a failed blob delete is retried by the sweep.
	if err := queueBlobDeleteTx(ctx, c, tx, tenantID, blobKey, uploaderID); err != nil {
		return "", err
	}
	if err := tx.Commit(); err != nil {
		return "", err
	}
	return blobKey, nil
}

// queueBlobDeleteTx queues an unposted upload's blob for deletion with its row's removal,
// keeping its uploader so that person's erasure waits for it.
func queueBlobDeleteTx(ctx context.Context, c *chatStore, tx *sql.Tx, tenantID, key, uploaderID string) error {
	_, err := tx.ExecContext(ctx, c.store.rebind(`INSERT INTO pending_blob_deletes (tenant_id, blob_key, user_id, not_before, uploader_id) VALUES (?, ?, '', 0, ?) ON CONFLICT (tenant_id, blob_key) DO UPDATE SET uploader_id = excluded.uploader_id WHERE pending_blob_deletes.uploader_id = ''`), tenantID, key, uploaderID)
	return err
}

func (c *chatStore) lockAttachmentQuotaTx(ctx context.Context, tx *sql.Tx, tenantID string) error {
	if c.store.driver == "postgres" {
		// Transaction-scoped advisory lock isolates quota admission per schema and tenant
		// across all connections and replicas, releasing automatically on commit or rollback.
		_, err := tx.ExecContext(ctx,
			`SELECT pg_advisory_xact_lock(hashtext('kymessages:attachment-quota:' || current_schema()), hashtext($1))`,
			tenantID,
		)
		return err
	}
	// Acquire SQLite's writer before any quota reads. Deferred read-to-write upgrades from
	// separate replica connections otherwise fail immediately with SQLITE_BUSY.
	_, err := tx.ExecContext(ctx, `UPDATE tenants SET id = id WHERE id = ?`, tenantID)
	return err
}

// lockAttachmentQuotasTx takes several orgs' quota locks, on PostgreSQL in one statement in the
// order of the lock key itself (hashtext; two orgs can share one), so every holder of more than
// one takes them in the same order.
func (c *chatStore) lockAttachmentQuotasTx(ctx context.Context, tx *sql.Tx, tenantIDs []string) error {
	ids := slices.Clone(tenantIDs)
	slices.Sort(ids)
	ids = slices.Compact(ids)
	if len(ids) == 0 {
		return nil
	}
	if c.store.driver != "postgres" || len(ids) == 1 {
		// One SQLite writer lock covers every org.
		return c.lockAttachmentQuotaTx(ctx, tx, ids[0])
	}
	var b strings.Builder
	b.WriteString(`WITH ordered AS MATERIALIZED (SELECT k FROM (VALUES `)
	args := make([]any, len(ids))
	for i, id := range ids {
		if i > 0 {
			b.WriteString(", ")
		}
		fmt.Fprintf(&b, "($%d::text, %d)", i+1, i+1)
		args[i] = id
	}
	b.WriteString(`) AS v(k, ord) ORDER BY hashtext(k), ord) SELECT pg_advisory_xact_lock(hashtext('kymessages:attachment-quota:' || current_schema()), hashtext(k)) FROM ordered`)
	_, err := tx.ExecContext(ctx, b.String(), args...)
	return err
}

func (c *chatStore) attachmentQuotaUsageTx(ctx context.Context, tx *sql.Tx, tenantID, uploaderID string, nowMs int64) (tenantUsed, pendingUsed int64, err error) {
	pruneQ := c.store.rebind(`DELETE FROM attachment_upload_reservations WHERE tenant_id = ? AND expires_at <= ?`)
	if _, err := tx.ExecContext(ctx, pruneQ, tenantID, nowMs); err != nil {
		return 0, 0, err
	}

	// One statement, so one snapshot: a deletion moves bytes from attachments to retained versions
	// without the quota lock, and between two statements both sums would miss them.
	err = tx.QueryRowContext(ctx, c.store.rebind(`SELECT
	COALESCE((SELECT SUM(size_bytes) FROM retained_attachment_versions WHERE tenant_id = ?), 0) +
	COALESCE((SELECT SUM(size_bytes) FROM attachments WHERE tenant_id = ?), 0) +
	COALESCE((SELECT SUM(reserved_bytes) FROM attachment_upload_reservations WHERE tenant_id = ?), 0),
	COALESCE((SELECT SUM(size_bytes) FROM attachments WHERE tenant_id = ? AND uploader_id = ? AND message_id IS NULL), 0) +
	COALESCE((SELECT SUM(reserved_bytes) FROM attachment_upload_reservations WHERE tenant_id = ? AND uploader_id = ?), 0)`),
		tenantID, tenantID, tenantID, tenantID, uploaderID, tenantID, uploaderID).Scan(&tenantUsed, &pendingUsed)
	return tenantUsed, pendingUsed, err
}

func (c *chatStore) ReserveAttachmentQuota(ctx context.Context, tenantID, uploaderID string, requestedBytes int64, limits AttachmentQuotaLimits, ttl time.Duration) (*AttachmentQuotaReservation, error) {
	tenantID = normalizeTenant(tenantID)
	if requestedBytes <= 0 {
		return nil, fmt.Errorf("requestedBytes must be positive")
	}
	if ttl <= 0 {
		ttl = 3 * time.Minute
	}
	tx, err := c.store.db.BeginTx(ctx, nil)
	if err != nil {
		return nil, err
	}
	defer func() { _ = tx.Rollback() }()

	if err := c.lockAttachmentQuotaTx(ctx, tx, tenantID); err != nil {
		return nil, err
	}
	if limits.ActiveUploader {
		limits, err = c.directoryQuotaTx(ctx, tx, tenantID, limits)
		if err != nil {
			return nil, err
		}
		if limits.MaxUploadBytes > 0 {
			requestedBytes = min(requestedBytes, limits.MaxUploadBytes)
		}
	}
	now := nowMilli()
	tenantUsed, pendingUsed, err := c.attachmentQuotaUsageTx(ctx, tx, tenantID, uploaderID, now)
	if err != nil {
		return nil, err
	}

	granted := requestedBytes
	limiting := AttachmentQuotaLimitUpload

	if limits.MaxTotalBytes > 0 {
		totalRem := limits.MaxTotalBytes - tenantUsed
		if totalRem <= 0 {
			return nil, ErrAttachmentTenantQuotaExceeded
		}
		if totalRem < granted {
			granted = totalRem
			limiting = AttachmentQuotaLimitTenant
		}
	}
	if limits.MaxPendingUserBytes > 0 {
		pendingRem := limits.MaxPendingUserBytes - pendingUsed
		if pendingRem <= 0 {
			return nil, ErrAttachmentPendingQuotaExceeded
		}
		if pendingRem < granted {
			granted = pendingRem
			limiting = AttachmentQuotaLimitPending
		}
	}
	if limits.Pool {
		ceiling, err := c.poolCeilingTx(ctx, tx, tenantID)
		if err != nil {
			return nil, err
		}
		poolRem := ceiling - tenantUsed
		if poolRem <= 0 {
			return nil, ErrPoolFull
		}
		if poolRem < granted {
			granted = poolRem
			limiting = AttachmentQuotaLimitPool
		}
	}

	resID := "res_" + uuid.Must(uuid.NewV7()).String()
	insQ := c.store.rebind(`
		INSERT INTO attachment_upload_reservations (id, tenant_id, uploader_id, reserved_bytes, expires_at)
		VALUES (?, ?, ?, ?, ?)`)
	if _, err := tx.ExecContext(ctx, insQ, resID, tenantID, uploaderID, granted, now+ttl.Milliseconds()); err != nil {
		return nil, err
	}
	if err := tx.Commit(); err != nil {
		return nil, err
	}
	return &AttachmentQuotaReservation{
		ID:            resID,
		ReservedBytes: granted,
		LimitingKind:  limiting,
	}, nil
}

func (c *chatStore) ReleaseAttachmentQuota(ctx context.Context, tenantID, reservationID string) error {
	if reservationID == "" {
		return nil
	}
	tenantID = normalizeTenant(tenantID)
	q := c.store.rebind(`DELETE FROM attachment_upload_reservations WHERE tenant_id = ? AND id = ?`)
	_, err := c.store.db.ExecContext(ctx, q, tenantID, reservationID)
	return err
}

func (c *chatStore) CommitAttachmentWithQuota(ctx context.Context, reservationID string, a *Attachment, limits AttachmentQuotaLimits) (err error) {
	commitAttempted := false
	defer func() {
		if err != nil && !commitAttempted {
			err = errors.Join(ErrAttachmentNotCommitted, err)
		}
	}()
	a.TenantID = normalizeTenant(a.TenantID)
	if a.ID == "" {
		a.ID = "att_" + uuid.Must(uuid.NewV7()).String()
	}
	if a.BlobKey == "" {
		a.BlobKey = a.ID
	}
	if a.CreatedAt == 0 {
		a.CreatedAt = nowMilli()
	}

	tx, err := c.store.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback() }()

	if err := c.lockAttachmentQuotaTx(ctx, tx, a.TenantID); err != nil {
		return err
	}
	if limits.ActiveUploader {
		limits, err = c.directoryQuotaTx(ctx, tx, a.TenantID, limits)
		if err != nil {
			return err
		}
		if limits.MaxUploadBytes > 0 && a.SizeBytes > limits.MaxUploadBytes {
			return ErrAttachmentUploadQuotaExceeded
		}
	}
	if reservationID != "" {
		delResQ := c.store.rebind(`DELETE FROM attachment_upload_reservations WHERE tenant_id = ? AND id = ?`)
		if _, err := tx.ExecContext(ctx, delResQ, a.TenantID, reservationID); err != nil {
			return err
		}
	}
	tenantUsed, pendingUsed, err := c.attachmentQuotaUsageTx(ctx, tx, a.TenantID, a.UploaderID, nowMilli())
	if err != nil {
		return err
	}
	if limits.MaxTotalBytes > 0 && tenantUsed+a.SizeBytes > limits.MaxTotalBytes {
		return ErrAttachmentTenantQuotaExceeded
	}
	if limits.MaxPendingUserBytes > 0 && a.MessageID == "" && pendingUsed+a.SizeBytes > limits.MaxPendingUserBytes {
		return ErrAttachmentPendingQuotaExceeded
	}
	if limits.ActiveUploader {
		// Under the tenant lock the org purge also takes: an upload whose person was erased or
		// whose org was deleted while it was in flight commits nothing.
		var status, tenant string
		if err := tx.QueryRowContext(ctx, c.store.rebind(`SELECT u.status, t.status FROM users u JOIN tenants t ON t.id = ? WHERE u.id = ? AND u.org_id = t.id AND NOT EXISTS (SELECT 1 FROM tenant_pending_revocations p WHERE p.tenant_id = t.id)`), a.TenantID, a.UploaderID).Scan(&status, &tenant); err != nil || status != "active" || tenant != TenantStatusActive {
			return ErrForbidden
		}
	}
	if limits.Pool {
		ceiling, err := c.poolCeilingTx(ctx, tx, a.TenantID)
		if err != nil {
			return err
		}
		if tenantUsed+a.SizeBytes > ceiling {
			return ErrPoolFull
		}
	}

	// Consuming the unclaimed intent fences the attachment insert against a sweep
	// that has claimed or already erased this blob.
	intent, err := tx.ExecContext(ctx, c.store.rebind(`DELETE FROM pending_blob_deletes WHERE tenant_id = ? AND blob_key = ? AND user_id = ''`), a.TenantID, a.BlobKey)
	if err != nil {
		return err
	}
	n, err := intent.RowsAffected()
	if err != nil {
		return err
	}
	if n != 1 {
		return ErrAttachmentInvalid
	}
	insQ := c.store.rebind(`
		INSERT INTO attachments (id, tenant_id, room_id, message_id, uploader_id, blob_key, filename, mime_type, size_bytes, sha256_hex, created_at, version_id)
		VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`)
	if _, err := tx.ExecContext(ctx, insQ,
		a.ID, a.TenantID, a.RoomID, nullString(a.MessageID), a.UploaderID,
		a.BlobKey, a.Filename, a.MimeType, a.SizeBytes, a.SHA256Hex, a.CreatedAt, a.VersionID,
	); err != nil {
		return uniqueError(err)
	}
	commitAttempted = true
	return tx.Commit()
}

func (c *chatStore) SumAttachmentBytesByTenant(ctx context.Context, tenantID string) (int64, error) {
	tenantID = normalizeTenant(tenantID)
	q := c.store.rebind(`SELECT COALESCE(SUM(size_bytes), 0) FROM attachments WHERE tenant_id = ?`)
	var total int64
	if err := c.store.db.QueryRowContext(ctx, q, tenantID).Scan(&total); err != nil {
		return 0, err
	}
	return total, nil
}

func (c *chatStore) SumPendingAttachmentBytesByUploader(ctx context.Context, tenantID, uploaderID string) (int64, error) {
	tenantID = normalizeTenant(tenantID)
	q := c.store.rebind(`SELECT COALESCE(SUM(size_bytes), 0) FROM attachments WHERE tenant_id = ? AND uploader_id = ? AND message_id IS NULL`)
	var total int64
	if err := c.store.db.QueryRowContext(ctx, q, tenantID, uploaderID).Scan(&total); err != nil {
		return 0, err
	}
	return total, nil
}

func (c *chatStore) PurgeOrphanAttachments(ctx context.Context, olderThanMilli int64, limit int) ([]BlobRef, error) {
	if limit <= 0 {
		limit = 200
	}
	tx, err := c.store.db.BeginTx(ctx, nil)
	if err != nil {
		return nil, err
	}
	defer func() { _ = tx.Rollback() }()

	if _, err := tx.ExecContext(ctx, c.store.rebind(`DELETE FROM attachment_upload_reservations WHERE expires_at <= ?`), nowMilli()); err != nil {
		return nil, err
	}

	selQ := c.store.rebind(`
		SELECT id, tenant_id, blob_key, uploader_id FROM attachments
		WHERE message_id IS NULL AND created_at < ?
		ORDER BY created_at ASC, id ASC
		LIMIT ?`)
	rows, err := tx.QueryContext(ctx, selQ, olderThanMilli, limit)
	if err != nil {
		return nil, err
	}
	type candidate struct {
		id, uploader string
		BlobRef
	}
	var candidates []candidate
	for rows.Next() {
		var item candidate
		if err := rows.Scan(&item.id, &item.TenantID, &item.Key, &item.uploader); err != nil {
			_ = rows.Close()
			return nil, err
		}
		candidates = append(candidates, item)
	}
	if err := rows.Err(); err != nil {
		_ = rows.Close()
		return nil, err
	}
	_ = rows.Close()
	if len(candidates) == 0 {
		if err := tx.Commit(); err != nil {
			return nil, err
		}
		return nil, nil
	}

	delQ := c.store.rebind(`DELETE FROM attachments WHERE id = ? AND message_id IS NULL`)
	deletedKeys := make([]BlobRef, 0, len(candidates))
	for _, item := range candidates {
		res, err := tx.ExecContext(ctx, delQ, item.id)
		if err != nil {
			return nil, err
		}
		if n, err := res.RowsAffected(); err == nil && n == 1 {
			if err := queueBlobDeleteTx(ctx, c, tx, item.TenantID, item.Key, item.uploader); err != nil {
				return nil, err
			}
			deletedKeys = append(deletedKeys, item.BlobRef)
		}
	}
	if err := tx.Commit(); err != nil {
		return nil, err
	}
	return deletedKeys, nil
}

func (c *chatStore) attachAttachments(ctx context.Context, db rowQueryer, msgs []*Message) error {
	if len(msgs) == 0 {
		return nil
	}
	byID := make(map[string]*Message, len(msgs))
	placeholders := make([]string, len(msgs))
	args := make([]any, len(msgs))
	for i, m := range msgs {
		byID[m.ID] = m
		placeholders[i] = "?"
		args[i] = m.ID
	}

	sqlText := fmt.Sprintf(
		`SELECT `+attachmentColumns+` FROM attachments WHERE message_id IN (%s)`+notErasingUploader+` ORDER BY created_at ASC, id ASC`,
		strings.Join(placeholders, ","),
	)
	rows, err := db.QueryContext(ctx, c.store.rebind(sqlText), args...)
	if err != nil {
		return err
	}
	defer rows.Close()

	for rows.Next() {
		a, err := scanAttachment(rows)
		if err != nil {
			return err
		}
		if m := byID[a.MessageID]; m != nil {
			m.Attachments = append(m.Attachments, *a)
		}
	}
	return rows.Err()
}

// AttachmentTenant returns the org of the attachment stored under blobKey.
func (c *chatStore) AttachmentTenant(ctx context.Context, blobKey string) (string, error) {
	var t string
	err := c.store.db.QueryRowContext(ctx, c.store.rebind(`SELECT tenant_id FROM attachments WHERE blob_key = ?`), blobKey).Scan(&t)
	if errors.Is(err, sql.ErrNoRows) {
		return "", ErrNotFound
	}
	return t, err
}
