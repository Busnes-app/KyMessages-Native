package migrations

const sessionKeyringSchema = `
ALTER TABLE sessions ADD COLUMN keyring_expected INTEGER NOT NULL DEFAULT 0;
CREATE TABLE session_keyring_bindings (
    token_hash VARCHAR(64) PRIMARY KEY,
    binding TEXT NOT NULL,
    expires_at BIGINT NOT NULL
);
`
