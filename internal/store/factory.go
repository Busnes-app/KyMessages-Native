package store

import (
	"context"
	"database/sql"
	"fmt"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/Busnes-app/ky_server_base/internal/config"
	_ "github.com/jackc/pgx/v5/stdlib"
	_ "modernc.org/sqlite"
)

// Open initializes and returns the configured database store backend.
func Open(ctx context.Context, cfg config.DatabaseConfig) (Store, error) {
	driver := strings.ToLower(cfg.Driver)
	switch driver {
	case "sqlite", "sqlite3", "":
		return openSQLite(ctx, cfg.DSN, cfg.EncryptionKey, cfg.SQLiteDriver)
	case "postgres", "postgresql", "pgx":
		return openPostgres(ctx, cfg.DSN, cfg.ReadReplicaDSN, cfg.MaxOpenConns, cfg.MaxIdleConns, cfg.ConnMaxLifetime, cfg.EncryptionKey)
	default:
		return nil, fmt.Errorf("unsupported database driver: %q (supported: sqlite, postgres)", cfg.Driver)
	}
}

func openSQLite(ctx context.Context, dsn string, key []byte, driverName string) (Store, error) {
	if driverName == "" {
		driverName = "sqlite"
	}
	filePath := dsn
	if strings.HasPrefix(dsn, "file:") {
		u, err := url.Parse(dsn)
		if err != nil {
			return nil, fmt.Errorf("invalid SQLite URI: %w", err)
		}
		filePath = u.Path
		if u.Opaque != "" {
			filePath = u.Opaque
		}
	} else if idx := strings.Index(dsn, "?"); idx != -1 {
		filePath = dsn[:idx]
	}

	dir := filepath.Dir(filePath)
	if dir != "" && dir != "." {
		if err := os.MkdirAll(dir, 0755); err != nil {
			return nil, fmt.Errorf("failed to create sqlite directory %s: %w", dir, err)
		}
	}

	if !strings.Contains(dsn, "_pragma") {
		delim := "?"
		if strings.Contains(dsn, "?") {
			delim = "&"
		}
		dsn = fmt.Sprintf("%s%s_pragma=busy_timeout(5000)&_pragma=journal_mode(WAL)&_pragma=foreign_keys(ON)&_pragma=synchronous(NORMAL)", dsn, delim)
	}

	db, err := sql.Open(driverName, dsn)
	if err != nil {
		return nil, fmt.Errorf("failed to open sqlite database: %w", err)
	}

	db.SetMaxOpenConns(1)
	db.SetMaxIdleConns(1)

	if err := db.PingContext(ctx); err != nil {
		_ = db.Close()
		return nil, fmt.Errorf("failed to ping sqlite database: %w", err)
	}

	return newSQLStore(ctx, db, nil, "sqlite", key)
}

func openPostgres(ctx context.Context, dsn, readReplicaDSN string, maxOpen, maxIdle int, maxLifetime time.Duration, key []byte) (Store, error) {
	db, err := sql.Open("pgx", dsn)
	if err != nil {
		return nil, fmt.Errorf("failed to open postgres database: %w", err)
	}

	if maxOpen <= 0 {
		maxOpen = 25
	}
	if maxIdle <= 0 {
		maxIdle = 5
	}
	if maxLifetime <= 0 {
		maxLifetime = 15 * time.Minute
	}

	db.SetMaxOpenConns(maxOpen)
	db.SetMaxIdleConns(maxIdle)
	db.SetConnMaxLifetime(maxLifetime)

	if err := db.PingContext(ctx); err != nil {
		_ = db.Close()
		return nil, fmt.Errorf("failed to ping postgres database: %w", err)
	}

	var readDB *sql.DB
	if strings.TrimSpace(readReplicaDSN) != "" {
		readDB, err = sql.Open("pgx", readReplicaDSN)
		if err != nil {
			_ = db.Close()
			return nil, fmt.Errorf("failed to open postgres read replica: %w", err)
		}
		readDB.SetMaxOpenConns(maxOpen)
		readDB.SetMaxIdleConns(maxIdle)
		readDB.SetConnMaxLifetime(maxLifetime)
		if err := readDB.PingContext(ctx); err != nil {
			_ = readDB.Close()
			_ = db.Close()
			return nil, fmt.Errorf("failed to ping postgres read replica: %w", err)
		}
	}

	return newSQLStore(ctx, db, readDB, "postgres", key)
}
