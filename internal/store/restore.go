package store

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"strings"
	"time"

	"github.com/google/uuid"
)

// InvalidateRestoredGrants is an offline restore operation, before accepting any
// traffic. It clears ephemeral sessions/challenges/pairings and push subscriptions (a
// snapshot cannot prove which were revoked after backup) and meeting guest sessions (a
// restored admission would let a removed guest back in), closes any active calls
// from snapshot time, revokes active bot tokens (since a snapshot cannot prove
// which tokens were revoked after backup), and resets multi-tenant KyIdentity sync
// freshness/cursors, active customer tenant admission, and cached storage pool grants
// (preserving tenancy.mode, tenancy.staff_org_id, permanent erased_subjects tombstones,
// the single-tenant default org, the staff org, and pool_seq/pool_required_seq fences).
func (s *SQLStore) InvalidateRestoredGrants(ctx context.Context) error {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	if s.driver == "postgres" { // every room and member changes, and no replica waits
		if _, err := tx.ExecContext(ctx, `SET LOCAL statement_timeout = 0`); err != nil {
			return err
		}
	}
	now := time.Now().UTC()
	// These tables contain only multi-mode state. Retain old media targets before restored
	// call records are ended, so a fresh owner cannot inherit an old admission or bearer.
	if _, err := tx.ExecContext(ctx, `INSERT INTO pending_call_evictions(tenant_id,livekit_room,peer_id,user_id,sfu_server,sfu_generation)
 SELECT DISTINCT c.tenant_id,c.livekit_room,'','',c.sfu_server,c.sfu_generation FROM call_sessions c
 WHERE c.livekit_room IS NOT NULL AND c.livekit_room<>'' AND EXISTS(SELECT 1 FROM call_room_owners o WHERE o.room_id=c.room_id AND o.tenant_id=c.tenant_id)
 ON CONFLICT DO NOTHING`); err != nil {
		return err
	}
	if _, err := tx.ExecContext(ctx, `DELETE FROM call_seats`); err != nil {
		return err
	}
	if _, err := tx.ExecContext(ctx, `UPDATE call_room_owners SET expires_at=0,generation=generation+1`); err != nil {
		return err
	}
	// Which call server is active is the backup's word: none takes people until an operator has
	// ended what the servers run and prepared one again.
	if _, err := tx.ExecContext(ctx, `UPDATE call_server_state SET state='closed',generation=generation+1,command='' WHERE generation>0`); err != nil {
		return err
	}
	for _, query := range []string{
		// Restored rings and wakes are stale: they go without ends (the sessions they name go too).
		`DELETE FROM push_wakes`,
		`DELETE FROM call_rings`,
		`DELETE FROM sessions`,
		`DELETE FROM session_keyring_bindings`,
		`DELETE FROM sso_native_flows`,
		`DELETE FROM session_revocations`,
		`DELETE FROM mfa_challenges`,
		`DELETE FROM device_pairings`,
		`DELETE FROM push_subscriptions`,
		`DELETE FROM attachment_upload_reservations`,
		// A one-time key claimed after the backup would be handed out again, but its device already
		// spent the private half, and a fallback key may have been rotated away since; restored mail
		// was already read. Every key becomes a retired tombstone, so a retried upload cannot
		// revive it either. Devices upload new keys when the upload response shows none.
		`UPDATE e2ee_one_time_keys SET claimed = 1`,
		`DELETE FROM e2ee_to_device`,
		// A device list reserved before the restore is not taken any more: it would lie below it.
		`UPDATE e2ee_master_keys SET device_list_reserved = '', device_list_reserved_until = 0 WHERE device_list_reserved <> ''`,
		// A QR pairing is a short-lived grant; master keys, cross-signatures and the key backup stay.
		`DELETE FROM e2ee_pairings`,
		// The erased list is applied again and looks for itself whether anything is left. Rows of
		// user_erasure_rooms stay: they hide what the backup still holds.
		`UPDATE user_erasure_state SET rows_erased_at = NULL`,
		`DELETE FROM meeting_guest_sessions`,
		// Clear KyIdentity sync freshness and all cursors (never tenancy.mode,
		// tenancy.staff_org_id, or erased_subjects) so startup refuses a pre-restore <24h
		// timestamp offline and replays orgs/erasures from zero once KyIdentity answers.
		`DELETE FROM server_settings WHERE key IN (
			'tenancy.kyidentity_synced_at',
			'tenancy.full_sync_at',
			'tenancy.orgs_revision',
			'tenancy.erased_revision',
			'tenancy.full_orgs_revision',
			'tenancy.full_erased_revision'
		)`,
	} {
		if _, err := tx.ExecContext(ctx, query); err != nil {
			return err
		}
	}
	// Mark active customer orgs unverified (suspended) until a fresh KyIdentity sync admits
	// them again; keep the single-tenant default org, the staff org, and terminal deleted
	// tombstones intact.
	if _, err := tx.ExecContext(ctx, s.rebind(`UPDATE tenants SET status = ?
		WHERE status = ? AND id <> ?
		AND NOT EXISTS (SELECT 1 FROM server_settings WHERE key = ? AND value = tenants.id)`),
		TenantStatusSuspended, TenantStatusActive, DefaultTenantID, TenancyStaffOrgSettingKey); err != nil {
		return err
	}
	// Whether members may export is KyIdentity's current word too, never the backup's.
	if _, err := tx.ExecContext(ctx, `UPDATE tenant_directory SET export_revision = 0`); err != nil {
		return err
	}
	// Clear cached storage pool grants so pre-restore ceilings/expiry cannot be spent before
	// a fresh KyIdentity report, while preserving pool_seq and pool_required_seq fences.
	if _, err := tx.ExecContext(ctx, s.rebind(`UPDATE tenants
		SET pool_ceiling_bytes = NULL, pool_expires_at = NULL, pool_answered_at = NULL, pool_reported_bytes = NULL
		WHERE id <> ?`), DefaultTenantID); err != nil {
		return err
	}
	if _, err := tx.ExecContext(ctx, s.rebind(`UPDATE call_sessions SET ended_at = ? WHERE ended_at IS NULL`), now.UnixMilli()); err != nil {
		return err
	}
	if _, err := tx.ExecContext(ctx, s.rebind(`UPDATE agents SET token_hash = '', token_state = ?, token_revision = token_revision + 1, expires_at = NULL WHERE token_state = ?`), AgentTokenRevoked, AgentTokenActive); err != nil {
		return err
	}
	// A guest link taken back after the backup would work again, so none does.
	if _, err := tx.ExecContext(ctx, s.rebind(`UPDATE meeting_guests SET revoked_at = ? WHERE revoked_at IS NULL`), now.UnixMilli()); err != nil {
		return err
	}
	at, err := s.numberPastLostMessages(ctx, tx)
	if err != nil {
		return err
	}
	if err := s.emptyBotDeviceLists(ctx, tx, at/1000); err != nil {
		return err
	}
	if _, err := tx.ExecContext(ctx, s.rebind(`INSERT INTO audit_records (action, details, created_at) VALUES (?, ?, ?)`),
		"restore.grants_invalidated", "Sessions, challenges, pairings, push subscriptions, guest links, active calls, bot tokens, one-time encryption keys, undelivered encryption mail, device verification pairings, tenancy sync state and cached storage pool grants invalidated. Users sign in again and rotate bot tokens.", now); err != nil {
		return err
	}
	return tx.Commit()
}

// joinedReadSeq (of a room ID) is where a new member's read cursor starts: at 0, so that everything
// is unread, but at the room's last number once a restore made the numbers jump (no room counts up to
// 10^12): what is unread is the difference of two numbers.
const joinedReadSeq = `(SELECT CASE WHEN last_seq >= 1000000000000 THEN last_seq ELSE 0 END FROM rooms WHERE id = ?)`

// lostPeriodsKey holds the times whose messages a restore lost: a JSON list of lostPeriod.
const lostPeriodsKey = "restore.lost_periods"

// lostPeriod is one restore's, in Unix ms: from the newest message of the backup to the restore.
type lostPeriod struct {
	From int64 `json:"from"`
	To   int64 `json:"to"`
}

// lostPeriodMargin covers a message that had its ID, but was not stored yet, when a newer one was,
// and the clocks of replicas that differ a little.
const lostPeriodMargin = time.Minute

// restoreClockBehind is how far the clock can lie behind what a backup holds for the restore to go on
// after that: apps believe no time more than a day ahead.
const restoreClockBehind = 23 * time.Hour

// E2EEMaxAheadOfRestore is how far above the time of the last restore, in seconds, a device may ask
// for a number it says it has seen: enough for a clock that was set back in between. Well inside
// restoreClockBehind, so that nobody can push the next restore out of it, and inside what the user's
// other devices still sign (web signableCount).
const E2EEMaxAheadOfRestore = 12 * 60 * 60

// numberPastLostMessages makes every room go on above any number the lost messages can have had, at
// the time in Unix ms: an app that has seen one of those would otherwise take the next messages for
// old ones and never ask for them. Everything restored counts as read. It also records the lost
// period, for MessageStates and RestoredAt.
//
// It answers the time of the restore: the database's clock, or the next full second after the newest
// time or number the backup holds, if the clock is behind that (restoreClockBehind). So no number of
// a device list, given or reserved, lies above it in seconds: apps know a list from before the
// restore by that. A list that claims a time still further ahead is dropped.
func (s *SQLStore) numberPastLostMessages(ctx context.Context, tx *sql.Tx) (int64, error) {
	var at, newest int64
	if err := tx.QueryRowContext(ctx, `SELECT `+s.dbNowMillis()).Scan(&at); err != nil {
		return 0, err
	}
	if err := tx.QueryRowContext(ctx, `SELECT COALESCE(MAX((SELECT MAX(m.created_at) FROM messages m WHERE m.tenant_id = t.id)), 0) FROM tenants t`).Scan(&newest); err != nil {
		return 0, err
	}
	periods, err := s.lostPeriods(ctx, tx)
	if err != nil {
		return 0, err
	}
	known, limit := int64(0), at+restoreClockBehind.Milliseconds()
	see := func(ms int64) {
		if ms < limit {
			known = max(known, ms)
		}
	}
	see(newest)
	for _, p := range periods {
		see(p.To)
	}
	for _, q := range []struct {
		query string
		unit  int64
	}{
		{`SELECT COALESCE(MAX(last_seq), 0) FROM rooms WHERE last_seq < ?`, 1},
		{`SELECT COALESCE(MAX(device_list_epoch), 0) FROM e2ee_master_keys WHERE device_list_epoch < ?`, 1000},
		{`SELECT COALESCE(MAX(device_list_reserved_epoch), 0) FROM e2ee_master_keys WHERE device_list_reserved_epoch < ?`, 1000},
		{`SELECT COALESCE(MAX(epoch), 0) FROM e2ee_bot_devices WHERE epoch < ?`, 1000},
	} {
		var n int64
		if err := tx.QueryRowContext(ctx, s.rebind(q.query), limit/q.unit).Scan(&n); err != nil {
			return 0, err
		}
		see(n * q.unit)
	}
	if known >= at {
		at = (known/1000 + 1) * 1000
	}
	if _, err := tx.ExecContext(ctx, s.rebind(`UPDATE e2ee_master_keys SET device_list = '', device_list_signature = '', device_list_epoch = 0, device_list_reserved_epoch = 0
		WHERE device_list_epoch > ? OR device_list_reserved_epoch > ?`), at/1000, at/1000); err != nil {
		return 0, err
	}
	if _, err := tx.ExecContext(ctx, s.rebind(`UPDATE rooms SET last_seq = ? WHERE last_seq < ?`), at, at); err != nil {
		return 0, err
	}
	if _, err := tx.ExecContext(ctx, `UPDATE room_members SET last_read_seq = (SELECT r.last_seq FROM rooms r WHERE r.id = room_members.room_id)`); err != nil {
		return 0, err
	}
	lost := lostPeriod{From: min(max(0, newest-lostPeriodMargin.Milliseconds()), at), To: at}
	if n := len(periods); n > 0 && periods[n-1].From == lost.From {
		periods = periods[:n-1] // run again before anything was written
	}
	value, err := json.Marshal(append(periods, lost))
	if err != nil {
		return 0, err
	}
	_, err = tx.ExecContext(ctx, s.rebind(`INSERT INTO server_settings (key, value, updated_at) VALUES (?, ?, ?)
		ON CONFLICT (key) DO UPDATE SET value = excluded.value, updated_at = excluded.updated_at`), lostPeriodsKey, string(value), time.Now().UTC())
	return at, err
}

// emptyBotDeviceLists takes every bot's device list away, as when its token is renewed, also one that
// an earlier identity of the owner signed. The next one has to lie above any epoch the lost lists can
// have had, so each bot gets an empty list at the time in Unix seconds, also one that had none: it may
// have got its first after the backup. The owners check the devices again. A person's list stays until
// one of their devices signs a new one, which ReserveDeviceList numbers the same way.
func (s *SQLStore) emptyBotDeviceLists(ctx context.Context, tx *sql.Tx, epoch int64) error {
	if _, err := tx.ExecContext(ctx, `DELETE FROM e2ee_bot_devices`); err != nil {
		return err
	}
	_, err := tx.ExecContext(ctx, s.rebind(`INSERT INTO e2ee_bot_devices (bot_user_id, tenant_id, owner_user_id, owner_version, epoch, devices, signature, updated_at)
		SELECT a.user_id, m.tenant_id, a.owner_user_id, m.version, ?, '[]', '', ?
		FROM agents a
		JOIN users u ON u.id = a.owner_user_id
		JOIN e2ee_master_keys m ON m.user_id = a.owner_user_id AND m.tenant_id = COALESCE(NULLIF(u.org_id, ''), ?)`), epoch, epoch, DefaultTenantID)
	return err
}

// RestoredAt is when this database was last restored from a backup, in Unix ms: 0 for never.
func (e *e2eeStore) RestoredAt(ctx context.Context) (int64, error) {
	return e.store.restoredAt(ctx, e.store.db)
}

func (s *SQLStore) restoredAt(ctx context.Context, db rowQuerier) (int64, error) {
	periods, err := s.lostPeriods(ctx, db)
	if err != nil || len(periods) == 0 {
		return 0, err
	}
	return periods[len(periods)-1].To, nil
}

type rowQuerier interface {
	QueryRowContext(context.Context, string, ...any) *sql.Row
}

func (s *SQLStore) lostPeriods(ctx context.Context, db rowQuerier) (periods []lostPeriod, err error) {
	var value string
	err = db.QueryRowContext(ctx, s.rebind(`SELECT value FROM server_settings WHERE key = ?`), lostPeriodsKey).Scan(&value)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	if err == nil {
		err = json.Unmarshal([]byte(value), &periods)
	}
	return periods, err
}

// madeIn reports whether a message ID was made in one of the periods: it carries its time.
func madeIn(periods []lostPeriod, messageID string) bool {
	raw, ok := strings.CutPrefix(messageID, "msg_")
	id, err := uuid.Parse(raw)
	if !ok || err != nil || id.Version() != 7 {
		return false
	}
	sec, nsec := id.Time().UnixTime()
	at := time.Unix(sec, nsec).UnixMilli()
	for _, p := range periods {
		if at >= p.From && at <= p.To {
			return true
		}
	}
	return false
}

// lostStates answers, of the IDs that the caller can't read, those a restore lost. An ID that is
// still stored, in whatever organization or room, is not among them.
func (c *chatStore) lostStates(ctx context.Context, ids []string) ([]MessageState, error) {
	periods, err := c.store.lostPeriods(ctx, c.store.db)
	if err != nil || len(periods) == 0 {
		return nil, err
	}
	var out []MessageState
	for _, id := range ids {
		if !madeIn(periods, id) {
			continue
		}
		var stored bool
		if err := c.store.db.QueryRowContext(ctx, c.store.rebind(`SELECT EXISTS (SELECT 1 FROM messages WHERE id = ?)`), id).Scan(&stored); err != nil {
			return nil, err
		}
		if !stored {
			out = append(out, MessageState{ID: id, Lost: true})
		}
	}
	return out, nil
}

// ResumePoolReports is the offline operator step after a restore that lets every org's storage
// reports start again (`kymessages resume-storage-reports`): KyIdentity keeps the highest sequence
// it has seen, which a restored pool_seq lies below. Each org's sequence becomes the largest of its
// own, the one KyIdentity answered (pool_required_seq) and the database's time in Unix ms, and what
// is left of an older grant goes, so uploads wait for a fresh one. Never automatic: a stale or
// isolated replica that advanced itself would overwrite a newer writer's usage.
func (s *SQLStore) ResumePoolReports(ctx context.Context) error {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	largest := "GREATEST"
	if s.driver != "postgres" {
		largest = "MAX"
	}
	if _, err := tx.ExecContext(ctx, s.rebind(`UPDATE tenants
		SET pool_seq = `+largest+`(pool_seq, pool_required_seq, `+s.dbNowMillis()+`), pool_required_seq = 0,
			pool_ceiling_bytes = NULL, pool_expires_at = NULL, pool_answered_at = NULL, pool_reported_bytes = NULL
		WHERE id <> ?`), DefaultTenantID); err != nil {
		return err
	}
	if _, err := tx.ExecContext(ctx, s.rebind(`INSERT INTO audit_records (action, details, created_at) VALUES (?, ?, ?)`),
		"restore.storage_reports_resumed", "Storage report sequences advanced and cached storage pool grants cleared for every organization.", time.Now().UTC()); err != nil {
		return err
	}
	return tx.Commit()
}
