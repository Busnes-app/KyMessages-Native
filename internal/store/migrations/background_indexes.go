package migrations

import (
	"context"
	"database/sql"
	"database/sql/driver"
	"errors"
	"fmt"
)

// backgroundIndexes are built once the server runs, on both databases, and are no migration:
// building over a large table takes as long as reading it, which no start may wait for, and an
// older version runs unchanged with or without them. No code may need one to be there.
var backgroundIndexes = []struct{ name, on string }{
	// An org's stored sizes, so the storage pool report and each upload's check add them up from
	// the index alone and not from every attachment row.
	{"idx_attachments_tenant_size", "attachments(tenant_id, size_bytes)"},
	{"idx_retained_versions_tenant_size", "retained_attachment_versions(tenant_id, size_bytes)"},
	// A person's reactions, for the batches of an erasure.
	{"idx_message_reactions_user", "message_reactions(user_id)"},
}

// ErrIndexBuildBusy: another replica is building the background indexes. Ask again later: it may
// not finish.
var ErrIndexBuildBusy = errors.New("another replica is building the indexes")

// BuildBackgroundIndexes builds the backgroundIndexes that are missing and returns the names it
// built. On SQLite requests wait for the server's one connection during each build.
func BuildBackgroundIndexes(ctx context.Context, db *sql.DB, driverName string) (built []string, err error) {
	if driverName == "postgres" {
		return buildPostgresBackgroundIndexes(ctx, db)
	}
	for _, ix := range backgroundIndexes {
		var there bool
		if err := db.QueryRowContext(ctx, `SELECT EXISTS (SELECT 1 FROM sqlite_master WHERE type = 'index' AND name = ?)`, ix.name).Scan(&there); err != nil {
			return built, fmt.Errorf("inspect index %s: %w", ix.name, err)
		}
		if there {
			continue
		}
		if _, err := db.ExecContext(ctx, `CREATE INDEX IF NOT EXISTS `+ix.name+` ON `+ix.on); err != nil {
			return built, fmt.Errorf("create index %s: %w", ix.name, err)
		}
		built = append(built, ix.name)
	}
	return built, nil
}

// buildPostgresBackgroundIndexes also builds an index again that an interrupted build left
// INVALID. Reads and writes go on meanwhile. Its advisory lock is not the one a start takes
// (EnsurePostgresOnlineIndexes), so a replica that starts during a build does not wait for it. A
// build first waits for every older transaction to end, a long backup included: that wait has no
// limit, also when the role or database sets one, because it blocks no reads or writes and giving
// up would throw the work away.
func buildPostgresBackgroundIndexes(ctx context.Context, db *sql.DB) (built []string, err error) {
	conn, err := db.Conn(ctx)
	if err != nil {
		return nil, fmt.Errorf("background index connection: %w", err)
	}
	defer conn.Close()
	var acquired bool
	if err := conn.QueryRowContext(ctx, `SELECT pg_try_advisory_lock(hashtext('kymessages:background_indexes:' || current_schema()))`).Scan(&acquired); err != nil {
		return nil, fmt.Errorf("background index lock: %w", err)
	}
	if !acquired {
		return nil, ErrIndexBuildBusy
	}
	// The connection is closed, not given back: that ends the lock and the settings below without
	// a statement that could hang or guess their old values.
	defer func() { _ = conn.Raw(func(any) error { return driver.ErrBadConn }) }()
	// transaction_timeout exists from PostgreSQL 17 on.
	if _, err := conn.ExecContext(ctx, `SELECT set_config(name, '0', false) FROM pg_settings WHERE name IN ('lock_timeout', 'statement_timeout', 'transaction_timeout')`); err != nil {
		return nil, fmt.Errorf("background index time limits: %w", err)
	}
	for _, ix := range backgroundIndexes {
		_, valid, err := pgIndexState(ctx, conn, ix.name)
		if err != nil {
			return built, fmt.Errorf("inspect index %s: %w", ix.name, err)
		}
		if valid {
			continue
		}
		if err := ensureOnlineCreateIndex(ctx, conn, pgOnlineCreateIndex{ix.name, `CREATE INDEX CONCURRENTLY IF NOT EXISTS ` + ix.name + ` ON ` + ix.on}); err != nil {
			return built, err
		}
		built = append(built, ix.name)
	}
	return built, nil
}
