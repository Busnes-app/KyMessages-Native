package migrations

// retainedVersionChecksSchema records when the hosted expiry reconciliation last read a retained
// version's bucket state, so each run takes the least recently checked rows and a version the
// lifecycle has not removed yet is not re-read every sweep.
const retainedVersionChecksSchema = `
ALTER TABLE retained_attachment_versions ADD COLUMN checked_at BIGINT NOT NULL DEFAULT 0;
CREATE INDEX retained_attachment_versions_due ON retained_attachment_versions(checked_at, retained_at);
`
