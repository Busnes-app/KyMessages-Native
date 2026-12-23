// Package testdb hands tests an isolated database configuration.
//
// Default backend is a throwaway SQLite file. Set KY_TEST_POSTGRES_DSN to run
// the same tests against a real Postgres instance; each caller gets its own
// schema, dropped on cleanup.
package testdb

import (
	"context"
	"database/sql"
	"fmt"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/Busnes-app/ky_server_base/internal/config"
	"github.com/google/uuid"
)

var (
	sqliteTemplateOnce  sync.Once
	sqliteTemplateBytes []byte
	sqliteTemplateErr   error
)

// SeedSQLiteTemplate copies a once-migrated SQLite database into cfg.DSN before store.Open so
// tests skip re-executing all DDL migrations on every throwaway file. It is a no-op for non-SQLite
// configs, file: URI DSNs, or files that already exist.
func SeedSQLiteTemplate(t *testing.T, cfg config.DatabaseConfig, initTemplate func(dsn string) error) {
	t.Helper()
	driver := strings.ToLower(cfg.Driver)
	if driver != "" && driver != "sqlite" && driver != "sqlite3" {
		return
	}
	if cfg.DSN == "" || strings.HasPrefix(cfg.DSN, "file:") {
		return
	}
	filePath := cfg.DSN
	if idx := strings.Index(filePath, "?"); idx != -1 {
		filePath = filePath[:idx]
	}
	if filePath == "" || filePath == ":memory:" {
		return
	}
	if _, err := os.Stat(filePath); err == nil {
		return
	}

	sqliteTemplateOnce.Do(func() {
		dir, err := os.MkdirTemp("", "kymessages-sqlite-tpl-*")
		if err != nil {
			sqliteTemplateErr = fmt.Errorf("create template dir: %w", err)
			return
		}
		defer os.RemoveAll(dir)

		tplPath := filepath.Join(dir, "template.db")
		if err := initTemplate(tplPath); err != nil {
			sqliteTemplateErr = err
			return
		}
		if _, err := os.Stat(tplPath + "-wal"); err == nil {
			sqliteTemplateErr = fmt.Errorf("template database left uncheckpointed WAL file")
			return
		}
		data, err := os.ReadFile(tplPath)
		if err != nil {
			sqliteTemplateErr = fmt.Errorf("read template database: %w", err)
			return
		}
		sqliteTemplateBytes = data
	})
	if sqliteTemplateErr != nil {
		t.Fatalf("testdb: sqlite template: %v", sqliteTemplateErr)
	}
	if err := os.MkdirAll(filepath.Dir(filePath), 0755); err != nil {
		t.Fatalf("testdb: mkdir for sqlite db: %v", err)
	}
	if err := os.WriteFile(filePath, sqliteTemplateBytes, 0600); err != nil {
		t.Fatalf("testdb: write seeded sqlite db: %v", err)
	}
}

// Key is the master encryption key every test store opens with.
var Key = []byte("0123456789abcdef0123456789abcdef")

// Config returns a database config pointing at an isolated, empty database.
func Config(t *testing.T) config.DatabaseConfig {
	t.Helper()

	dsn := os.Getenv("KY_TEST_POSTGRES_DSN")
	if dsn == "" {
		return config.DatabaseConfig{
			Driver:        "sqlite",
			DSN:           filepath.Join(t.TempDir(), "test.db"),
			EncryptionKey: Key,
		}
	}
	return postgresConfig(t, dsn)
}

func postgresConfig(t *testing.T, dsn string) config.DatabaseConfig {
	t.Helper()

	u, err := url.Parse(dsn)
	if err != nil {
		t.Fatalf("testdb: parse postgres dsn: %v", err)
	}

	// The "pgx" driver is registered by the store package, which every caller imports.
	admin, err := sql.Open("pgx", dsn)
	if err != nil {
		t.Fatalf("testdb: open postgres: %v", err)
	}
	admin.SetMaxOpenConns(1)
	admin.SetMaxIdleConns(0)

	// Each test gets its own PostgreSQL database so production's global migration
	// advisory lock (per-database in PostgreSQL) never serializes parallel tests.
	// Serialize CREATE DATABASE across concurrent test packages/goroutines via a
	// test-only advisory lock on the admin connection so template1 is not contended.
	dbName := "t_" + strings.ReplaceAll(uuid.NewString(), "-", "")
	ctx := context.Background()
	conn, err := admin.Conn(ctx)
	if err != nil {
		_ = admin.Close()
		t.Fatalf("testdb: admin conn: %v", err)
	}
	if _, err := conn.ExecContext(ctx, `SELECT pg_advisory_lock(hashtext('kymessages:testdb:create'))`); err != nil {
		_ = conn.Close()
		_ = admin.Close()
		t.Fatalf("testdb: create lock: %v", err)
	}
	_, createErr := conn.ExecContext(ctx, "CREATE DATABASE "+dbName)
	_, _ = conn.ExecContext(ctx, `SELECT pg_advisory_unlock(hashtext('kymessages:testdb:create'))`)
	_ = conn.Close()
	if createErr != nil {
		_ = admin.Close()
		t.Fatalf("testdb: create database %s: %v", dbName, createErr)
	}

	t.Cleanup(func() {
		_, _ = admin.ExecContext(context.Background(), "DROP DATABASE IF EXISTS "+dbName+" WITH (FORCE)")
		_ = admin.Close()
	})

	u.Path = "/" + dbName
	return config.DatabaseConfig{
		EncryptionKey: Key,
		Driver:        "postgres",
		DSN:           u.String(),
		MaxOpenConns:  5,
		MaxIdleConns:  1,
	}
}

// MovableClock lets a test move the clock of cfg's PostgreSQL database, and only that: call it
// before the store opens. The store reads its database clock through an unqualified
// clock_timestamp(), which then finds the one made here first.
func MovableClock(t *testing.T, cfg config.DatabaseConfig) (advance func(time.Duration)) {
	t.Helper()
	db, err := sql.Open("pgx", cfg.DSN)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = db.Close() })
	exec := func(query string, args ...any) {
		t.Helper()
		if _, err := db.Exec(query, args...); err != nil {
			t.Fatalf("testdb: movable clock: %v", err)
		}
	}
	exec(`CREATE TABLE test_clock (ahead INTERVAL NOT NULL)`)
	exec(`INSERT INTO test_clock VALUES ('0')`)
	exec(`CREATE FUNCTION public.clock_timestamp() RETURNS timestamptz LANGUAGE sql VOLATILE AS 'SELECT pg_catalog.clock_timestamp() + (SELECT ahead FROM public.test_clock)'`)
	exec(`DO $$ BEGIN EXECUTE format('ALTER DATABASE %I SET search_path = public, pg_catalog', current_database()); END $$`)
	return func(d time.Duration) {
		t.Helper()
		exec(`UPDATE test_clock SET ahead = ahead + $1 * INTERVAL '1 millisecond'`, d.Milliseconds())
	}
}
