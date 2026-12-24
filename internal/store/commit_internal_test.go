package store

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"io"
	"testing"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
)

// Only a server that said no, or was never asked, proves that a commit wrote nothing.
func TestFailedCommitIsARollbackOnlyWhenProven(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name string
		err  error
		want bool
	}{
		{"ended before", sql.ErrTxDone, true},
		{"turned into a rollback", pgx.ErrTxCommitRollback, true},
		{"serialization failure", fmt.Errorf("commit: %w", &pgconn.PgError{Code: "40001"}), true},
		{"disk full", &pgconn.PgError{Code: "53100"}, true},
		{"resolution unknown", &pgconn.PgError{Code: "08007"}, false},
		{"shutdown", &pgconn.PgError{Code: "57P01"}, false},
		{"link gone", io.ErrUnexpectedEOF, false},
		{"out of time while it ran", context.DeadlineExceeded, false},
		{"unnamed", errors.New("commit failed"), false},
	} {
		if got := rolledBack(tc.err); got != tc.want {
			t.Errorf("%s: rolled back = %v, want %v", tc.name, got, tc.want)
		}
	}
}
