package store

import (
	"context"
	"crypto/subtle"
	"database/sql"
	"errors"

	"github.com/google/uuid"
)

// Native push transports and the one capability a ringing client registers.
const (
	NativeTransportFCM         = "fcm"
	NativeTransportUnifiedPush = "unifiedpush"
	NativeCapabilityRing       = "ring.v1"
)

const (
	nativeTokenSealLabel = "kymessages/native_push_targets.token/v1"
	nativeAuthSealLabel  = "kymessages/native_push_targets.auth/v1"
)

// nativeAAD binds a sealed value to its table, column and row id.
func nativeAAD(column, id string) []byte {
	return []byte("native_push_targets\x00" + column + "\x00" + id)
}

// NativePushTarget is the one FCM or UnifiedPush target of a session. Token and Auth are
// plaintext here and sealed at rest; P256DH is a public key.
type NativePushTarget struct {
	ID           string
	TenantID     string // the user's own org (principal_tenant_id)
	UserID       string
	SessionHash  string
	Transport    string
	Token        string
	P256DH       string
	Auth         string
	Capabilities string
	Generation   int64
	CreatedAt    int64
	UpdatedAt    int64
	LastOKAt     int64
}

// UpsertNativePushTarget stores the session's target. Re-registering identical transport,
// token and keys only refreshes updated_at and last_ok_at, so a sender's (id, generation)
// fence stays valid; any change replaces the values and bumps generation. Beyond maxPerUser
// targets the user's oldest last_ok_at go. It locks the user then the session, like
// UpsertPushSubscription, so a session revoked first gets ErrNotFound and one revoked after
// cascades the row away. Without a sealing key it fails and writes nothing.
func (c *chatStore) UpsertNativePushTarget(ctx context.Context, t *NativePushTarget, maxPerUser int) (*NativePushTarget, error) {
	if t == nil || t.SessionHash == "" || t.UserID == "" || t.Token == "" || t.Capabilities == "" ||
		(t.Transport != NativeTransportFCM && t.Transport != NativeTransportUnifiedPush) ||
		(t.Transport == NativeTransportUnifiedPush) != (t.P256DH != "" && t.Auth != "") {
		return nil, ErrInvalidInput
	}
	st := c.store
	tx, err := st.db.BeginTx(ctx, nil)
	if err != nil {
		return nil, err
	}
	defer func() { _ = tx.Rollback() }()

	if err := oneRow(tx.ExecContext(ctx, st.rebind(`UPDATE users SET id = id WHERE id = ? AND status = 'active'`), t.UserID)); err != nil {
		return nil, err
	}
	if err := oneRow(tx.ExecContext(ctx, st.rebind(`UPDATE sessions SET token_hash = token_hash WHERE token_hash = ? AND user_id = ?`), t.SessionHash, t.UserID)); err != nil {
		return nil, err
	}

	out := *t
	out.TenantID = normalizeTenant(t.TenantID)
	now := nowMilli()
	out.UpdatedAt, out.LastOKAt = now, now
	var oldTransport, oldToken, oldP256DH, oldAuth string
	err = tx.QueryRowContext(ctx, st.rebind(`
		SELECT id, transport, token_sealed, p256dh, auth_sealed, generation, created_at
		FROM native_push_targets WHERE session_token_hash = ?`), t.SessionHash).
		Scan(&out.ID, &oldTransport, &oldToken, &oldP256DH, &oldAuth, &out.Generation, &out.CreatedAt)
	found := err == nil
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		return nil, err
	}
	if found && oldTransport == out.Transport && st.sameNativeSecret("token_sealed", out.ID, oldToken, out.Token) &&
		oldP256DH == out.P256DH && st.sameNativeSecret("auth_sealed", out.ID, oldAuth, out.Auth) {
		if _, err := tx.ExecContext(ctx, st.rebind(`
			UPDATE native_push_targets SET capabilities = ?, updated_at = ?, last_ok_at = ? WHERE id = ?`),
			out.Capabilities, now, now, out.ID); err != nil {
			return nil, err
		}
	} else {
		if !found {
			out.ID = "np_" + uuid.Must(uuid.NewV7()).String()
			out.CreatedAt, out.Generation = now, 0
		}
		out.Generation++
		tokenSealed, err := sealValue(st.nativeToken, nativeAAD("token_sealed", out.ID), out.Token)
		if err != nil {
			return nil, err
		}
		authSealed := ""
		if out.Auth != "" {
			if authSealed, err = sealValue(st.nativeAuth, nativeAAD("auth_sealed", out.ID), out.Auth); err != nil {
				return nil, err
			}
		}
		q := `UPDATE native_push_targets SET transport = ?, token_sealed = ?, p256dh = ?, auth_sealed = ?,
			capabilities = ?, generation = ?, updated_at = ?, last_ok_at = ? WHERE id = ?`
		args := []any{out.Transport, tokenSealed, out.P256DH, authSealed, out.Capabilities, out.Generation, now, now, out.ID}
		if !found {
			q = `INSERT INTO native_push_targets (transport, token_sealed, p256dh, auth_sealed, capabilities,
				generation, updated_at, last_ok_at, id, principal_tenant_id, user_id, session_token_hash, created_at)
				VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`
			args = append(args, out.TenantID, out.UserID, out.SessionHash, out.CreatedAt)
		}
		if err := oneRow(tx.ExecContext(ctx, st.rebind(q), args...)); err != nil {
			return nil, err
		}
	}

	if maxPerUser > 0 {
		rows, err := tx.QueryContext(ctx, st.rebind(`
			SELECT session_token_hash FROM native_push_targets WHERE user_id = ? AND id <> ?
			ORDER BY last_ok_at DESC, id DESC`), out.UserID, out.ID)
		if err != nil {
			return nil, err
		}
		var stale []string
		for kept := 1; rows.Next(); kept++ {
			var session string
			if err := rows.Scan(&session); err != nil {
				_ = rows.Close()
				return nil, err
			}
			if kept >= maxPerUser {
				stale = append(stale, session)
			}
		}
		if err := errors.Join(rows.Err(), rows.Close()); err != nil {
			return nil, err
		}
		for _, session := range stale {
			if err := st.finalizeTargetRingsTx(ctx, tx, session, true); err != nil {
				return nil, err
			}
			if _, err := tx.ExecContext(ctx, st.rebind(`DELETE FROM native_push_targets WHERE session_token_hash = ?`), session); err != nil {
				return nil, err
			}
		}
	}
	if err := tx.Commit(); err != nil {
		return nil, err
	}
	return &out, nil
}

// sameNativeSecret reports whether stored opens to plain. A row that won't open counts as
// changed, so re-registering heals it.
func (s *SQLStore) sameNativeSecret(column, id, stored, plain string) bool {
	if stored == "" || plain == "" {
		return stored == plain
	}
	aead := s.nativeToken
	if column == "auth_sealed" {
		aead = s.nativeAuth
	}
	opened, err := openValue(aead, nativeAAD(column, id), stored)
	return err == nil && subtle.ConstantTimeCompare([]byte(opened), []byte(plain)) == 1
}

// GetNativePushTarget returns the session's target with its token and auth opened.
func (c *chatStore) GetNativePushTarget(ctx context.Context, sessionHash string) (*NativePushTarget, error) {
	st := c.store
	var t NativePushTarget
	var tokenSealed, authSealed string
	err := st.db.QueryRowContext(ctx, st.rebind(`
		SELECT id, principal_tenant_id, user_id, session_token_hash, transport, token_sealed, p256dh,
			auth_sealed, capabilities, generation, created_at, updated_at, last_ok_at
		FROM native_push_targets WHERE session_token_hash = ?`), sessionHash).Scan(
		&t.ID, &t.TenantID, &t.UserID, &t.SessionHash, &t.Transport, &tokenSealed, &t.P256DH,
		&authSealed, &t.Capabilities, &t.Generation, &t.CreatedAt, &t.UpdatedAt, &t.LastOKAt)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, ErrNotFound
	}
	if err != nil {
		return nil, err
	}
	if t.Token, err = openValue(st.nativeToken, nativeAAD("token_sealed", t.ID), tokenSealed); err != nil {
		return nil, err
	}
	if authSealed != "" {
		if t.Auth, err = openValue(st.nativeAuth, nativeAAD("auth_sealed", t.ID), authSealed); err != nil {
			return nil, err
		}
	}
	return &t, nil
}

// DeleteNativePushTarget removes the session's target; no row is not an error. Its ringing
// rings are cancelled first, their ends carrying a sealed delivery snapshot (§4.2).
func (c *chatStore) DeleteNativePushTarget(ctx context.Context, sessionHash string) error {
	tx, err := c.store.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback() }()
	if err := c.store.finalizeTargetRingsTx(ctx, tx, sessionHash, true); err != nil {
		return err
	}
	if _, err := tx.ExecContext(ctx, c.store.rebind(`DELETE FROM native_push_targets WHERE session_token_hash = ?`), sessionHash); err != nil {
		return err
	}
	return tx.Commit()
}
