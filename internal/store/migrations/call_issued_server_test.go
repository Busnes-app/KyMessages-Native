package migrations_test

import (
	"context"
	"database/sql"
	"testing"
	"time"

	"github.com/Busnes-app/ky_server_base/internal/store/migrations"
	"github.com/Busnes-app/ky_server_base/internal/testdb"
)

// Migration 86 alters two busy tables. On PostgreSQL it waits for their lock only under
// lock_timeout and retries: a long reader holding the table neither fails the upgrade nor makes
// the queries queued behind the ALTER wait without bound.
func TestMigration86WaitsForItsLockWithRetries(t *testing.T) {
	t.Parallel()
	cfg := testdb.Config(t)
	if cfg.Driver != "postgres" {
		t.Skip("PostgreSQL lock_timeout")
	}
	ctx := context.Background()
	db, err := sql.Open("pgx", cfg.DSN)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	db.SetMaxOpenConns(5)
	if err := migrations.RunThrough(ctx, db, cfg.Driver, 85); err != nil {
		t.Fatal(err)
	}
	reader, err := db.BeginTx(ctx, nil)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := reader.ExecContext(ctx, `SELECT COUNT(*) FROM pending_call_evictions`); err != nil {
		t.Fatal(err)
	}
	done := make(chan error, 1)
	start := time.Now()
	go func() { done <- migrations.Run(ctx, db, cfg.Driver) }()
	time.Sleep(500 * time.Millisecond) // the ALTER is waiting for the reader now
	// A query queued behind the waiting ALTER waits at most its lock_timeout (5 s).
	qctx, cancel := context.WithTimeout(ctx, 8*time.Second)
	defer cancel()
	queued := time.Now()
	if _, err := db.ExecContext(qctx, `SELECT COUNT(*) FROM pending_call_evictions`); err != nil {
		t.Fatalf("a query behind the migration: %v", err)
	}
	if waited := time.Since(queued); waited > 6*time.Second {
		t.Fatalf("a query waited %s behind the migration", waited)
	}
	// The reader outlasts the first attempt's lock_timeout, then finishes: the retry succeeds.
	time.Sleep(time.Until(start.Add(9 * time.Second)))
	if err := reader.Commit(); err != nil {
		t.Fatal(err)
	}
	if err := <-done; err != nil {
		t.Fatalf("migration after the reader finished: %v", err)
	}
	if took := time.Since(start); took < 5*time.Second {
		t.Fatalf("the migration finished in %s, before the reader let go", took)
	}
	var n int
	if err := db.QueryRowContext(ctx, `SELECT COUNT(*) FROM information_schema.columns WHERE table_name IN ('call_issued_rooms','pending_call_evictions') AND column_name IN ('sfu_server','retry_at','retries')`).Scan(&n); err != nil || n != 4 {
		t.Fatalf("columns added: %d %v", n, err)
	}
}
