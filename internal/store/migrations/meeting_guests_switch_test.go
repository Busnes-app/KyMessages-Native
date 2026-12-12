package migrations_test

import (
	"context"
	"database/sql"
	"testing"

	"github.com/Busnes-app/ky_server_base/internal/store/migrations"
	"github.com/Busnes-app/ky_server_base/internal/testdb"
)

// Migration 79 adds tenants.allow_meeting_guests defaulted OFF (0) for every existing org
// (both default self-hosted and multi-tenant orgs), revokes pre-upgrade guest invite links,
// clears shared guest sessions, and retires guest SFU call seats while preserving human grants.
func TestMigration79MeetingGuestsDefaultOffForExistingOrgs(t *testing.T) {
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
		`INSERT INTO tenants(id,slug,display_name,plan,status,p2p_policy,p2p_max_video,p2p_max_audio,guest_force_sfu,created_at) VALUES('00000000-0000-4000-8000-0000000000aa','org-aa','Org AA','business','active','hybrid',2,4,1,1)`,
		`INSERT INTO users(id,username,role,status,created_at,updated_at) VALUES('u_human','human','user','active',CURRENT_TIMESTAMP,CURRENT_TIMESTAMP)`,
		`INSERT INTO sessions(token_hash,user_id,created_at,expires_at) VALUES('human-sess','u_human',CURRENT_TIMESTAMP,'2099-01-01 00:00:00+00:00')`,
		`INSERT INTO rooms(id,tenant_id,kind,created_by,created_at) VALUES('rm_def','default','meeting','u_human',1)`,
		`INSERT INTO meetings(id,tenant_id,room_id,organizer_sub,title,updated_at) VALUES('mtg_def','default','rm_def','sub-h','M',1)`,
		`INSERT INTO meeting_guests(id,tenant_id,meeting_id,guest_key,token_hash,revoked_at,created_at) VALUES('gst_pre','default','mtg_def','k1','hash_pre_79',NULL,1)`,
		`INSERT INTO call_sessions(id,tenant_id,room_id,mode,epoch,livekit_room,started_by,started_at) VALUES('call_pre','default','rm_def','sfu_livekit',2,'lk_pre','u_human',1)`,
		`INSERT INTO call_seats(room_id,tenant_id,user_id,peer_id,session_hash,livekit_room,media_epoch,call_id) VALUES('rm_def','default','u_human','peer_h','human-sess','lk_pre',2,'call_pre')`,
		`INSERT INTO call_seats(room_id,tenant_id,user_id,peer_id,session_hash,livekit_room,media_epoch,call_id) VALUES('rm_def','default','guest_pre','peer_g','','lk_pre',2,'call_pre')`,
		`INSERT INTO meeting_guest_sessions(secret_hash,guest_id,tenant_id,meeting_id,room_id,guest_key,invite_hash,display_name,status,knocked_at,decided_by,seen_at,expires_at) VALUES('sec_pre','guest_pre','default','mtg_def','rm_def','k1','hash_pre_79','Visitor','admitted',1,'u_human',1,9999999999999)`,
		// Single-tenant pre-upgrade SFU meeting call (no call_seats rows) + internal-only SFU channel call
		// + hosted member-only SFU meeting call with an unused guest link (member seat only, no guest seat).
		`INSERT INTO rooms(id,tenant_id,kind,created_by,created_at) VALUES('rm_st_mtg','default','meeting','u_human',1)`,
		`INSERT INTO meetings(id,tenant_id,room_id,organizer_sub,title,updated_at) VALUES('mtg_st','default','rm_st_mtg','sub-h','Single Mtg',1)`,
		`INSERT INTO meeting_guests(id,tenant_id,meeting_id,guest_key,token_hash,revoked_at,created_at) VALUES('gst_st_pre','default','mtg_st','k2','hash_st_pre_79',NULL,1)`,
		`INSERT INTO call_sessions(id,tenant_id,room_id,mode,epoch,livekit_room,started_by,started_at) VALUES('call_st_pre','default','rm_st_mtg','sfu_livekit',1,'lk_st_pre','u_human',1)`,
		`INSERT INTO rooms(id,tenant_id,kind,created_by,created_at) VALUES('rm_int','default','channel','u_human',1)`,
		`INSERT INTO call_sessions(id,tenant_id,room_id,mode,epoch,livekit_room,started_by,started_at) VALUES('call_int_pre','default','rm_int','sfu_livekit',1,'lk_int_pre','u_human',1)`,
		`INSERT INTO rooms(id,tenant_id,kind,created_by,created_at) VALUES('rm_hosted_mem','00000000-0000-4000-8000-0000000000aa','meeting','u_human',1)`,
		`INSERT INTO meetings(id,tenant_id,room_id,organizer_sub,title,updated_at) VALUES('mtg_hm','00000000-0000-4000-8000-0000000000aa','rm_hosted_mem','sub-h','Hosted Mem',1)`,
		`INSERT INTO meeting_guests(id,tenant_id,meeting_id,guest_key,token_hash,revoked_at,created_at) VALUES('gst_hm_pre','00000000-0000-4000-8000-0000000000aa','mtg_hm','k3','hash_hm_pre_79',NULL,1)`,
		`INSERT INTO call_sessions(id,tenant_id,room_id,mode,epoch,livekit_room,started_by,started_at) VALUES('call_hm_pre','00000000-0000-4000-8000-0000000000aa','rm_hosted_mem','sfu_livekit',1,'lk_hm_pre','u_human',1)`,
		`INSERT INTO call_seats(room_id,tenant_id,user_id,peer_id,session_hash,livekit_room,media_epoch,call_id) VALUES('rm_hosted_mem','00000000-0000-4000-8000-0000000000aa','u_human','peer_hm','human-sess','lk_hm_pre',1,'call_hm_pre')`,
	} {
		if _, err := db.ExecContext(ctx, stmt); err != nil {
			t.Fatalf("seed %s: %v", stmt, err)
		}
	}

	// Idempotent across repeated Run calls.
	for range 2 {
		if err := migrations.Run(ctx, db, cfg.Driver); err != nil {
			t.Fatal(err)
		}
		for _, check := range []struct {
			query string
			want  int
		}{
			{`SELECT COUNT(*) FROM tenants WHERE allow_meeting_guests <> 0`, 0},
			{`SELECT COUNT(*) FROM tenants WHERE id IN ('default', '00000000-0000-4000-8000-0000000000aa') AND allow_meeting_guests = 0`, 2},
			{`SELECT COUNT(*) FROM meeting_guests WHERE id IN ('gst_pre', 'gst_st_pre', 'gst_hm_pre') AND revoked_at IS NOT NULL`, 3},
			{`SELECT COUNT(*) FROM meeting_guest_sessions`, 0},
			{`SELECT COUNT(*) FROM call_seats WHERE session_hash = ''`, 0},
			{`SELECT COUNT(*) FROM call_seats WHERE user_id = 'u_human' AND session_hash = 'human-sess'`, 2},
			{`SELECT COUNT(*) FROM pending_call_evictions WHERE tenant_id = 'default' AND livekit_room = 'lk_pre' AND user_id = 'guest_pre'`, 1},
			{`SELECT COUNT(*) FROM pending_call_evictions WHERE tenant_id = 'default' AND livekit_room = 'lk_pre' AND peer_id = ''`, 0},
			{`SELECT COUNT(*) FROM pending_call_evictions WHERE tenant_id = 'default' AND livekit_room = 'lk_st_pre' AND peer_id = ''`, 1},
			{`SELECT COUNT(*) FROM pending_call_evictions WHERE livekit_room IN ('lk_int_pre', 'lk_hm_pre')`, 0},
			{`SELECT COUNT(*) FROM call_sessions WHERE id = 'call_pre' AND epoch = 3 AND livekit_room <> 'lk_pre'`, 1},
			{`SELECT COUNT(*) FROM call_sessions WHERE id = 'call_st_pre' AND epoch = 2 AND livekit_room <> 'lk_st_pre'`, 1},
			{`SELECT COUNT(*) FROM call_sessions WHERE id = 'call_int_pre' AND epoch = 1 AND livekit_room = 'lk_int_pre'`, 1},
			{`SELECT COUNT(*) FROM call_sessions WHERE id = 'call_hm_pre' AND epoch = 1 AND livekit_room = 'lk_hm_pre'`, 1},
		} {
			var got int
			if err := db.QueryRowContext(ctx, check.query).Scan(&got); err != nil || got != check.want {
				t.Fatalf("migration 79 invariant %s = %d, want %d (err=%v)", check.query, got, check.want, err)
			}
		}
	}
}
