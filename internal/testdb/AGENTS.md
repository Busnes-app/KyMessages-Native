# TestDB

## Purpose
Supplies tests with an isolated, empty database configuration so the same suite runs on either supported backend.

## Ownership
Owns test-only database provisioning and teardown. Never imported by production code.

## Local Contracts
- `Config(t *testing.T) config.DatabaseConfig` returns a SQLite temp file by default.
- `SeedSQLiteTemplate(t *testing.T, cfg config.DatabaseConfig, initTemplate func(dsn string) error)` seeds a fresh SQLite file from a once-migrated in-memory template (no-op on PostgreSQL or existing files) so non-migration tests skip re-running every DDL migration.
- With `KY_TEST_POSTGRES_DSN` set, it returns a Postgres config scoped to a per-caller schema, dropped on cleanup, with bounded pool limits (`MaxOpenConns: 5`, `MaxIdleConns: 1`) and a zero-idle admin handle so parallel tests stay within `max_connections`.
- Test files must obtain database config here, never by hardcoding a driver, so CI can switch backends.

## Verification
- `go test ./...` (SQLite)
- `KY_TEST_POSTGRES_DSN=... go test -count=1 ./...` (PostgreSQL)

## Child DOX Index
None.
