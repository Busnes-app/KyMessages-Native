package migrations

// Migration 92 keeps what is left of each erasure: one row per room with messages of an erased
// person or bot (actor_id), and one with an empty room_id for their reactions and uploads. While
// a row is there, reads treat what it names as deleted. next_seq is where the next batch begins;
// a whole room goes with everything in it. user_erasure_state.rows_erased_at says that nothing is
// left; a restore clears it. Erasures from before removed every row at once.
const erasureRoomsSchema = `
CREATE TABLE user_erasure_rooms (
 actor_id VARCHAR(64) NOT NULL,
 room_id VARCHAR(64) NOT NULL,
 owner_user_id VARCHAR(64) NOT NULL,
 tenant_id VARCHAR(64) NOT NULL,
 whole INTEGER NOT NULL DEFAULT 0,
 next_seq BIGINT NOT NULL DEFAULT 0,
 created_at BIGINT NOT NULL,
 PRIMARY KEY (actor_id, room_id)
);
CREATE INDEX idx_user_erasure_rooms_owner ON user_erasure_rooms(owner_user_id);
ALTER TABLE user_erasure_state ADD COLUMN rows_erased_at BIGINT;
UPDATE user_erasure_state SET rows_erased_at = COALESCE(completed_at, 0);
`
