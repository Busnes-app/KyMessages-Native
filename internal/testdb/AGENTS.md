# TestDB

## Purpose
Supplies tests with an isolated, empty database configuration so the same suite runs on either supported backend.

## Ownership
Owns test-only database provisioning and teardown. Never imported by production code.

## Local Contracts
- `Config(t *testing.T) config.DatabaseConfig` returns a SQLite temp file by default.
- `SeedSQLiteTemplate(t *testing.T, cfg config.DatabaseConfig, initTemplate func(dsn string) error)` seeds a fresh SQLite file from a once-migrated in-memory template (no-op on PostgreSQL or existing files) so non-migration tests skip re-running every DDL migration.
- With `KY_TEST_POSTGRES_DSN` set, it returns a Postgres config pointing at an isolated per-caller database (created under a test-only admin advisory lock to avoid `template1` contention and dropped with `DROP DATABASE IF EXISTS ... WITH (FORCE)` on cleanup), with bounded pool limits (`MaxOpenConns: 5`, `MaxIdleConns: 1`) so parallel tests stay within `max_connections` without changing production's global migration advisory lock.
- `MovableClock(t, cfg)` (PostgreSQL, before the store opens) returns a function that moves the clock of that test's database only.
- Test files must obtain database config here, never by hardcoding a driver, so CI can switch backends.

## Verification
- `go test ./...` (SQLite)
- `KY_TEST_POSTGRES_DSN=... go test -count=1 ./...` (PostgreSQL)

## Child DOX Index
None.
