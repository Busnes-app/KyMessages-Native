package migrations_test

import (
	"context"
	"database/sql"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/Busnes-app/ky_server_base/internal/store/migrations"
	"github.com/Busnes-app/ky_server_base/internal/testdb"
	_ "github.com/jackc/pgx/v5/stdlib"
	_ "modernc.org/sqlite"
)

// Migration 76 adds sliding/hard expiry columns to sessions and backfills agents.expires_at
// for existing active bot tokens: created_at + 90 d if still in the future, else now + 90 d
// so no existing token becomes silently invalid on upgrade.
func TestMigration76BackfillsAgentExpiry(t *testing.T) {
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

	if err := migrations.RunThrough(ctx, db, cfg.Driver, 75); err != nil {
		t.Fatalf("RunThrough(75): %v", err)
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
	if err := db.QueryRowContext(ctx, rebind(`SELECT hard_expires_at, idle_ttl_secs, last_active_at FROM sessions WHERE token_hash = 'legacy_sess'`)).Scan(&hard, &idle, &active); err != nil {
		t.Fatalf("select legacy_sess: %v", err)
	}
	if hard.Valid || idle != 0 || active.Valid {
		t.Errorf("legacy_sess got hard=%v idle=%d active=%v, want NULL/0/NULL", hard, idle, active)
	}
}

// In a multi-tenant database (tenancy.mode = 'multi'), migration 76 converts pre-migration
// sessions to persisted 8 h idle and 24 h hard deadlines from migration time without extending
// sessions that already expire sooner.
func TestLegacyHostedSessionMigration76ClampsMultiOnly(t *testing.T) {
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

	if err := migrations.RunThrough(ctx, db, cfg.Driver, 75); err != nil {
		t.Fatalf("RunThrough(75): %v", err)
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
	exec(`INSERT INTO server_settings (key, value, updated_at) VALUES ('tenancy.mode', 'multi', ?)`, now)
	exec(`INSERT INTO users (id, username, created_at, updated_at) VALUES ('u_multi', 'umulti', ?, ?)`, now, now)
	exec(`INSERT INTO sessions (token_hash, user_id, created_at, expires_at) VALUES ('legacy_7d', 'u_multi', ?, ?)`, now, now.Add(7*24*time.Hour))
	exec(`INSERT INTO sessions (token_hash, user_id, created_at, expires_at) VALUES ('legacy_2h', 'u_multi', ?, ?)`, now, now.Add(2*time.Hour))

	before := time.Now().UTC()
	if err := migrations.Run(ctx, db, cfg.Driver); err != nil {
		t.Fatalf("migrations.Run: %v", err)
	}
	after := time.Now().UTC()

	var exp7d time.Time
	var hard7d, active7d sql.NullTime
	var idle7d int64
	if err := db.QueryRowContext(ctx, rebind(`SELECT expires_at, hard_expires_at, idle_ttl_secs, last_active_at FROM sessions WHERE token_hash = 'legacy_7d'`)).Scan(&exp7d, &hard7d, &idle7d, &active7d); err != nil {
		t.Fatal(err)
	}
	if idle7d != 8*3600 || !hard7d.Valid || !active7d.Valid {
		t.Fatalf("legacy_7d ceilings not persisted: idle=%d hard=%v active=%v", idle7d, hard7d, active7d)
	}
	if exp7d.UTC().Before(before.Add(8*time.Hour-5*time.Second)) || exp7d.UTC().After(after.Add(8*time.Hour+5*time.Second)) {
		t.Errorf("legacy_7d expires_at = %v, want ~now+8h", exp7d.UTC())
	}
	if hard7d.Time.UTC().Before(before.Add(24*time.Hour-5*time.Second)) || hard7d.Time.UTC().After(after.Add(24*time.Hour+5*time.Second)) {
		t.Errorf("legacy_7d hard_expires_at = %v, want ~now+24h", hard7d.Time.UTC())
	}

	var exp2h time.Time
	var hard2h sql.NullTime
	if err := db.QueryRowContext(ctx, rebind(`SELECT expires_at, hard_expires_at FROM sessions WHERE token_hash = 'legacy_2h'`)).Scan(&exp2h, &hard2h); err != nil {
		t.Fatal(err)
	}
	if !hard2h.Valid || exp2h.UTC().After(now.Add(2*time.Hour+2*time.Second)) || hard2h.Time.UTC().After(now.Add(2*time.Hour+2*time.Second)) {
		t.Errorf("legacy_2h was extended: exp=%v hard=%v (orig %v)", exp2h.UTC(), hard2h.Time.UTC(), now.Add(2*time.Hour))
	}
}
