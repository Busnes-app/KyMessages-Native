package migrations

// Migration 84 (perf_scale_indexes):
//   - Drop idx_messages_room_seq (redundant with UNIQUE(room_id, seq), which Postgres scans
//     backward identically) and unused idx_messages_tenant_created to cut write amplification on
//     messages inserts.
//   - Add partial index idx_e2ee_otk_available so ClaimOneTimeKey / CountOneTimeKeys hit only
//     unclaimed non-fallback keys instead of scanning tombstones.
//   - Set fillfactor = 80 on high-churn tables room_members and sessions on PostgreSQL to keep
//     cursor and session updates HOT.
const perfScaleIndexesSQLite = `
DROP INDEX IF EXISTS idx_messages_room_seq;
DROP INDEX IF EXISTS idx_messages_tenant_created;
CREATE INDEX IF NOT EXISTS idx_e2ee_otk_available ON e2ee_one_time_keys(user_id, device_id, key_id) WHERE fallback = 0 AND claimed = 0;
`

const perfScaleIndexesPostgres = `
DROP INDEX IF EXISTS idx_messages_room_seq;
DROP INDEX IF EXISTS idx_messages_tenant_created;
CREATE INDEX IF NOT EXISTS idx_e2ee_otk_available ON e2ee_one_time_keys(user_id, device_id, key_id) WHERE fallback = 0 AND claimed = 0;
ALTER TABLE room_members SET (fillfactor = 80);
ALTER TABLE sessions SET (fillfactor = 80);
`
