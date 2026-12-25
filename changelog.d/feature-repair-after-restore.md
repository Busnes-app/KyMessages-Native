Added

- **After a restore, encryption goes on without resetting identities.** Each device puts back the newest signed list of its owner's devices, the checked colleagues and, if the backup is older than it, the encryption identity itself. It also starts new keys for sending and fills up the key backup once more. If the last sign-in is too old for that, the app asks to confirm it's you. Update the apps after a restore. Bot owners check their bots' devices again, as after a new token. See `docs/RESTORE.md`. No migration.
