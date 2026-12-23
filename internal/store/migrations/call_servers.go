package migrations

// callServersSchema (migration 91) lets a hosted cell have several call servers with one of them
// active (store call_servers.go). call_server_state is one row: the active server, its state and
// a generation that rises with every successful command, with the command that set it and the last
// passed test call. A hosted call and its queued room retirements name the server and generation
// they were opened in; call_server_fences records that a server's rooms from before a generation
// are gone. All empty with one configured server (KY_LIVEKIT_URL). Older versions ignore it.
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
ALTER TABLE pending_call_evictions ADD COLUMN sfu_generation BIGINT NOT NULL DEFAULT 0;
`
