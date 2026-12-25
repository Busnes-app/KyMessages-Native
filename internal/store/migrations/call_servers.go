package migrations

// callServersSchema (migration 91) lets a hosted cell have several call servers with one of them
// active (store call_servers.go). call_server_state is one row: the active server, its state and
// a generation that rises with every successful command, with the command that set it and the last
// passed test call. A hosted call and its queued room retirements name the server and generation
// they were opened in; call_server_fences records that a server's rooms from before a generation
// are gone. A seat names those of the room it has a ticket for: its call may have moved on since.
// The trigger that takes the seats of an ended session (migration 64) hands them on. All empty with
// one configured server (KY_LIVEKIT_URL). Older versions ignore it.
const callServersSchema = `
CREATE TABLE call_server_state (
 id INTEGER PRIMARY KEY CHECK (id = 1),
 server VARCHAR(64) NOT NULL DEFAULT '',
 state VARCHAR(16) NOT NULL DEFAULT 'closed',
 generation BIGINT NOT NULL DEFAULT 0,
 command VARCHAR(255) NOT NULL DEFAULT '',
 tested_generation BIGINT NOT NULL DEFAULT 0,
 tested_at BIGINT NOT NULL DEFAULT 0
);
INSERT INTO call_server_state (id) VALUES (1);
CREATE TABLE call_server_fences (
 server VARCHAR(64) PRIMARY KEY,
 generation BIGINT NOT NULL
);
ALTER TABLE call_sessions ADD COLUMN sfu_server VARCHAR(64) NOT NULL DEFAULT '';
ALTER TABLE call_sessions ADD COLUMN sfu_generation BIGINT NOT NULL DEFAULT 0;
ALTER TABLE call_seats ADD COLUMN sfu_server VARCHAR(64) NOT NULL DEFAULT '';
ALTER TABLE call_seats ADD COLUMN sfu_generation BIGINT NOT NULL DEFAULT 0;
ALTER TABLE pending_call_evictions ADD COLUMN sfu_generation BIGINT NOT NULL DEFAULT 0;
`

const callServersSQLite = callServersSchema + `
DROP TRIGGER call_seats_session_revoked;
CREATE TRIGGER call_seats_session_revoked BEFORE DELETE ON sessions BEGIN
 INSERT INTO pending_call_evictions(tenant_id,livekit_room,peer_id,user_id,sfu_server,sfu_generation)
 SELECT p.tenant_id,p.livekit_room,p.peer_id,p.user_id,p.sfu_server,p.sfu_generation FROM call_seats p
 JOIN call_sessions c ON c.id=p.call_id AND c.tenant_id=p.tenant_id AND c.room_id=p.room_id
 WHERE p.session_hash=OLD.token_hash AND p.user_id=OLD.user_id AND p.livekit_room<>''
 ON CONFLICT DO NOTHING;
 UPDATE call_sessions SET epoch=epoch+1,livekit_room='ky_' || id || '_e' || CAST(epoch+1 AS TEXT)
 WHERE ended_at IS NULL AND mode='sfu_livekit' AND livekit_room IS NOT NULL AND livekit_room<>''
 AND id IN(SELECT call_id FROM call_seats WHERE session_hash=OLD.token_hash AND user_id=OLD.user_id);
 DELETE FROM call_seats WHERE session_hash=OLD.token_hash AND user_id=OLD.user_id;
END;`

const callServersPostgres = callServersSchema + `
CREATE OR REPLACE FUNCTION revoke_session_call_seats() RETURNS trigger LANGUAGE plpgsql AS $$
DECLARE p RECORD;
BEGIN
 FOR p IN DELETE FROM call_seats WHERE session_hash=OLD.token_hash AND user_id=OLD.user_id
 RETURNING tenant_id,call_id,peer_id,user_id,livekit_room,sfu_server,sfu_generation LOOP
  IF p.livekit_room<>'' THEN
   INSERT INTO pending_call_evictions(tenant_id,livekit_room,peer_id,user_id,sfu_server,sfu_generation)
   VALUES(p.tenant_id,p.livekit_room,p.peer_id,p.user_id,p.sfu_server,p.sfu_generation) ON CONFLICT DO NOTHING;
  END IF;
  UPDATE call_sessions SET epoch=epoch+1,livekit_room='ky_' || id || '_e' || CAST(epoch+1 AS TEXT)
  WHERE id=p.call_id AND tenant_id=p.tenant_id AND ended_at IS NULL AND mode='sfu_livekit'
  AND livekit_room IS NOT NULL AND livekit_room<>''
  AND EXISTS(SELECT 1 FROM tenants WHERE id=p.tenant_id AND status<>'deleted');
 END LOOP;
 RETURN OLD;
END $$;`
