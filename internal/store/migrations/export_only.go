package migrations

// Migration 89 marks export-only sessions, and records at which directory revision KyIdentity let an
// org's members export. A revision, not a flag: a replica of an older version that stores a newer
// snapshot leaves the column alone, and the permission then no longer matches the snapshot.
const exportOnlySchema = `
ALTER TABLE sessions ADD COLUMN export_only INTEGER NOT NULL DEFAULT 0;
ALTER TABLE tenant_directory ADD COLUMN export_revision BIGINT NOT NULL DEFAULT 0;
`
