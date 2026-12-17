package migrations_test

import (
	"context"
	"database/sql"
	"testing"

	"github.com/Busnes-app/ky_server_base/internal/store/migrations"
	"github.com/Busnes-app/ky_server_base/internal/testdb"
)

func beforeAuditHardening(t *testing.T, seed ...string) (*sql.DB, string) {
	t.Helper()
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

	if err := migrations.RunThrough(ctx, db, cfg.Driver, 79); err != nil {
		t.Fatal(err)
	}
	for _, stmt := range []string{
		`INSERT INTO users(id,username,role,status,created_at,updated_at) VALUES('u1','u1','user','active',CURRENT_TIMESTAMP,CURRENT_TIMESTAMP)`,
		`INSERT INTO users(id,username,role,status,created_at,updated_at) VALUES('u2','u2','user','active',CURRENT_TIMESTAMP,CURRENT_TIMESTAMP)`,
		`INSERT INTO users(id,username,role,status,created_at,updated_at) VALUES('u3','u3','user','active',CURRENT_TIMESTAMP,CURRENT_TIMESTAMP)`,
	} {
		if _, err := db.ExecContext(ctx, stmt); err != nil {
			t.Fatal(err)
		}
	}
	for _, stmt := range seed {
		if _, err := db.ExecContext(ctx, stmt); err != nil {
			t.Fatalf("seed v79: %v", err)
		}
	}
	return db, cfg.Driver
}

func TestAuditHardeningMigration80(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	db, driver := beforeAuditHardening(t,
		`INSERT INTO e2ee_devices(user_id,device_id,tenant_id,curve25519,ed25519,signature,created_at)
		 VALUES('u1','D1','default','curve-dup','ed-dup','sig',10),
		       ('u1','D2','default','curve-dup','ed-other','sig',10)`,
	)

	if err := migrations.RunThrough(ctx, db, driver, 80); err != nil {
		t.Fatalf("upgrade to v80 with pre-existing duplicates: %v", err)
	}
	// Re-running is idempotent.
	if err := migrations.RunThrough(ctx, db, driver, 80); err != nil {
		t.Fatalf("re-run v80: %v", err)
	}

	// Duplicate curve25519 on another user/device must be rejected by the unique index.
	if _, err := db.ExecContext(ctx, `INSERT INTO e2ee_devices(user_id,device_id,tenant_id,curve25519,ed25519,signature,created_at) VALUES('u3','D9','default','curve-dup','ed-new','sig-9',9)`); err == nil {
		t.Fatalf("expected unique constraint failure on duplicate curve25519")
	}
	// Duplicate ed25519 on another user/device must be rejected by the unique index.
	if _, err := db.ExecContext(ctx, `INSERT INTO e2ee_devices(user_id,device_id,tenant_id,curve25519,ed25519,signature,created_at) VALUES('u3','D9','default','curve-new','ed-dup','sig-9',9)`); err == nil {
		t.Fatalf("expected unique constraint failure on duplicate ed25519")
	}
}

func TestAuditHardeningMigrationRejectsCrossUserPriorityPoisoning(t *testing.T) {
	t.Parallel()
	t.Run("earliest registration", func(t *testing.T) {
		db, driver := beforeAuditHardening(t,
			`INSERT INTO e2ee_devices(user_id,device_id,tenant_id,curve25519,ed25519,signature,master_signature,created_at) VALUES
			 ('u3','D1','default','curve-dup','ed-dup','sig','',10),
			 ('u1','D2','default','curve-dup','ed-other','sig','signed',20),
			 ('u2','D3','default','curve-other','ed-dup','sig','signed',30)`,
			`INSERT INTO e2ee_one_time_keys(user_id,device_id,key_id,key_value,signature) VALUES('u3','D1','key','value','sig')`,
		)
		if err := migrations.RunThrough(t.Context(), db, driver, 80); err != nil {
			t.Fatal(err)
		}
		var count int
		if err := db.QueryRow(`SELECT count(*) FROM e2ee_devices JOIN e2ee_one_time_keys USING(user_id,device_id)
			WHERE user_id='u3' AND device_id='D1'`).Scan(&count); err != nil || count != 1 {
			t.Fatalf("earliest registration with its one-time key = %d (%v), want 1", count, err)
		}
	})
	for _, key := range []string{"curve25519", "ed25519"} {
		t.Run("ambiguous "+key, func(t *testing.T) {
			db, driver := beforeAuditHardening(t,
				`INSERT INTO e2ee_devices(user_id,device_id,tenant_id,curve25519,ed25519,signature,master_signature,created_at) VALUES
				 ('u1','D1','default','curve1','ed1','sig','',10),
				 ('u2','D2','default','curve2','ed2','sig','signed',10)`,
				`UPDATE e2ee_devices SET `+key+`='shared'`,
			)
			if err := migrations.RunThrough(t.Context(), db, driver, 80); err == nil {
				t.Fatal("expected migration to stop on tied registrations")
			}
			var count int
			if err := db.QueryRow(`SELECT count(*) FROM e2ee_devices`).Scan(&count); err != nil || count != 2 {
				t.Fatalf("registrations after rollback = %d (%v), want 2", count, err)
			}
		})
	}
}

func TestLegacyAdHocGuestLinkGetsBoundedWindow(t *testing.T) {
	t.Parallel()
	db, driver := beforeAuditHardening(t,
		`INSERT INTO rooms(id,tenant_id,kind,created_by,created_at) VALUES
		 ('instant','default','meeting','u1',100),
		 ('channel','default','meeting','u2',200),
		 ('calendar','default','meeting','u1',300),
		 ('scheduled','default','meeting','u1',400)`,
		`INSERT INTO meetings(id,tenant_id,room_id,organizer_sub,title,updated_at) VALUES
		 ('mtg_01910000-0000-7000-8000-000000000001','default','instant','u1','M',100),
		 ('mtg_01910000-0000-7000-8000-000000000002','default','channel','u1','M',200),
		 ('mtg_1234567890123456789012345678','default','calendar','subject','M',300),
		 ('mtg_01910000-0000-7000-8000-000000000003','default','scheduled','u1','M',400)`,
		`INSERT INTO meeting_guests(id,tenant_id,meeting_id,guest_key,token_hash,created_at)
		 SELECT room_id,tenant_id,id,CASE WHEN room_id='channel' THEN 'guest-1' ELSE 'invite-01910000' END,room_id,updated_at FROM meetings`,
		`INSERT INTO meeting_windows(tenant_id,meeting_id,starts_at,ends_at)
		 SELECT tenant_id,id,600,700 FROM meetings WHERE room_id='scheduled'`,
	)
	if err := migrations.RunThrough(t.Context(), db, driver, 80); err != nil {
		t.Fatal(err)
	}
	rows, err := db.Query(`SELECT m.room_id,w.starts_at,w.ends_at FROM meeting_windows w
		JOIN meetings m ON m.id=w.meeting_id AND m.tenant_id=w.tenant_id`)
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	want := map[string][2]int64{"instant": {100, 86400100}, "channel": {200, 86400200}, "scheduled": {600, 700}}
	for rows.Next() {
		var room string
		var window [2]int64
		if err := rows.Scan(&room, &window[0], &window[1]); err != nil {
			t.Fatal(err)
		}
		if expected, ok := want[room]; !ok || window != expected {
			t.Errorf("unexpected window for %s: %v", room, window)
		}
		delete(want, room)
	}
	if err := rows.Err(); err != nil || len(want) != 0 {
		t.Fatalf("missing windows %v (%v)", want, err)
	}
}

func TestAdmittedGuestSessionMigrationPreservesHistoryFloor(t *testing.T) {
	t.Parallel()
	db, driver := beforeAuditHardening(t,
		`INSERT INTO rooms(id,tenant_id,kind,created_by,created_at,last_seq) VALUES
		 ('r1','default','meeting','u1',1,42), ('r2','default','meeting','u2',2,99)`,
		`INSERT INTO meetings(id,tenant_id,room_id,organizer_sub,title,updated_at) VALUES('m1','default','r1','u1','M',1)`,
		`INSERT INTO meeting_guest_sessions(secret_hash,guest_id,tenant_id,meeting_id,room_id,guest_key,invite_hash,display_name,status,knocked_at,decided_by,seen_at,expires_at) VALUES
		 ('s1','g1','default','m1','r1','k1','ih1','Guest','waiting',1,'',1,9999999999999),
		 ('s2','g2','default','m1','r1','k2','ih2','Guest','admitted',1,'u1',1,9999999999999)`,
	)
	if err := migrations.RunThrough(t.Context(), db, driver, 80); err != nil {
		t.Fatal(err)
	}
	var waiting, admitted int64
	err := db.QueryRow(`SELECT w.admitted_after_seq,a.admitted_after_seq FROM meeting_guest_sessions w
		CROSS JOIN meeting_guest_sessions a WHERE w.guest_id='g1' AND a.guest_id='g2'`).Scan(&waiting, &admitted)
	if err != nil || waiting != 0 || admitted != 42 {
		t.Fatalf("waiting/admitted floors = %d/%d (%v), want 0/42", waiting, admitted, err)
	}
}
