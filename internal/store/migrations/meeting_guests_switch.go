package migrations

// Migration 79 adds the per-org/per-install outside-meeting-guest switch
// (tenants.allow_meeting_guests), default off (0) for every org including existing ones.
// Any pre-upgrade guest invite links and shared guest sessions are revoked/cleared and
// pre-upgrade guest SFU seats (session_hash=”) as well as single-tenant active SFU
// meeting calls with active guest links are rotated and queued for room retirement.
const tenantAllowMeetingGuestsSQLite = `
ALTER TABLE tenants ADD COLUMN allow_meeting_guests INTEGER NOT NULL DEFAULT 0;
INSERT INTO pending_call_evictions(tenant_id,livekit_room,peer_id,user_id)
 SELECT tenant_id,livekit_room,peer_id,user_id FROM call_seats
 WHERE session_hash='' AND livekit_room<>'' ON CONFLICT DO NOTHING;
INSERT INTO pending_call_evictions(tenant_id,livekit_room,peer_id,user_id)
 SELECT cs.tenant_id,cs.livekit_room,'',''
 FROM call_sessions cs
 JOIN meetings m ON m.tenant_id=cs.tenant_id AND m.room_id=cs.room_id
 WHERE cs.ended_at IS NULL AND cs.livekit_room IS NOT NULL AND cs.livekit_room<>''
  AND EXISTS(SELECT 1 FROM meeting_guests mg WHERE mg.tenant_id=m.tenant_id AND mg.meeting_id=m.id AND mg.revoked_at IS NULL)
  AND NOT EXISTS(SELECT 1 FROM call_seats s WHERE s.call_id=cs.id)
  AND NOT EXISTS(SELECT 1 FROM call_room_owners o WHERE o.room_id=cs.room_id)
 ON CONFLICT DO NOTHING;
UPDATE call_sessions SET epoch=epoch+1,livekit_room='ky_' || id || '_e' || CAST(epoch+1 AS TEXT)
 WHERE ended_at IS NULL AND mode='sfu_livekit' AND (
  id IN(SELECT call_id FROM call_seats WHERE session_hash='')
  OR (livekit_room IS NOT NULL AND livekit_room<>'' AND EXISTS(
   SELECT 1 FROM meetings m JOIN meeting_guests mg ON mg.tenant_id=m.tenant_id AND mg.meeting_id=m.id
   WHERE m.tenant_id=call_sessions.tenant_id AND m.room_id=call_sessions.room_id AND mg.revoked_at IS NULL)
   AND NOT EXISTS(SELECT 1 FROM call_seats s WHERE s.call_id=call_sessions.id)
   AND NOT EXISTS(SELECT 1 FROM call_room_owners o WHERE o.room_id=call_sessions.room_id))
 );
DELETE FROM call_seats WHERE session_hash='';
DELETE FROM meeting_guest_sessions;
UPDATE meeting_guests SET revoked_at = CAST(strftime('%s','now') AS INTEGER) * 1000 WHERE revoked_at IS NULL;
`

const tenantAllowMeetingGuestsPostgres = `
ALTER TABLE tenants ADD COLUMN allow_meeting_guests INTEGER NOT NULL DEFAULT 0;
INSERT INTO pending_call_evictions(tenant_id,livekit_room,peer_id,user_id)
 SELECT tenant_id,livekit_room,peer_id,user_id FROM call_seats
 WHERE session_hash='' AND livekit_room<>'' ON CONFLICT DO NOTHING;
INSERT INTO pending_call_evictions(tenant_id,livekit_room,peer_id,user_id)
 SELECT cs.tenant_id,cs.livekit_room,'',''
 FROM call_sessions cs
 JOIN meetings m ON m.tenant_id=cs.tenant_id AND m.room_id=cs.room_id
 WHERE cs.ended_at IS NULL AND cs.livekit_room IS NOT NULL AND cs.livekit_room<>''
  AND EXISTS(SELECT 1 FROM meeting_guests mg WHERE mg.tenant_id=m.tenant_id AND mg.meeting_id=m.id AND mg.revoked_at IS NULL)
  AND NOT EXISTS(SELECT 1 FROM call_seats s WHERE s.call_id=cs.id)
  AND NOT EXISTS(SELECT 1 FROM call_room_owners o WHERE o.room_id=cs.room_id)
 ON CONFLICT DO NOTHING;
UPDATE call_sessions SET epoch=epoch+1,livekit_room='ky_' || id || '_e' || CAST(epoch+1 AS TEXT)
 WHERE ended_at IS NULL AND mode='sfu_livekit' AND (
  id IN(SELECT call_id FROM call_seats WHERE session_hash='')
  OR (livekit_room IS NOT NULL AND livekit_room<>'' AND EXISTS(
   SELECT 1 FROM meetings m JOIN meeting_guests mg ON mg.tenant_id=m.tenant_id AND mg.meeting_id=m.id
   WHERE m.tenant_id=call_sessions.tenant_id AND m.room_id=call_sessions.room_id AND mg.revoked_at IS NULL)
   AND NOT EXISTS(SELECT 1 FROM call_seats s WHERE s.call_id=call_sessions.id)
   AND NOT EXISTS(SELECT 1 FROM call_room_owners o WHERE o.room_id=call_sessions.room_id))
 );
DELETE FROM call_seats WHERE session_hash='';
DELETE FROM meeting_guest_sessions;
UPDATE meeting_guests SET revoked_at = CAST(FLOOR(EXTRACT(EPOCH FROM NOW()) * 1000) AS BIGINT) WHERE revoked_at IS NULL;
`
