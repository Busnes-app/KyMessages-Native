package store_test

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"strings"
	"testing"

	"github.com/Busnes-app/ky_server_base/internal/store"
	"github.com/Busnes-app/ky_server_base/internal/testdb"
	_ "github.com/jackc/pgx/v5/stdlib"
	_ "modernc.org/sqlite"
)

// A log line gets a database error's code, never its text, which may repeat what somebody sent.
func TestLogErrorLeavesOutTheDatabasesText(t *testing.T) {
	t.Parallel()
	cfg := testdb.Config(t)
	driver, stmt := "sqlite", `SELECT json('private-value')`
	if cfg.Driver == "postgres" {
		driver, stmt = "pgx", `SELECT CAST('private-value' AS INTEGER)`
	}
	db, err := sql.Open(driver, cfg.DSN)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	var x any
	err = db.QueryRowContext(context.Background(), stmt).Scan(&x)
	if err == nil {
		t.Fatal("the statement did not fail")
	}
	if got, want := store.LogError(fmt.Errorf("save private-name: %w", err)), "database error "+store.ErrorCode(err); got != want || strings.HasSuffix(want, "unknown") {
		t.Errorf("LogError = %q, want %q", got, want)
	}
	if got := store.LogError(fmt.Errorf("read: %w", errors.New("connection refused"))); got != "read: connection refused" {
		t.Errorf("LogError of another error = %q", got)
	}
}
