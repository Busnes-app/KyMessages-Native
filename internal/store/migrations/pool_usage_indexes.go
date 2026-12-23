package migrations

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
)

// Migration 89 (pool_usage_indexes): one index per table that holds stored bytes, with an org's
// sizes in it, so the storage pool report and each upload's check add them up from the index
// alone and not from every attachment row.
//
// SQLite builds them inside the migration. On PostgreSQL the migration only records its version:
// building over a large table takes as long as reading it, and no start may wait for that, so
// BuildPostgresBackgroundIndexes does it once the server runs. Everything works without them.
const (
	poolUsageIndexesSQLite = `
CREATE INDEX IF NOT EXISTS idx_attachments_tenant_size ON attachments(tenant_id, size_bytes);
CREATE INDEX IF NOT EXISTS idx_retained_versions_tenant_size ON retained_attachment_versions(tenant_id, size_bytes);
`
	poolUsageIndexesPostgres = `-- built online after the start (BuildPostgresBackgroundIndexes)`
)

var pgBackgroundIndexes = []pgOnlineCreateIndex{
	{
		name: "idx_attachments_tenant_size",
		ddl:  `CREATE INDEX CONCURRENTLY IF NOT EXISTS idx_attachments_tenant_size ON attachments(tenant_id, size_bytes)`,
	},
	{
		name: "idx_retained_versions_tenant_size",
		ddl:  `CREATE INDEX CONCURRENTLY IF NOT EXISTS idx_retained_versions_tenant_size ON retained_attachment_versions(tenant_id, size_bytes)`,
	},
}

// ErrIndexBuildBusy: another replica is building the background indexes. Ask again later: it may
// not finish.
var ErrIndexBuildBusy = errors.New("another replica is building the indexes")

// BuildPostgresBackgroundIndexes builds the pgBackgroundIndexes that are missing or were left
// INVALID by an interrupted build, and returns the names it built. Reads and writes go on
// meanwhile. Its advisory lock is not the one a start takes (EnsurePostgresOnlineIndexes), so a
// replica that starts during a build does not wait for it. A build first waits for every older
// transaction to end, a long backup included: that wait has no limit, because it blocks no reads
// or writes and giving up would throw the work away.
func BuildPostgresBackgroundIndexes(ctx context.Context, db *sql.DB) (built []string, err error) {
	conn, err := db.Conn(ctx)
	if err != nil {
		return nil, fmt.Errorf("background index connection: %w", err)
	}
	defer conn.Close()
	const lock = `(hashtext('kymessages:background_indexes:' || current_schema()))`
	var acquired bool
	if err := conn.QueryRowContext(ctx, `SELECT pg_try_advisory_lock`+lock).Scan(&acquired); err != nil {
		return nil, fmt.Errorf("background index lock: %w", err)
	}
	if !acquired {
		return nil, ErrIndexBuildBusy
	}
	defer func() {
		_, _ = conn.ExecContext(context.WithoutCancel(ctx), `RESET lock_timeout`)
		_, _ = conn.ExecContext(context.WithoutCancel(ctx), `SELECT pg_advisory_unlock`+lock)
	}()
	if _, err := conn.ExecContext(ctx, `SET lock_timeout = 0`); err != nil {
		return nil, fmt.Errorf("background index lock_timeout: %w", err)
	}
	for _, spec := range pgBackgroundIndexes {
		_, valid, err := pgIndexState(ctx, conn, spec.name)
		if err != nil {
			return built, fmt.Errorf("inspect index %s: %w", spec.name, err)
		}
		if valid {
			continue
		}
		if err := ensureOnlineCreateIndex(ctx, conn, spec); err != nil {
			return built, err
		}
		built = append(built, spec.name)
	}
	return built, nil
}
