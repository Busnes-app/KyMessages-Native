package migrations

// One native push target (FCM token or UnifiedPush endpoint) per session. The session FK
// cascade removes it whenever the session goes: logout, revocation, expiry, any 401.
// token_sealed and auth_sealed hold v1: AES-GCM values, never plaintext.
const nativePushTargetsSchema = `
CREATE TABLE native_push_targets (
    id VARCHAR(64) PRIMARY KEY,
    principal_tenant_id VARCHAR(64) NOT NULL,
    user_id VARCHAR(64) NOT NULL,
    session_token_hash VARCHAR(64) NOT NULL UNIQUE REFERENCES sessions(token_hash) ON DELETE CASCADE,
    transport VARCHAR(16) NOT NULL,
    token_sealed TEXT NOT NULL,
    p256dh TEXT NOT NULL DEFAULT '',
    auth_sealed TEXT NOT NULL DEFAULT '',
    capabilities TEXT NOT NULL,
    generation BIGINT NOT NULL,
    created_at BIGINT NOT NULL,
    updated_at BIGINT NOT NULL,
    last_ok_at BIGINT NOT NULL
);
CREATE INDEX idx_native_push_targets_user ON native_push_targets(user_id, last_ok_at);
`
