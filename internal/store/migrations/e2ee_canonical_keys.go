package migrations

import (
	"context"
	"database/sql"
	"encoding/base64"
	"strconv"
)

// e2eeCanonicalKeysSchema does nothing itself; dropNonCanonicalE2EEKeys does the work.
const e2eeCanonicalKeysSchema = `SELECT 1`

// canonicalB64 reports whether v is the one unpadded standard base64 spelling of its bytes,
// the only form the key upload accepts. Empty means no key.
func canonicalB64(v string) bool {
	b, err := base64.RawStdEncoding.Strict().DecodeString(v)
	return err == nil && base64.RawStdEncoding.EncodeToString(b) == v
}

// dropNonCanonicalE2EEKeys removes public keys stored before uploads required canonical base64.
// Conforming clients only ever wrote canonical text, so such a row came from some other client.
// Rewriting it is not an option: the device's self-signature covers the text it sent, and the
// rewritten key could collide with another device's under the unique identity-key indexes. So a
// device with a non-canonical identity key goes with its one-time keys and inbound mail, as
// do one-time keys and mail carrying non-canonical keys. A client whose device row goes is told
// the device is unknown and must register again in canonical form.
func dropNonCanonicalE2EEKeys(ctx context.Context, tx *sql.Tx, driver string) error {
	ph := func(n int) string {
		if driver == "postgres" {
			return "$" + strconv.Itoa(n)
		}
		return "?"
	}
	type pair struct{ a, b string }
	var devices []pair
	if err := scanRows(ctx, tx, `SELECT user_id, device_id, curve25519, ed25519, xwing_key FROM e2ee_devices`, func(r *sql.Rows) error {
		var u, d, c, e, x string
		if err := r.Scan(&u, &d, &c, &e, &x); err != nil {
			return err
		}
		if !canonicalB64(c) || !canonicalB64(e) || (x != "" && !canonicalB64(x)) {
			devices = append(devices, pair{u, d})
		}
		return nil
	}); err != nil {
		return err
	}
	// Dependents first and by name, so the result does not hang on SQLite's foreign_keys pragma.
	for _, d := range devices {
		for _, q := range []string{
			`DELETE FROM e2ee_one_time_keys WHERE user_id = ` + ph(1) + ` AND device_id = ` + ph(2),
			`DELETE FROM e2ee_to_device WHERE recipient_user = ` + ph(1) + ` AND recipient_device = ` + ph(2),
			`DELETE FROM e2ee_devices WHERE user_id = ` + ph(1) + ` AND device_id = ` + ph(2),
		} {
			if _, err := tx.ExecContext(ctx, q, d.a, d.b); err != nil {
				return err
			}
		}
	}

	type otk struct {
		user, device, keyID string
		fallback            int
	}
	var keys []otk
	if err := scanRows(ctx, tx, `SELECT user_id, device_id, key_id, fallback, key_value FROM e2ee_one_time_keys`, func(r *sql.Rows) error {
		var k otk
		var v string
		if err := r.Scan(&k.user, &k.device, &k.keyID, &k.fallback, &v); err != nil {
			return err
		}
		if !canonicalB64(v) {
			keys = append(keys, k)
		}
		return nil
	}); err != nil {
		return err
	}
	for _, k := range keys {
		if _, err := tx.ExecContext(ctx, `DELETE FROM e2ee_one_time_keys WHERE user_id = `+ph(1)+` AND device_id = `+ph(2)+` AND key_id = `+ph(3)+` AND fallback = `+ph(4),
			k.user, k.device, k.keyID, k.fallback); err != nil {
			return err
		}
	}

	var mail []int64
	if err := scanRows(ctx, tx, `SELECT id, sender_curve25519, sender_ed25519, sender_xwing_key FROM e2ee_to_device`, func(r *sql.Rows) error {
		var id int64
		var c, e, x string
		if err := r.Scan(&id, &c, &e, &x); err != nil {
			return err
		}
		// Empty sender keys predate migration 54; clients already refuse those.
		if (c != "" && !canonicalB64(c)) || (e != "" && !canonicalB64(e)) || (x != "" && !canonicalB64(x)) {
			mail = append(mail, id)
		}
		return nil
	}); err != nil {
		return err
	}
	for _, id := range mail {
		if _, err := tx.ExecContext(ctx, `DELETE FROM e2ee_to_device WHERE id = `+ph(1), id); err != nil {
			return err
		}
	}
	return nil
}

func scanRows(ctx context.Context, tx *sql.Tx, query string, each func(*sql.Rows) error) error {
	rows, err := tx.QueryContext(ctx, query)
	if err != nil {
		return err
	}
	defer func() { _ = rows.Close() }()
	for rows.Next() {
		if err := each(rows); err != nil {
			return err
		}
	}
	return rows.Err()
}
