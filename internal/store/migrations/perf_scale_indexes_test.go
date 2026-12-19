package migrations_test

import (
	"context"
	"database/sql"
	"fmt"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/Busnes-app/ky_server_base/internal/store/migrations"
	"github.com/Busnes-app/ky_server_base/internal/testdb"
	_ "github.com/jackc/pgx/v5/stdlib"
	_ "modernc.org/sqlite"
)

// Verify PostgreSQL Migration 84 applies only the fast metadata-only rooms.membership_gen
// column add inside the migration transaction (under lock_timeout=5s with retry), while index
// creation/drops and fillfactor updates run outside any transaction via CONCURRENTLY, surviving
// sustained live reads/writes, concurrent replica startup, INVALID index recovery, and restarts.
func TestMigration84OnlinePostgresUpgradeAndRecovery(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	cfg := testdb.Config(t)
	sqlDriver := "sqlite"
	if cfg.Driver == "postgres" {
		sqlDriver = "pgx"
	}
	db, err := sql.Open(sqlDriver, cfg.DSN)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	if cfg.Driver == "postgres" {
		db.SetMaxOpenConns(20)
	}

	if err := migrations.RunThrough(ctx, db, cfg.Driver, 83); err != nil {
		t.Fatalf("RunThrough(83): %v", err)
	}

	rebind := func(q string) string {
		if cfg.Driver != "postgres" {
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

	now := time.Now().UTC()
	nowMs := now.UnixMilli()

	// Seed substantial rows in users, rooms, room_members, messages, and e2ee_one_time_keys at v83.
	if _, err := db.ExecContext(ctx, rebind(`INSERT INTO users (id, username, email, display_name, role, status, sso_provider, sso_subject, created_at, updated_at) VALUES (?, ?, ?, ?, 'user', 'active', 'local', '', ?, ?)`),
		"u_mig84", "mig84", "mig84@example.com", "Mig84", now, now); err != nil {
		t.Fatalf("seed user: %v", err)
	}
	if _, err := db.ExecContext(ctx, rebind(`INSERT INTO e2ee_devices (user_id, device_id, tenant_id, curve25519, ed25519, signature, created_at) VALUES (?, ?, 'default', 'cu', 'ed', 'sig', ?)`),
		"u_mig84", "dev_mig84", nowMs); err != nil {
		t.Fatalf("seed e2ee device: %v", err)
	}

	const numRooms = 40
	const msgsPerRoom = 50
	const numOTKs = 2000

	tx, err := db.BeginTx(ctx, nil)
	if err != nil {
		t.Fatal(err)
	}
	for r := range numRooms {
		rid := fmt.Sprintf("rm_mig84_%02d", r)
		if _, err := tx.ExecContext(ctx, rebind(`INSERT INTO rooms (id, tenant_id, kind, name, topic, is_private, created_by, last_seq, created_at) VALUES (?, 'default', 'channel', ?, '', 0, 'u_mig84', ?, ?)`),
			rid, rid, msgsPerRoom, nowMs); err != nil {
			_ = tx.Rollback()
			t.Fatalf("seed room %d: %v", r, err)
		}
		if _, err := tx.ExecContext(ctx, rebind(`INSERT INTO room_members (tenant_id, room_id, user_id, role, last_read_seq, notify_mode, joined_at) VALUES ('default', ?, 'u_mig84', 'owner', 0, 'all', ?)`),
			rid, nowMs); err != nil {
			_ = tx.Rollback()
			t.Fatalf("seed member %d: %v", r, err)
		}
		for s := 1; s <= msgsPerRoom; s++ {
			mid := fmt.Sprintf("msg_%02d_%04d", r, s)
			if _, err := tx.ExecContext(ctx, rebind(`INSERT INTO messages (id, tenant_id, room_id, seq, sender_id, sender_name, encoding, body, created_at) VALUES (?, 'default', ?, ?, 'u_mig84', 'Mig84', 'plain_v1', 'hello', ?)`),
				mid, rid, s, nowMs+int64(s)); err != nil {
				_ = tx.Rollback()
				t.Fatalf("seed msg %s: %v", mid, err)
			}
		}
	}
	for i := range numOTKs {
		claimed := 0
		if i%3 == 0 {
			claimed = 1
		}
		if _, err := tx.ExecContext(ctx, rebind(`INSERT INTO e2ee_one_time_keys (user_id, device_id, key_id, key_value, signature, fallback, claimed) VALUES ('u_mig84', 'dev_mig84', ?, 'a2V5', 'sig', 0, ?)`),
			fmt.Sprintf("k_%05d", i), claimed); err != nil {
			_ = tx.Rollback()
			t.Fatalf("seed otk %d: %v", i, err)
		}
	}
	if err := tx.Commit(); err != nil {
		t.Fatal(err)
	}

	if cfg.Driver != "postgres" {
		// SQLite path: verify transactional migration 84 upgrades cleanly and sets default 1.
		if err := migrations.Run(ctx, db, cfg.Driver); err != nil {
			t.Fatalf("sqlite Run(84): %v", err)
		}
		var gen int64
		if err := db.QueryRowContext(ctx, `SELECT membership_gen FROM rooms WHERE id = 'rm_mig84_00'`).Scan(&gen); err != nil || gen != 1 {
			t.Fatalf("sqlite rooms.membership_gen = (%d, %v), want 1", gen, err)
		}
		return
	}

	// PostgreSQL online upgrade rehearsal: drive sustained concurrent reads AND writes
	// across rooms, messages, and e2ee_one_time_keys while racing TWO starting replicas.
	loadCtx, stopLoad := context.WithCancel(ctx)
	var totalOps, failedOps atomic.Int64
	var maxLatencyNs atomic.Int64
	recordOp := func(start time.Time, err error) {
		totalOps.Add(1)
		if err != nil && loadCtx.Err() == nil {
			failedOps.Add(1)
			t.Errorf("live query failed during migration 84: %v", err)
		}
		d := time.Since(start).Nanoseconds()
		for {
			cur := maxLatencyNs.Load()
			if d <= cur || maxLatencyNs.CompareAndSwap(cur, d) {
				break
			}
		}
	}

	var loadWG sync.WaitGroup
	// Concurrent message writer
	loadWG.Add(1)
	go func() {
		defer loadWG.Done()
		seq := msgsPerRoom + 1
		for loadCtx.Err() == nil {
			start := time.Now()
			_, err := db.ExecContext(loadCtx, `INSERT INTO messages (id, tenant_id, room_id, seq, sender_id, sender_name, encoding, body, created_at) VALUES ($1, 'default', 'rm_mig84_00', $2, 'u_mig84', 'Mig84', 'plain_v1', 'live-write', $3)`,
				fmt.Sprintf("live_msg_%d", seq), seq, time.Now().UnixMilli())
			recordOp(start, err)
			seq++
			time.Sleep(2 * time.Millisecond)
		}
	}()
	// Concurrent OTK reader + writer
	loadWG.Add(1)
	go func() {
		defer loadWG.Done()
		n := 0
		for loadCtx.Err() == nil {
			start := time.Now()
			var cnt int
			err := db.QueryRowContext(loadCtx, `SELECT COUNT(*) FROM e2ee_one_time_keys WHERE user_id = 'u_mig84' AND device_id = 'dev_mig84' AND fallback = 0 AND claimed = 0`).Scan(&cnt)
			recordOp(start, err)
			start = time.Now()
			_, err = db.ExecContext(loadCtx, `INSERT INTO e2ee_one_time_keys (user_id, device_id, key_id, key_value, signature, fallback, claimed) VALUES ('u_mig84', 'dev_mig84', $1, 'a2V5', 'sig', 0, 0)`,
				fmt.Sprintf("live_k_%d", n))
			recordOp(start, err)
			n++
			time.Sleep(2 * time.Millisecond)
		}
	}()
	// Concurrent room reader
	loadWG.Add(1)
	go func() {
		defer loadWG.Done()
		for loadCtx.Err() == nil {
			start := time.Now()
			var cnt int
			err := db.QueryRowContext(loadCtx, `SELECT COUNT(*) FROM rooms WHERE tenant_id = 'default'`).Scan(&cnt)
			recordOp(start, err)
			time.Sleep(2 * time.Millisecond)
		}
	}()

	// Race TWO starting replicas calling migrations.Run concurrently.
	migStart := time.Now()
	var raceWG sync.WaitGroup
	raceErrs := make([]error, 2)
	for i := range 2 {
		raceWG.Add(1)
		go func(idx int) {
			defer raceWG.Done()
			raceErrs[idx] = migrations.Run(ctx, db, "postgres")
		}(i)
	}
	raceWG.Wait()
	migDuration := time.Since(migStart)

	stopLoad()
	loadWG.Wait()

	for i, rerr := range raceErrs {
		if rerr != nil {
			t.Fatalf("replica %d migrations.Run failed: %v", i, rerr)
		}
	}
	if failed := failedOps.Load(); failed != 0 {
		t.Fatalf("failed live queries during online migration = %d, want 0", failed)
	}

	// Verify schema state: membership_gen=1, idx_e2ee_otk_available valid, redundant indexes dropped, fillfactor=80.
	var gen int64
	if err := db.QueryRowContext(ctx, `SELECT membership_gen FROM rooms WHERE id = 'rm_mig84_00'`).Scan(&gen); err != nil || gen != 1 {
		t.Fatalf("rooms.membership_gen = (%d, %v), want 1", gen, err)
	}
	var valid bool
	if err := db.QueryRowContext(ctx, `
		SELECT i.indisvalid
		FROM pg_class c
		JOIN pg_namespace n ON n.oid = c.relnamespace
		JOIN pg_index i ON i.indexrelid = c.oid
		WHERE n.nspname = current_schema() AND c.relname = 'idx_e2ee_otk_available'`).Scan(&valid); err != nil || !valid {
		t.Fatalf("idx_e2ee_otk_available valid = (%v, %v), want true", valid, err)
	}
	for _, dropped := range []string{"idx_messages_room_seq", "idx_messages_tenant_created"} {
		var count int
		if err := db.QueryRowContext(ctx, `
			SELECT COUNT(*)
			FROM pg_class c
			JOIN pg_namespace n ON n.oid = c.relnamespace
			WHERE n.nspname = current_schema() AND c.relname = $1`, dropped).Scan(&count); err != nil || count != 0 {
			t.Fatalf("redundant index %s count = (%d, %v), want 0", dropped, count, err)
		}
	}
	for _, tbl := range []string{"room_members", "sessions"} {
		var hasFF bool
		if err := db.QueryRowContext(ctx, `
			SELECT COALESCE('fillfactor=80' = ANY(c.reloptions), false)
			FROM pg_class c
			JOIN pg_namespace n ON n.oid = c.relnamespace
			WHERE n.nspname = current_schema() AND c.relname = $1 AND c.relkind = 'r'`, tbl).Scan(&hasFF); err != nil || !hasFF {
			t.Fatalf("table %s fillfactor=80 = (%v, %v), want true", tbl, hasFF, err)
		}
	}

	// Simulate recovery from a pre-existing INVALID index left by an interrupted concurrent build.
	if _, err := db.ExecContext(ctx, `
		UPDATE pg_index SET indisvalid = false
		WHERE indexrelid = (
			SELECT c.oid FROM pg_class c
			JOIN pg_namespace n ON n.oid = c.relnamespace
			WHERE n.nspname = current_schema() AND c.relname = 'idx_e2ee_otk_available'
		)`); err != nil {
		t.Fatalf("mark idx_e2ee_otk_available invalid: %v", err)
	}
	if err := migrations.EnsurePostgresOnlineIndexes(ctx, db); err != nil {
		t.Fatalf("EnsurePostgresOnlineIndexes invalid recovery: %v", err)
	}
	if err := db.QueryRowContext(ctx, `
		SELECT i.indisvalid
		FROM pg_class c
		JOIN pg_namespace n ON n.oid = c.relnamespace
		JOIN pg_index i ON i.indexrelid = c.oid
		WHERE n.nspname = current_schema() AND c.relname = 'idx_e2ee_otk_available'`).Scan(&valid); err != nil || !valid {
		t.Fatalf("recovered idx_e2ee_otk_available valid = (%v, %v), want true", valid, err)
	}

	// Idempotent restart check.
	restartStart := time.Now()
	if err := migrations.Run(ctx, db, "postgres"); err != nil {
		t.Fatalf("idempotent restart migrations.Run: %v", err)
	}
	restartDuration := time.Since(restartStart)

	t.Logf("ONLINE_MIG84_METRICS: mig_duration=%s max_blocked_query_latency=%s live_ops=%d failed_ops=%d idempotent_restart=%s",
		migDuration.Round(time.Millisecond),
		time.Duration(maxLatencyNs.Load()).Round(time.Microsecond),
		totalOps.Load(),
		failedOps.Load(),
		restartDuration.Round(time.Microsecond),
	)
}
