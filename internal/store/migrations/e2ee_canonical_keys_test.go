package migrations_test

import (
	"context"
	"database/sql"
	"encoding/base64"
	"strconv"
	"strings"
	"testing"

	"github.com/Busnes-app/ky_server_base/internal/store/migrations"
	"github.com/Busnes-app/ky_server_base/internal/testdb"
)

func TestE2EECanonicalKeysMigration81(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	cfg := testdb.Config(t)
	driver := cfg.Driver
	if driver == "postgres" {
		driver = "pgx"
	}
	db, err := sql.Open(driver, cfg.DSN)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { db.Close() })
	if err := migrations.RunThrough(ctx, db, cfg.Driver, 80); err != nil {
		t.Fatal(err)
	}

	key := func(b byte) string {
		return base64.RawStdEncoding.EncodeToString([]byte(strings.Repeat(string(rune(b)), 32)))
	}
	// bits spells the same bytes as a canonical 32-byte key with its two unused trailing bits
	// set; wrapped spells them with a line break.
	const alphabet = "ABCDEFGHIJKLMNOPQRSTUVWXYZabcdefghijklmnopqrstuvwxyz0123456789+/"
	bits := func(k string) string {
		return k[:len(k)-1] + string(alphabet[strings.IndexByte(alphabet, k[len(k)-1])+1])
	}
	wrapped := func(k string) string { return k[:20] + "\n" + k[20:] }
	dev := func(user, id, curve, ed, xwing string, created int) string {
		return "('" + user + "','" + id + "','default','" + curve + "','" + ed + "','sig','" + xwing + "'," + strconv.Itoa(created) + ")"
	}
	mail := func(to, from, curve, ed string, created int) string {
		return "('default','" + to[:2] + "','" + to[3:] + "','" + from[:2] + "','" + from[3:] + "','m','{}'," + strconv.Itoa(created) + ",'" + curve + "','" + ed + "')"
	}

	for _, stmt := range []string{
		`INSERT INTO users(id,username,role,status,created_at,updated_at) VALUES('u1','u1','user','active',CURRENT_TIMESTAMP,CURRENT_TIMESTAMP)`,
		`INSERT INTO users(id,username,role,status,created_at,updated_at) VALUES('u2','u2','user','active',CURRENT_TIMESTAMP,CURRENT_TIMESTAMP)`,
		`INSERT INTO e2ee_devices(user_id,device_id,tenant_id,curve25519,ed25519,signature,xwing_key,created_at) VALUES ` + strings.Join([]string{
			dev("u1", "GOOD0001", key('a'), key('b'), "", 10),
			dev("u2", "GOOD0002", key('c'), key('d'), key('e'), 11),
			// Flagged by each check in turn: Curve25519, Ed25519, and the X-Wing key alone.
			dev("u2", "BITS0001", bits(key('a')), key('f'), "", 20),
			dev("u2", "WRAP0001", key('g'), wrapped(key('b')), "", 30),
			dev("u1", "XWNG0001", key('h'), key('i'), bits(key('j')), 40),
		}, ","),
		`INSERT INTO e2ee_one_time_keys(user_id,device_id,key_id,key_value,signature,fallback) VALUES
		 ('u1','GOOD0001','k1','` + key('k') + `','sig',0),
		 ('u1','GOOD0001','k2','` + bits(key('k')) + `','sig',0),
		 ('u2','BITS0001','b1','` + key('l') + `','sig',0),
		 ('u2','BITS0001','bf','` + key('m') + `','sig',1),
		 ('u1','XWNG0001','x1','` + key('n') + `','sig',0)`,
		`INSERT INTO e2ee_to_device(tenant_id,recipient_user,recipient_device,sender_user,sender_device,type,content,created_at,sender_curve25519,sender_ed25519) VALUES ` + strings.Join([]string{
			mail("u1/GOOD0001", "u2/BITS0001", bits(key('a')), key('f'), 1), // non-canonical sender snapshot
			mail("u1/GOOD0001", "u2/GOOD0002", key('c'), key('d'), 2),       // survives
			mail("u1/GOOD0001", "u2/OLD00001", "", "", 3),                   // pre-sender-key mail survives
			mail("u2/BITS0001", "u2/GOOD0002", key('c'), key('d'), 4),       // valid mail, removed recipient
			mail("u1/XWNG0001", "u2/GOOD0002", key('c'), key('d'), 5),       // valid mail, removed recipient
		}, ","),
	} {
		if _, err := db.ExecContext(ctx, stmt); err != nil {
			t.Fatalf("seed v80: %v", err)
		}
	}

	strs := func(q string) []string {
		rows, err := db.QueryContext(ctx, q)
		if err != nil {
			t.Fatal(err)
		}
		defer rows.Close()
		var out []string
		for rows.Next() {
			var s string
			if err := rows.Scan(&s); err != nil {
				t.Fatal(err)
			}
			out = append(out, s)
		}
		if err := rows.Err(); err != nil {
			t.Fatal(err)
		}
		return out
	}
	const (
		devicesQ = `SELECT device_id FROM e2ee_devices ORDER BY device_id`
		keysQ    = `SELECT device_id || '/' || key_id FROM e2ee_one_time_keys ORDER BY device_id, key_id`
		mailQ    = `SELECT recipient_device || '<' || sender_device FROM e2ee_to_device ORDER BY created_at`
	)
	// The seed really holds the dependents the upgrade must remove.
	if got := strings.Join(strs(keysQ), ","); got != "BITS0001/b1,BITS0001/bf,GOOD0001/k1,GOOD0001/k2,XWNG0001/x1" {
		t.Fatalf("seeded one-time keys = %q", got)
	}
	if got := len(strs(mailQ)); got != 5 {
		t.Fatalf("seeded mail = %d rows", got)
	}

	if err := migrations.Run(ctx, db, cfg.Driver); err != nil {
		t.Fatalf("upgrade to v81: %v", err)
	}

	if got := strings.Join(strs(devicesQ), ","); got != "GOOD0001,GOOD0002" {
		t.Errorf("devices = %q, want only the canonical ones", got)
	}
	// The removed devices' ordinary and fallback keys go with them.
	if got := strings.Join(strs(keysQ), ","); got != "GOOD0001/k1" {
		t.Errorf("one-time keys = %q, want only the canonical key of a kept device", got)
	}
	// Mail to a removed device goes even from a valid sender; another recipient's stays.
	if got := strings.Join(strs(mailQ), ","); got != "GOOD0001<GOOD0002,GOOD0001<OLD00001" {
		t.Errorf("mail = %q, want the kept device's canonical and pre-sender-key mail", got)
	}
	// Re-running is a no-op.
	if err := migrations.Run(ctx, db, cfg.Driver); err != nil {
		t.Fatalf("re-run: %v", err)
	}
}
