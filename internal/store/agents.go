package store

import (
	"context"
	"database/sql"
	"fmt"
	"time"
)

type agentStore struct {
	store *SQLStore
}

const agentColumns = "id, user_id, username, display_name, owner_user_id, token_hash, token_state, token_revision, last_used_at, expires_at, created_by, created_at"

func scanAgent(row interface{ Scan(...any) error }) (*Agent, error) {
	var a Agent
	var lastUsed, expiresAt sql.NullTime
	err := row.Scan(&a.ID, &a.UserID, &a.Username, &a.DisplayName, &a.OwnerUserID, &a.TokenHash, &a.TokenState, &a.TokenRevision, &lastUsed, &expiresAt, &a.CreatedBy, &a.CreatedAt)
	if err != nil {
		return nil, err
	}
	if lastUsed.Valid {
		t := lastUsed.Time.UTC()
		a.LastUsedAt = &t
	}
	if expiresAt.Valid {
		t := expiresAt.Time.UTC()
		a.ExpiresAt = &t
	}
	return &a, nil
}

func validAgentToken(tokenHash, state string) error {
	switch {
	case state == AgentTokenActive && tokenHash != "":
	case (state == AgentTokenRevoked || state == AgentTokenExpired) && tokenHash == "":
	default:
		return fmt.Errorf("agent token state %q with token hash length %d", state, len(tokenHash))
	}
	return nil
}

func (s *agentStore) CreateAgent(ctx context.Context, a *Agent) error {
	if err := validAgentToken(a.TokenHash, a.TokenState); err != nil {
		return err
	}
	if a.CreatedAt.IsZero() {
		a.CreatedAt = time.Now().UTC()
	}
	var lastUsed, expiresAt any
	if a.LastUsedAt != nil {
		lastUsed = a.LastUsedAt.UTC()
	}
	if a.ExpiresAt != nil && a.TokenState == AgentTokenActive {
		expiresAt = a.ExpiresAt.UTC()
	}
	q := s.store.rebind(`INSERT INTO agents (` + agentColumns + `) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`)
	_, err := s.store.db.ExecContext(ctx, q, a.ID, a.UserID, a.Username, a.DisplayName, a.OwnerUserID, a.TokenHash, a.TokenState, a.TokenRevision, lastUsed, expiresAt, a.CreatedBy, a.CreatedAt)
	return uniqueError(err)
}

func (s *agentStore) GetAgent(ctx context.Context, id string) (*Agent, error) {
	a, err := scanAgent(s.store.db.QueryRowContext(ctx, s.store.rebind(`SELECT `+agentColumns+` FROM agents WHERE id = ?`), id))
	if errorsIs(err, sql.ErrNoRows) {
		return nil, ErrNotFound
	}
	if err != nil {
		return nil, err
	}
	return a, nil
}

func (s *agentStore) GetAgentByUserID(ctx context.Context, userID string) (*Agent, error) {
	if userID == "" {
		return nil, ErrNotFound
	}
	a, err := scanAgent(s.store.db.QueryRowContext(ctx, s.store.rebind(`SELECT `+agentColumns+` FROM agents WHERE user_id = ?`), userID))
	if errorsIs(err, sql.ErrNoRows) {
		return nil, ErrNotFound
	}
	if err != nil {
		return nil, err
	}
	return a, nil
}

func (s *agentStore) GetAgentByTokenHash(ctx context.Context, tokenHash string) (*Agent, error) {
	if tokenHash == "" {
		return nil, ErrNotFound
	}
	q := s.store.rebind(`SELECT ` + agentColumns + ` FROM agents WHERE token_hash = ? AND token_state = ?`)
	a, err := scanAgent(s.store.db.QueryRowContext(ctx, q, tokenHash, AgentTokenActive))
	if errorsIs(err, sql.ErrNoRows) {
		return nil, ErrNotFound
	}
	if err != nil {
		return nil, err
	}
	return a, nil
}

func (s *agentStore) ListAgents(ctx context.Context) ([]*Agent, error) {
	rows, err := s.store.db.QueryContext(ctx, `SELECT `+agentColumns+` FROM agents ORDER BY created_at, id`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []*Agent
	for rows.Next() {
		a, err := scanAgent(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, a)
	}
	return out, rows.Err()
}

func (s *agentStore) ListAgentsByOwner(ctx context.Context, ownerUserID string) ([]*Agent, error) {
	rows, err := s.store.db.QueryContext(ctx, s.store.rebind(`SELECT `+agentColumns+` FROM agents WHERE owner_user_id = ? ORDER BY created_at, id`), ownerUserID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []*Agent
	for rows.Next() {
		a, err := scanAgent(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, a)
	}
	return out, rows.Err()
}

func (s *agentStore) SetAgentToken(ctx context.Context, id string, from AgentTokenExpect, newTokenHash, state string, expiresAt *time.Time, invalidateDevices bool) error {
	if err := validAgentToken(newTokenHash, state); err != nil {
		return err
	}
	now := s.store.now()
	apply := func(q interface {
		ExecContext(context.Context, string, ...any) (sql.Result, error)
	}) error {
		if state == AgentTokenActive {
			var exp any
			if expiresAt != nil {
				exp = expiresAt.UTC()
			}
			stmt := s.store.rebind(`UPDATE agents SET token_hash = ?, token_state = ?, token_revision = token_revision + 1, expires_at = ?, last_used_at = ? WHERE id = ? AND token_hash = ? AND token_state = ? AND token_revision = ?`)
			res, err := q.ExecContext(ctx, stmt, newTokenHash, state, exp, now, id, from.TokenHash, from.State, from.Revision)
			return oneRow(uniqueResult(res, err))
		}
		stmt := s.store.rebind(`UPDATE agents SET token_hash = ?, token_state = ?, token_revision = token_revision + 1, expires_at = NULL WHERE id = ? AND token_hash = ? AND token_state = ? AND token_revision = ?`)
		res, err := q.ExecContext(ctx, stmt, newTokenHash, state, id, from.TokenHash, from.State, from.Revision)
		return oneRow(uniqueResult(res, err))
	}
	if !invalidateDevices {
		return apply(s.store.db)
	}
	tx, err := s.store.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback() }()
	if err := apply(tx); err != nil {
		return err
	}
	var botUserID string
	if err := tx.QueryRowContext(ctx, s.store.rebind(`SELECT user_id FROM agents WHERE id = ?`), id).Scan(&botUserID); err != nil {
		return err
	}
	if _, err := tx.ExecContext(ctx, s.store.rebind(`DELETE FROM e2ee_devices WHERE user_id = ?`), botUserID); err != nil {
		return err
	}
	// Clear the owner-vouched bot device list and advance its epoch atomically (seeding epoch 1
	// when no row exists yet and the owner holds a master key) so any concurrent pre-renewal
	// PutBotDevices compare-and-swap fails with ErrE2EEVersion while post-renewal owner
	// re-vouching advances cleanly from the bumped floor. A list already at the BIGINT limit
	// keeps that epoch as its floor instead of overflowing.
	upsertRes, err := tx.ExecContext(ctx, s.store.rebind(`
		INSERT INTO e2ee_bot_devices (bot_user_id, tenant_id, owner_user_id, owner_version, epoch, devices, signature, updated_at)
		SELECT a.user_id, COALESCE(NULLIF(u.org_id, ''), ?), a.owner_user_id, m.version, 1, '[]', '', ?
		FROM agents a
		JOIN users u ON u.id = a.owner_user_id
		JOIN e2ee_master_keys m ON m.user_id = a.owner_user_id AND m.tenant_id = COALESCE(NULLIF(u.org_id, ''), ?)
		WHERE a.id = ?
		ON CONFLICT (bot_user_id) DO UPDATE SET
			epoch = CASE WHEN e2ee_bot_devices.epoch < `+maxEpochSQL+` THEN e2ee_bot_devices.epoch + 1 ELSE e2ee_bot_devices.epoch END,
			devices = '[]',
			signature = '',
			updated_at = excluded.updated_at`),
		DefaultTenantID, now.Unix(), DefaultTenantID, id)
	if err != nil {
		return err
	}
	if n, _ := upsertRes.RowsAffected(); n == 0 {
		if _, err := tx.ExecContext(ctx, s.store.rebind(`UPDATE e2ee_bot_devices SET epoch = `+advanceEpochSQL+`, devices = '[]', signature = '', updated_at = ? WHERE bot_user_id = ?`), now.Unix(), botUserID); err != nil {
			return err
		}
	}
	return tx.Commit()
}

// maxEpochSQL is the largest BIGINT, and advanceEpochSQL raises an epoch column by one without
// passing it: at the limit the epoch stays, so it never overflows (an error on PostgreSQL, a
// silent REAL on SQLite) or goes back.
const (
	maxEpochSQL     = "9223372036854775807"
	advanceEpochSQL = "CASE WHEN epoch < " + maxEpochSQL + " THEN epoch + 1 ELSE epoch END"
)

func (s *agentStore) TouchAgentLastUsed(ctx context.Context, id string, at time.Time) error {
	q := s.store.rebind(`UPDATE agents SET last_used_at = ? WHERE id = ?`)
	_, err := s.store.db.ExecContext(ctx, q, at.UTC(), id)
	return err
}

func uniqueResult(res sql.Result, err error) (sql.Result, error) { return res, uniqueError(err) }

func (s *agentStore) DeleteAgent(ctx context.Context, id string) error {
	tx, err := s.store.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback() }()
	// Ordinary removal keeps the bot account and its posted history. Retain the exact
	// owner association before the registry row goes, including an offboarded owner's
	// durable subject mapping. Org-less single-mode owners create no erasure state.
	if _, err := tx.ExecContext(ctx, s.store.rebind(`INSERT INTO user_erasure_actors (owner_user_id, tenant_id, user_id)
        SELECT a.owner_user_id, COALESCE(NULLIF(u.org_id, ''), p.org_id), a.user_id
        FROM agents a LEFT JOIN users u ON u.id = a.owner_user_id
        LEFT JOIN user_subjects p ON p.user_id = a.owner_user_id
        WHERE a.id = ? AND COALESCE(NULLIF(u.org_id, ''), p.org_id, '') <> ''
        ON CONFLICT DO NOTHING`), id); err != nil {
		return err
	}
	res, err := tx.ExecContext(ctx, s.store.rebind(`DELETE FROM agents WHERE id = ?`), id)
	if err := oneRow(res, err); err != nil {
		return err
	}
	return tx.Commit()
}
