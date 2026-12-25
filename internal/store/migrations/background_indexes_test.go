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

var backgroundIndexes = []string{"idx_attachments_tenant_size", "idx_retained_versions_tenant_size", "idx_message_reactions_user"}

// No start builds the background indexes or needs them. On PostgreSQL writes go on while they are
// built, one replica builds at a time, a build that was cut off is found and done again, and the
// pool gets no connection back with the build's settings or lock.
func TestBackgroundIndexesAreBuiltAfterTheStart(t *testing.T) {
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
		for _, want := range [][]string{backgroundIndexes, nil} {
			if built, err := migrations.BuildBackgroundIndexes(ctx, db, cfg.Driver); err != nil || !slices.Equal(built, want) {
				t.Fatalf("built %v, %v, want %v", built, err, want)
			}
		}
		return
	}

	db, err := sql.Open("pgx", cfg.DSN)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	// The first build's connections have an operator's short time limits, which must not make it
	// start over and over. (Of the last two, PostgreSQL applies only the shorter one.)
	impatient, err := sql.Open("pgx", cfg.DSN)
	if err != nil {
		t.Fatal(err)
	}
	defer impatient.Close()
	impatient.SetMaxOpenConns(1)
	if _, err := impatient.ExecContext(ctx, `SELECT set_config(s.name, l.ms, false) FROM (VALUES ('lock_timeout', '20'), ('statement_timeout', '1000'), ('transaction_timeout', '900')) AS l(name, ms) JOIN pg_settings s ON s.name = l.name`); err != nil {
		t.Fatal(err)
	}
	if err := migrations.Run(ctx, db, cfg.Driver); err != nil {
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
	for _, name := range backgroundIndexes {
		if oid, _ := index(name); oid != 0 {
			t.Fatalf("the start built %s", name)
		}
	}

	bctx, stop := context.WithCancel(ctx)
	defer stop()
	stopped := make(chan error, 1)
	go func() {
		_, err := migrations.BuildBackgroundIndexes(bctx, impatient, cfg.Driver)
		stopped <- err
	}()
	var building int64
	for building == 0 { // waits for the upload to end
		if ctx.Err() != nil {
			t.Fatal("the build did not begin")
		}
		time.Sleep(10 * time.Millisecond)
		building, _ = index(backgroundIndexes[0])
	}
	start("during a build")
	_ = write().Rollback()
	if _, err := migrations.BuildBackgroundIndexes(ctx, db, cfg.Driver); !errors.Is(err, migrations.ErrIndexBuildBusy) {
		t.Fatalf("second replica during a build = %v, want ErrIndexBuildBusy", err)
	}
	time.Sleep(1200 * time.Millisecond) // past every limit above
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
	if oid, valid := index(backgroundIndexes[0]); oid != building || valid {
		t.Fatalf("after the replica stopped: index %d valid=%v, want the half-built %d", oid, valid, building)
	}
	_ = upload.Rollback()
	build := func(db *sql.DB) (built []string) { // once PostgreSQL has ended the last builder's session
		t.Helper()
		for {
			built, err := migrations.BuildBackgroundIndexes(ctx, db, cfg.Driver)
			if err == nil {
				return built
			}
			if !errors.Is(err, migrations.ErrIndexBuildBusy) {
				t.Fatal(err)
			}
			time.Sleep(10 * time.Millisecond)
		}
	}
	if built := build(db); !slices.Equal(built, backgroundIndexes) {
		t.Fatalf("next build = %v, want all", built)
	}
	for _, name := range backgroundIndexes {
		if _, valid := index(name); !valid {
			t.Fatalf("%s is not complete", name)
		}
	}

	session := func() (pid int) {
		t.Helper()
		if err := impatient.QueryRowContext(ctx, `SELECT pg_backend_pid()`).Scan(&pid); err != nil {
			t.Fatal(err)
		}
		return pid
	}
	before := session()
	if built := build(impatient); len(built) != 0 {
		t.Fatalf("build with nothing to do = %v", built)
	}
	if session() == before {
		t.Fatal("the pool got the build's connection back")
	}
}
