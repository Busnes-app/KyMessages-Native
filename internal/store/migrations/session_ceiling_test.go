package migrations_test

import (
	"context"
	"database/sql"
	"fmt"
	"net/url"
	"strings"
	"testing"
	"time"

	"github.com/Busnes-app/ky_server_base/internal/store/migrations"
	"github.com/Busnes-app/ky_server_base/internal/testdb"
	_ "github.com/jackc/pgx/v5/stdlib"
	_ "modernc.org/sqlite"
)

// Migration 77 adds sliding/hard expiry columns to sessions and backfills agents.expires_at
// for existing active bot tokens: created_at + 90 d if still in the future, else now + 90 d
// so no existing token becomes silently invalid on upgrade.
func TestMigration77BackfillsAgentExpiry(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	cfg := testdb.Config(t)
	driver := "sqlite"
	if cfg.Driver == "postgres" {
		driver = "pgx"
		// 90 days are 90 times 24 hours only where the clocks do not change meanwhile.
		u, err := url.Parse(cfg.DSN)
		if err != nil {
			t.Fatal(err)
		}
		q := u.Query()
		q.Set("timezone", "UTC")
		u.RawQuery = q.Encode()
		cfg.DSN = u.String()
	}
	db, err := sql.Open(driver, cfg.DSN)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()

	if err := migrations.RunThrough(ctx, db, cfg.Driver, 76); err != nil {
		t.Fatalf("RunThrough(76): %v", err)
	}

	rebind := func(q string) string {
		if driver != "pgx" {
			return q
		}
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
		return b.String()
	}
	exec := func(q string, args ...any) {
		t.Helper()
		if _, err := db.ExecContext(ctx, rebind(q), args...); err != nil {
			t.Fatalf("%s: %v", q, err)
		}
	}

	now := time.Now().UTC().Truncate(time.Second)
	recentCreated := now.Add(-10 * 24 * time.Hour)
	oldCreated := now.Add(-120 * 24 * time.Hour)

	exec(`INSERT INTO users (id, username, created_at, updated_at) VALUES ('owner1', 'owner1', ?, ?)`, now, now)
	exec(`INSERT INTO sessions (token_hash, user_id, created_at, expires_at) VALUES ('legacy_sess', 'owner1', ?, ?)`, now, now.Add(7*24*time.Hour))
	exec(`INSERT INTO device_pairings (secret, user_id, status, created_at, expires_at, authenticated_at) VALUES ('single_pending', 'owner1', 'pending', ?, ?, ?)`, now, now.Add(90*time.Second), now)

	// Active recent agent -> created_at + 90d (now + 80d).
	exec(`INSERT INTO agents (id, user_id, username, display_name, owner_user_id, token_hash, token_state, created_by, created_at) VALUES ('agt_recent', 'bot_recent', 'agent-recent', 'Recent', 'owner1', 'hash_recent', 'active', 'admin', ?)`, recentCreated)
	// Active old agent (>90d old) -> now + 90d (never immediately invalid).
	exec(`INSERT INTO agents (id, user_id, username, display_name, owner_user_id, token_hash, token_state, created_by, created_at) VALUES ('agt_old', 'bot_old', 'agent-old', 'Old', 'owner1', 'hash_old', 'active', 'admin', ?)`, oldCreated)
	// Revoked & expired agents -> expires_at stays NULL.
	exec(`INSERT INTO agents (id, user_id, username, display_name, owner_user_id, token_hash, token_state, created_by, created_at) VALUES ('agt_revoked', 'bot_revoked', 'agent-revoked', 'Revoked', 'owner1', '', 'revoked', 'admin', ?)`, recentCreated)
	exec(`INSERT INTO agents (id, user_id, username, display_name, owner_user_id, token_hash, token_state, created_by, created_at) VALUES ('agt_expired', 'bot_expired', 'agent-expired', 'Expired', 'owner1', '', 'expired', 'admin', ?)`, oldCreated)

	beforeMigrate := time.Now().UTC()
	if err := migrations.Run(ctx, db, cfg.Driver); err != nil {
		t.Fatalf("migrations.Run: %v", err)
	}
	afterMigrate := time.Now().UTC()

	readExpiry := func(id string) sql.NullTime {
		t.Helper()
		var nt sql.NullTime
		if err := db.QueryRowContext(ctx, rebind(`SELECT expires_at FROM agents WHERE id = ?`), id).Scan(&nt); err != nil {
			t.Fatalf("select %s: %v", id, err)
		}
		return nt
	}

	recentExp := readExpiry("agt_recent")
	if !recentExp.Valid {
		t.Fatal("agt_recent expires_at is NULL")
	}
	wantRecent := recentCreated.Add(90 * 24 * time.Hour)
	if diff := recentExp.Time.UTC().Sub(wantRecent); diff < -2*time.Second || diff > 2*time.Second {
		t.Errorf("agt_recent expires_at = %v, want ~%v (diff %v)", recentExp.Time.UTC(), wantRecent, diff)
	}

	oldExp := readExpiry("agt_old")
	if !oldExp.Valid {
		t.Fatal("agt_old expires_at is NULL")
	}
	minOld := beforeMigrate.Add(90*24*time.Hour - 5*time.Second)
	maxOld := afterMigrate.Add(90*24*time.Hour + 5*time.Second)
	if oldExp.Time.UTC().Before(minOld) || oldExp.Time.UTC().After(maxOld) {
		t.Errorf("agt_old expires_at = %v, want within [%v, %v]", oldExp.Time.UTC(), minOld, maxOld)
	}

	for _, id := range []string{"agt_revoked", "agt_expired"} {
		if exp := readExpiry(id); exp.Valid {
			t.Errorf("%s expires_at = %v, want NULL", id, exp.Time)
		}
	}

	// Verify new sessions columns exist with expected defaults for legacy rows.
	var hard sql.NullTime
	var idle int64
	var active sql.NullTime
	var kind string
	if err := db.QueryRowContext(ctx, rebind(`SELECT hard_expires_at, idle_ttl_secs, last_active_at, session_kind FROM sessions WHERE token_hash = 'legacy_sess'`)).Scan(&hard, &idle, &active, &kind); err != nil {
		t.Fatalf("select legacy_sess: %v", err)
	}
	if hard.Valid || idle != 0 || active.Valid || kind != "" {
		t.Errorf("legacy_sess got hard=%v idle=%d active=%v kind=%q, want NULL/0/NULL/''", hard, idle, active, kind)
	}
	var rev int64
	if err := db.QueryRowContext(ctx, rebind(`SELECT token_revision FROM agents WHERE id = 'agt_recent'`)).Scan(&rev); err != nil || rev != 0 {
		t.Errorf("agt_recent token_revision = %d err=%v, want 0", rev, err)
	}
	var singlePending int
	if err := db.QueryRowContext(ctx, rebind(`SELECT COUNT(*) FROM device_pairings WHERE secret = 'single_pending'`)).Scan(&singlePending); err != nil || singlePending != 1 {
		t.Errorf("single_pending count = %d err=%v, want 1", singlePending, err)
	}
}

// In a multi-tenant database (tenancy.mode = 'multi'), migration 77 records migration time in
// last_active_at for pre-migration sessions without shortening expires_at so existing native
// kyn_ sessions preserve their 7-day default while legacy browser sessions enforce 8 h idle /
// 24 h hard deadlines from that baseline on first presentation.
func TestLegacyHostedSessionMigration77PreservesNative(t *testing.T) {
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

	if err := migrations.RunThrough(ctx, db, cfg.Driver, 76); err != nil {
		t.Fatalf("RunThrough(76): %v", err)
	}

	rebind := func(q string) string {
		if driver != "pgx" {
			return q
		}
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
		return b.String()
	}
	exec := func(q string, args ...any) {
		t.Helper()
		if _, err := db.ExecContext(ctx, rebind(q), args...); err != nil {
			t.Fatalf("%s: %v", q, err)
		}
	}

	now := time.Now().UTC().Truncate(time.Second)
	want7d := now.Add(7 * 24 * time.Hour)
	want2h := now.Add(2 * time.Hour)
	exec(`INSERT INTO server_settings (key, value, updated_at) VALUES ('tenancy.mode', 'multi', ?)`, now)
	exec(`INSERT INTO users (id, username, created_at, updated_at) VALUES ('u_multi', 'umulti', ?, ?)`, now, now)
	exec(`INSERT INTO sessions (token_hash, user_id, created_at, expires_at) VALUES ('legacy_native_7d', 'u_multi', ?, ?)`, now, want7d)
	exec(`INSERT INTO sessions (token_hash, user_id, created_at, expires_at) VALUES ('legacy_2h', 'u_multi', ?, ?)`, now, want2h)
	exec(`INSERT INTO device_pairings (secret, user_id, status, created_at, expires_at, authenticated_at) VALUES ('multi_pending', 'u_multi', 'pending', ?, ?, ?)`, now, now.Add(90*time.Second), now)

	before := time.Now().UTC()
	if err := migrations.Run(ctx, db, cfg.Driver); err != nil {
		t.Fatalf("migrations.Run: %v", err)
	}
	after := time.Now().UTC()

	var exp7d time.Time
	var hard7d, active7d sql.NullTime
	var idle7d int64
	var kind7d string
	if err := db.QueryRowContext(ctx, rebind(`SELECT expires_at, hard_expires_at, idle_ttl_secs, last_active_at, session_kind FROM sessions WHERE token_hash = 'legacy_native_7d'`)).Scan(&exp7d, &hard7d, &idle7d, &active7d, &kind7d); err != nil {
		t.Fatal(err)
	}
	if hard7d.Valid || idle7d != 0 || kind7d != "" {
		t.Fatalf("legacy_native_7d prematurely clamped: idle=%d hard=%v kind=%q", idle7d, hard7d, kind7d)
	}
	if !active7d.Valid || active7d.Time.UTC().Before(before.Add(-5*time.Second)) || active7d.Time.UTC().After(after.Add(5*time.Second)) {
		t.Fatalf("legacy_native_7d last_active_at = %v, want migration baseline ~%v", active7d, before)
	}
	if !exp7d.UTC().Equal(want7d) {
		t.Errorf("legacy_native_7d expires_at = %v, want preserved %v", exp7d.UTC(), want7d)
	}

	var exp2h time.Time
	var active2h sql.NullTime
	if err := db.QueryRowContext(ctx, rebind(`SELECT expires_at, last_active_at FROM sessions WHERE token_hash = 'legacy_2h'`)).Scan(&exp2h, &active2h); err != nil {
		t.Fatal(err)
	}
	if !active2h.Valid || !exp2h.UTC().Equal(want2h) {
		t.Errorf("legacy_2h got exp=%v active=%v, want exp=%v active=non-null", exp2h.UTC(), active2h, want2h)
	}
	// Pre-migration multi-tenant pending pairings have no parent_hard_expires_at and must be dropped.
	var multiPending int
	if err := db.QueryRowContext(ctx, rebind(`SELECT COUNT(*) FROM device_pairings WHERE secret = 'multi_pending'`)).Scan(&multiPending); err != nil || multiPending != 0 {
		t.Errorf("multi_pending count = %d err=%v, want 0 (dropped on upgrade)", multiPending, err)
	}
}
