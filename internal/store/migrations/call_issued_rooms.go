package migrations

// callIssuedRoomsSchema (migration 85) records, per single-mode LiveKit room, the users handed a
// join token for it, until the room is confirmed deleted (store call_removal.go).
const callIssuedRoomsSchema = `
CREATE TABLE call_issued_rooms (
 tenant_id VARCHAR(64) NOT NULL,
 livekit_room VARCHAR(255) NOT NULL,
 user_id VARCHAR(64) NOT NULL,
 room_id VARCHAR(64) NOT NULL,
 call_id VARCHAR(64) NOT NULL,
 PRIMARY KEY(tenant_id,livekit_room,user_id)
);
CREATE INDEX idx_call_issued_rooms_user ON call_issued_rooms(user_id,tenant_id);
CREATE INDEX idx_call_issued_rooms_call ON call_issued_rooms(call_id,tenant_id);
`

// callIssuedServerSchema (migration 86) names the LiveKit server each single-mode room is on, as
// rtc.ServerID writes it, so its retirement is confirmed only by that server. An empty one is a
// room an older version recorded, on a server nobody knows now: its queued retirement takes its
// room's record's server, and with none, only a deletion the configured server confirms or an
// operator's forget-call-server -unrecorded clears it; a "not found" defers it to retry_at (Unix
// ms on the database clock), after a pause that doubles with retries (store call_server.go).
// Older versions ignore the columns and can run against them; on PostgreSQL the ALTERs wait for
// their lock under lock_timeout, with retries.
const callIssuedServerSchema = `
ALTER TABLE call_issued_rooms ADD COLUMN sfu_server VARCHAR(255) NOT NULL DEFAULT '';
ALTER TABLE pending_call_evictions ADD COLUMN sfu_server VARCHAR(255) NOT NULL DEFAULT '';
ALTER TABLE pending_call_evictions ADD COLUMN retry_at BIGINT NOT NULL DEFAULT 0;
ALTER TABLE pending_call_evictions ADD COLUMN retries INTEGER NOT NULL DEFAULT 0;
`
