package migrations_test

import (
	"context"
	"database/sql"
	"encoding/base64"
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
	good, goodEd, other, otherEd := key('a'), key('b'), key('c'), key('d')
	// The same 32 bytes as good with non-zero trailing bits, and good with a line break.
	bits := good[:len(good)-1] + string(good[len(good)-1]+1)
	wrapped := good[:20] + "\n" + good[20:]

	for _, stmt := range []string{
		`INSERT INTO users(id,username,role,status,created_at,updated_at) VALUES('u1','u1','user','active',CURRENT_TIMESTAMP,CURRENT_TIMESTAMP)`,
		`INSERT INTO users(id,username,role,status,created_at,updated_at) VALUES('u2','u2','user','active',CURRENT_TIMESTAMP,CURRENT_TIMESTAMP)`,
		`INSERT INTO e2ee_devices(user_id,device_id,tenant_id,curve25519,ed25519,signature,created_at) VALUES
		 ('u1','GOOD0001','default','` + good + `','` + goodEd + `','sig',10),
		 ('u2','BITS0001','default','` + bits + `','` + otherEd + `','sig',20),
		 ('u2','WRAP0001','default','` + other + `','` + wrapped + `','sig',30)`,
		`INSERT INTO e2ee_one_time_keys(user_id,device_id,key_id,key_value,signature,fallback) VALUES
		 ('u1','GOOD0001','k1','` + other + `','sig',0),
		 ('u1','GOOD0001','k2','` + bits + `','sig',0)`,
		`INSERT INTO e2ee_to_device(tenant_id,recipient_user,recipient_device,sender_user,sender_device,type,content,created_at,sender_curve25519,sender_ed25519) VALUES
		 ('default','u1','GOOD0001','u2','BITS0001','m','{}',1,'` + bits + `','` + otherEd + `'),
		 ('default','u1','GOOD0001','u1','GOOD0001','m','{}',2,'` + good + `','` + goodEd + `'),
		 ('default','u1','GOOD0001','u2','OLD00001','m','{}',3,'','')`,
	} {
		if _, err := db.ExecContext(ctx, stmt); err != nil {
			t.Fatalf("seed v80: %v", err)
		}
	}

	if err := migrations.Run(ctx, db, cfg.Driver); err != nil {
		t.Fatalf("upgrade to v81: %v", err)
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
		return out
	}
	if got := strings.Join(strs(`SELECT device_id FROM e2ee_devices ORDER BY device_id`), ","); got != "GOOD0001" {
		t.Errorf("devices = %q, want only the canonical one", got)
	}
	if got := strings.Join(strs(`SELECT key_id FROM e2ee_one_time_keys ORDER BY key_id`), ","); got != "k1" {
		t.Errorf("one-time keys = %q, want only the canonical one", got)
	}
	if got := strings.Join(strs(`SELECT sender_device FROM e2ee_to_device ORDER BY created_at`), ","); got != "GOOD0001,OLD00001" {
		t.Errorf("mail = %q, want the canonical and the pre-sender-key rows", got)
	}
}
