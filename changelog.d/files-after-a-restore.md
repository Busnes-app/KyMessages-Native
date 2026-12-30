Changed

- **Multi-tenant: compare the attachments after every restore.** Files that were sent after the backup are not known to the restored database and would stay in the bucket. `kymessages adopt-attachments -replicas-stopped` reports them, and `-confirm -hide-without-row <number>` hides them, also when the bucket is still the same or the backup is older than the first file. Files of organizations that are newer than the backup are counted separately and need a second run after the first start. See `docs/RESTORE.md`. No migration.
