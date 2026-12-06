package migrations

import (
	"context"
	"database/sql"
)

// RunThrough applies migrations up to and including version, to build an older schema.
func RunThrough(ctx context.Context, db *sql.DB, driver string, version int) error {
	var subset []Migration
	for _, m := range registry {
		if m.Version <= version {
			subset = append(subset, m)
		}
	}
	return runMigrations(ctx, db, driver, subset)
}
