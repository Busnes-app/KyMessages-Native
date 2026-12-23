package store

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"slices"
	"strconv"
	"strings"
	"time"
)

// Tenancy sync and purge (multi mode). KyIdentity's org list is the authority; this database
// only remembers what it last applied. An org a complete full read did not list is held
// offline (suspended, missing_since set, its lifecycle revision untouched) and never purged.
// Only an explicit deletion purges.

// TenancyDBNowKey is the TenancySyncState entry holding the database clock's Unix second, so
// sync-time ages are measured on the clock that stamped them, never a replica's.
const TenancyDBNowKey = "~db_now"

// TenancySyncState reads the cursors, the database clock and the durable cleanup queue in one
// primary query.
func (c *chatStore) TenancySyncState(ctx context.Context) (map[string]string, []string, error) {
	rows, err := c.store.db.QueryContext(ctx, `SELECT key, value FROM server_settings WHERE key IN (
 'tenancy.orgs_revision', 'tenancy.erased_revision', 'tenancy.full_orgs_revision', 'tenancy.full_erased_revision', 'tenancy.kyidentity_synced_at')
 UNION ALL SELECT '`+TenancyDBNowKey+`', `+c.dbUnixNowSQL()+`
 UNION ALL SELECT '', tenant_id FROM tenant_pending_revocations ORDER BY 1, 2`)
	if err != nil {
		return nil, nil, err
	}
	defer rows.Close()
	settings := make(map[string]string)
	var pending []string
	for rows.Next() {
		var key, value string
		if err := rows.Scan(&key, &value); err != nil {
			return nil, nil, err
		}
		if key == "" {
			pending = append(pending, value)
		} else {
			settings[key] = value
		}
	}
	return settings, pending, rows.Err()
}

// dbUnixNowSQL is the database clock's current Unix second as text. Sync times are stamped
// from it so every replica of a PostgreSQL install shares one clock and a replica's fast
// clock cannot date a sync in the future; SQLite is one process on one host.
func (c *chatStore) dbUnixNowSQL() string {
	if c.store.driver == "postgres" {
		return `CAST(CAST(floor(EXTRACT(EPOCH FROM clock_timestamp())) AS BIGINT) AS TEXT)`
	}
	return `CAST(strftime('%s', 'now') AS TEXT)`
}

// dbEpochSQL is the database clock's current time in fractional Unix seconds.
func (c *chatStore) dbEpochSQL() string {
	if c.store.driver == "postgres" {
		return `CAST(EXTRACT(EPOCH FROM clock_timestamp()) AS DOUBLE PRECISION)`
	}
	return `((julianday('now') - 2440587.5) * 86400.0)`
}

// TenancySettingAge is how long before the database clock's now the Unix second stored under
// key lies (negative when it is ahead). No replica's clock enters it. ErrNotFound when unset,
// ErrInvalidInput when unparseable; callers treat both as no sync on record (fail closed).
func (c *chatStore) TenancySettingAge(ctx context.Context, key string) (time.Duration, error) {
	var v string
	var now float64
	err := c.store.db.QueryRowContext(ctx, c.store.rebind(`SELECT value, `+c.dbEpochSQL()+` FROM server_settings WHERE key = ?`), key).Scan(&v, &now)
	if errors.Is(err, sql.ErrNoRows) {
		return 0, ErrNotFound
	}
	if err != nil {
		return 0, err
	}
	at, err := strconv.ParseInt(strings.TrimSpace(v), 10, 64)
	if err != nil {
		return 0, fmt.Errorf("%w: %s is not a Unix time: %v", ErrInvalidInput, key, err)
	}
	return time.Duration((now - float64(at)) * float64(time.Second)), nil
}

// FinishTenancyFullSync clears daily progress atomically with the full-sync and sync
// timestamps, both from the database clock.
func (c *chatStore) FinishTenancyFullSync(ctx context.Context) error {
	now, stamp := time.Now().UTC(), c.dbUnixNowSQL()
	_, err := c.store.db.ExecContext(ctx, c.store.rebind(`INSERT INTO server_settings (key, value, updated_at) VALUES
 ('tenancy.full_orgs_revision', '0', ?), ('tenancy.full_erased_revision', '0', ?),
 ('tenancy.full_sync_at', `+stamp+`, ?), ('tenancy.kyidentity_synced_at', `+stamp+`, ?)
 ON CONFLICT (key) DO UPDATE SET value = excluded.value, updated_at = excluded.updated_at`), now, now, now, now)
	return err
}

// StampTenancySynced records a complete sync (tenancy.kyidentity_synced_at) at the database
// clock's time.
func (c *chatStore) StampTenancySynced(ctx context.Context) error {
	_, err := c.store.db.ExecContext(ctx, c.store.rebind(`INSERT INTO server_settings (key, value, updated_at) VALUES
 ('tenancy.kyidentity_synced_at', `+c.dbUnixNowSQL()+`, ?)
 ON CONFLICT (key) DO UPDATE SET value = excluded.value, updated_at = excluded.updated_at`), time.Now().UTC())
	return err
}

func (c *chatStore) MissingTenantIDs(ctx context.Context) ([]string, error) {
	return c.ids(ctx, `SELECT id FROM tenants WHERE missing_since IS NOT NULL`)
}

// ActiveTenantIDs lists the active orgs (not the default tenant).
func (c *chatStore) ActiveTenantIDs(ctx context.Context) ([]string, error) {
	return c.ids(ctx, `SELECT id FROM tenants WHERE status = 'active' AND id <> ? ORDER BY id`, DefaultTenantID)
}

// isProtectedTenant reports whether tenantID is the default tenant or the configured staff org
// (tenancy.staff_org_id), neither of which may ever be marked deleted or purged.
func (c *chatStore) isProtectedTenant(ctx context.Context, q interface {
	QueryRowContext(context.Context, string, ...any) *sql.Row
}, tenantID string) (bool, error) {
	if tenantID == "" || tenantID == DefaultTenantID {
		return true, nil
	}
	var staffID string
	err := q.QueryRowContext(ctx, c.store.rebind(`SELECT value FROM server_settings WHERE key = ?`), TenancyStaffOrgSettingKey).Scan(&staffID)
	if errors.Is(err, sql.ErrNoRows) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	return staffID != "" && tenantID == staffID, nil
}

// DeletedUnpurgedTenants lists deleted orgs whose data has not been purged yet.
func (c *chatStore) DeletedUnpurgedTenants(ctx context.Context) ([]string, error) {
	return c.ids(ctx, `SELECT id FROM tenants WHERE status = 'deleted' AND purged_at IS NULL AND id <> ? AND id NOT IN (SELECT value FROM server_settings WHERE key = ? AND value <> '') ORDER BY id`, DefaultTenantID, TenancyStaffOrgSettingKey)
}

// DuePurgeTenants lists deleted, unpurged orgs whose next purge check is due at now.
func (c *chatStore) DuePurgeTenants(ctx context.Context, now time.Time) ([]string, error) {
	return c.ids(ctx, `SELECT id FROM tenants WHERE status = 'deleted' AND purged_at IS NULL AND purge_check_after <= ? AND id <> ? AND id NOT IN (SELECT value FROM server_settings WHERE key = ? AND value <> '') ORDER BY purge_check_after, id`, now.UnixMilli(), DefaultTenantID, TenancyStaffOrgSettingKey)
}

// DeferTenantPurge postpones a deleted org's next purge check (its objects still await the
// bucket's lifecycle, or its address could not be resolved).
func (c *chatStore) DeferTenantPurge(ctx context.Context, tenantID string, until time.Time) error {
	_, err := c.store.db.ExecContext(ctx, c.store.rebind(`UPDATE tenants SET purge_check_after = ? WHERE id = ? AND status = 'deleted' AND purged_at IS NULL`), until.UnixMilli(), tenantID)
	return err
}

func (c *chatStore) ids(ctx context.Context, q string, args ...any) ([]string, error) {
	rows, err := c.store.db.QueryContext(ctx, c.store.rebind(q), args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []string
	for rows.Next() {
		var id string
		if err := rows.Scan(&id); err != nil {
			return nil, err
		}
		out = append(out, id)
	}
	return out, rows.Err()
}

// MarkTenantMissing holds an active org offline as if suspended. It reports whether it changed.
func (c *chatStore) MarkTenantMissing(ctx context.Context, tenantID string, nowMs int64) (bool, error) {
	tx, err := c.store.db.BeginTx(ctx, nil)
	if err != nil {
		return false, err
	}
	defer func() { _ = tx.Rollback() }()
	res, err := tx.ExecContext(ctx, c.store.rebind(`UPDATE tenants SET status = 'suspended', missing_since = ? WHERE id = ? AND status = 'active'`), nowMs, tenantID)
	if err != nil {
		return false, err
	}
	n, err := res.RowsAffected()
	if err != nil {
		return false, err
	}
	if n == 1 {
		if _, err := tx.ExecContext(ctx, c.store.rebind(`INSERT INTO tenant_pending_revocations (tenant_id) VALUES (?) ON CONFLICT (tenant_id) DO NOTHING`), tenantID); err != nil {
			return false, err
		}
	}
	return n == 1, tx.Commit()
}

// ClearTenantMissing serves a missing org again once KyIdentity lists it as active at revision,
// unless a newer lifecycle event applied since (which also clears the flag, see
// ApplyTenantLifecycle): a stale listing never undoes a newer suspension.
func (c *chatStore) ClearTenantMissing(ctx context.Context, tenantID string, revision int64) (bool, error) {
	return c.changed(ctx, `UPDATE tenants SET status = 'active', missing_since = NULL WHERE id = ? AND missing_since IS NOT NULL AND status = 'suspended' AND lifecycle_revision <= ? AND NOT EXISTS (SELECT 1 FROM tenant_pending_revocations p WHERE p.tenant_id = tenants.id)`, tenantID, revision)
}

// TenantMissing reports whether tenantID carries the missing flag.
func (c *chatStore) TenantMissing(ctx context.Context, tenantID string) (bool, error) {
	var since sql.NullInt64
	err := c.store.db.QueryRowContext(ctx, c.store.rebind(`SELECT missing_since FROM tenants WHERE id = ?`), tenantID).Scan(&since)
	if errors.Is(err, sql.ErrNoRows) {
		return false, nil
	}
	return since.Valid, err
}

func (c *chatStore) changed(ctx context.Context, q string, args ...any) (bool, error) {
	res, err := c.store.db.ExecContext(ctx, c.store.rebind(q), args...)
	if err != nil {
		return false, err
	}
	n, err := res.RowsAffected()
	return n == 1, err
}

// PurgeAttachmentBatch returns up to limit of a deleted org's attachment blobs. The caller
// deletes the blobs, then DeleteAttachmentRows, so an interrupted purge still has a row for
// every blob left. It returns none (ErrRevocationPending) before the org's sessions have ended.
func (c *chatStore) PurgeAttachmentBatch(ctx context.Context, tenantID string, limit int) ([]BlobRef, error) {
	protected, err := c.isProtectedTenant(ctx, c.store.db, tenantID)
	if err != nil {
		return nil, err
	}
	if protected {
		return nil, ErrForbidden
	}
	var pending bool
	if err := c.store.db.QueryRowContext(ctx, c.store.rebind(`SELECT EXISTS (SELECT 1 FROM tenant_pending_revocations WHERE tenant_id = ?)`), tenantID).Scan(&pending); err != nil {
		return nil, err
	}
	if pending {
		return nil, ErrRevocationPending
	}
	rows, err := c.store.db.QueryContext(ctx, c.store.rebind(`SELECT a.id, a.tenant_id, a.blob_key FROM attachments a
JOIN tenants t ON t.id = a.tenant_id AND t.status = 'deleted' WHERE a.tenant_id = ? ORDER BY a.id LIMIT ?`), tenantID, limit)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []BlobRef
	for rows.Next() {
		var r BlobRef
		if err := rows.Scan(&r.ID, &r.TenantID, &r.Key); err != nil {
			return nil, err
		}
		out = append(out, r)
	}
	return out, rows.Err()
}

// DeleteAttachmentRows deletes a deleted org's attachment rows by ID.
func (c *chatStore) DeleteAttachmentRows(ctx context.Context, tenantID string, refs []BlobRef) error {
	tx, err := c.store.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback() }()
	for _, r := range refs {
		if _, err := tx.ExecContext(ctx, c.store.rebind(`DELETE FROM attachments WHERE id = ? AND tenant_id = ? AND tenant_id IN (SELECT id FROM tenants WHERE status = 'deleted')`), r.ID, tenantID); err != nil {
			return err
		}
	}
	return tx.Commit()
}

// PurgeTenantRows deletes the rest of a deleted org's data, child tables first, once its
// attachments are gone. The tenants row stays as a tombstone, so a late event cannot bring the
// org back. It does nothing for an org that is not deleted or already purged.
func (c *chatStore) PurgeTenantRows(ctx context.Context, tenantID string) error {
	tx, err := c.store.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback() }()
	protected, err := c.isProtectedTenant(ctx, tx, tenantID)
	if err != nil {
		return err
	}
	if protected {
		return ErrForbidden
	}
	// The upload commit's lock: a commit in flight finishes first, and later ones see the org
	// deleted and commit nothing.
	if err := c.lockAttachmentQuotaTx(ctx, tx, tenantID); err != nil {
		return err
	}
	// One statement, so the deletion and the row it wrote are seen together or not at all.
	var pending bool
	if err := tx.QueryRowContext(ctx, c.store.rebind(`SELECT EXISTS (SELECT 1 FROM tenant_pending_revocations p WHERE p.tenant_id = tenants.id) FROM tenants WHERE id = ? AND status = 'deleted' AND purged_at IS NULL`), tenantID).Scan(&pending); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return nil
		}
		return err
	}
	if pending {
		return ErrRevocationPending
	}
	// Retained charges, queued blob deletes and every accepted erasure's state (actors, subject
	// mappings, completion) stay until MarkTenantPurged, after the prefix is confirmed empty.
	if err := queueCallSeatsTx(ctx, c.store, tx, `call_seats.tenant_id=?`, tenantID); err != nil {
		return err
	}
	// Retain every SFU room before its call/room rows disappear. Cleanup must finish before
	// MarkTenantPurged may hide this org from later attempts.
	if _, err := tx.ExecContext(ctx, c.store.rebind(`INSERT INTO pending_call_evictions(tenant_id,livekit_room,peer_id,user_id)
 SELECT DISTINCT tenant_id,livekit_room,'','' FROM call_sessions WHERE tenant_id=? AND livekit_room IS NOT NULL AND livekit_room<>'' ON CONFLICT DO NOTHING`), tenantID); err != nil {
		return err
	}
	// And every room a token was handed out for (single-mode call_issued_rooms): its record goes
	// now, its retirement stays queued.
	if _, err := tx.ExecContext(ctx, c.store.rebind(`INSERT INTO pending_call_evictions(tenant_id,livekit_room,peer_id,user_id)
 SELECT DISTINCT tenant_id,livekit_room,'','' FROM call_issued_rooms WHERE tenant_id=? ON CONFLICT DO NOTHING`), tenantID); err != nil {
		return err
	}
	if _, err := tx.ExecContext(ctx, c.store.rebind(`DELETE FROM call_issued_rooms WHERE tenant_id=?`), tenantID); err != nil {
		return err
	}
	members := `SELECT id FROM users WHERE org_id = ?`
	// Its people, erased ones and bots included, by what an audit row may name them.
	people := `SELECT id FROM users WHERE org_id = ? UNION SELECT user_id FROM agents WHERE owner_user_id IN (` + members + `) UNION SELECT user_id FROM user_erasure_actors WHERE tenant_id = ?`
	for _, s := range []struct {
		q    string
		args []any
	}{
		{`DELETE FROM audit_records WHERE user_id IN (` + people + `) OR resource IN (` + people + `
 UNION SELECT 'user:' || id FROM (` + people + `) p
 UNION SELECT subject FROM user_subjects WHERE org_id = ?
 UNION SELECT id FROM agents WHERE owner_user_id IN (` + members + `)
 UNION SELECT id FROM meetings WHERE tenant_id = ?)`, slices.Repeat([]any{tenantID}, 12)},
		{`DELETE FROM attachments WHERE tenant_id = ?`, []any{tenantID}},
		{`DELETE FROM message_reactions WHERE message_id IN (SELECT id FROM messages WHERE tenant_id = ?)`, []any{tenantID}},
		{`DELETE FROM messages WHERE tenant_id = ?`, []any{tenantID}},
		{`DELETE FROM meeting_guest_sessions WHERE tenant_id = ?`, []any{tenantID}},
		{`DELETE FROM meeting_guests WHERE tenant_id = ?`, []any{tenantID}},
		{`DELETE FROM meeting_windows WHERE tenant_id = ?`, []any{tenantID}},
		{`DELETE FROM meetings WHERE tenant_id = ?`, []any{tenantID}},
		{`DELETE FROM call_sessions WHERE tenant_id = ?`, []any{tenantID}},
		// Rings go without ends: the org's sessions and targets go with it.
		{`DELETE FROM push_wakes WHERE ring_id IN (SELECT id FROM call_rings WHERE room_tenant_id = ? OR caller_tenant_id = ? OR target_tenant_id = ?)`, []any{tenantID, tenantID, tenantID}},
		{`DELETE FROM call_rings WHERE room_tenant_id = ? OR caller_tenant_id = ? OR target_tenant_id = ?`, []any{tenantID, tenantID, tenantID}},
		{`DELETE FROM room_members WHERE tenant_id = ?`, []any{tenantID}},
		// Room webhooks (where the table exists) cascade from rooms.
		{`DELETE FROM rooms WHERE tenant_id = ?`, []any{tenantID}},
		{`DELETE FROM push_subscriptions WHERE tenant_id = ?`, []any{tenantID}},
		{`DELETE FROM attachment_upload_reservations WHERE tenant_id = ?`, []any{tenantID}},
		{`DELETE FROM presence WHERE tenant_id = ?`, []any{tenantID}},
		{`DELETE FROM device_pairings WHERE user_id IN (` + members + `)`, []any{tenantID}},
		{`UPDATE session_revocations SET user_id = '', sso_sid = '' WHERE user_id IN (` + members + `)`, []any{tenantID}},
		{`DELETE FROM users WHERE id IN (SELECT user_id FROM agents WHERE owner_user_id IN (` + members + `))`, []any{tenantID}},
		{`DELETE FROM agents WHERE owner_user_id IN (` + members + `)`, []any{tenantID}},
		// Sessions, MFA challenges, presence and push subscriptions cascade from users.
		{`DELETE FROM users WHERE org_id = ?`, []any{tenantID}},
	} {
		if _, err := tx.ExecContext(ctx, c.store.rebind(s.q), s.args...); err != nil {
			return err
		}
	}
	return tx.Commit()
}

// StartTenantPurge records when a deleted org's purge first ran and returns it; the purge waits an
// upload settle window from then before it trusts a prefix listing. The first run also records that
// the org's sessions still have to end: a version that kept no such record may have deleted the
// org. Where that version purged already, it left a start time, and no session to end.
func (c *chatStore) StartTenantPurge(ctx context.Context, tenantID string, now time.Time) (time.Time, error) {
	tx, err := c.store.db.BeginTx(ctx, nil)
	if err != nil {
		return time.Time{}, err
	}
	defer func() { _ = tx.Rollback() }()
	protected, err := c.isProtectedTenant(ctx, tx, tenantID)
	if err != nil {
		return time.Time{}, err
	}
	if protected {
		return time.Time{}, ErrForbidden
	}
	res, err := tx.ExecContext(ctx, c.store.rebind(`UPDATE tenants SET purge_started_at = ? WHERE id = ? AND status = 'deleted' AND purge_started_at = 0 AND purged_at IS NULL`), now.UnixMilli(), tenantID)
	if err != nil {
		return time.Time{}, err
	}
	n, err := res.RowsAffected()
	if err != nil {
		return time.Time{}, err
	}
	if n == 1 {
		if _, err := tx.ExecContext(ctx, c.store.rebind(`INSERT INTO tenant_pending_revocations (tenant_id) VALUES (?) ON CONFLICT (tenant_id) DO NOTHING`), tenantID); err != nil {
			return time.Time{}, err
		}
	}
	var ms int64
	if err := tx.QueryRowContext(ctx, c.store.rebind(`SELECT purge_started_at FROM tenants WHERE id = ?`), tenantID).Scan(&ms); err != nil {
		return time.Time{}, err
	}
	return time.UnixMilli(ms), tx.Commit()
}

// TenantQueuedBlobDeletes counts a tenant's queued blob deletes (intents, staged removals,
// erasures and late uploads): each must finish on its own before the org may be purged.
func (c *chatStore) TenantQueuedBlobDeletes(ctx context.Context, tenantID string) (int, error) {
	var n int
	err := c.store.db.QueryRowContext(ctx, c.store.rebind(`SELECT COUNT(*) FROM pending_blob_deletes WHERE tenant_id = ?`), tenantID).Scan(&n)
	return n, err
}

// tenantPurgedTx reports whether tenantID's purge has finished (no row: not purged).
func (c *chatStore) tenantPurgedTx(ctx context.Context, tx *sql.Tx, tenantID string) (bool, error) {
	var purged bool
	err := tx.QueryRowContext(ctx, c.store.rebind(`SELECT purged_at IS NOT NULL FROM tenants WHERE id = ?`), tenantID).Scan(&purged)
	if errors.Is(err, sql.ErrNoRows) {
		return false, nil
	}
	return purged, err
}

// MarkTenantPurged finishes a deleted org's purge in one transaction, under the upload commit's
// tenant lock, once the caller has confirmed the org's whole blob prefix empty. It refuses while
// any queued blob delete or SFU cleanup remains. It then drops the org's retained charges,
// records every still-pending accepted erasure complete (audited `sso.user_erased`, once) since
// all of its objects and calls are gone, removes the erasure workflow rows (actors, subject
// mappings, state; the erased-subject fence stays), and marks the org purged. A failure before
// it reruns the purge.
func (c *chatStore) MarkTenantPurged(ctx context.Context, tenantID string) error {
	tx, err := c.store.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback() }()
	protected, err := c.isProtectedTenant(ctx, tx, tenantID)
	if err != nil {
		return err
	}
	if protected {
		return ErrForbidden
	}
	if err := c.lockAttachmentQuotaTx(ctx, tx, tenantID); err != nil {
		return err
	}
	var one int
	if err := tx.QueryRowContext(ctx, c.store.rebind(`SELECT 1 FROM tenants WHERE id = ? AND status = 'deleted' AND purged_at IS NULL`), tenantID).Scan(&one); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return nil
		}
		return err
	}
	var queued int
	if err := tx.QueryRowContext(ctx, c.store.rebind(`SELECT COUNT(*) FROM pending_blob_deletes WHERE tenant_id=?`), tenantID).Scan(&queued); err != nil {
		return err
	}
	if queued != 0 {
		return ErrObjectCleanupPending // each queued delete finishes on its own
	}
	var pending int
	if err := tx.QueryRowContext(ctx, c.store.rebind(`SELECT COUNT(*) FROM pending_call_evictions WHERE tenant_id=?`), tenantID).Scan(&pending); err != nil {
		return err
	}
	if pending != 0 {
		return ErrCallCleanupPending
	}
	if _, err := tx.ExecContext(ctx, c.store.rebind(`DELETE FROM retained_attachment_versions WHERE tenant_id = ?`), tenantID); err != nil {
		return err
	}
	rows, err := tx.QueryContext(ctx, c.store.rebind(`UPDATE user_erasure_state SET completed_at = ? WHERE tenant_id = ? AND completed_at IS NULL RETURNING user_id`), time.Now().UnixMilli(), tenantID)
	if err != nil {
		return err
	}
	var completed []string
	for rows.Next() {
		var id string
		if err := rows.Scan(&id); err != nil {
			rows.Close()
			return err
		}
		completed = append(completed, id)
	}
	if err := errors.Join(rows.Err(), rows.Close()); err != nil {
		return err
	}
	// Its people's rows went with them (PurgeTenantRows); these name the org itself. What stays is
	// written below: that it was purged, and whose erasure that finished.
	if _, err := tx.ExecContext(ctx, c.store.rebind(`DELETE FROM audit_records WHERE resource = ?`), "tenant:"+tenantID); err != nil {
		return err
	}
	for _, id := range completed {
		if _, err := tx.ExecContext(ctx, c.store.rebind(`INSERT INTO audit_records (action, resource, details, created_at) VALUES ('sso.user_erased', ?, '', ?)`), "user:"+id, time.Now().UTC()); err != nil {
			return err
		}
	}
	for _, q := range []string{`DELETE FROM user_erasure_state WHERE tenant_id = ?`, `DELETE FROM user_erasure_actors WHERE tenant_id = ?`, `DELETE FROM user_subjects WHERE org_id = ?`} {
		if _, err := tx.ExecContext(ctx, c.store.rebind(q), tenantID); err != nil {
			return err
		}
	}
	res, err := tx.ExecContext(ctx, c.store.rebind(`UPDATE tenants SET purged_at = ? WHERE id = ? AND status = 'deleted' AND purged_at IS NULL`), time.Now().UnixMilli(), tenantID)
	if err != nil {
		return err
	}
	if n, _ := res.RowsAffected(); n == 1 {
		if _, err := tx.ExecContext(ctx, c.store.rebind(`INSERT INTO audit_records (action, resource, details, created_at) VALUES ('tenancy.org_purged', ?, '', ?)`), "tenant:"+tenantID, time.Now().UTC()); err != nil {
			return err
		}
	}
	return tx.Commit()
}

// ErrRevocationPending refuses to purge an org whose sessions have not all been ended: purged with
// their users, they would answer as unknown, not session_revoked.
var ErrRevocationPending = errors.New("the org's sessions have not ended yet")

// PendingTenantRevocations survives missing detection, lifecycle changes and process restarts.
func (c *chatStore) PendingTenantRevocations(ctx context.Context) ([]string, error) {
	return c.ids(ctx, `SELECT tenant_id FROM tenant_pending_revocations ORDER BY tenant_id`)
}

// CompleteTenantRevocation takes the tenant row first, as ApplyTenantDirectory does: a deletion
// applied during a sweep that kept the sessions found the pending row already there, so it must
// still be there for the sweep that ends them.
func (c *chatStore) CompleteTenantRevocation(ctx context.Context, id string, ended bool) error {
	tx, err := c.store.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback() }()
	if _, err := tx.ExecContext(ctx, c.store.rebind(`UPDATE tenants SET id = id WHERE id = ?`), id); err != nil {
		return err
	}
	if _, err := tx.ExecContext(ctx, c.store.rebind(`DELETE FROM tenant_pending_revocations WHERE tenant_id = ?
 AND (? = 1 OR NOT EXISTS (SELECT 1 FROM tenants t WHERE t.id = tenant_pending_revocations.tenant_id AND t.status = 'deleted'))`), id, boolToInt(ended)); err != nil {
		return err
	}
	return tx.Commit()
}

// TenantSyncRow is what a full tenancy read compares a listed org with: the stored tenant row,
// its directory snapshot (HasDirectory) and whether that snapshot's cell is served here.
type TenantSyncRow struct {
	Status            string
	LifecycleRevision int64
	Missing           bool
	PendingRevocation bool
	HasDirectory      bool
	Directory         TenantDirectoryEntry
	Served            bool
}

// TenantSyncSnapshot reads every tenant row with its directory snapshot in one primary query,
// so a full read of thousands of orgs applies only the ones that changed.
func (c *chatStore) TenantSyncSnapshot(ctx context.Context) (map[string]TenantSyncRow, error) {
	rows, err := c.store.db.QueryContext(ctx, `SELECT t.id, t.status, t.lifecycle_revision,
 CASE WHEN t.missing_since IS NULL THEN 0 ELSE 1 END, CASE WHEN p.tenant_id IS NULL THEN 0 ELSE 1 END,
 CASE WHEN d.tenant_id IS NULL THEN 0 ELSE 1 END, COALESCE(d.revision, 0), COALESCE(d.status, ''), COALESCE(d.enabled, 0), COALESCE(d.valid, 0),
 COALESCE(d.max_upload_bytes, 0), COALESCE(d.max_pending_user_bytes, 0), COALESCE(d.home_region, ''),
 CASE WHEN d.export_revision > 0 AND d.export_revision = d.revision THEN 1 ELSE 0 END,
 CASE WHEN d.tenant_id IS NOT NULL AND `+cellServedSQL+` THEN 1 ELSE 0 END
 FROM tenants t
 LEFT JOIN tenant_directory d ON d.tenant_id = t.id
 LEFT JOIN tenant_pending_revocations p ON p.tenant_id = t.id`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := make(map[string]TenantSyncRow)
	for rows.Next() {
		var id string
		var r TenantSyncRow
		var missing, pending, hasDir, enabled, valid, export, served int
		if err := rows.Scan(&id, &r.Status, &r.LifecycleRevision, &missing, &pending, &hasDir,
			&r.Directory.Revision, &r.Directory.Status, &enabled, &valid,
			&r.Directory.Quotas.MaxUploadBytes, &r.Directory.Quotas.MaxPendingUserBytes, &r.Directory.HomeRegion, &export, &served); err != nil {
			return nil, err
		}
		r.Missing, r.PendingRevocation, r.HasDirectory, r.Served = missing == 1, pending == 1, hasDir == 1, served == 1
		r.Directory.TenantID, r.Directory.Enabled, r.Directory.Valid = id, enabled == 1, valid == 1
		r.Directory.Export = export == 1
		out[id] = r
	}
	return out, rows.Err()
}
