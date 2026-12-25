Added

- **Multi-tenant: attachments can move to another bucket.** After all files were copied there, `kymessages adopt-attachments -replicas-stopped -confirm` records their new version numbers, hides files of messages and organizations deleted before, and says what is missing. Without `-confirm` it only compares. See `docs/RESTORE.md`. No migration.
