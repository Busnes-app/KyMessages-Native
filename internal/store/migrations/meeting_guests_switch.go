package migrations

// Migration 79 adds the per-org/per-install outside-meeting-guest switch
// (tenants.allow_meeting_guests), default off (0) for every org including existing ones.
// Any pre-upgrade guest invite links and shared guest sessions are revoked/cleared and
// guest SFU seats (session_hash=”) are queued for eviction cleanly.
const tenantAllowMeetingGuestsSQLite = `
ALTER TABLE tenants ADD COLUMN allow_meeting_guests INTEGER NOT NULL DEFAULT 0;
INSERT INTO pending_call_evictions(tenant_id,livekit_room,peer_id,user_id)
 SELECT tenant_id,livekit_room,peer_id,user_id FROM call_seats
 WHERE session_hash='' AND livekit_room<>'' ON CONFLICT DO NOTHING;
UPDATE call_sessions SET epoch=epoch+1,livekit_room='ky_' || id || '_e' || CAST(epoch+1 AS TEXT)
 WHERE ended_at IS NULL AND mode='sfu_livekit' AND id IN(SELECT call_id FROM call_seats WHERE session_hash='');
DELETE FROM call_seats WHERE session_hash='';
DELETE FROM meeting_guest_sessions;
UPDATE meeting_guests SET revoked_at = CAST(strftime('%s','now') AS INTEGER) * 1000 WHERE revoked_at IS NULL;
`

const tenantAllowMeetingGuestsPostgres = `
ALTER TABLE tenants ADD COLUMN allow_meeting_guests INTEGER NOT NULL DEFAULT 0;
INSERT INTO pending_call_evictions(tenant_id,livekit_room,peer_id,user_id)
 SELECT tenant_id,livekit_room,peer_id,user_id FROM call_seats
 WHERE session_hash='' AND livekit_room<>'' ON CONFLICT DO NOTHING;
UPDATE call_sessions SET epoch=epoch+1,livekit_room='ky_' || id || '_e' || CAST(epoch+1 AS TEXT)
 WHERE ended_at IS NULL AND mode='sfu_livekit' AND id IN(SELECT call_id FROM call_seats WHERE session_hash='');
DELETE FROM call_seats WHERE session_hash='';
DELETE FROM meeting_guest_sessions;
UPDATE meeting_guests SET revoked_at = CAST(FLOOR(EXTRACT(EPOCH FROM NOW()) * 1000) AS BIGINT) WHERE revoked_at IS NULL;
`
