package store

import (
	"context"
	"database/sql"
	"errors"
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
	owner, err := s.agentOwner(ctx, a.OwnerUserID)
	if err != nil {
		return err
	}
	tx, err := s.store.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback() }()
	signedIn, err := s.tokenSignIn(ctx, tx, a.OwnerUserID, owner, AgentIssuer{UserID: a.CreatedBy, SessionHash: a.SessionHash, SignedInAt: a.SignedInAt})
	if err != nil {
		return err
	}
	q := s.store.rebind(`INSERT INTO agents (` + agentColumns + `, token_signed_in_at) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`)
	if _, err := tx.ExecContext(ctx, q, a.ID, a.UserID, a.Username, a.DisplayName, a.OwnerUserID, a.TokenHash, a.TokenState, a.TokenRevision, lastUsed, expiresAt, a.CreatedBy, a.CreatedAt, signedIn); err != nil {
		return uniqueError(err)
	}
	return tx.Commit()
}

// ssoIdentity is a KyIdentity sign-in; the zero value is an owner without one.
type ssoIdentity struct{ subject, orgID string }

// agentOwner reads the KyIdentity sign-in of an agent's owner. It never changes, so it is read
// before the transaction, which on SQLite must begin with a write.
func (s *agentStore) agentOwner(ctx context.Context, userID string) (ssoIdentity, error) {
	var owner ssoIdentity
	err := s.store.db.QueryRowContext(ctx, s.store.rebind(`SELECT sso_subject, org_id FROM users WHERE sso_provider = 'kyidentity' AND id = ?`), userID).Scan(&owner.subject, &owner.orgID)
	if errorsIs(err, sql.ErrNoRows) {
		return ssoIdentity{}, nil
	}
	return owner, err
}

// tokenSignIn returns the sign-in time a new token is recorded with. An owner whose sign-in is no
// newer than their last sign-out everywhere is refused, and so is one whose session is gone or
// has expired: the change that took their access (revokeOwnerAgents) or a logout deletes it. Anyone else did not sign out: their token is
// recorded as of that sign-out, so another one in the same second ends it, and so does the same one
// delivered again. It holds the identity row, if there is one, and then the owner's row through the commit, as
// EndOwnerAgentTokens and every caller of revokeOwnerAgents do: either those find the new token, or
// this finds what they recorded and deleted.
func (s *agentStore) tokenSignIn(ctx context.Context, tx *sql.Tx, ownerID string, owner ssoIdentity, by AgentIssuer) (int64, error) {
	byOwner := by.UserID == ownerID
	var ended int64
	if owner.subject != "" {
		if err := lockSSOIdentity(ctx, s.store, tx, owner.subject, owner.orgID); err != nil {
			return 0, err
		}
		if err := tx.QueryRowContext(ctx, s.store.rebind(`SELECT agents_ended_before FROM sso_identities WHERE subject = ? AND org_id = ?`), owner.subject, owner.orgID).Scan(&ended); err != nil {
			return 0, err
		}
	}
	if _, err := tx.ExecContext(ctx, s.store.rebind(`UPDATE users SET id = id WHERE id = ?`), ownerID); err != nil {
		return 0, err
	}
	if byOwner {
		var expires time.Time
		var hard sql.NullTime
		err := tx.QueryRowContext(ctx, s.store.rebind(`SELECT expires_at, hard_expires_at FROM sessions WHERE token_hash = ? AND user_id = ?`), by.SessionHash, by.UserID).Scan(&expires, &hard)
		if errorsIs(err, sql.ErrNoRows) {
			return 0, ErrAgentTokenEnded
		}
		if err != nil {
			return 0, err
		}
		// Compared here: SQLite compares stored times as text, whatever their zone.
		if now := s.store.now(); !now.Before(expires) || hard.Valid && !now.Before(hard.Time) {
			return 0, ErrAgentTokenEnded
		}
	}
	switch {
	case ended == 0 || by.SignedInAt > ended:
		return by.SignedInAt, nil
	case byOwner:
		return 0, ErrAgentTokenEnded
	}
	return ended, nil
}

func (s *agentStore) EndOwnerAgentTokens(ctx context.Context, subject, orgID string, before int64, invalidateDevices bool) (string, []*Agent, error) {
	tx, err := s.store.db.BeginTx(ctx, nil)
	if err != nil {
		return "", nil, err
	}
	defer func() { _ = tx.Rollback() }()
	if err := lockSSOIdentity(ctx, s.store, tx, subject, orgID); err != nil {
		return "", nil, err
	}
	ownerID, err := ssoLogoutAccount(ctx, s.store, tx, subject, orgID)
	if err != nil {
		return "", nil, err
	}
	if _, err := tx.ExecContext(ctx, s.store.rebind(`UPDATE sso_identities SET agents_ended_before = ? WHERE subject = ? AND org_id = ? AND agents_ended_before < ?`), before, subject, orgID, before); err != nil {
		return "", nil, err
	}
	if ownerID == "" {
		return "", nil, tx.Commit()
	}
	ended, err := s.endTokensTx(ctx, tx, ownerID, before, invalidateDevices)
	if err != nil {
		return "", nil, err
	}
	return ownerID, ended, tx.Commit()
}

// endTokensTx ends the active tokens of ownerID's bots that were issued with a sign-in up to before.
func (s *agentStore) endTokensTx(ctx context.Context, tx *sql.Tx, ownerID string, before int64, invalidateDevices bool) ([]*Agent, error) {
	rows, err := tx.QueryContext(ctx, s.store.rebind(`SELECT `+agentColumns+` FROM agents WHERE owner_user_id = ? AND token_state = ? AND token_signed_in_at <= ? ORDER BY id`), ownerID, AgentTokenActive, before)
	if err != nil {
		return nil, err
	}
	var ended []*Agent
	for rows.Next() {
		a, err := scanAgent(rows)
		if err != nil {
			rows.Close()
			return nil, err
		}
		ended = append(ended, a)
	}
	if err := errors.Join(rows.Err(), rows.Close()); err != nil {
		return nil, err
	}
	for _, a := range ended {
		// A token changed meanwhile fails the whole step, which is then sent again.
		from := AgentTokenExpect{TokenHash: a.TokenHash, State: a.TokenState, Revision: a.TokenRevision}
		if err := s.setTokenTx(ctx, tx, a.ID, from, "", AgentTokenRevoked, nil, s.store.now(), 0, invalidateDevices); err != nil {
			return nil, fmt.Errorf("end the token of agent %s: %v", a.ID, err)
		}
		if _, err := tx.ExecContext(ctx, s.store.rebind(`DELETE FROM e2ee_devices WHERE user_id = ?`), a.UserID); err != nil {
			return nil, err
		}
	}
	return ended, nil
}

// revokeOwnerAgents ends every bot token of a person whose access an administrator or the directory
// takes away, in the transaction that takes it: a directory event is spent then, and an owner who
// stays active is not found by ExpireIdleAgents. A token still being issued from one of the person's
// sessions is refused (tokenSignIn). For that the caller holds the user's row, for a KyIdentity
// account after its sign-in (lockSSOIdentity), and deletes the sessions in the same transaction.
// UpdateProfileRevokingGrants and DeleteUser lock the user's row alone: they never get a KyIdentity
// account, only SCIM's own (scim's ownedUser) or a bot's.
func revokeOwnerAgents(ctx context.Context, st *SQLStore, tx *sql.Tx, ownerID string) error {
	return revokeOwnerAgentsBefore(ctx, st, tx, ownerID, allSignIns)
}

// revokeOwnerAgentsBefore is revokeOwnerAgents for the tokens issued with a sign-in up to before.
func revokeOwnerAgentsBefore(ctx context.Context, st *SQLStore, tx *sql.Tx, ownerID string, before int64) error {
	var orgID string
	err := tx.QueryRowContext(ctx, st.rebind(`SELECT org_id FROM users WHERE id = ?`), ownerID).Scan(&orgID)
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		return err
	}
	// Only hosted accounts carry an org (invalidateDevices is for hosted servers).
	ended, err := (&agentStore{store: st}).endTokensTx(ctx, tx, ownerID, before, orgID != "")
	if err != nil {
		return err
	}
	for _, a := range ended {
		if _, err := tx.ExecContext(ctx, st.rebind(`INSERT INTO audit_records (user_id, action, resource, details, ip_address, created_at) VALUES ('', 'agent.owner_inactive', ?, ?, '', ?)`), a.ID, fmt.Sprintf("outcome=%q owner=%q", "revoked", ownerID), time.Now().UTC()); err != nil {
			return err
		}
	}
	return nil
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

func (s *agentStore) SetAgentToken(ctx context.Context, id string, from AgentTokenExpect, newTokenHash, state string, expiresAt *time.Time, invalidateDevices bool, by AgentIssuer) error {
	if err := validAgentToken(newTokenHash, state); err != nil {
		return err
	}
	now := s.store.now()
	var ownerID string
	var owner ssoIdentity
	if state == AgentTokenActive {
		err := s.store.db.QueryRowContext(ctx, s.store.rebind(`SELECT owner_user_id FROM agents WHERE id = ?`), id).Scan(&ownerID)
		if errorsIs(err, sql.ErrNoRows) {
			return ErrNotFound
		}
		if err != nil {
			return err
		}
		if owner, err = s.agentOwner(ctx, ownerID); err != nil {
			return err
		}
	}
	tx, err := s.store.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback() }()
	var signedIn int64
	if state == AgentTokenActive {
		if signedIn, err = s.tokenSignIn(ctx, tx, ownerID, owner, by); err != nil {
			return err
		}
	}
	if err := s.setTokenTx(ctx, tx, id, from, newTokenHash, state, expiresAt, now, signedIn, invalidateDevices); err != nil {
		return err
	}
	return tx.Commit()
}

func (s *agentStore) setTokenTx(ctx context.Context, tx *sql.Tx, id string, from AgentTokenExpect, newTokenHash, state string, expiresAt *time.Time, now time.Time, signedIn int64, invalidateDevices bool) error {
	set, args := `expires_at = NULL`, []any{newTokenHash, state}
	if state == AgentTokenActive {
		var exp any
		if expiresAt != nil {
			exp = expiresAt.UTC()
		}
		set, args = `expires_at = ?, last_used_at = ?, token_signed_in_at = ?`, append(args, exp, now, signedIn)
	}
	res, err := tx.ExecContext(ctx, s.store.rebind(`UPDATE agents SET token_hash = ?, token_state = ?, token_revision = token_revision + 1, `+set+` WHERE id = ? AND token_hash = ? AND token_state = ? AND token_revision = ?`),
		append(args, id, from.TokenHash, from.State, from.Revision)...)
	if err := oneRow(uniqueResult(res, err)); err != nil || !invalidateDevices {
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
	return nil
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
