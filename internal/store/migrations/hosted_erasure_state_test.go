package migrations_test

import (
	"context"
	"database/sql"
	"testing"

	"github.com/Busnes-app/ky_server_base/internal/store/migrations"
	"github.com/Busnes-app/ky_server_base/internal/testdb"
)

// Queued deletes written before v83 get their uploader from a surviving retained copy or live
// attachment row of the same key; the rest stay empty (unknown), which blocks completion.
func TestHostedErasureStateBackfillsUploaders(t *testing.T) {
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
	if err := migrations.RunThrough(ctx, db, cfg.Driver, 82); err != nil {
		t.Fatal(err)
	}
	for _, q := range []string{
		`INSERT INTO users(id,username,role,status,created_at,updated_at) VALUES('owner','owner','user','active',CURRENT_TIMESTAMP,CURRENT_TIMESTAMP)`,
		`INSERT INTO rooms(id,tenant_id,kind,created_by,created_at) VALUES('room','default','channel','owner',1)`,
		`INSERT INTO attachments(id,tenant_id,room_id,uploader_id,blob_key,filename,mime_type,size_bytes,sha256_hex,created_at) VALUES('live','default','room','live-uploader','live-key','n','application/octet-stream',1,'d',1)`,
		`INSERT INTO retained_attachment_versions(tenant_id,attachment_id,blob_key,version_id,uploader_id,uploader_provider,uploader_subject,size_bytes,sha256_hex,retained_at) VALUES('default','gone','retained-key','v1','retained-uploader','kyidentity','s',1,'d',1)`,
		`INSERT INTO pending_blob_deletes(tenant_id,blob_key,user_id) VALUES('default','live-key','')`,
		`INSERT INTO pending_blob_deletes(tenant_id,blob_key,user_id) VALUES('default','retained-key','erasing-owner')`,
		`INSERT INTO pending_blob_deletes(tenant_id,blob_key,user_id) VALUES('default','unknown-key','~sweep:old-claim')`,
	} {
		if _, err := db.ExecContext(ctx, q); err != nil {
			t.Fatal(err)
		}
	}
	if err := migrations.Run(ctx, db, cfg.Driver); err != nil {
		t.Fatal(err)
	}
	for key, want := range map[string]string{"live-key": "live-uploader", "retained-key": "retained-uploader", "unknown-key": ""} {
		var got, owner string
		if err := db.QueryRowContext(ctx, `SELECT uploader_id, user_id FROM pending_blob_deletes WHERE blob_key = '`+key+`'`).Scan(&got, &owner); err != nil || got != want {
			t.Fatalf("%s: uploader %q, want %q (%v)", key, got, want, err)
		}
	}
	var started, check int64
	if err := db.QueryRowContext(ctx, `SELECT COUNT(*) FROM tenants WHERE purge_started_at <> 0 OR purge_check_after <> 0`).Scan(&started); err != nil || started != 0 {
		t.Fatalf("purge timing not zero: %d %v", started, err)
	}
	_ = check
}
