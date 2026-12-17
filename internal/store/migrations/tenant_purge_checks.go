package migrations

// tenantPurgeChecksSchema supports erasure through the bucket lifecycle (hosted):
//   - tenants.purge_check_after spaces a deleted org's purge checks, so its prefix is not
//     re-listed on every run while the lifecycle has not removed its objects;
//   - tenants.purge_started_at starts the upload settle window: no upload queued before the
//     deletion may still publish when the purge confirms the prefix empty;
//   - pending_blob_deletes.uploader_id keeps who uploaded each queued blob, independent of the
//     entry's owner or sweep lease, so every affected person's erasure waits for it.
const tenantPurgeChecksSchema = `
ALTER TABLE tenants ADD COLUMN purge_check_after BIGINT NOT NULL DEFAULT 0;
ALTER TABLE tenants ADD COLUMN purge_started_at BIGINT NOT NULL DEFAULT 0;
ALTER TABLE pending_blob_deletes ADD COLUMN uploader_id TEXT NOT NULL DEFAULT '';
CREATE INDEX pending_blob_deletes_uploader ON pending_blob_deletes(tenant_id, uploader_id);
`
