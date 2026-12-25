package migrations_test

import (
	"context"
	"database/sql"
	"strings"
	"testing"
	"time"

	"github.com/Busnes-app/ky_server_base/internal/store/migrations"
	"github.com/Busnes-app/ky_server_base/internal/testdb"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/stdlib"
)

// The server's pool limits how long a statement runs and waits for a lock. Migrations and index
// builds take as long as they need, and the pool never gets their connection back without limits.
func TestPostgresMigrationsOutlastThePoolsTimeLimits(t *testing.T) {
	t.Parallel()
	cfg := testdb.Config(t)
	if cfg.Driver != "postgres" {
		t.Skip("PostgreSQL only")
	}
	ctx := context.Background()
	plain, err := sql.Open("pgx", cfg.DSN)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = plain.Close() })
	conf, err := pgx.ParseConfig(cfg.DSN)
	if err != nil {
		t.Fatal(err)
	}
	limited := func(lock, statement string) *sql.DB {
		db := stdlib.OpenDB(*conf, stdlib.OptionAfterConnect(func(ctx context.Context, c *pgx.Conn) error {
			_, err := c.Exec(ctx, `SELECT set_config('lock_timeout', $1, false), set_config('statement_timeout', $2, false)`, lock, statement)
			return err
		}))
		db.SetMaxOpenConns(1)
		t.Cleanup(func() { _ = db.Close() })
		return db
	}
	keeps := func(db *sql.DB, lock, statement string) {
		t.Helper()
		var gotLock, gotStatement string
		if err := db.QueryRowContext(ctx, `SELECT current_setting('lock_timeout'), current_setting('statement_timeout')`).Scan(&gotLock, &gotStatement); err != nil || gotLock != lock || gotStatement != statement {
			t.Errorf("the pool's connection now has lock_timeout %s and statement_timeout %s (%v), want %s and %s", gotLock, gotStatement, err, lock, statement)
		}
	}
	// blocked runs work while hold keeps another transaction open for five times the limits.
	blocked := func(hold string, work func() error) {
		t.Helper()
		tx, err := plain.BeginTx(ctx, &sql.TxOptions{Isolation: sql.LevelRepeatableRead})
		if err != nil {
			t.Fatal(err)
		}
		defer func() { _ = tx.Rollback() }()
		if _, err := tx.ExecContext(ctx, hold); err != nil {
			t.Fatal(err)
		}
		done := make(chan error, 1)
		go func() { done <- work() }()
		select {
		case err := <-done:
			t.Fatalf("%s did not hold the work up (%v)", hold, err)
		case <-time.After(time.Second):
		}
		if err := tx.Rollback(); err != nil {
			t.Fatal(err)
		}
		if err := <-done; err != nil {
			t.Errorf("after waiting for %s: %v", hold, err)
		}
	}

	if err := migrations.Run(ctx, plain, "postgres"); err != nil {
		t.Fatal(err)
	}
	for _, l := range [][2]string{{"200ms", "0"}, {"0", "200ms"}} {
		db := limited(l[0], l[1])
		blocked(`SELECT pg_advisory_xact_lock(hashtext('kymessages:migrate'))`, func() error { return migrations.Run(ctx, db, "postgres") })
		keeps(db, l[0], l[1])
		if err := migrations.RunThrough(ctx, db, "postgres", 1000); err != nil { // without the index build after it
			t.Fatal(err)
		}
		keeps(db, l[0], l[1])
	}

	// An index build waits for every transaction older than it.
	if _, err := plain.ExecContext(ctx, `DROP INDEX idx_e2ee_otk_available`); err != nil {
		t.Fatal(err)
	}
	db := limited("7s", "200ms")
	blocked(`SELECT COUNT(*) FROM e2ee_one_time_keys`, func() error { return migrations.EnsurePostgresOnlineIndexes(ctx, db) })
	keeps(db, "7s", "200ms")
}

// The operator's own limits hold for migrations too.
func TestPostgresMigrationsKeepTheOperatorsTimeLimits(t *testing.T) {
	t.Parallel()
	cfg := testdb.Config(t)
	if cfg.Driver != "postgres" {
		t.Skip("PostgreSQL only")
	}
	ctx := context.Background()
	conf, err := pgx.ParseConfig(cfg.DSN)
	if err != nil {
		t.Fatal(err)
	}
	conf.RuntimeParams["lock_timeout"] = "200ms"
	db := stdlib.OpenDB(*conf)
	t.Cleanup(func() { _ = db.Close() })
	tx, err := db.BeginTx(ctx, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = tx.Rollback() }()
	if _, err := tx.ExecContext(ctx, `SELECT pg_advisory_xact_lock(hashtext('kymessages:migrate'))`); err != nil {
		t.Fatal(err)
	}
	wait, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	if err := migrations.Run(wait, db, "postgres"); err == nil || !strings.Contains(err.Error(), "55P03") {
		t.Fatalf("a migration behind a held lock = %v, want the operator's lock_timeout", err)
	}
}
