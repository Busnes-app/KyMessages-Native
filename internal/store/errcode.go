package store

import (
	"errors"
	"fmt"
	"strconv"

	"github.com/jackc/pgx/v5/pgconn"
	"modernc.org/sqlite"
)

// ErrorCode is the database's code for a store error, safe to log because it never carries a
// submitted value: the PostgreSQL SQLSTATE, "sqlite:" and the SQLite result code, or "unknown".
func ErrorCode(err error) string {
	var pgErr *pgconn.PgError
	if errors.As(err, &pgErr) {
		return pgErr.Code
	}
	var liteErr *sqlite.Error
	if errors.As(err, &liteErr) {
		return "sqlite:" + strconv.Itoa(liteErr.Code())
	}
	return "unknown"
}

// LogError is err for a log line: its text, or only its ErrorCode when a database error is in it,
// whose text may repeat a submitted value.
func LogError(err error) string {
	var pgErr *pgconn.PgError
	var liteErr *sqlite.Error
	if errors.As(err, &pgErr) || errors.As(err, &liteErr) {
		return "database error " + ErrorCode(err)
	}
	return fmt.Sprint(err)
}
