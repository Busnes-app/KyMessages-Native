package migrations

// Push ringing (spec 2026-12-11 §4.3): one call_rings row per rung device and its outbox
// rows in push_wakes. No FK to sessions or calls: a ring and its end outlive both on purpose.
// wake_sealed and target_snapshot_sealed hold v1: AES-GCM values, NULLed once a wake is
// sent, dropped or expired. Timestamps are Unix milliseconds.
const callRingsSchema = `
CREATE TABLE call_rings (
    id VARCHAR(64) PRIMARY KEY,
    room_tenant_id VARCHAR(64) NOT NULL,
    caller_tenant_id VARCHAR(64) NOT NULL,
    target_tenant_id VARCHAR(64) NOT NULL,
    room_id VARCHAR(64) NOT NULL,
    call_generation VARCHAR(64) NOT NULL,
    caller_user_id VARCHAR(64) NOT NULL,
    target_user_id VARCHAR(64) NOT NULL,
    target_session_token_hash VARCHAR(64) NOT NULL,
    video INTEGER NOT NULL DEFAULT 0,
    state VARCHAR(16) NOT NULL,
    expires_at BIGINT NOT NULL,
    created_at BIGINT NOT NULL,
    sent_at BIGINT,
    ended_at BIGINT,
    UNIQUE (call_generation, target_session_token_hash)
);
CREATE INDEX idx_call_rings_generation ON call_rings(call_generation, target_user_id);
CREATE INDEX idx_call_rings_session ON call_rings(target_session_token_hash);
CREATE INDEX idx_call_rings_open ON call_rings(expires_at) WHERE state IN ('pending', 'ringing');
CREATE INDEX idx_call_rings_ended ON call_rings(ended_at);
CREATE TABLE push_wakes (
    id VARCHAR(64) PRIMARY KEY,
    wake_hash VARCHAR(64) NOT NULL UNIQUE,
    wake_sealed TEXT,
    target_snapshot_sealed TEXT,
    lease_holder VARCHAR(128) NOT NULL DEFAULT '',
    lease_until BIGINT,
    lease_gen BIGINT NOT NULL DEFAULT 0,
    ring_id VARCHAR(64) NOT NULL,
    target_session_token_hash VARCHAR(64) NOT NULL,
    kind VARCHAR(16) NOT NULL,
    send_after BIGINT NOT NULL,
    attempts INTEGER NOT NULL DEFAULT 0,
    sent_at BIGINT,
    expires_at BIGINT NOT NULL,
    UNIQUE (ring_id, kind)
);
CREATE INDEX idx_push_wakes_due ON push_wakes(send_after) WHERE sent_at IS NULL AND wake_sealed IS NOT NULL;
CREATE INDEX idx_push_wakes_session ON push_wakes(target_session_token_hash);
CREATE INDEX idx_push_wakes_expires ON push_wakes(expires_at);
`
