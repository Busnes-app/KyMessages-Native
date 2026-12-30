Changed

- **The record of directory messages from KyIdentity no longer grows for good.** KyMessages remembers the ID of each message to recognise a repeat. A clean-up now notes when it first sees an ID and deletes it 14 days later. The IDs that are there before its first run stay, as do those from before a restore of KyIdentity. With a KyIdentity from before 23 December 2026 all IDs stay. What decides which message is the newest for a person always stays.
