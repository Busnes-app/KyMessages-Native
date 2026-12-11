package migrations

import (
	"context"
	"database/sql"
	"time"
)

const agentBackfillTTL = 90 * 24 * time.Hour

// Migration 76 adds sliding idle + hard absolute expiry metadata to sessions, and
// absolute expiry to agents (backfilling existing active tokens so none become silently
// invalid on upgrade: created_at + 90 d if still in the future, else now + 90 d).
const sessionCeilingSQLite = `
ALTER TABLE sessions ADD COLUMN hard_expires_at DATETIME;
ALTER TABLE sessions ADD COLUMN idle_ttl_secs BIGINT NOT NULL DEFAULT 0;
ALTER TABLE sessions ADD COLUMN last_active_at DATETIME;
ALTER TABLE agents ADD COLUMN expires_at DATETIME;
`

const sessionCeilingPostgres = `
ALTER TABLE sessions ADD COLUMN hard_expires_at TIMESTAMPTZ;
ALTER TABLE sessions ADD COLUMN idle_ttl_secs BIGINT NOT NULL DEFAULT 0;
ALTER TABLE sessions ADD COLUMN last_active_at TIMESTAMPTZ;
ALTER TABLE agents ADD COLUMN expires_at TIMESTAMPTZ;
UPDATE agents
SET expires_at = CASE
    WHEN created_at + INTERVAL '90 days' > NOW() THEN created_at + INTERVAL '90 days'
    ELSE NOW() + INTERVAL '90 days'
END
WHERE token_state = 'active' AND expires_at IS NULL;
`

// backfillAgentExpirySQLite populates agents.expires_at for existing active rows on SQLite
// using Go's time codec so historical SQLite timestamp formats (including subseconds and
// timezone offsets) decode reliably. PostgreSQL runs its UPDATE in sessionCeilingPostgres.
func backfillAgentExpirySQLite(ctx context.Context, tx *sql.Tx, driver string) error {
	if driver != "sqlite" {
		return nil
	}
	rows, err := tx.QueryContext(ctx, `SELECT id, created_at FROM agents WHERE token_state = 'active' AND expires_at IS NULL`)
	if err != nil {
		return err
	}
	type agentRow struct {
		id        string
		createdAt time.Time
	}
	var list []agentRow
	for rows.Next() {
		var r agentRow
		if err := rows.Scan(&r.id, &r.createdAt); err != nil {
			_ = rows.Close()
			return err
		}
		list = append(list, r)
	}
	if err := rows.Err(); err != nil {
		_ = rows.Close()
		return err
	}
	_ = rows.Close()

	now := time.Now().UTC()
	for _, r := range list {
		exp := r.createdAt.UTC().Add(agentBackfillTTL)
		if !exp.After(now) {
			exp = now.Add(agentBackfillTTL)
		}
		if _, err := tx.ExecContext(ctx, `UPDATE agents SET expires_at = ? WHERE id = ?`, exp, r.id); err != nil {
			return err
		}
	}
	return nil
}
