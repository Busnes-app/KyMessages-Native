Changed

- **Multi-tenant: KyIdentity decides at each sign-in who is an administrator.** A person of the staff organization with the app role `kymessage.admin` is one, wherever that role stands in the list; without it they are an ordinary user again. Directory updates no longer change the role. Give your administrators this app role in KyIdentity before you update, and stop all old servers first: old and new ones side by side would change the role back and forth. No migration.
- **A two-step sign-in reset that arrives late leaves newer sign-ins alone.** When KyIdentity says when the reset happened (`ky_event_at`), only what was signed in with up to then ends. Without that time everything ends, as before. No migration.
