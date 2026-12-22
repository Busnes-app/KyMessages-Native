package store

import (
	"context"
	"database/sql"
	"database/sql/driver"
	"math/rand/v2"
	"os"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/stdlib"
)

// pgConnectTimeout bounds each PostgreSQL dial unless the operator sets connect_timeout. database/sql
// opens connections for waiting callers in one background goroutine with no deadline of its
// own: without this, one dial that never completes (a router that stops accepting) holds every
// pool slot queued behind it until TCP gives up, about two minutes, while callers wait.
const pgConnectTimeout = 5 * time.Second

// pgExpiresKey keys a connection's own end of life in its pgconn CustomData.
const pgExpiresKey = "ky.expires_at"

// openPGPool opens dsn with a bounded dial, maxIdle kept idle (connections are reused, not
// reopened, after each burst), and each connection retired at its own time between 80% and
// 100% of lifetime, so connections opened together are not all reopened together. A connection
// past its time is dropped the next time it is taken (ResetSession); the pool's own lifetime
// limit closes any left idle past lifetime.
func openPGPool(dsn string, maxOpen, maxIdle int, lifetime time.Duration) (*sql.DB, error) {
	cfg, err := pgConfig(dsn)
	if err != nil {
		return nil, err
	}
	db := stdlib.OpenDB(*cfg,
		stdlib.OptionAfterConnect(func(_ context.Context, c *pgx.Conn) error {
			c.PgConn().CustomData()[pgExpiresKey] = time.Now().Add(lifetime - rand.N(lifetime/5+1))
			return nil
		}),
		stdlib.OptionResetSession(func(_ context.Context, c *pgx.Conn) error {
			if at, ok := c.PgConn().CustomData()[pgExpiresKey].(time.Time); ok && time.Now().After(at) {
				return driver.ErrBadConn
			}
			return nil
		}),
	)
	db.SetMaxOpenConns(maxOpen)
	db.SetMaxIdleConns(maxIdle)
	db.SetConnMaxLifetime(lifetime)
	return db, nil
}

// pgConfig parses dsn and bounds each dial by pgConnectTimeout unless the operator chose
// connect_timeout, in the DSN or PGCONNECT_TIMEOUT; their 0 waits as long as the network does,
// as in libpq.
func pgConfig(dsn string) (*pgx.ConnConfig, error) {
	cfg, err := pgx.ParseConfig(dsn)
	if err != nil {
		return nil, err
	}
	if cfg.ConnectTimeout <= 0 && !connectTimeoutZeroChosen(dsn) {
		cfg.ConnectTimeout = pgConnectTimeout
	}
	return cfg, nil
}

// connectTimeoutZeroChosen tells an operator's connect_timeout=0 from no connect_timeout, which
// pgx reports alike: it parses dsn again with connect_timeout=1 ahead of the operator's own
// settings, which win over it as later keys do in pgx.
func connectTimeoutZeroChosen(dsn string) bool {
	if os.Getenv("PGCONNECT_TIMEOUT") != "" {
		return true
	}
	probe := "connect_timeout=1 " + dsn
	for _, scheme := range []string{"postgres://", "postgresql://"} {
		rest, ok := strings.CutPrefix(dsn, scheme)
		if !ok {
			continue
		}
		// The query starts at the first '?' after the user information, as pgx reads it.
		at := len(scheme)
		if i := strings.IndexAny(rest, "@/"); i >= 0 && rest[i] == '@' {
			at += i + 1
		}
		if q := strings.IndexByte(dsn[at:], '?'); q >= 0 {
			at += q + 1
			probe = dsn[:at] + "connect_timeout=1&" + dsn[at:]
		} else {
			probe = dsn + "?connect_timeout=1"
		}
	}
	cfg, err := pgx.ParseConfig(probe)
	return err == nil && cfg.ConnectTimeout == 0
}

// PoolStats is the PostgreSQL connection pool's counters (database/sql); ok is false on SQLite,
// whose one connection is always contended.
func (s *SQLStore) PoolStats() (stats sql.DBStats, ok bool) {
	if s.driver != "postgres" {
		return sql.DBStats{}, false
	}
	return s.db.Stats(), true
}
