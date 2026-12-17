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
	devSig := func(user, id, curve, ed, sig, xwing string, created int) string {
		return "('" + user + "','" + id + "','default','" + curve + "','" + ed + "','" + sig + "','" + xwing + "'," + strconv.Itoa(created) + ")"
	}
	dev := func(user, id, curve, ed, xwing string, created int) string {
		return devSig(user, id, curve, ed, "sig", xwing, created)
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
			// Canonical keys with a non-canonical self-signature.
			devSig("u1", "SIGS0001", key('p'), key('q'), bits(key('r')), "", 50),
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

func TestE2EECanonicalKeysMigration81IdentityTables(t *testing.T) {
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

	const alphabet = "ABCDEFGHIJKLMNOPQRSTUVWXYZabcdefghijklmnopqrstuvwxyz0123456789+/"
	n := 0
	key := func() string { // a fresh canonical 32-byte value
		n++
		return base64.RawStdEncoding.EncodeToString([]byte(strings.Repeat(string(rune('A'+n)), 32)))
	}
	bits := func(k string) string {
		return k[:len(k)-1] + string(alphabet[strings.IndexByte(alphabet, k[len(k)-1])+1])
	}
	q := func(v string) string { return "'" + v + "'" }
	row := func(vs ...string) string { return "(" + strings.Join(vs, ",") + ")" }
	// master is an identity row with its pin set, signed device list and a live reservation
	// (a hex digest, never base64).
	master := func(user, selfSig, pins string) string {
		return row(q(user), q("default"), "1", q(key()), q(selfSig), q(key()), q(key()), q(key()), q(key()),
			"1", q(pins), q(`["U1DEV002"]`), "2", q(key()), q(strings.Repeat("ab", 32)), "9999999999", "3", "1")
	}
	botList := func(bot, owner, curve string, epoch int) string {
		devices := `[{"device_id":"BOTDEV01","curve25519":"` + curve + `","ed25519":"` + key() + `"}]`
		return row(q(bot), q("default"), q(owner), "1", strconv.Itoa(epoch), q(devices), q(key()), "1")
	}

	var users []string
	for _, u := range []string{"u1", "u2", "u3", "u4", "bot_b1", "bot_b2", "bot_b3", "bot_b4"} {
		users = append(users, row(q(u), q(u), q("user"), q("active"), "CURRENT_TIMESTAMP", "CURRENT_TIMESTAMP"))
	}
	for _, stmt := range []string{
		`INSERT INTO users(id,username,role,status,created_at,updated_at) VALUES ` + strings.Join(users, ","),
		// u1's identity is canonical throughout; u2's self-signature and u3's pin set are not.
		`INSERT INTO e2ee_master_keys(user_id,tenant_id,version,master_key,self_signature,backup_key,backup_signature,recovery_master,recovery_backup,
		 pins_counter,pins,device_list,device_list_epoch,device_list_signature,device_list_reserved,device_list_reserved_until,device_list_reserved_epoch,updated_at) VALUES ` +
			master("u1", key(), key()) + "," + master("u2", bits(key()), key()) + "," + master("u3", key(), bits(key())),
		`INSERT INTO e2ee_devices(user_id,device_id,tenant_id,curve25519,ed25519,signature,master_signature,master_version,created_at) VALUES ` + strings.Join([]string{
			row(q("u1"), q("U1DEV001"), q("default"), q(key()), q(key()), q(key()), q(bits(key())), "1", "1"), // its cross-signature alone is cleared
			row(q("u1"), q("U1DEV002"), q("default"), q(key()), q(key()), q(key()), q(key()), "1", "1"),       // kept
			row(q("u2"), q("U2DEV001"), q("default"), q(key()), q(key()), q(key()), q(key()), "1", "1"),       // owner's identity goes
		}, ","),
		`INSERT INTO e2ee_key_backup(user_id,tenant_id,version,room_id,sender_key,session_id,first_index,sealed,updated_at) VALUES ` + strings.Join([]string{
			row(q("u1"), q("default"), "1", q("r1"), q(key()), q("s1"), "0", q(key()), "1"),       // kept
			row(q("u1"), q("default"), "1", q("r1"), q(key()), q("s2"), "0", q(bits(key())), "1"), // non-canonical seal
			row(q("u2"), q("default"), "1", q("r1"), q(key()), q("s1"), "0", q(key()), "1"),       // owner's identity goes
		}, ","),
		`INSERT INTO e2ee_bot_devices(bot_user_id,tenant_id,owner_user_id,owner_version,epoch,devices,signature,updated_at) VALUES ` + strings.Join([]string{
			botList("bot_b1", "u2", key(), 1),       // vouched by an identity that goes: deleted
			botList("bot_b2", "u1", bits(key()), 3), // a non-canonical device key: emptied, epoch kept as a floor
			botList("bot_b3", "u1", key(), 1),       // kept
			// Already at the BIGINT limit: emptied, keeping that epoch rather than overflowing.
			row(q("bot_b4"), q("default"), q("u1"), "1", "9223372036854775807", q(`[{"device_id":"BOTDEV01","curve25519":"`+bits(key())+`","ed25519":"`+key()+`"}]`), q(key()), "1"),
		}, ","),
		`INSERT INTO e2ee_pairings(id,user_id,tenant_id,initiator_device,master_version,ephemeral_key,sealed,expires_at) VALUES ` + strings.Join([]string{
			row(q("p1"), q("u1"), q("default"), q("U1DEV002"), "1", q(bits(key())), q(""), "9999999999"),
			row(q("p2"), q("u2"), q("default"), q("U2DEV001"), "1", q(key()), q(""), "9999999999"),
			row(q("p3"), q("u3"), q("default"), q("U3DEV001"), "1", q(key()), q(key()), "9999999999"), // u3's identity goes
			row(q("p4"), q("u4"), q("default"), q("U4DEV001"), "1", q(key()), q(key()), "9999999999"),
		}, ","),
	} {
		if _, err := db.ExecContext(ctx, stmt); err != nil {
			t.Fatalf("seed v80: %v", err)
		}
	}

	if err := migrations.Run(ctx, db, cfg.Driver); err != nil {
		t.Fatalf("upgrade to v81: %v", err)
	}

	strs := func(query string) string {
		rows, err := db.QueryContext(ctx, query)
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
		return strings.Join(out, ",")
	}
	for _, c := range []struct{ query, want string }{
		{`SELECT user_id || ':' || pins_counter || ':' || device_list_epoch || ':' || device_list_reserved_epoch FROM e2ee_master_keys ORDER BY user_id`, "u1:1:2:3"},
		{`SELECT device_id || ':' || CAST(master_version AS VARCHAR(8)) FROM e2ee_devices ORDER BY device_id`, "U1DEV001:0,U1DEV002:1,U2DEV001:0"},
		{`SELECT device_id FROM e2ee_devices WHERE master_signature = '' ORDER BY device_id`, "U1DEV001,U2DEV001"},
		{`SELECT user_id || '/' || session_id FROM e2ee_key_backup ORDER BY user_id, session_id`, "u1/s1"},
		{`SELECT bot_user_id || ':' || epoch || ':' || devices || ':' || signature FROM e2ee_bot_devices WHERE signature = '' ORDER BY bot_user_id`, "bot_b2:4:[]:,bot_b4:9223372036854775807:[]:"},
		{`SELECT bot_user_id || ':' || epoch FROM e2ee_bot_devices WHERE signature <> '' ORDER BY bot_user_id`, "bot_b3:1"},
		{`SELECT id FROM e2ee_pairings ORDER BY id`, "p4"},
	} {
		if got := strs(c.query); got != c.want {
			t.Errorf("%s = %q, want %q", c.query, got, c.want)
		}
	}
}
