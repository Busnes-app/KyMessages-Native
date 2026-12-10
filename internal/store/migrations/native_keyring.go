package migrations

const nativeKeyringFlowsAndRevocationsSchema = `
CREATE TABLE sso_native_flows (
    state VARCHAR(64) PRIMARY KEY,
    nonce VARCHAR(64) NOT NULL,
    code_challenge VARCHAR(64) NOT NULL,
    keyring_pk_hash VARCHAR(64) NOT NULL,
    redirect_uri TEXT NOT NULL,
    prefix_leaf VARCHAR(64) NOT NULL,
    prefix_mid VARCHAR(64) NOT NULL,
    prefix_agg VARCHAR(64) NOT NULL,
    created_at BIGINT NOT NULL,
    expires_at BIGINT NOT NULL
);
CREATE INDEX idx_sso_native_flows_expires ON sso_native_flows(expires_at);
CREATE INDEX idx_sso_native_flows_leaf ON sso_native_flows(prefix_leaf, created_at);
CREATE INDEX idx_sso_native_flows_mid ON sso_native_flows(prefix_mid, created_at);
CREATE INDEX idx_sso_native_flows_agg ON sso_native_flows(prefix_agg, created_at);

CREATE TABLE session_revocations (
    token_hash VARCHAR(64) PRIMARY KEY,
    revoked_at BIGINT NOT NULL,
    expires_at BIGINT NOT NULL,
    expired INTEGER NOT NULL DEFAULT 0,
    user_id TEXT NOT NULL DEFAULT '',
    sso_sid TEXT NOT NULL DEFAULT ''
);
CREATE INDEX idx_session_revocations_user ON session_revocations(user_id);
CREATE INDEX idx_session_revocations_expires ON session_revocations(expires_at);
`
