Fixed

- **Web: the browser keeps its encryption keys when the sign-in server was restored from a backup.** People are asked to sign in again and go on where they were, as after a session that ran out. The keys are still deleted when something else ended the session, or when another person signs in to Chat in the same browser. This needs a KyIdentity that sends `ky_restored` in its logout. Before you restore KyIdentity, update every Chat server and stop the old ones. No migration.
