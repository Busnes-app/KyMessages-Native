Fixed

- **A username is free again when KyIdentity gives it to somebody else.** An account that was removed or disabled kept its username, so a new person with that name could be refused for good. The new person now gets the name, and the old account shows as `removed:` and its ID until the person is enabled again; what they wrote keeps their name. Accounts in use, paused ones and local ones are never touched. Each takeover is in the audit log (`sso.username_freed`), without names. Nobody can choose a username that begins with `removed:`. No migration.
