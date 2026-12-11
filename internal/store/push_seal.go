package store

import (
	"context"
	"crypto/aes"
	"crypto/cipher"
	"crypto/rand"
	"encoding/base64"
	"errors"
	"fmt"
	"strings"

	"github.com/Busnes-app/ky_server_base/internal/crypto"
)

// pushSealLabel derives the key sealing push_subscriptions.auth_secret from
// <DataDir>/encryption.key, apart from the TOTP and recovery-token keys.
const (
	pushSealLabel  = "kymessages/push_subscriptions.auth_secret/v1"
	pushSealPrefix = "v1:" // plaintext is base64url and never holds ':'
)

var errPushSealKey = errors.New("store: push subscription sealing key is not configured")

func newPushSealer(master []byte) (cipher.AEAD, error) {
	if len(master) != 32 {
		return nil, nil
	}
	block, err := aes.NewCipher(crypto.DeriveKey(master, pushSealLabel))
	if err != nil {
		return nil, err
	}
	return cipher.NewGCM(block)
}

// pushAAD binds the ciphertext to its table, column and row id.
func pushAAD(id string) []byte { return []byte("push_subscriptions\x00auth_secret\x00" + id) }

func (s *SQLStore) sealPushAuth(id, plain string) (string, error) {
	if s.pushAEAD == nil {
		return "", errPushSealKey
	}
	nonce := make([]byte, s.pushAEAD.NonceSize())
	if _, err := rand.Read(nonce); err != nil {
		return "", err
	}
	return pushSealPrefix + base64.RawURLEncoding.EncodeToString(s.pushAEAD.Seal(nonce, nonce, []byte(plain), pushAAD(id))), nil
}

func (s *SQLStore) openPushAuth(id, stored string) (string, error) {
	if !strings.HasPrefix(stored, pushSealPrefix) {
		return stored, nil // legacy row not yet upgraded
	}
	if s.pushAEAD == nil {
		return "", errPushSealKey
	}
	raw, err := base64.RawURLEncoding.DecodeString(strings.TrimPrefix(stored, pushSealPrefix))
	n := s.pushAEAD.NonceSize()
	if err != nil || len(raw) < n {
		return "", errors.New("store: push subscription secret is malformed")
	}
	plain, err := s.pushAEAD.Open(nil, raw[:n], raw[n:], pushAAD(id))
	if err != nil {
		return "", errors.New("store: push subscription secret does not open")
	}
	return string(plain), nil
}

// sealLegacyPushAuth seals every plaintext row. Each update only matches the exact
// plaintext it read, so a rerun or a concurrent replica never double-seals.
func (s *SQLStore) sealLegacyPushAuth(ctx context.Context) error {
	if s.pushAEAD == nil {
		return nil
	}
	rows, err := s.db.QueryContext(ctx, s.rebind(`SELECT id, auth_secret FROM push_subscriptions WHERE auth_secret NOT LIKE 'v1:%'`))
	if err != nil {
		return err
	}
	type row struct{ id, plain string }
	var todo []row
	for rows.Next() {
		var r row
		if err := rows.Scan(&r.id, &r.plain); err != nil {
			_ = rows.Close()
			return err
		}
		todo = append(todo, r)
	}
	if err := errors.Join(rows.Err(), rows.Close()); err != nil {
		return err
	}
	for _, r := range todo {
		sealed, err := s.sealPushAuth(r.id, r.plain)
		if err != nil {
			return err
		}
		if _, err := s.db.ExecContext(ctx, s.rebind(`UPDATE push_subscriptions SET auth_secret = ? WHERE id = ? AND auth_secret = ?`), sealed, r.id, r.plain); err != nil {
			return fmt.Errorf("seal push subscription %s: %w", r.id, err)
		}
	}
	return nil
}
