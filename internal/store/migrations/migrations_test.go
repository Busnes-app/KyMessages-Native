package migrations_test

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/Busnes-app/ky_server_base/internal/store"
	"github.com/Busnes-app/ky_server_base/internal/store/migrations"
	"github.com/Busnes-app/ky_server_base/internal/testdb"
	_ "github.com/jackc/pgx/v5/stdlib"
	_ "modernc.org/sqlite"
)

// A v16 database with 1/7/30-day rooms holding events blanked by the old expiry.
func TestThreadAutoPurgeMigratesV16(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	cfg := testdb.Config(t)
	driver := "sqlite"
	if cfg.Driver == "postgres" {
		driver = "pgx"
	}
	db, err := sql.Open(driver, cfg.DSN)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	if err := migrations.RunThrough(ctx, db, cfg.Driver, 16); err != nil {
		t.Fatal(err)
	}
	exec := func(q string, args ...any) error {
		if driver == "pgx" {
			var b strings.Builder
			n := 0
			for _, r := range q {
				if r == '?' {
					n++
					fmt.Fprintf(&b, "$%d", n)
				} else {
					b.WriteRune(r)
				}
			}
			q = b.String()
		}
		_, err := db.ExecContext(ctx, q, args...)
		return err
	}
	must := func(err error) {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
	}
	now := time.Now().UTC()
	must(exec(`INSERT INTO users (id, username, created_at, updated_at) VALUES ('owner', 'owner', ?, ?)`, now, now))
	const live = "b3BhcXVl"
	for _, days := range []int64{1, 7, 30} {
		room := fmt.Sprintf("r%d", days)
		// The old sweep blanked sequences 1 and 2 and raised the floor and bytes past them.
		must(exec(`INSERT INTO messaging_rooms (id, name, owner_id, created_at, retention_days, sequence, retained_from, retained_bytes) VALUES (?, ?, 'owner', ?, ?, 3, 3, ?)`, room, room, now.Unix(), days, len(live)))
		old := now.Add(-time.Duration(days+5) * 24 * time.Hour)
		for seq, at := range map[int64]time.Time{1: old, 2: old.Add(time.Second), 3: now} {
			payload := ""
			if seq == 3 {
				payload = live
			}
			must(exec(`INSERT INTO messaging_events (room_id, sequence, device_id, event_id, kind, epoch, roster_hash, payload, request_hash, created_at, expires_at) VALUES (?, ?, 'dev', ?, 'application', 1, 'h', ?, 'rh', ?, ?)`,
				room, seq, fmt.Sprintf("e%d", seq), payload, at.Unix(), at.Unix()+days*86400))
			must(exec(`INSERT INTO audit_records (user_id, action, resource, details, created_at) VALUES ('owner', 'messaging.event_accepted', ?, ?, ?)`,
				room, fmt.Sprintf("device_id=dev sequence=%d kind=application", seq), at))
		}
		must(exec(`INSERT INTO audit_records (user_id, action, resource, details, created_at) VALUES ('owner', 'messaging.room_created', ?, '', ?)`, room, old))
	}

	// Through 17 only: migration 21 drops these tables.
	must(migrations.RunThrough(ctx, db, cfg.Driver, 17))

	scalar := func(q, room string) int64 {
		t.Helper()
		if driver == "pgx" {
			q = strings.Replace(q, "?", "$1", 1)
		}
		var n int64
		must(db.QueryRowContext(ctx, q, room).Scan(&n))
		return n
	}
	for _, days := range []int64{1, 7, 30} {
		room := fmt.Sprintf("r%d", days)
		for q, want := range map[string]int64{
			`SELECT retention_days FROM messaging_rooms WHERE id = ?`:                                                         days,
			`SELECT COUNT(*) FROM messaging_events WHERE room_id = ?`:                                                         1,
			`SELECT MIN(sequence) FROM messaging_events WHERE room_id = ?`:                                                    3,
			`SELECT retained_from FROM messaging_rooms WHERE id = ?`:                                                          3,
			`SELECT sequence FROM messaging_rooms WHERE id = ?`:                                                               3,
			`SELECT retained_bytes FROM messaging_rooms WHERE id = ?`:                                                         int64(len(live)),
			`SELECT COALESCE(SUM(LENGTH(payload)), 0) FROM messaging_events WHERE room_id = ?`:                                int64(len(live)),
			`SELECT COUNT(*) FROM audit_records WHERE action = 'messaging.event_accepted' AND resource = ?`:                   1,
			`SELECT COUNT(*) FROM audit_records WHERE details = 'device_id=dev sequence=3 kind=application' AND resource = ?`: 1,
			`SELECT COUNT(*) FROM audit_records WHERE action = 'messaging.room_created' AND resource = ?`:                     1,
		} {
			if got := scalar(q, room); got != want {
				t.Errorf("%s [%s] = %d, want %d", q, room, got, want)
			}
		}
	}
	if err := exec(`UPDATE messaging_rooms SET retention_days = 5 WHERE id = 'r1'`); err == nil {
		t.Error("CHECK accepted retention 5")
	}
	must(exec(`UPDATE messaging_rooms SET retention_days = 0 WHERE id = 'r1'`))
	if err := exec(`UPDATE messaging_events SET expires_at = 0`); err == nil {
		t.Error("messaging_events.expires_at still exists")
	}
}

// Devices suspended before migration 19 start their 30 days at upgrade instead of never.
func TestSuspendedAtBackfill(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	cfg := testdb.Config(t)
	driver := "sqlite"
	if cfg.Driver == "postgres" {
		driver = "pgx"
	}
	db, err := sql.Open(driver, cfg.DSN)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	if err := migrations.RunThrough(ctx, db, cfg.Driver, 18); err != nil {
		t.Fatal(err)
	}
	now := time.Now().UTC()
	if _, err := db.ExecContext(ctx, `INSERT INTO users (id, username, created_at, updated_at) VALUES ('owner', 'owner', $1, $2)`, now, now); err != nil {
		t.Fatal(err)
	}
	for _, d := range []struct {
		id, status string
		token      any
	}{{"suspended", "approved", nil}, {"live", "approved", "hash"}, {"revoked", "revoked", nil}} {
		if _, err := db.ExecContext(ctx, `INSERT INTO messaging_devices (id, user_id, name, public_key, status, challenge, enrollment_session, expires_at, token_hash, created_at) VALUES ($1, 'owner', 'n', $2, $3, '', '', 0, $4, 0)`, d.id, d.id, d.status, d.token); err != nil {
			t.Fatal(err)
		}
	}
	before := time.Now().Unix()
	if err := migrations.RunThrough(ctx, db, cfg.Driver, 19); err != nil {
		t.Fatal(err)
	}
	after := time.Now().Unix()
	for id, wantSet := range map[string]bool{"suspended": true, "live": false, "revoked": false} {
		var at int64
		if err := db.QueryRowContext(ctx, `SELECT suspended_at FROM messaging_devices WHERE id = $1`, id).Scan(&at); err != nil {
			t.Fatal(err)
		}
		if wantSet && (at < before || at > after) || !wantSet && at != 0 {
			t.Errorf("%s suspended_at = %d, migration ran in [%d, %d]", id, at, before, after)
		}
	}
}

// Migration 20 renames the stored KySignOn provider; rerunning its SQL changes nothing more.
func TestKyIdentityProviderRename(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	cfg := testdb.Config(t)
	driver := "sqlite"
	if cfg.Driver == "postgres" {
		driver = "pgx"
	}
	db, err := sql.Open(driver, cfg.DSN)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	must := func(_ sql.Result, err error) {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
	}
	if err := migrations.RunThrough(ctx, db, cfg.Driver, 19); err != nil {
		t.Fatal(err)
	}
	now := time.Now().UTC()
	for _, u := range [][2]string{{"suite", "kysignon"}, {"local", "local"}, {"generic", "oidc"}} {
		must(db.ExecContext(ctx, `INSERT INTO users (id, username, sso_provider, sso_subject, created_at, updated_at) VALUES ($1, $1, $2, $1, $3, $4)`, u[0], u[1], now, now))
	}
	must(db.ExecContext(ctx, `INSERT INTO directory_sync_state (provider, subject, revision) VALUES ('kysignon', 'suite', 7)`))
	must(db.ExecContext(ctx, `INSERT INTO directory_sync_events (provider, event_id) VALUES ('kysignon', 'evt-1')`))

	check := func(run string) {
		t.Helper()
		for id, want := range map[string]string{"suite": "kyidentity", "local": "local", "generic": "oidc"} {
			var got string
			if err := db.QueryRowContext(ctx, `SELECT sso_provider FROM users WHERE id = $1`, id).Scan(&got); err != nil {
				t.Fatal(err)
			}
			if got != want {
				t.Errorf("%s: user %s sso_provider = %q, want %q", run, id, got, want)
			}
		}
		for _, q := range []string{
			`SELECT COUNT(*) FROM directory_sync_state WHERE provider = 'kyidentity' AND subject = 'suite' AND revision = 7`,
			`SELECT COUNT(*) FROM directory_sync_events WHERE provider = 'kyidentity' AND event_id = 'evt-1'`,
		} {
			var n int
			if err := db.QueryRowContext(ctx, q).Scan(&n); err != nil {
				t.Fatal(err)
			}
			if n != 1 {
				t.Errorf("%s: %s = %d, want 1", run, q, n)
			}
		}
		var stale int
		if err := db.QueryRowContext(ctx, `SELECT (SELECT COUNT(*) FROM users WHERE sso_provider = 'kysignon') + (SELECT COUNT(*) FROM directory_sync_state WHERE provider = 'kysignon') + (SELECT COUNT(*) FROM directory_sync_events WHERE provider = 'kysignon')`).Scan(&stale); err != nil {
			t.Fatal(err)
		}
		if stale != 0 {
			t.Errorf("%s: %d kysignon rows remain", run, stale)
		}
	}
	if err := migrations.Run(ctx, db, cfg.Driver); err != nil {
		t.Fatal(err)
	}
	check("first run")
	// Forget that v20 ran so the second Run executes its SQL again.
	must(db.ExecContext(ctx, `DELETE FROM schema_migrations WHERE version = 20`))
	if err := migrations.Run(ctx, db, cfg.Driver); err != nil {
		t.Fatal(err)
	}
	check("second run")
}

// Migration 21 removes the retired messaging stack; rerunning it is harmless.
func TestDropMessagingTables(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	cfg := testdb.Config(t)
	driver := "sqlite"
	if cfg.Driver == "postgres" {
		driver = "pgx"
	}
	dsn := cfg.DSN
	if driver == "sqlite" {
		dsn += "?_pragma=foreign_keys(1)"
	}
	db, err := sql.Open(driver, dsn)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	if err := migrations.RunThrough(ctx, db, cfg.Driver, 20); err != nil {
		t.Fatal(err)
	}
	now := time.Now().UTC()
	exec := func(q string, args ...any) {
		t.Helper()
		if _, err := db.ExecContext(ctx, q, args...); err != nil {
			t.Fatal(q, err)
		}
	}
	exec(`INSERT INTO users (id, username, sso_provider, sso_subject, created_at, updated_at) VALUES ('u1', 'u1', 'kyidentity', 'u1', $1, $2)`, now, now)
	exec(`INSERT INTO sessions (token_hash, user_id, created_at, expires_at) VALUES ('s1', 'u1', $1, $2)`, now, now.Add(time.Hour))
	exec(`INSERT INTO audit_records (action, details, created_at) VALUES ('messaging.device_resumed', '', $1)`, now)
	exec(`INSERT INTO audit_records (action, details, created_at) VALUES ('admin.login', '', $1)`, now)
	for _, key := range []string{"messages_backup_interval_sec", "messages_backup_last_attempt", "messages_kyrecovery_last_deposit", "backup_interval_sec"} {
		exec(`INSERT INTO server_settings (key, value, updated_at) VALUES ($1, '1', $2)`, key, now)
	}
	// A row in every messaging table, so a drop blocked by a foreign key fails the migration.
	exec(`INSERT INTO messaging_identities (user_id) VALUES ('u1')`)
	exec(`INSERT INTO messaging_devices (id, user_id, name, public_key, status, challenge, enrollment_session, expires_at, token_hash, created_at) VALUES ('d1', 'u1', 'n', 'pk', 'approved', '', '', 0, 'th', 0)`)
	exec(`INSERT INTO messaging_rooms (id, name, owner_id, created_at) VALUES ('r1', 'r', 'u1', 0)`)
	exec(`INSERT INTO messaging_members (room_id, user_id, status) VALUES ('r1', 'u1', 'active')`)
	exec(`INSERT INTO messaging_events (room_id, sequence, device_id, event_id, kind, epoch, roster_hash, payload, request_hash, created_at) VALUES ('r1', 1, 'd1', 'e1', 'commit', 1, 'h', 'p', 'rh', 0)`)
	exec(`INSERT INTO messaging_welcomes (room_id, sequence, device_id, payload) VALUES ('r1', 1, 'd1', 'w')`)
	exec(`INSERT INTO messaging_epoch_devices (room_id, device_id, generation, joined_sequence) VALUES ('r1', 'd1', 1, 1)`)
	exec(`INSERT INTO messaging_key_packages (id, device_id, payload, expires_at) VALUES ('k1', 'd1', 'p', 0)`)
	exec(`INSERT INTO messaging_recovery_auth (state_hash, user_id, session_hash, device_id, public_key, subject, registry_hash, sealed_request, created_at, expires_at) VALUES ('st', 'u1', 's1', 'd1', 'pk', 'u1', 'rh', 'sr', 0, 0)`)
	exec(`INSERT INTO messaging_reset_receipts (state_hash, user_id, session_hash, device_id, identity_generation, completed_at) VALUES ('st', 'u1', 's1', 'd1', 1, 0)`)

	check := func(run string) {
		t.Helper()
		for _, table := range []string{"messaging_welcomes", "messaging_events", "messaging_epoch_devices", "messaging_members", "messaging_rooms", "messaging_key_packages", "messaging_recovery_auth", "messaging_reset_receipts", "messaging_devices", "messaging_identities"} {
			if _, err := db.ExecContext(ctx, `SELECT 1 FROM `+table+` LIMIT 1`); err == nil {
				t.Errorf("%s: %s still exists", run, table)
			}
		}
		idxQ := `SELECT COUNT(*) FROM sqlite_master WHERE type = 'index' AND name = 'audit_action_resource_created'`
		if cfg.Driver == "postgres" {
			idxQ = `SELECT COUNT(*) FROM pg_indexes WHERE schemaname = current_schema() AND indexname = 'audit_action_resource_created'`
		}
		for q, want := range map[string]int{
			idxQ: 0,
			`SELECT COUNT(*) FROM audit_records WHERE action LIKE 'messaging.%'`:     0,
			`SELECT COUNT(*) FROM audit_records WHERE action = 'admin.login'`:        1,
			`SELECT COUNT(*) FROM server_settings WHERE key LIKE 'messages_%'`:       0,
			`SELECT COUNT(*) FROM server_settings WHERE key = 'backup_interval_sec'`: 1,
			`SELECT COUNT(*) FROM users WHERE id = 'u1'`:                             1,
			`SELECT COUNT(*) FROM sessions WHERE token_hash = 's1'`:                  1,
		} {
			var n int
			if err := db.QueryRowContext(ctx, q).Scan(&n); err != nil {
				t.Fatal(err)
			}
			if n != want {
				t.Errorf("%s: %s = %d, want %d", run, q, n, want)
			}
		}
	}
	if err := migrations.Run(ctx, db, cfg.Driver); err != nil {
		t.Fatal(err)
	}
	check("first run")
	// Forget that v21 ran so the second Run executes its SQL again.
	exec(`DELETE FROM schema_migrations WHERE version = 21`)
	if err := migrations.Run(ctx, db, cfg.Driver); err != nil {
		t.Fatal(err)
	}
	check("rerun")
}

// A database migrated by a newer build is refused, both by Run and by store.Open.
func TestNewerSchemaIsRefused(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	cfg := testdb.Config(t)
	st, err := store.Open(ctx, cfg)
	if err != nil {
		t.Fatal(err)
	}
	if err := st.Close(); err != nil {
		t.Fatal(err)
	}
	driver := "sqlite"
	if cfg.Driver == "postgres" {
		driver = "pgx"
	}
	db, err := sql.Open(driver, cfg.DSN)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	if _, err := db.ExecContext(ctx, `INSERT INTO schema_migrations (version, name, applied_at) VALUES (9999, 'from_the_future', $1)`, time.Now().UTC()); err != nil {
		t.Fatal(err)
	}
	if err := migrations.Run(ctx, db, cfg.Driver); !errors.Is(err, migrations.ErrNewerSchema) {
		t.Fatalf("Run on a newer schema: %v", err)
	}
	if st, err := store.Open(ctx, cfg); !errors.Is(err, migrations.ErrNewerSchema) {
		if st != nil {
			_ = st.Close()
		}
		t.Fatalf("store.Open on a newer schema: %v", err)
	}
}

func TestRunRefusesAnUnknownDriver(t *testing.T) {
	t.Parallel()
	if err := migrations.Run(context.Background(), nil, "mysql"); err == nil {
		t.Fatal("unknown driver accepted")
	}
}

// Migration 52 removes incoming webhooks for end-to-end encryption, leaving one audit row per
// webhook that was still live.
func TestRemoveRoomWebhooks(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	cfg := testdb.Config(t)
	driver := "sqlite"
	if cfg.Driver == "postgres" {
		driver = "pgx"
	}
	db, err := sql.Open(driver, cfg.DSN)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	if err := migrations.RunThrough(ctx, db, cfg.Driver, 31); err != nil {
		t.Fatal(err)
	}
	exec := func(q string) {
		t.Helper()
		if _, err := db.ExecContext(ctx, q); err != nil {
			t.Fatal(q, err)
		}
	}
	exec(`INSERT INTO tenants (id, slug, display_name, created_at) VALUES ('t1', 't1', 'T', 0)`)
	exec(`INSERT INTO rooms (id, tenant_id, kind, created_by, created_at) VALUES ('r1', 't1', 'channel', 'u1', 0)`)
	exec(`INSERT INTO room_webhooks (id, tenant_id, room_id, name, direction, token_hash, created_by, created_at) VALUES ('wh_live', 't1', 'r1', 'CI', 'incoming', 'h1', 'u1', 0)`)
	exec(`INSERT INTO room_webhooks (id, tenant_id, room_id, name, direction, token_hash, created_by, revoked_at, created_at) VALUES ('wh_old', 't1', 'r1', 'Old', 'incoming', 'h2', 'u1', 5, 0)`)
	if err := migrations.Run(ctx, db, cfg.Driver); err != nil {
		t.Fatal(err)
	}
	if _, err := db.ExecContext(ctx, `SELECT 1 FROM room_webhooks`); err == nil {
		t.Fatal("room_webhooks still exists")
	}
	var n int
	var who, which string
	if err := db.QueryRowContext(ctx, `SELECT COUNT(*), MIN(user_id), MIN(resource) FROM audit_records WHERE action = 'webhook.removed'`).Scan(&n, &who, &which); err != nil || n != 1 || who != "u1" || which != "wh_live" {
		t.Fatalf("audit rows = %d (%s, %s) %v, want one for the live webhook", n, who, which, err)
	}
}

// Replicas start together. On PostgreSQL the migration lock makes every runner wait for the
// first, then find nothing left to apply; without it one of them fails on schema_migrations.
func TestConcurrentRunsAllSucceed(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	cfg := testdb.Config(t)
	driver := "sqlite"
	if cfg.Driver == "postgres" {
		driver = "pgx"
	} else {
		t.Skip("one SQLite file has one writer; the lock is PostgreSQL only")
	}
	const n = 4
	errs := make(chan error, n)
	for range n {
		go func() {
			db, err := sql.Open(driver, cfg.DSN)
			if err != nil {
				errs <- err
				return
			}
			defer db.Close()
			errs <- migrations.Run(ctx, db, cfg.Driver)
		}()
	}
	for range n {
		if err := <-errs; err != nil {
			t.Fatalf("concurrent migration run: %v", err)
		}
	}
}

// Migration 56 rekeys meetings by (tenant_id, id): existing meetings, windows and guests keep
// their data and gain their meeting's tenant, and a second org may then reuse a meeting ID.
func TestMeetingsPerTenantKeyKeepsData(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	cfg := testdb.Config(t)
	driver, dsn := "sqlite", cfg.DSN+"?_pragma=foreign_keys(1)"
	if cfg.Driver == "postgres" {
		driver, dsn = "pgx", cfg.DSN
	}
	db, err := sql.Open(driver, dsn)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	if err := migrations.RunThrough(ctx, db, cfg.Driver, 55); err != nil {
		t.Fatal(err)
	}
	ph := func(q string) string {
		if driver != "pgx" {
			return q
		}
		n := 0
		var b strings.Builder
		for _, r := range q {
			if r == '?' {
				n++
				fmt.Fprintf(&b, "$%d", n)
				continue
			}
			b.WriteRune(r)
		}
		return b.String()
	}
	exec := func(q string, args ...any) {
		t.Helper()
		if _, err := db.ExecContext(ctx, ph(q), args...); err != nil {
			t.Fatal(q, err)
		}
	}
	exec(`INSERT INTO tenants (id, slug, display_name, created_at) VALUES ('org-a', 'org-a', 'A', 1), ('org-b', 'org-b', 'B', 1)`)
	exec(`INSERT INTO rooms (id, tenant_id, kind, name, topic, is_private, last_seq, created_by, created_at) VALUES ('rm-a', 'org-a', 'meeting', 'A', '', 1, 0, 'u', 1), ('rm-b', 'org-b', 'meeting', 'B', '', 1, 0, 'u', 1)`)
	exec(`INSERT INTO meetings (id, tenant_id, room_id, organizer_sub, title, updated_at) VALUES ('m1', 'org-a', 'rm-a', 's', 'T', 1)`)
	exec(`INSERT INTO meeting_windows (meeting_id, starts_at, ends_at) VALUES ('m1', 10, 20)`)
	exec(`INSERT INTO meeting_guests (id, meeting_id, guest_key, token_hash, created_at) VALUES ('g1', 'm1', 'k', 'h1', 1)`)
	if err := migrations.Run(ctx, db, cfg.Driver); err != nil {
		t.Fatal(err)
	}
	var tw, tg string
	if err := db.QueryRowContext(ctx, `SELECT w.tenant_id, g.tenant_id FROM meeting_windows w JOIN meeting_guests g ON g.meeting_id = w.meeting_id WHERE w.meeting_id = 'm1'`).Scan(&tw, &tg); err != nil || tw != "org-a" || tg != "org-a" {
		t.Fatalf("children after migration: %q %q %v", tw, tg, err)
	}
	// Another org may now hold the same meeting ID, with its own windows and guest key.
	exec(`INSERT INTO meetings (id, tenant_id, room_id, organizer_sub, title, updated_at) VALUES ('m1', 'org-b', 'rm-b', 's', 'T', 1)`)
	exec(`INSERT INTO meeting_windows (tenant_id, meeting_id, starts_at, ends_at) VALUES ('org-b', 'm1', 10, 20)`)
	exec(`INSERT INTO meeting_guests (id, tenant_id, meeting_id, guest_key, token_hash, created_at) VALUES ('g2', 'org-b', 'm1', 'k', 'h2', 1)`)
	// A child naming a meeting its org does not hold is refused.
	if _, err := db.ExecContext(ctx, ph(`INSERT INTO meeting_windows (tenant_id, meeting_id, starts_at, ends_at) VALUES ('org-c', 'm1', 1, 2)`)); err == nil {
		t.Fatal("window for another org's meeting was accepted")
	}
	// Deleting one org's meeting cascades to its children only.
	exec(`DELETE FROM meetings WHERE tenant_id = 'org-a' AND id = 'm1'`)
	var n int
	if err := db.QueryRowContext(ctx, `SELECT COUNT(*) FROM meeting_guests`).Scan(&n); err != nil || n != 1 {
		t.Fatalf("guests after deleting org-a's meeting: %d %v", n, err)
	}
}

func TestErasedSubjectUpgradeRetainsPermanentFences(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	cfg := testdb.Config(t)
	driver := "sqlite"
	if cfg.Driver == "postgres" {
		driver = "pgx"
	}
	db, err := sql.Open(driver, cfg.DSN)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	if err := migrations.RunThrough(ctx, db, cfg.Driver, 62); err != nil {
		t.Fatal(err)
	}
	for _, q := range []string{
		`INSERT INTO user_subjects(provider,subject,user_id,org_id) VALUES ('kyidentity','upgrade-erased','old-id','old-org')`,
		`INSERT INTO user_erasure_state(user_id,tenant_id,completed_at) VALUES ('old-id','old-org',123)`,
		`INSERT INTO users(id,username,created_at,updated_at,sso_provider,sso_subject,org_id,status) VALUES ('restored-id','restored','2026-11-01T00:00:00Z','2026-11-01T00:00:00Z','kyidentity','upgrade-erased','old-org','active')`,
	} {
		if _, err := db.ExecContext(ctx, q); err != nil {
			t.Fatal(err)
		}
	}
	if err := migrations.Run(ctx, db, cfg.Driver); err != nil {
		t.Fatal(err)
	}
	var subject, org, status string
	var erasedAt int64
	if err := db.QueryRowContext(ctx, `SELECT subject,org_id,erased_at FROM erased_subjects`).Scan(&subject, &org, &erasedAt); err != nil || subject != "upgrade-erased" || org != "old-org" || erasedAt != 123 {
		t.Fatalf("upgrade lost provenance: %q %q %d %v", subject, org, erasedAt, err)
	}
	if err := db.QueryRowContext(ctx, `SELECT status FROM users WHERE id='restored-id'`).Scan(&status); err != nil || status != "deleted" {
		t.Fatalf("upgrade left restored subject active: %q %v", status, err)
	}
	for _, q := range []string{
		`UPDATE erased_subjects SET erased_at=0`,
		`DELETE FROM erased_subjects`,
		`UPDATE users SET status='active' WHERE id='restored-id'`,
		`INSERT INTO users(id,username,created_at,updated_at,sso_provider,sso_subject,org_id) VALUES ('new-id','new','2026-11-01T00:00:00Z','2026-11-01T00:00:00Z','kyidentity','upgrade-erased','old-org')`,
	} {
		if _, err := db.ExecContext(ctx, q); err == nil {
			t.Fatalf("permanent fence allowed %s", q)
		}
	}
	// Single-mode accounts remain outside the hosted fence, byte for byte.
	if _, err := db.ExecContext(ctx, `INSERT INTO users(id,username,created_at,updated_at,sso_provider,sso_subject) VALUES ('single-id','single','2026-11-01T00:00:00Z','2026-11-01T00:00:00Z','kyidentity','upgrade-erased')`); err != nil {
		t.Fatalf("single-mode account changed: %v", err)
	}
}

func TestCallRoutingUpgradePreservesSingleModeCallRecords(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	cfg := testdb.Config(t)
	driver := "sqlite"
	if cfg.Driver == "postgres" {
		driver = "pgx"
	}
	db, err := sql.Open(driver, cfg.DSN)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	if err := migrations.RunThrough(ctx, db, cfg.Driver, 63); err != nil {
		t.Fatal(err)
	}
	for _, q := range []string{
		`INSERT INTO rooms(id,tenant_id,kind,created_by,created_at) VALUES ('legacy-call-room','default','channel','legacy-owner',123)`,
		`INSERT INTO call_sessions(id,tenant_id,room_id,mode,epoch,sfu_sticky,livekit_room,started_by,started_at,ended_at) VALUES ('legacy-call','default','legacy-call-room','sfu_livekit',7,1,'legacy-sfu','legacy-owner',123,456)`,
	} {
		if _, err := db.ExecContext(ctx, q); err != nil {
			t.Fatal(err)
		}
	}
	type record struct {
		id, mode, room, starter string
		epoch, sticky           int
		started, ended          int64
	}
	read := func() record {
		t.Helper()
		var r record
		if err := db.QueryRowContext(ctx, `SELECT id,mode,livekit_room,started_by,epoch,sfu_sticky,started_at,ended_at FROM call_sessions WHERE id='legacy-call'`).Scan(&r.id, &r.mode, &r.room, &r.starter, &r.epoch, &r.sticky, &r.started, &r.ended); err != nil {
			t.Fatal(err)
		}
		return r
	}
	before := read()
	if err := migrations.Run(ctx, db, cfg.Driver); err != nil {
		t.Fatal(err)
	}
	if after := read(); after != before {
		t.Fatalf("single-mode call changed on upgrade: %+v -> %+v", before, after)
	}
	for _, table := range []string{"call_room_owners", "call_seats", "pending_call_evictions"} {
		var n int
		if err := db.QueryRowContext(ctx, `SELECT COUNT(*) FROM `+table).Scan(&n); err != nil || n != 0 {
			t.Fatalf("single mode gained %s state: %d %v", table, n, err)
		}
	}
}
