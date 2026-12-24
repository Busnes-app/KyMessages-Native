package store

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"strings"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"modernc.org/sqlite"
	sqlite3 "modernc.org/sqlite/lib"
)

// ErrCommitUnknown is a commit the database may have made without saying so: its answer was lost.
var ErrCommitUnknown = errors.New("store: outcome of the commit unknown")

// commitKnown commits tx. Every error but ErrCommitUnknown means that nothing was written, once the
// caller's deferred Rollback ran.
func commitKnown(ctx context.Context, tx *sql.Tx) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	err := tx.Commit()
	if err == nil || rolledBack(err) {
		return err
	}
	return fmt.Errorf("%w: %w", ErrCommitUnknown, err)
}

// rolledBack reports whether a failed commit certainly wrote nothing.
func rolledBack(err error) bool {
	// The transaction ended before the commit was sent, or the server turned it into a rollback.
	if errors.Is(err, sql.ErrTxDone) || errors.Is(err, pgx.ErrTxCommitRollback) || pgconn.SafeToRetry(err) {
		return true
	}
	var pg *pgconn.PgError
	if errors.As(err, &pg) {
		// 08007 says "unknown" itself; class 57 (a shutdown) can follow a commit already on disk.
		return !strings.HasPrefix(pg.Code, "08") && !strings.HasPrefix(pg.Code, "57")
	}
	var lite *sqlite.Error
	if errors.As(err, &lite) {
		code := lite.Code() & 0xff
		return code == sqlite3.SQLITE_BUSY || code == sqlite3.SQLITE_FULL
	}
	return false
}
