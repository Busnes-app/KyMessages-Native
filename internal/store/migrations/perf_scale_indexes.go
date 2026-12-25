package migrations

import (
	"context"
	"database/sql"
	"database/sql/driver"
	"errors"
	"fmt"
	"time"

	"github.com/jackc/pgx/v5/pgconn"
)

// Migration 84 (perf_scale_indexes):
//   - Add rooms.membership_gen BIGINT NOT NULL DEFAULT 1 so room events carry a monotonic
//     membership generation (never 0 for valid rooms) and hubs fail closed even if a
//     membership-removal bus notification is dropped.
//   - Drop idx_messages_room_seq (redundant with UNIQUE(room_id, seq), which Postgres scans
//     backward identically) and unused idx_messages_tenant_created to cut write amplification on
//     messages inserts.
//   - Add partial index idx_e2ee_otk_available so ClaimOneTimeKey / CountOneTimeKeys hit only
//     unclaimed non-fallback keys instead of scanning tombstones.
//   - Set fillfactor = 80 on high-churn tables room_members and sessions on PostgreSQL to keep
//     cursor and session updates HOT.
//
// On SQLite (local single-file DB) all steps run inside migration 84's transaction.
// On PostgreSQL migration 84 performs ONLY the metadata-only rooms.membership_gen column add
// under a 5s lock_timeout with bounded retry; all index creates/drops and table storage option
// updates run outside any transaction via EnsurePostgresOnlineIndexes using CONCURRENTLY.
const perfScaleIndexesSQLite = `
DROP INDEX IF EXISTS idx_messages_room_seq;
DROP INDEX IF EXISTS idx_messages_tenant_created;
CREATE INDEX IF NOT EXISTS idx_e2ee_otk_available ON e2ee_one_time_keys(user_id, device_id, key_id) WHERE fallback = 0 AND claimed = 0;
ALTER TABLE rooms ADD COLUMN membership_gen BIGINT NOT NULL DEFAULT 1;
`

const perfScaleIndexesPostgres = `
ALTER TABLE rooms ADD COLUMN IF NOT EXISTS membership_gen BIGINT NOT NULL DEFAULT 1;
`

const (
	pgOnlineLockTimeout    = "5s"
	pgOnlineMaxAttempts    = 12
	pgOnlineInitialBackoff = 100 * time.Millisecond
	pgOnlineMaxBackoff     = 2 * time.Second
)

type pgOnlineCreateIndex struct {
	name string
	ddl  string
}

var pgOnlineCreateIndexes = []pgOnlineCreateIndex{
	{
		name: "idx_e2ee_otk_available",
		ddl:  `CREATE INDEX CONCURRENTLY IF NOT EXISTS idx_e2ee_otk_available ON e2ee_one_time_keys(user_id, device_id, key_id) WHERE fallback = 0 AND claimed = 0`,
	},
}

var pgOnlineDropIndexes = []string{
	"idx_messages_room_seq",
	"idx_messages_tenant_created",
}

var pgOnlineFillfactorTables = []string{
	"room_members",
	"sessions",
}

func pgErrorCode(err error) string {
	var pgErr *pgconn.PgError
	if errors.As(err, &pgErr) {
		return pgErr.Code
	}
	var stateErr interface{ SQLState() string }
	if errors.As(err, &stateErr) {
		return stateErr.SQLState()
	}
	return ""
}

func isRetryablePGLockErr(err error) bool {
	switch pgErrorCode(err) {
	case "55P03", "40P01", "40001": // lock_not_available, deadlock_detected, serialization_failure
		return true
	default:
		return false
	}
}

func sleepWithContext(ctx context.Context, d time.Duration) error {
	t := time.NewTimer(d)
	defer t.Stop()
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-t.C:
		return nil
	}
}

// liftTimeouts takes the pool's own lock and statement limits (store.setTimeouts) off conn: a
// migration may wait for another replica's and run for as long as the table needs. RESET keeps what
// the operator chose. The caller discards conn, so the pool never hands it out without its limits.
func liftTimeouts(ctx context.Context, conn *sql.Conn) error {
	if _, err := conn.ExecContext(ctx, `RESET lock_timeout; RESET statement_timeout`); err != nil {
		return fmt.Errorf("lift time limits: %w", err)
	}
	return nil
}

// discard closes conn instead of giving it back to the pool.
func discard(conn *sql.Conn) {
	_ = conn.Raw(func(any) error { return driver.ErrBadConn })
}

// EnsurePostgresOnlineIndexes runs idempotent, non-transactional CONCURRENTLY index builds,
// redundant index drops, and online table storage option updates after schema migrations complete.
// Replicas coordinate via a non-blocking schema-scoped advisory lock, recover any pre-existing
// INVALID index left by an interrupted build, and bound lock waits with lock_timeout = 5s.
func EnsurePostgresOnlineIndexes(ctx context.Context, db *sql.DB) error {
	conn, err := db.Conn(ctx)
	if err != nil {
		return fmt.Errorf("online index connection: %w", err)
	}
	defer conn.Close()
	defer discard(conn)
	if err := liftTimeouts(ctx, conn); err != nil {
		return err
	}

	// Coordinate concurrent replicas without blocking inside a single query; poll with backoff.
	lockDelay := 25 * time.Millisecond
	for {
		var acquired bool
		if err := conn.QueryRowContext(ctx, `SELECT pg_try_advisory_lock(hashtext('kymessages:online_indexes:' || current_schema()))`).Scan(&acquired); err != nil {
			return fmt.Errorf("online index advisory lock: %w", err)
		}
		if acquired {
			break
		}
		if err := sleepWithContext(ctx, lockDelay); err != nil {
			return fmt.Errorf("waiting for online index lock: %w", err)
		}
		lockDelay = min(lockDelay*2, 250*time.Millisecond)
	}
	defer func() {
		_, _ = conn.ExecContext(context.WithoutCancel(ctx), `SELECT pg_advisory_unlock(hashtext('kymessages:online_indexes:' || current_schema()))`)
	}()

	if _, err := conn.ExecContext(ctx, `SET lock_timeout = '`+pgOnlineLockTimeout+`'`); err != nil {
		return fmt.Errorf("online index set lock_timeout: %w", err)
	}

	for _, spec := range pgOnlineCreateIndexes {
		if err := ensureOnlineCreateIndex(ctx, conn, spec); err != nil {
			return err
		}
	}
	for _, name := range pgOnlineDropIndexes {
		if err := ensureOnlineDropIndex(ctx, conn, name); err != nil {
			return err
		}
	}
	for _, tbl := range pgOnlineFillfactorTables {
		if err := ensureOnlineFillfactor(ctx, conn, tbl); err != nil {
			return err
		}
	}
	return nil
}

func pgIndexState(ctx context.Context, conn *sql.Conn, indexName string) (exists bool, valid bool, err error) {
	err = conn.QueryRowContext(ctx, `
		SELECT i.indisvalid
		FROM pg_class c
		JOIN pg_namespace n ON n.oid = c.relnamespace
		JOIN pg_index i ON i.indexrelid = c.oid
		WHERE n.nspname = current_schema() AND c.relname = $1 AND c.relkind = 'i'`,
		indexName,
	).Scan(&valid)
	if errors.Is(err, sql.ErrNoRows) {
		return false, false, nil
	}
	if err != nil {
		return false, false, err
	}
	return true, valid, nil
}

func execOnlinePGWithRetry(ctx context.Context, conn *sql.Conn, label, stmt string) error {
	backoff := pgOnlineInitialBackoff
	var lastErr error
	for attempt := range pgOnlineMaxAttempts {
		_, err := conn.ExecContext(ctx, stmt)
		if err == nil {
			return nil
		}
		lastErr = err
		if !isRetryablePGLockErr(err) || attempt == pgOnlineMaxAttempts-1 {
			return fmt.Errorf("%s: %w", label, err)
		}
		if err := sleepWithContext(ctx, backoff); err != nil {
			return fmt.Errorf("%s: %w", label, err)
		}
		backoff = min(backoff*2, pgOnlineMaxBackoff)
	}
	return fmt.Errorf("%s: %w", label, lastErr)
}

func ensureOnlineCreateIndex(ctx context.Context, conn *sql.Conn, spec pgOnlineCreateIndex) error {
	backoff := pgOnlineInitialBackoff
	var lastErr error
	for attempt := range pgOnlineMaxAttempts {
		exists, valid, err := pgIndexState(ctx, conn, spec.name)
		if err != nil {
			return fmt.Errorf("inspect index %s: %w", spec.name, err)
		}
		if exists && valid {
			return nil
		}
		if exists && !valid {
			if err := execOnlinePGWithRetry(ctx, conn, "drop invalid index "+spec.name, `DROP INDEX CONCURRENTLY IF EXISTS `+spec.name); err != nil {
				return err
			}
		}
		_, err = conn.ExecContext(ctx, spec.ddl)
		if err == nil {
			exists, valid, checkErr := pgIndexState(ctx, conn, spec.name)
			if checkErr != nil {
				return fmt.Errorf("verify index %s: %w", spec.name, checkErr)
			}
			if exists && valid {
				return nil
			}
			lastErr = fmt.Errorf("index %s is not valid after concurrent build", spec.name)
		} else {
			lastErr = err
			if !isRetryablePGLockErr(err) {
				return fmt.Errorf("create index %s: %w", spec.name, err)
			}
		}
		if attempt == pgOnlineMaxAttempts-1 {
			break
		}
		if err := sleepWithContext(ctx, backoff); err != nil {
			return fmt.Errorf("create index %s: %w", spec.name, err)
		}
		backoff = min(backoff*2, pgOnlineMaxBackoff)
	}
	return fmt.Errorf("create index %s: %w", spec.name, lastErr)
}

func ensureOnlineDropIndex(ctx context.Context, conn *sql.Conn, indexName string) error {
	exists, _, err := pgIndexState(ctx, conn, indexName)
	if err != nil {
		return fmt.Errorf("inspect index %s: %w", indexName, err)
	}
	if !exists {
		return nil
	}
	return execOnlinePGWithRetry(ctx, conn, "drop index "+indexName, `DROP INDEX CONCURRENTLY IF EXISTS `+indexName)
}

func ensureOnlineFillfactor(ctx context.Context, conn *sql.Conn, tableName string) error {
	var hasOption bool
	err := conn.QueryRowContext(ctx, `
		SELECT COALESCE('fillfactor=80' = ANY(c.reloptions), false)
		FROM pg_class c
		JOIN pg_namespace n ON n.oid = c.relnamespace
		WHERE n.nspname = current_schema() AND c.relname = $1 AND c.relkind = 'r'`,
		tableName,
	).Scan(&hasOption)
	if errors.Is(err, sql.ErrNoRows) {
		return nil
	}
	if err != nil {
		return fmt.Errorf("inspect table %s options: %w", tableName, err)
	}
	if hasOption {
		return nil
	}
	return execOnlinePGWithRetry(ctx, conn, "set fillfactor on "+tableName, `ALTER TABLE `+tableName+` SET (fillfactor = 80)`)
}
