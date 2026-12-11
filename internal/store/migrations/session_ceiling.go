package migrations

import (
	"context"
	"database/sql"
	"time"
)

const (
	agentBackfillTTL           = 90 * 24 * time.Hour
	legacyHostedSessionIdleTTL = 8 * time.Hour
	legacyHostedSessionHardTTL = 24 * time.Hour
)

// Migration 76 adds sliding idle + hard absolute expiry metadata to sessions, and
// absolute expiry to agents (backfilling existing active tokens so none become silently
// invalid on upgrade: created_at + 90 d if still in the future, else now + 90 d).
// In multi-tenant databases (tenancy.mode = 'multi'), pre-migration sessions are also
// clamped to persisted 8 h idle / 24 h hard deadlines using migration time as the initial
// activity baseline so untouched sessions and open WebSockets obey the hosted ceilings.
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
UPDATE sessions
SET hard_expires_at = LEAST(expires_at, NOW() + INTERVAL '24 hours'),
    expires_at = LEAST(expires_at, NOW() + INTERVAL '8 hours'),
    idle_ttl_secs = 28800,
    last_active_at = NOW()
WHERE hard_expires_at IS NULL
  AND EXISTS (SELECT 1 FROM server_settings WHERE key = 'tenancy.mode' AND value = 'multi');
`

// backfillSessionCeilingSQLite populates agents.expires_at (and, in multi-tenant databases,
// clamps pre-migration sessions to 8 h idle / 24 h hard deadlines) on SQLite using Go's
// time codec so historical SQLite timestamp formats decode reliably. PostgreSQL runs its
// UPDATE statements inside sessionCeilingPostgres.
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

	srows, err := tx.QueryContext(ctx, `SELECT token_hash, expires_at FROM sessions WHERE hard_expires_at IS NULL`)
	if err != nil {
		return err
	}
	type sessRow struct {
		tokenHash string
		expiresAt time.Time
	}
	var sessions []sessRow
	for srows.Next() {
		var r sessRow
		if err := srows.Scan(&r.tokenHash, &r.expiresAt); err != nil {
			_ = srows.Close()
			return err
		}
		sessions = append(sessions, r)
	}
	if err := srows.Err(); err != nil {
		_ = srows.Close()
		return err
	}
	_ = srows.Close()

	hardCap := now.Add(legacyHostedSessionHardTTL)
	idleCap := now.Add(legacyHostedSessionIdleTTL)
	idleSecs := int64(legacyHostedSessionIdleTTL / time.Second)
	for _, r := range sessions {
		cur := r.expiresAt.UTC()
		hard := hardCap
		if cur.Before(hard) {
			hard = cur
		}
		idleExp := idleCap
		if cur.Before(idleExp) {
			idleExp = cur
		}
		if _, err := tx.ExecContext(ctx, `UPDATE sessions SET hard_expires_at = ?, expires_at = ?, idle_ttl_secs = ?, last_active_at = ? WHERE token_hash = ?`, hard, idleExp, idleSecs, now, r.tokenHash); err != nil {
			return err
		}
	}
	return nil
}
