package migrations

import (
	"context"
	"database/sql"
	"time"
)

const agentBackfillTTL = 90 * 24 * time.Hour

// Migration 77 adds sliding idle + hard absolute expiry metadata and session_kind
// ('web', 'native', or ” for pre-migration rows) to sessions, and absolute expiry
// to agents (backfilling existing active tokens so none become silently invalid on
// upgrade: created_at + 90 d if still in the future, else now + 90 d).
// In multi-tenant databases (tenancy.mode = 'multi'), pre-migration sessions record
// migration time in last_active_at without shortening expires_at, so existing native
// kyn_ sessions retain their 7-day lifetime while legacy browser sessions enforce
// persisted 8 h idle / 24 h hard deadlines from that baseline on first presentation
// (including WebSocket upgrades, which authenticate before accepting).
const sessionCeilingSQLite = `
ALTER TABLE sessions ADD COLUMN hard_expires_at DATETIME;
ALTER TABLE sessions ADD COLUMN idle_ttl_secs BIGINT NOT NULL DEFAULT 0;
ALTER TABLE sessions ADD COLUMN last_active_at DATETIME;
ALTER TABLE sessions ADD COLUMN session_kind TEXT NOT NULL DEFAULT '';
ALTER TABLE device_pairings ADD COLUMN parent_hard_expires_at DATETIME;
ALTER TABLE agents ADD COLUMN expires_at DATETIME;
ALTER TABLE agents ADD COLUMN token_revision BIGINT NOT NULL DEFAULT 0;
`

const sessionCeilingPostgres = `
ALTER TABLE sessions ADD COLUMN hard_expires_at TIMESTAMPTZ;
ALTER TABLE sessions ADD COLUMN idle_ttl_secs BIGINT NOT NULL DEFAULT 0;
ALTER TABLE sessions ADD COLUMN last_active_at TIMESTAMPTZ;
ALTER TABLE sessions ADD COLUMN session_kind VARCHAR(16) NOT NULL DEFAULT '';
ALTER TABLE device_pairings ADD COLUMN parent_hard_expires_at TIMESTAMPTZ;
ALTER TABLE agents ADD COLUMN expires_at TIMESTAMPTZ;
ALTER TABLE agents ADD COLUMN token_revision BIGINT NOT NULL DEFAULT 0;
UPDATE agents
SET expires_at = CASE
    WHEN created_at + INTERVAL '90 days' > NOW() THEN created_at + INTERVAL '90 days'
    ELSE NOW() + INTERVAL '90 days'
END
WHERE token_state = 'active' AND expires_at IS NULL;
UPDATE sessions
SET last_active_at = NOW()
WHERE hard_expires_at IS NULL
  AND last_active_at IS NULL
  AND EXISTS (SELECT 1 FROM server_settings WHERE key = 'tenancy.mode' AND value = 'multi');
DELETE FROM device_pairings
WHERE status = 'pending'
  AND parent_hard_expires_at IS NULL
  AND EXISTS (SELECT 1 FROM server_settings WHERE key = 'tenancy.mode' AND value = 'multi');
`

// backfillSessionCeilingSQLite populates agents.expires_at (and, in multi-tenant databases,
// records migration time in sessions.last_active_at for pre-migration rows without shortening
// native sessions' expires_at) on SQLite using Go's time codec so historical SQLite timestamp
// formats decode reliably. PostgreSQL runs its UPDATE statements inside sessionCeilingPostgres.
func backfillSessionCeilingSQLite(ctx context.Context, tx *sql.Tx, driver string) error {
	if driver != "sqlite" {
		return nil
	}
	now := time.Now().UTC()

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

	for _, r := range list {
		exp := r.createdAt.UTC().Add(agentBackfillTTL)
		if !exp.After(now) {
			exp = now.Add(agentBackfillTTL)
		}
		if _, err := tx.ExecContext(ctx, `UPDATE agents SET expires_at = ? WHERE id = ?`, exp, r.id); err != nil {
			return err
		}
	}

	var mode string
	err = tx.QueryRowContext(ctx, `SELECT value FROM server_settings WHERE key = 'tenancy.mode'`).Scan(&mode)
	if err != nil && err != sql.ErrNoRows {
		return err
	}
	if mode != "multi" {
		return nil
	}

	if _, err := tx.ExecContext(ctx, `UPDATE sessions SET last_active_at = ? WHERE hard_expires_at IS NULL AND last_active_at IS NULL`, now); err != nil {
		return err
	}
	if _, err := tx.ExecContext(ctx, `DELETE FROM device_pairings WHERE status = 'pending' AND parent_hard_expires_at IS NULL`); err != nil {
		return err
	}
	return nil
}
