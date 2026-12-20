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
