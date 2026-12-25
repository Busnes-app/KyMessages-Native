Fixed

- **After a restore, rooms go on for apps that stayed open.** Each room continues at a much higher message number, so every app asks for the new messages; everything restored counts as read. With `room_ids`, `POST /api/v1/messages/state` tells members `lost` for a message from the time after the backup, and an export names that period. `kymessages restore` and `kymessages invalidate-grants` now also revoke all guest links: send new ones afterwards. See `docs/RESTORE.md`. No migration.
