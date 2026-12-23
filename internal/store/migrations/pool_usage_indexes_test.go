package migrations_test

import (
	"context"
	"database/sql"
	"errors"
	"slices"
	"testing"
	"time"

	"github.com/Busnes-app/ky_server_base/internal/store/migrations"
	"github.com/Busnes-app/ky_server_base/internal/testdb"
)

var poolUsageIndexes = []string{"idx_attachments_tenant_size", "idx_retained_versions_tenant_size"}

// On PostgreSQL no start waits for migration 89's indexes, writes go on while they are built, one
// replica builds at a time, and a build that was cut off is found and done again.
func TestPoolUsageIndexesAreBuiltAfterTheStart(t *testing.T) {
	t.Parallel()
	cfg := testdb.Config(t)
	ctx, cancel := context.WithTimeout(t.Context(), time.Minute)
	defer cancel()
	if cfg.Driver != "postgres" {
		db, err := sql.Open("sqlite", cfg.DSN)
		if err != nil {
			t.Fatal(err)
		}
		defer db.Close()
		if err := migrations.Run(ctx, db, cfg.Driver); err != nil {
			t.Fatal(err)
		}
		for _, name := range poolUsageIndexes {
			var n int
			if err := db.QueryRowContext(ctx, `SELECT COUNT(*) FROM sqlite_master WHERE type = 'index' AND name = ?`, name).Scan(&n); err != nil || n != 1 {
				t.Fatalf("%s: %d, %v", name, n, err)
			}
		}
		return
	}

	db, err := sql.Open("pgx", cfg.DSN)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	// The first build's connections have an operator's short lock_timeout, which must not make it
	// start over and over.
	impatient, err := sql.Open("pgx", cfg.DSN)
	if err != nil {
		t.Fatal(err)
	}
	defer impatient.Close()
	impatient.SetMaxOpenConns(1)
	if _, err := impatient.ExecContext(ctx, `SET lock_timeout = 20`); err != nil {
		t.Fatal(err)
	}
	if err := migrations.RunThrough(ctx, db, cfg.Driver, 88); err != nil {
		t.Fatal(err)
	}
	// index returns an index's identity (0: absent) and whether it is complete.
	index := func(name string) (oid int64, valid bool) {
		t.Helper()
		err := db.QueryRowContext(ctx, `SELECT c.oid::bigint, i.indisvalid FROM pg_class c JOIN pg_namespace n ON n.oid = c.relnamespace JOIN pg_index i ON i.indexrelid = c.oid
WHERE n.nspname = current_schema() AND c.relname = $1`, name).Scan(&oid, &valid)
		if err != nil && !errors.Is(err, sql.ErrNoRows) {
			t.Fatal(err)
		}
		return oid, valid
	}
	creating := func() (running bool) {
		t.Helper()
		if err := db.QueryRowContext(ctx, `SELECT EXISTS (SELECT 1 FROM pg_stat_activity WHERE datname = current_database() AND state = 'active' AND query LIKE 'CREATE INDEX CONCURRENTLY%')`).Scan(&running); err != nil {
			t.Fatal(err)
		}
		return running
	}
	write := func() *sql.Tx { // an upload that has written its row and not committed
		t.Helper()
		tx, err := db.BeginTx(ctx, nil)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := tx.ExecContext(ctx, `LOCK TABLE attachments IN ROW EXCLUSIVE MODE`); err != nil {
			t.Fatalf("a write waits for the build: %v", err)
		}
		return tx
	}
	start := func(when string) {
		t.Helper()
		sctx, cancel := context.WithTimeout(ctx, 20*time.Second)
		defer cancel()
		if err := migrations.Run(sctx, db, cfg.Driver); err != nil {
			t.Fatalf("start %s: %v", when, err)
		}
	}

	upload := write()
	defer func() { _ = upload.Rollback() }()
	start("during an upload")
	if oid, _ := index(poolUsageIndexes[0]); oid != 0 {
		t.Fatal("the start built the index")
	}

	bctx, stop := context.WithCancel(ctx)
	defer stop()
	stopped := make(chan error, 1)
	go func() {
		_, err := migrations.BuildPostgresBackgroundIndexes(bctx, impatient)
		stopped <- err
	}()
	var building int64
	for building == 0 { // waits for the upload to end
		if ctx.Err() != nil {
			t.Fatal("the build did not begin")
		}
		time.Sleep(10 * time.Millisecond)
		building, _ = index(poolUsageIndexes[0])
	}
	start("during a build")
	_ = write().Rollback()
	if _, err := migrations.BuildPostgresBackgroundIndexes(ctx, db); !errors.Is(err, migrations.ErrIndexBuildBusy) {
		t.Fatalf("second replica during a build = %v, want ErrIndexBuildBusy", err)
	}
	time.Sleep(300 * time.Millisecond)
	if !creating() {
		t.Fatal("the build gave up on the upload")
	}

	stop()
	if err := <-stopped; err == nil {
		t.Fatal("the build outlived its replica")
	}
	for creating() { // until PostgreSQL has ended its session
		time.Sleep(10 * time.Millisecond)
	}
	if oid, valid := index(poolUsageIndexes[0]); oid != building || valid {
		t.Fatalf("after the replica stopped: index %d valid=%v, want the half-built %d", oid, valid, building)
	}
	_ = upload.Rollback()
	var built []string
	for {
		built, err = migrations.BuildPostgresBackgroundIndexes(ctx, db)
		if !errors.Is(err, migrations.ErrIndexBuildBusy) { // until PostgreSQL ended the stopped replica's session
			break
		}
		time.Sleep(10 * time.Millisecond)
	}
	if err != nil || !slices.Equal(built, poolUsageIndexes) {
		t.Fatalf("next build = %v, %v, want both", built, err)
	}
	for _, name := range poolUsageIndexes {
		if _, valid := index(name); !valid {
			t.Fatalf("%s is not complete", name)
		}
	}
	if built, err := migrations.BuildPostgresBackgroundIndexes(ctx, db); err != nil || len(built) != 0 {
		t.Fatalf("build with nothing to do = %v, %v", built, err)
	}
}
