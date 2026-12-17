package migrations

// tenantPurgeChecksSchema spaces the org purge's checks of a deleted org whose objects the
// bucket's lifecycle has not removed yet (lifecycle erasure), so its prefix is not re-listed on
// every five-minute purge run.
const tenantPurgeChecksSchema = `
ALTER TABLE tenants ADD COLUMN purge_check_after BIGINT NOT NULL DEFAULT 0;
`
