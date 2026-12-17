package migrations

// tenantPurgeChecksSchema supports erasure through the bucket lifecycle (hosted):
//   - tenants.purge_check_after spaces a deleted org's purge checks, so its prefix is not
//     re-listed on every run while the lifecycle has not removed its objects;
//   - tenants.purge_started_at starts the upload settle window: no upload queued before the
//     deletion may still publish when the purge confirms the prefix empty;
//   - pending_blob_deletes.uploader_id keeps who uploaded each queued blob, independent of the
//     entry's owner or sweep lease, so every affected person's erasure waits for it.
//
// Queued deletes written before this version name no uploader. The uploader is filled in from a
// retained copy or a live attachment row of the same key where one survives; the rest stay empty,
// which means unknown: until such an entry is confirmed gone, no erasure in its org completes.
// An older replica in a rolling upgrade also writes empty uploaders, with the same effect.
const tenantPurgeChecksSchema = `
ALTER TABLE tenants ADD COLUMN purge_check_after BIGINT NOT NULL DEFAULT 0;
ALTER TABLE tenants ADD COLUMN purge_started_at BIGINT NOT NULL DEFAULT 0;
ALTER TABLE pending_blob_deletes ADD COLUMN uploader_id TEXT NOT NULL DEFAULT '';
UPDATE pending_blob_deletes SET uploader_id = COALESCE(
 (SELECT v.uploader_id FROM retained_attachment_versions v WHERE v.tenant_id = pending_blob_deletes.tenant_id AND v.blob_key = pending_blob_deletes.blob_key AND v.uploader_id <> '' LIMIT 1),
 (SELECT a.uploader_id FROM attachments a WHERE a.tenant_id = pending_blob_deletes.tenant_id AND a.blob_key = pending_blob_deletes.blob_key AND a.uploader_id <> '' LIMIT 1),
 '');
CREATE INDEX pending_blob_deletes_uploader ON pending_blob_deletes(tenant_id, uploader_id);
`
