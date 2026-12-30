package store

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"sort"
	"strings"
	"time"
)

type e2eeStore struct {
	store *SQLStore
}

// claimBudget bounds how long a claim keeps retrying while every remaining one-time key is
// locked by other in-flight claims (SKIP LOCKED on PostgreSQL). A round fails only then, and
// those claims finish within a statement, so a claim retries, with a short backoff, until it
// wins a key or none remain; the fallback key is handed out only when one-time keys are gone.
const claimBudget = 2 * time.Second

func (s *e2eeStore) UpsertDevice(ctx context.Context, d *E2EEDevice) error {
	now := time.Now().Unix()
	res, err := s.store.db.ExecContext(ctx, s.store.rebind(`
		INSERT INTO e2ee_devices (user_id, device_id, tenant_id, curve25519, ed25519, signature, xwing_key, created_at)
		VALUES (?, ?, ?, ?, ?, ?, ?, ?) ON CONFLICT (user_id, device_id) DO NOTHING`),
		d.UserID, d.DeviceID, d.TenantID, d.Curve25519, d.Ed25519, d.Signature, d.XWingKey, now)
	if err != nil {
		if errors.Is(uniqueError(err), ErrAlreadyExists) {
			return ErrE2EEKeyMismatch
		}
		return err
	}
	if n, _ := res.RowsAffected(); n == 1 {
		d.CreatedAt = time.Unix(now, 0).UTC()
		return nil
	}
	// A device's identity keys never change: a different upload is a different device.
	cur, err := s.GetDevice(ctx, d.UserID, d.DeviceID)
	if err != nil {
		return err
	}
	if cur.TenantID != d.TenantID || cur.Curve25519 != d.Curve25519 || cur.Ed25519 != d.Ed25519 || cur.Signature != d.Signature {
		return ErrE2EEKeyMismatch
	}
	// An X-Wing key (E7) is set once: a device from before E7 may add one, nobody may change it
	// (the UPDATE matches only an empty key, so two racing uploads cannot both win).
	if d.XWingKey != "" && d.XWingKey != cur.XWingKey {
		if err := oneRow(s.store.db.ExecContext(ctx, s.store.rebind(`UPDATE e2ee_devices SET xwing_key = ? WHERE user_id = ? AND device_id = ? AND xwing_key = ''`), d.XWingKey, d.UserID, d.DeviceID)); err != nil {
			if errors.Is(err, ErrNotFound) {
				return ErrE2EEKeyMismatch
			}
			return err
		}
	}
	d.CreatedAt = cur.CreatedAt
	return nil
}

func scanDevice(sc interface{ Scan(...any) error }) (*E2EEDevice, error) {
	var d E2EEDevice
	var created int64
	if err := sc.Scan(&d.UserID, &d.DeviceID, &d.TenantID, &d.Curve25519, &d.Ed25519, &d.Signature, &d.MasterSignature, &d.MasterVersion, &d.XWingKey, &created); err != nil {
		return nil, err
	}
	d.CreatedAt = time.Unix(created, 0).UTC()
	return &d, nil
}

const deviceColumns = `user_id, device_id, tenant_id, curve25519, ed25519, signature, master_signature, master_version, xwing_key, created_at`

func (s *e2eeStore) GetDevice(ctx context.Context, userID, deviceID string) (*E2EEDevice, error) {
	d, err := scanDevice(s.store.db.QueryRowContext(ctx, s.store.rebind(`SELECT `+deviceColumns+` FROM e2ee_devices WHERE user_id = ? AND device_id = ?`), userID, deviceID))
	if errors.Is(err, sql.ErrNoRows) {
		return nil, ErrNotFound
	}
	return d, err
}

func (s *e2eeStore) GetDevices(ctx context.Context, tenantID string, refs []E2EEDeviceRef) (map[E2EEDeviceRef]*E2EEDevice, error) {
	out := make(map[E2EEDeviceRef]*E2EEDevice, len(refs))
	if len(refs) == 0 {
		return out, nil
	}
	seen := make(map[E2EEDeviceRef]struct{}, len(refs))
	unique := make([]E2EEDeviceRef, 0, len(refs))
	for _, ref := range refs {
		if ref.UserID == "" || ref.DeviceID == "" {
			continue
		}
		if _, dup := seen[ref]; !dup {
			seen[ref] = struct{}{}
			unique = append(unique, ref)
		}
	}
	if len(unique) == 0 {
		return out, nil
	}
	const chunkSize = 400
	for start := 0; start < len(unique); start += chunkSize {
		chunk := unique[start:min(start+chunkSize, len(unique))]
		args := make([]any, 0, 1+2*len(chunk))
		args = append(args, tenantID)
		var b strings.Builder
		b.WriteString(`SELECT ` + deviceColumns + ` FROM e2ee_devices WHERE tenant_id = ? AND `)
		if len(chunk) == 1 {
			b.WriteString(`user_id = ? AND device_id = ?`)
			args = append(args, chunk[0].UserID, chunk[0].DeviceID)
		} else {
			if s.store.driver == "postgres" {
				b.WriteString(`(user_id, device_id) IN (`)
			} else {
				b.WriteString(`(user_id, device_id) IN (VALUES `)
			}
			for i, ref := range chunk {
				if i > 0 {
					b.WriteString(", ")
				}
				b.WriteString("(?, ?)")
				args = append(args, ref.UserID, ref.DeviceID)
			}
			b.WriteString(")")
		}
		rows, err := s.store.db.QueryContext(ctx, s.store.rebind(b.String()), args...)
		if err != nil {
			return nil, err
		}
		for rows.Next() {
			d, err := scanDevice(rows)
			if err != nil {
				_ = rows.Close()
				return nil, err
			}
			out[E2EEDeviceRef{UserID: d.UserID, DeviceID: d.DeviceID}] = d
		}
		if err := rows.Err(); err != nil {
			_ = rows.Close()
			return nil, err
		}
		_ = rows.Close()
	}
	return out, nil
}

func (s *e2eeStore) ListDevices(ctx context.Context, tenantID string, userIDs []string) ([]E2EEDevice, error) {
	if len(userIDs) == 0 {
		return nil, nil
	}
	args := []any{tenantID}
	for _, id := range userIDs {
		args = append(args, id)
	}
	rows, err := s.store.db.QueryContext(ctx, s.store.rebind(`SELECT `+deviceColumns+` FROM e2ee_devices WHERE tenant_id = ? AND user_id IN (?`+strings.Repeat(", ?", len(userIDs)-1)+`) ORDER BY user_id, device_id`), args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []E2EEDevice
	for rows.Next() {
		d, err := scanDevice(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, *d)
	}
	return out, rows.Err()
}

func (s *e2eeStore) DeleteDevice(ctx context.Context, userID, deviceID string) error {
	return oneRow(s.store.db.ExecContext(ctx, s.store.rebind(`DELETE FROM e2ee_devices WHERE user_id = ? AND device_id = ?`), userID, deviceID))
}

func (s *e2eeStore) AddOneTimeKeys(ctx context.Context, userID, deviceID string, keys []E2EEOneTimeKey, max int) error {
	tx, err := s.store.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback() }()
	// Uploads for one device take turns, so the cap count below sees the other's rows. SQLite
	// already serializes writers; PostgreSQL's READ COMMITTED would let two both pass.
	if s.store.driver == "postgres" {
		if _, err := tx.ExecContext(ctx, s.store.rebind(`SELECT 1 FROM e2ee_devices WHERE user_id = ? AND device_id = ? FOR UPDATE`), userID, deviceID); err != nil {
			return err
		}
	}
	for _, k := range keys {
		if k.Fallback {
			// One live fallback key per device: a new one retires the old, which stays as a
			// tombstone so a stale retry of an older upload cannot bring it back.
			var seen int
			if err := tx.QueryRowContext(ctx, s.store.rebind(`SELECT COUNT(*) FROM e2ee_one_time_keys WHERE user_id = ? AND device_id = ? AND fallback = 1 AND key_id = ?`), userID, deviceID, k.KeyID).Scan(&seen); err != nil {
				return err
			}
			if seen > 0 {
				continue
			}
			if _, err := tx.ExecContext(ctx, s.store.rebind(`UPDATE e2ee_one_time_keys SET claimed = 1 WHERE user_id = ? AND device_id = ? AND fallback = 1 AND claimed = 0`), userID, deviceID); err != nil {
				return err
			}
		}
		fallback := 0
		if k.Fallback {
			fallback = 1
		}
		// A key ID already uploaded keeps its first value, so a retried upload is harmless and
		// an upload cannot swap a key someone may already be using. Claimed keys stay as
		// tombstones, so a retry whose first response was lost cannot publish a spent key again.
		if _, err := tx.ExecContext(ctx, s.store.rebind(`INSERT INTO e2ee_one_time_keys (user_id, device_id, key_id, key_value, signature, fallback) VALUES (?, ?, ?, ?, ?, ?) ON CONFLICT (user_id, device_id, fallback, key_id) DO NOTHING`),
			userID, deviceID, k.KeyID, k.Key, k.Signature, fallback); err != nil {
			return err
		}
	}
	// The cap counts what is stored after the upload, so keys already present cost nothing.
	var n int
	if err := tx.QueryRowContext(ctx, s.store.rebind(`SELECT COUNT(*) FROM e2ee_one_time_keys WHERE user_id = ? AND device_id = ? AND fallback = 0 AND claimed = 0`), userID, deviceID).Scan(&n); err != nil {
		return err
	}
	if n > max {
		return ErrE2EETooManyKeys
	}
	return tx.Commit()
}

func (s *e2eeStore) CountOneTimeKeys(ctx context.Context, userID, deviceID string) (int, error) {
	var n int
	err := s.store.db.QueryRowContext(ctx, s.store.rebind(`SELECT COUNT(*) FROM e2ee_one_time_keys WHERE user_id = ? AND device_id = ? AND fallback = 0 AND claimed = 0`), userID, deviceID).Scan(&n)
	return n, err
}

func (s *e2eeStore) HasFallbackKey(ctx context.Context, userID, deviceID string) (bool, error) {
	var n int
	err := s.store.db.QueryRowContext(ctx, s.store.rebind(`SELECT COUNT(*) FROM e2ee_one_time_keys WHERE user_id = ? AND device_id = ? AND fallback = 1 AND claimed = 0`), userID, deviceID).Scan(&n)
	return n > 0, err
}

func (s *e2eeStore) ClaimOneTimeKey(ctx context.Context, userID, deviceID string) (*E2EEOneTimeKey, error) {
	// SQLite serializes writers; PostgreSQL must not send every claim at the same lowest key.
	lock := ""
	if s.store.driver == "postgres" {
		lock = " FOR UPDATE SKIP LOCKED"
	}
	claim := s.store.rebind(`
		UPDATE e2ee_one_time_keys SET claimed = 1
		WHERE user_id = ? AND device_id = ? AND fallback = 0 AND claimed = 0 AND key_id = (
			SELECT key_id FROM e2ee_one_time_keys WHERE user_id = ? AND device_id = ? AND fallback = 0 AND claimed = 0 ORDER BY key_id LIMIT 1` + lock + `)
		RETURNING key_id, key_value, signature`)
	deadline := time.Now().Add(claimBudget)
	for round := 0; ; round++ {
		var k E2EEOneTimeKey
		err := s.store.db.QueryRowContext(ctx, claim, userID, deviceID, userID, deviceID).Scan(&k.KeyID, &k.Key, &k.Signature)
		if err == nil {
			return &k, nil
		}
		if !errors.Is(err, sql.ErrNoRows) {
			return nil, err
		}
		n, err := s.CountOneTimeKeys(ctx, userID, deviceID)
		if err != nil {
			return nil, err
		}
		if n == 0 || time.Now().After(deadline) {
			break // none left (or still contended past the budget): the fallback key
		}
		select {
		case <-ctx.Done():
			return nil, ctx.Err()
		case <-time.After(time.Duration(min(round+1, 20)) * time.Millisecond):
		}
	}
	return s.FallbackKey(ctx, userID, deviceID)
}

func (s *e2eeStore) FallbackKey(ctx context.Context, userID, deviceID string) (*E2EEOneTimeKey, error) {
	k := E2EEOneTimeKey{Fallback: true}
	err := s.store.db.QueryRowContext(ctx, s.store.rebind(`SELECT key_id, key_value, signature FROM e2ee_one_time_keys WHERE user_id = ? AND device_id = ? AND fallback = 1 AND claimed = 0`), userID, deviceID).Scan(&k.KeyID, &k.Key, &k.Signature)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, ErrNotFound
	}
	if err != nil {
		return nil, err
	}
	return &k, nil
}

func (s *e2eeStore) SendToDevice(ctx context.Context, msgs []E2EEToDevice) error {
	return s.SendToDeviceCapped(ctx, msgs, 0, 0)
}

func (s *e2eeStore) SendToDeviceCapped(ctx context.Context, msgs []E2EEToDevice, maxCount int, maxBytes int64) error {
	if len(msgs) == 0 {
		return nil
	}
	tx, err := s.store.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback() }()
	if maxCount > 0 {
		if err := s.checkMailCapsTx(ctx, tx, msgs, maxCount, maxBytes); err != nil {
			return err
		}
	}
	now := time.Now().Unix()
	const insertChunk = 200
	for start := 0; start < len(msgs); start += insertChunk {
		chunk := msgs[start:min(start+insertChunk, len(msgs))]
		var b strings.Builder
		b.WriteString(`INSERT INTO e2ee_to_device (tenant_id, recipient_user, recipient_device, sender_user, sender_device, sender_curve25519, sender_ed25519, sender_signature, sender_master_signature, sender_xwing_key, type, content, created_at) VALUES `)
		args := make([]any, 0, len(chunk)*13)
		for i, m := range chunk {
			if i > 0 {
				b.WriteString(", ")
			}
			b.WriteString("(?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)")
			args = append(args, m.TenantID, m.RecipientUserID, m.RecipientDeviceID, m.SenderUserID, m.SenderDeviceID, m.SenderCurve25519, m.SenderEd25519, m.SenderSignature, m.SenderMasterSignature, m.SenderXWingKey, m.Type, m.Content, now)
		}
		if _, err := tx.ExecContext(ctx, s.store.rebind(b.String()), args...); err != nil {
			return err
		}
	}
	return tx.Commit()
}

// checkMailCapsTx locks each (sender, recipient device) the batch writes to, then counts what is
// already queued plus the batch in a single batched GROUP BY query. PostgreSQL acquires all
// advisory locks in a single sorted-order query; SQLite takes its single writer first, so a
// second sender cannot read the same headroom.
func (s *e2eeStore) checkMailCapsTx(ctx context.Context, tx *sql.Tx, msgs []E2EEToDevice, maxCount int, maxBytes int64) error {
	type box struct {
		n int
		b int64
	}
	adds := map[[3]string]*box{}
	for _, m := range msgs {
		k := [3]string{m.SenderUserID, m.RecipientUserID, m.RecipientDeviceID}
		if adds[k] == nil {
			adds[k] = &box{}
		}
		adds[k].n++
		adds[k].b += int64(len(m.Content))
	}
	keys := make([][3]string, 0, len(adds))
	for k, add := range adds {
		if add.n > maxCount || add.b > maxBytes {
			return ErrMailboxFull
		}
		keys = append(keys, k)
	}
	sort.Slice(keys, func(i, j int) bool { return strings.Join(keys[i][:], "\n") < strings.Join(keys[j][:], "\n") })
	if s.store.driver == "postgres" {
		if len(keys) == 1 {
			if _, err := tx.ExecContext(ctx, `SELECT pg_advisory_xact_lock(hashtext('kymessages:mail:' || current_schema()), hashtext($1))`, strings.Join(keys[0][:], "\n")); err != nil {
				return err
			}
		} else {
			// Acquire every advisory lock in deterministic sorted order in one round-trip.
			var lb strings.Builder
			lb.WriteString(`WITH ordered AS MATERIALIZED (SELECT k FROM (VALUES `)
			largs := make([]any, 0, len(keys))
			for i, k := range keys {
				if i > 0 {
					lb.WriteString(", ")
				}
				fmt.Fprintf(&lb, "($%d::text, %d)", i+1, i+1)
				largs = append(largs, strings.Join(k[:], "\n"))
			}
			lb.WriteString(`) AS v(k, ord) ORDER BY ord) SELECT pg_advisory_xact_lock(hashtext('kymessages:mail:' || current_schema()), hashtext(k)) FROM ordered`)
			if _, err := tx.ExecContext(ctx, lb.String(), largs...); err != nil {
				return err
			}
		}
	} else if _, err := tx.ExecContext(ctx, `UPDATE tenants SET id = id WHERE id = ?`, msgs[0].TenantID); err != nil {
		return err
	}
	// Collect unique (recipient_user, recipient_device) pairs and sender_user IDs so the
	// GROUP BY query scans idx_e2ee_to_device_recipient(recipient_user, recipient_device, id).
	recipSeen := make(map[[2]string]struct{}, len(keys))
	recips := make([][2]string, 0, len(keys))
	senderSeen := make(map[string]struct{}, 1)
	senders := make([]string, 0, 1)
	for _, k := range keys {
		rp := [2]string{k[1], k[2]}
		if _, dup := recipSeen[rp]; !dup {
			recipSeen[rp] = struct{}{}
			recips = append(recips, rp)
		}
		if _, dup := senderSeen[k[0]]; !dup {
			senderSeen[k[0]] = struct{}{}
			senders = append(senders, k[0])
		}
	}
	// Bytes, as the batch counts them: LENGTH would count characters.
	size := "LENGTH(CAST(content AS BLOB))"
	if s.store.driver == "postgres" {
		size = "OCTET_LENGTH(content)"
	}
	senderPlaceholders := strings.Repeat("?,", len(senders))
	senderPlaceholders = senderPlaceholders[:len(senderPlaceholders)-1]

	const recipChunk = 400
	for start := 0; start < len(recips); start += recipChunk {
		chunk := recips[start:min(start+recipChunk, len(recips))]
		args := make([]any, 0, 2*len(chunk)+len(senders))
		var qb strings.Builder
		qb.WriteString(`SELECT recipient_user, recipient_device, sender_user, COUNT(*), COALESCE(SUM(` + size + `), 0) FROM e2ee_to_device WHERE `)
		if len(chunk) == 1 {
			qb.WriteString(`recipient_user = ? AND recipient_device = ?`)
			args = append(args, chunk[0][0], chunk[0][1])
		} else {
			if s.store.driver == "postgres" {
				qb.WriteString(`(recipient_user, recipient_device) IN (`)
			} else {
				qb.WriteString(`(recipient_user, recipient_device) IN (VALUES `)
			}
			for i, rp := range chunk {
				if i > 0 {
					qb.WriteString(", ")
				}
				qb.WriteString("(?, ?)")
				args = append(args, rp[0], rp[1])
			}
			qb.WriteString(")")
		}
		if len(senders) == 1 {
			qb.WriteString(` AND sender_user = ?`)
			args = append(args, senders[0])
		} else {
			qb.WriteString(` AND sender_user IN (` + senderPlaceholders + `)`)
			for _, su := range senders {
				args = append(args, su)
			}
		}
		qb.WriteString(` GROUP BY recipient_user, recipient_device, sender_user`)

		rows, err := tx.QueryContext(ctx, s.store.rebind(qb.String()), args...)
		if err != nil {
			return err
		}
		for rows.Next() {
			var ru, rd, su string
			var n int
			var b int64
			if err := rows.Scan(&ru, &rd, &su, &n, &b); err != nil {
				_ = rows.Close()
				return err
			}
			add, ok := adds[[3]string{su, ru, rd}]
			if !ok {
				continue
			}
			if n+add.n > maxCount || b+add.b > maxBytes {
				_ = rows.Close()
				return ErrMailboxFull
			}
		}
		if err := rows.Err(); err != nil {
			_ = rows.Close()
			return err
		}
		_ = rows.Close()
	}
	return nil
}

func (s *e2eeStore) ToDevice(ctx context.Context, userID, deviceID string, after int64, limit int) ([]E2EEToDevice, error) {
	rows, err := s.store.db.QueryContext(ctx, s.store.rebind(`
		SELECT id, tenant_id, recipient_user, recipient_device, sender_user, sender_device, sender_curve25519, sender_ed25519, sender_signature, sender_master_signature, sender_xwing_key, type, content, created_at
		FROM e2ee_to_device WHERE recipient_user = ? AND recipient_device = ? AND id > ? ORDER BY id LIMIT ?`), userID, deviceID, after, limit)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []E2EEToDevice
	for rows.Next() {
		var m E2EEToDevice
		var created int64
		if err := rows.Scan(&m.ID, &m.TenantID, &m.RecipientUserID, &m.RecipientDeviceID, &m.SenderUserID, &m.SenderDeviceID, &m.SenderCurve25519, &m.SenderEd25519, &m.SenderSignature, &m.SenderMasterSignature, &m.SenderXWingKey, &m.Type, &m.Content, &created); err != nil {
			return nil, err
		}
		m.CreatedAt = time.Unix(created, 0).UTC()
		out = append(out, m)
	}
	return out, rows.Err()
}

func (s *e2eeStore) AckToDevice(ctx context.Context, userID, deviceID string, ids []int64) error {
	if len(ids) == 0 {
		return nil
	}
	args := []any{userID, deviceID}
	for _, id := range ids {
		args = append(args, id)
	}
	_, err := s.store.db.ExecContext(ctx, s.store.rebind(`DELETE FROM e2ee_to_device WHERE recipient_user = ? AND recipient_device = ? AND id IN (?`+strings.Repeat(", ?", len(ids)-1)+`)`), args...)
	return err
}

func (s *e2eeStore) PruneToDevice(ctx context.Context, before time.Time) error {
	_, err := s.store.db.ExecContext(ctx, s.store.rebind(`DELETE FROM e2ee_to_device WHERE created_at < ?`), before.Unix())
	return err
}
