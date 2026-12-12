package migrations_test

import (
	"context"
	"database/sql"
	"testing"

	"github.com/Busnes-app/ky_server_base/internal/store/migrations"
	"github.com/Busnes-app/ky_server_base/internal/testdb"
)

func TestAuditHardeningMigration80(t *testing.T) {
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
	defer db.Close()

	if err := migrations.RunThrough(ctx, db, cfg.Driver, 77); err != nil {
		t.Fatal(err)
	}
	for _, stmt := range []string{
		`INSERT INTO users(id,username,role,status,created_at,updated_at) VALUES('u1','u1','user','active',CURRENT_TIMESTAMP,CURRENT_TIMESTAMP)`,
		`INSERT INTO users(id,username,role,status,created_at,updated_at) VALUES('u2','u2','user','active',CURRENT_TIMESTAMP,CURRENT_TIMESTAMP)`,
		`INSERT INTO e2ee_devices(user_id,device_id,tenant_id,curve25519,ed25519,signature,created_at) VALUES('u1','D1','default','curve-1','ed-1','sig-1',1)`,
		`INSERT INTO rooms(id,tenant_id,kind,created_by,created_at) VALUES('r1','default','meeting','u1',1)`,
		`INSERT INTO meetings(id,tenant_id,room_id,organizer_sub,title,updated_at) VALUES('m1','default','r1','u1','M',1)`,
		`INSERT INTO meeting_guest_sessions(secret_hash,guest_id,tenant_id,meeting_id,room_id,guest_key,invite_hash,display_name,status,knocked_at,decided_by,seen_at,expires_at) VALUES('s1','g1','default','m1','r1','k1','ih1','Guest','waiting',1,'',1,9999999999999)`,
	} {
		if _, err := db.ExecContext(ctx, stmt); err != nil {
			t.Fatalf("seed v77 (%s): %v", stmt, err)
		}
	}

	if err := migrations.Run(ctx, db, cfg.Driver); err != nil {
		t.Fatalf("upgrade to v80: %v", err)
	}
	// Re-running is idempotent.
	if err := migrations.Run(ctx, db, cfg.Driver); err != nil {
		t.Fatalf("re-run v80: %v", err)
	}

	// Pre-existing guest session has admitted_after_seq defaulted to 0.
	var seq int64
	if err := db.QueryRowContext(ctx, `SELECT admitted_after_seq FROM meeting_guest_sessions WHERE guest_id='g1'`).Scan(&seq); err != nil || seq != 0 {
		t.Fatalf("admitted_after_seq = %d (%v), want 0", seq, err)
	}

	// Duplicate curve25519 on another user/device must be rejected by the unique index.
	if _, err := db.ExecContext(ctx, `INSERT INTO e2ee_devices(user_id,device_id,tenant_id,curve25519,ed25519,signature,created_at) VALUES('u2','D2','default','curve-1','ed-2','sig-2',2)`); err == nil {
		t.Fatalf("expected unique constraint failure on duplicate curve25519")
	}
	// Duplicate ed25519 on another user/device must be rejected by the unique index.
	if _, err := db.ExecContext(ctx, `INSERT INTO e2ee_devices(user_id,device_id,tenant_id,curve25519,ed25519,signature,created_at) VALUES('u2','D2','default','curve-2','ed-1','sig-2',2)`); err == nil {
		t.Fatalf("expected unique constraint failure on duplicate ed25519")
	}
}
