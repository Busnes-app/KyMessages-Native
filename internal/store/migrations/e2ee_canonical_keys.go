package migrations

import (
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"log"
	"strconv"
	"strings"

	"github.com/Busnes-app/ky_server_base/internal/e2eeid"
)

// e2eeCanonicalKeysSchema does nothing itself; dropNonCanonicalE2EEKeys does the work.
const e2eeCanonicalKeysSchema = `SELECT 1`

// canonical reports whether every value is the one unpadded standard base64 spelling of its
// bytes, the only form the E2EE routes accept.
func canonical(vs ...string) bool {
	for _, v := range vs {
		if _, err := e2eeid.DecodeB64(v); err != nil {
			return false
		}
	}
	return true
}

// canonicalOrEmpty is canonical for optional values, where "" means none.
func canonicalOrEmpty(vs ...string) bool {
	for _, v := range vs {
		if v != "" && !canonical(v) {
			return false
		}
	}
	return true
}

// dropNonCanonicalE2EEKeys removes E2EE rows stored before the routes required canonical base64.
// Conforming clients only ever wrote canonical text, so such a row came from some other client.
// Rewriting it is not an option: signatures cover the text that was sent, and a rewritten
// identity key could collide with another device's under the unique identity-key indexes. So:
//   - a master identity with any non-canonical field goes the way a reset clears it: its key
//     backup, pairings, the bot lists it vouched for and its devices' cross-signatures go too,
//     and the user sets up encryption again;
//   - a device with a non-canonical identity key, X-Wing key or self-signature goes with its
//     one-time keys and inbound mail, and the client registers again (strict clients could not
//     check its keys); a non-canonical cross-signature alone is cleared;
//   - a bot device list with non-canonical text is emptied and its epoch advanced, so the owner
//     vouches again above the epoch colleagues saw (a list whose owner's identity went is deleted);
//   - one-time keys, backup sessions, pairings and mail carrying non-canonical text go on their own.
//
// Dependents are deleted by name, so the result does not hang on SQLite's foreign_keys pragma.
// Only per-table counts are logged, before the migration commits: they hold only if it does.
func dropNonCanonicalE2EEKeys(ctx context.Context, tx *sql.Tx, driver string) error {
	m := sweeper{ctx: ctx, tx: tx, driver: driver, counts: map[string]int64{}}

	// Master identities first: clearing one also removes rows the later passes would scan.
	m.sweep(`SELECT user_id, master_key, self_signature, backup_key, backup_signature, recovery_master, recovery_backup, pins, device_list_signature FROM e2ee_master_keys`,
		func(v []string) bool { return canonical(v[1:7]...) && canonicalOrEmpty(v[7:]...) },
		func(v []string) {
			m.exec("e2ee_key_backup", `DELETE FROM e2ee_key_backup WHERE user_id = ?`, v[0])
			m.exec("e2ee_pairings", `DELETE FROM e2ee_pairings WHERE user_id = ?`, v[0])
			m.exec("e2ee_bot_devices", `DELETE FROM e2ee_bot_devices WHERE owner_user_id = ?`, v[0])
			m.exec("e2ee_devices.master_signature", `UPDATE e2ee_devices SET master_signature = '', master_version = 0 WHERE user_id = ? AND master_signature <> ''`, v[0])
			m.exec("e2ee_master_keys", `DELETE FROM e2ee_master_keys WHERE user_id = ?`, v[0])
		})
	m.sweep(`SELECT user_id, device_id, curve25519, ed25519, xwing_key, signature FROM e2ee_devices`,
		func(v []string) bool { return canonical(v[2], v[3], v[5]) && canonicalOrEmpty(v[4]) },
		func(v []string) {
			m.exec("e2ee_one_time_keys", `DELETE FROM e2ee_one_time_keys WHERE user_id = ? AND device_id = ?`, v[0], v[1])
			m.exec("e2ee_to_device", `DELETE FROM e2ee_to_device WHERE recipient_user = ? AND recipient_device = ?`, v[0], v[1])
			m.exec("e2ee_devices", `DELETE FROM e2ee_devices WHERE user_id = ? AND device_id = ?`, v[0], v[1])
		})
	m.sweep(`SELECT user_id, device_id, master_signature FROM e2ee_devices`,
		func(v []string) bool { return canonicalOrEmpty(v[2]) },
		func(v []string) {
			m.exec("e2ee_devices.master_signature", `UPDATE e2ee_devices SET master_signature = '', master_version = 0 WHERE user_id = ? AND device_id = ?`, v[0], v[1])
		})
	m.sweep(`SELECT user_id, device_id, fallback, key_id, key_value, signature FROM e2ee_one_time_keys`,
		func(v []string) bool { return canonical(v[4], v[5]) },
		func(v []string) {
			m.exec("e2ee_one_time_keys", `DELETE FROM e2ee_one_time_keys WHERE user_id = ? AND device_id = ? AND fallback = ? AND key_id = ?`, v[0], v[1], v[2], v[3])
		})
	m.sweep(`SELECT user_id, version, room_id, sender_key, session_id, sealed FROM e2ee_key_backup`,
		func(v []string) bool { return canonical(v[3], v[5]) },
		func(v []string) {
			m.exec("e2ee_key_backup", `DELETE FROM e2ee_key_backup WHERE user_id = ? AND version = ? AND room_id = ? AND sender_key = ? AND session_id = ?`, v[0], v[1], v[2], v[3], v[4])
		})
	m.sweep(`SELECT bot_user_id, devices, signature FROM e2ee_bot_devices`,
		func(v []string) bool {
			var devices []e2eeid.BotDevice
			if json.Unmarshal([]byte(v[1]), &devices) != nil || !canonical(v[2]) {
				return false
			}
			for _, d := range devices {
				if !canonical(d.Curve25519, d.Ed25519) || !canonicalOrEmpty(d.XWingKey) {
					return false
				}
			}
			return true
		},
		func(v []string) {
			// The owner keeps their identity, so keep the epoch as a floor (as a token renewal
			// does): colleagues who saw this epoch accept the owner's next list above it. At the
			// BIGINT limit the epoch stays rather than overflow, which would fail the upgrade.
			m.exec("e2ee_bot_devices.cleared", `UPDATE e2ee_bot_devices SET epoch = CASE WHEN epoch < 9223372036854775807 THEN epoch + 1 ELSE epoch END, devices = '[]', signature = '' WHERE bot_user_id = ?`, v[0])
		})
	m.sweep(`SELECT id, ephemeral_key, sealed FROM e2ee_pairings`,
		func(v []string) bool { return canonicalOrEmpty(v[1], v[2]) },
		func(v []string) {
			m.exec("e2ee_pairings", `DELETE FROM e2ee_pairings WHERE id = ?`, v[0])
		})
	// Empty sender keys predate migration 54; clients already refuse those.
	m.sweep(`SELECT id, sender_curve25519, sender_ed25519, sender_signature, sender_xwing_key, sender_master_signature FROM e2ee_to_device`,
		func(v []string) bool { return canonicalOrEmpty(v[1:]...) },
		func(v []string) {
			m.exec("e2ee_to_device", `DELETE FROM e2ee_to_device WHERE id = ?`, v[0])
		})
	if m.err != nil {
		return m.err
	}

	parts := make([]string, 0, len(m.counts))
	for _, table := range []string{"e2ee_master_keys", "e2ee_devices", "e2ee_devices.master_signature", "e2ee_one_time_keys", "e2ee_key_backup", "e2ee_bot_devices", "e2ee_bot_devices.cleared", "e2ee_pairings", "e2ee_to_device"} {
		parts = append(parts, fmt.Sprintf("%s=%d", table, m.counts[table]))
	}
	log.Printf("[MIGRATIONS] v81 removing non-canonical E2EE rows (applies once v81 is recorded): %s", strings.Join(parts, " "))
	return nil
}

// sweeper runs the passes, keeping the first error and the rows each table lost.
type sweeper struct {
	ctx    context.Context
	tx     *sql.Tx
	driver string
	counts map[string]int64
	err    error
}

// sweep scans query (every column read as text) and calls drop for each row ok refuses, after
// the scan has closed its cursor.
func (m *sweeper) sweep(query string, ok func([]string) bool, drop func([]string)) {
	if m.err != nil {
		return
	}
	rows, err := m.tx.QueryContext(m.ctx, query)
	if err != nil {
		m.err = err
		return
	}
	cols, err := rows.Columns()
	var bad [][]string
	for err == nil && rows.Next() {
		v := make([]string, len(cols))
		ptrs := make([]any, len(v))
		for i := range v {
			ptrs[i] = &v[i]
		}
		if err = rows.Scan(ptrs...); err == nil && !ok(v) {
			bad = append(bad, v)
		}
	}
	if err == nil {
		err = rows.Err()
	}
	if cerr := rows.Close(); err == nil {
		err = cerr
	}
	if err != nil {
		m.err = err
		return
	}
	for _, v := range bad {
		drop(v)
	}
}

// exec runs one statement with ? placeholders and adds its affected rows to table's count.
func (m *sweeper) exec(table, query string, args ...any) {
	if m.err != nil {
		return
	}
	if m.driver == "postgres" {
		n := 0
		var b strings.Builder
		for _, r := range query {
			if r == '?' {
				n++
				b.WriteString("$" + strconv.Itoa(n))
				continue
			}
			b.WriteRune(r)
		}
		query = b.String()
	}
	res, err := m.tx.ExecContext(m.ctx, query, args...)
	if err != nil {
		m.err = err
		return
	}
	n, _ := res.RowsAffected()
	m.counts[table] += n
}
