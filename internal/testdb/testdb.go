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
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"

	"github.com/Busnes-app/ky_server_base/internal/config"
	"github.com/google/uuid"
)

var (
	sqliteTemplateOnce  sync.Once
	sqliteTemplateBytes []byte
	sqliteTemplateErr   error
	pgDropMu            sync.Mutex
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

// Config returns a database config pointing at an isolated, empty database.
func Config(t *testing.T) config.DatabaseConfig {
	t.Helper()

	dsn := os.Getenv("KY_TEST_POSTGRES_DSN")
	if dsn == "" {
		return config.DatabaseConfig{
			Driver: "sqlite",
			DSN:    filepath.Join(t.TempDir(), "test.db"),
		}
	}
	return postgresConfig(t, dsn)
}

func postgresConfig(t *testing.T, dsn string) config.DatabaseConfig {
	t.Helper()

	// The "pgx" driver is registered by the store package, which every caller imports.
	admin, err := sql.Open("pgx", dsn)
	if err != nil {
		t.Fatalf("testdb: open postgres: %v", err)
	}
	admin.SetMaxOpenConns(1)
	admin.SetMaxIdleConns(0)

	schema := "t_" + strings.ReplaceAll(uuid.NewString(), "-", "")
	if _, err := admin.ExecContext(context.Background(), "CREATE SCHEMA "+schema); err != nil {
		_ = admin.Close()
		t.Fatalf("testdb: create schema %s: %v", schema, err)
	}

	t.Cleanup(func() {
		// Serialize DROP SCHEMA CASCADE so parallel tests do not exhaust
		// PostgreSQL's shared lock table (max_locks_per_transaction).
		pgDropMu.Lock()
		_, _ = admin.ExecContext(context.Background(), "DROP SCHEMA "+schema+" CASCADE")
		pgDropMu.Unlock()
		_ = admin.Close()
	})

	sep := "?"
	if strings.Contains(dsn, "?") {
		sep = "&"
	}

	return config.DatabaseConfig{
		Driver:       "postgres",
		DSN:          dsn + sep + "search_path=" + schema,
		MaxOpenConns: 5,
		MaxIdleConns: 1,
	}
}
