package store

import (
	"context"
	"database/sql"
	"encoding/json"
	"testing"
	"time"
)

// Each org's sequence becomes the largest of its own, the one KyIdentity answered and the current
// time in ms; the stale mark and every trace of an older grant go.
func TestResumePoolReports(t *testing.T) {
	ctx := context.Background()
	s := openRevokeTestStore(t)
	ahead := time.Now().Add(time.Hour).UnixMilli()
	orgs := map[string]struct{ seq, required int64 }{
		"0a000000-0000-4000-8000-000000000001": {seq: 7},                       // below everything: the time
		"0a000000-0000-4000-8000-000000000002": {seq: 7, required: 9},          // the same, marked stale
		"0a000000-0000-4000-8000-000000000003": {seq: ahead, required: 9},      // its own
		"0a000000-0000-4000-8000-000000000004": {seq: 7, required: ahead + 50}, // KyIdentity's
	}
	for id, o := range orgs {
		if _, err := s.Chat().EnsureTenant(ctx, id); err != nil {
			t.Fatal(err)
		}
		if _, err := s.db.ExecContext(ctx, s.rebind(`UPDATE tenants SET pool_seq = ?, pool_required_seq = ?,
			pool_ceiling_bytes = 1, pool_expires_at = ?, pool_answered_at = ?, pool_reported_bytes = 1 WHERE id = ?`), o.seq, o.required, ahead, ahead, id); err != nil {
			t.Fatal(err)
		}
	}
	before := time.Now().UnixMilli()
	if err := s.ResumePoolReports(ctx); err != nil {
		t.Fatal(err)
	}
	for id, o := range orgs {
		var seq, required int64
		var ceiling, expires, answered, reported sql.NullInt64
		if err := s.db.QueryRowContext(ctx, s.rebind(`SELECT pool_seq, pool_required_seq, pool_ceiling_bytes, pool_expires_at, pool_answered_at, pool_reported_bytes FROM tenants WHERE id = ?`), id).
			Scan(&seq, &required, &ceiling, &expires, &answered, &reported); err != nil {
			t.Fatal(err)
		}
		if want := max(o.seq, o.required); want >= ahead && seq != want || want < ahead && (seq < before-5000 || seq >= ahead) {
			t.Errorf("%+v: sequence %d (now %d)", o, seq, before)
		}
		if required != 0 || ceiling.Valid || expires.Valid || answered.Valid || reported.Valid {
			t.Errorf("%+v: left %d %v %v %v %v", o, required, ceiling, expires, answered, reported)
		}
	}
	var audits int
	if err := s.db.QueryRowContext(ctx, `SELECT COUNT(*) FROM audit_records WHERE action = 'restore.storage_reports_resumed'`).Scan(&audits); err != nil || audits != 1 {
		t.Errorf("audit rows: %d %v", audits, err)
	}
}

// The time of a restore lies after everything the backup knows, in full seconds, when the clock was
// set back a little: no device list from before it has a higher number. What lies too far ahead for
// apps to believe the time of doesn't move it, and a list with such a number is dropped.
func TestRestoreTimeLiesAfterEverythingTheBackupHolds(t *testing.T) {
	ctx := context.Background()
	const org = "0a000000-0000-4000-8000-000000000001"
	insertMaster := func(column string) string {
		return `INSERT INTO e2ee_master_keys (user_id, tenant_id, version, master_key, self_signature, backup_key, backup_signature, recovery_master, recovery_backup, updated_at, device_list, device_list_signature, ` +
			column + `) VALUES ('u', '` + org + `', 1, '', '', '', '', '', '', 0, '["D1"]', 'sig', ?)`
	}
	for name, src := range map[string]struct {
		query string
		unit  int64
	}{
		"an earlier restore":  {"", 1},
		"a message":           {`INSERT INTO messages (id, tenant_id, room_id, seq, sender_id, sender_name, body, encoding, created_at) VALUES ('msg_x', '` + org + `', 'r', 1, 'u', 'u', 'x', 'plain_v1', ?)`, 1},
		"a room's number":     {`UPDATE rooms SET last_seq = ?`, 1},
		"a device list":       {insertMaster("device_list_epoch"), 1000},
		"a reserved list":     {insertMaster("device_list_reserved_epoch"), 1000},
		"a bot's device list": {`INSERT INTO e2ee_bot_devices (bot_user_id, tenant_id, owner_user_id, owner_version, epoch, devices, signature, updated_at) VALUES ('u', '` + org + `', 'u', 1, ?, '[]', '', 0)`, 1000},
	} {
		for _, ahead := range []time.Duration{time.Hour, 48 * time.Hour} {
			t.Run(name+" "+ahead.String(), func(t *testing.T) {
				s := openRevokeTestStore(t)
				if _, err := s.Chat().EnsureTenant(ctx, org); err != nil {
					t.Fatal(err)
				}
				if err := s.Users().CreateUser(ctx, &User{ID: "u", Username: "u", Role: "user", Status: "active", SSOProvider: "kyidentity", SSOSubject: "u", OrgID: org}); err != nil {
					t.Fatal(err)
				}
				if err := s.Chat().CreateRoom(ctx, &Room{ID: "r", TenantID: org, Kind: RoomKindChannel, Name: "r", CreatedBy: "u"}, []string{"u"}); err != nil {
					t.Fatal(err)
				}
				now := time.Now().UnixMilli()
				known := (now + ahead.Milliseconds()) / src.unit
				query, arg := src.query, any(known)
				if query == "" {
					value, _ := json.Marshal([]lostPeriod{{From: 1, To: known}})
					query, arg = `INSERT INTO server_settings (key, value, updated_at) VALUES ('`+lostPeriodsKey+`', ?, CURRENT_TIMESTAMP)`, string(value)
				}
				if _, err := s.db.ExecContext(ctx, s.rebind(query), arg); err != nil {
					t.Fatal(err)
				}
				if err := s.InvalidateRestoredGrants(ctx); err != nil {
					t.Fatal(err)
				}
				periods, err := s.lostPeriods(ctx, s.db)
				if err != nil {
					t.Fatal(err)
				}
				last := periods[len(periods)-1]
				if last.From > last.To {
					t.Errorf("lost from %d to %d", last.From, last.To)
				}
				if near := ahead == time.Hour; near && last.To != (known*src.unit/1000+1)*1000 || !near && (last.To < now-5000 || last.To > now+60_000) {
					t.Errorf("restored at %d; the backup holds %d, the clock said %d", last.To, known*src.unit, now)
				}
				var above int
				if err := s.db.QueryRowContext(ctx, s.rebind(`SELECT (SELECT COUNT(*) FROM e2ee_master_keys WHERE device_list_epoch > ? OR device_list_reserved_epoch > ?) + (SELECT COUNT(*) FROM e2ee_bot_devices WHERE epoch > ?)`),
					last.To/1000, last.To/1000, last.To/1000).Scan(&above); err != nil || above != 0 {
					t.Errorf("%d lists have a number above the restore, %v", above, err)
				}
				// A room that is still further on keeps its number.
				var seq int64
				if err := s.db.QueryRowContext(ctx, `SELECT last_seq FROM rooms`).Scan(&seq); err != nil || seq != last.To && !(name == "a room's number" && seq == known) {
					t.Errorf("the room goes on at %d, %v", seq, err)
				}
			})
		}
	}
}
