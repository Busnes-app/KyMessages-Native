Changed

- **Multi-tenant: many files at once no longer use up the server's memory.** A file kept in object storage took twice its size, for every upload and download at the same time and also when the reader had already left. It now takes its size once, and all files together at most 64 MiB, one person at most half of it and behind everyone else who waits. Others wait up to 10 seconds, then the server answers 503 with `Retry-After`; the web app asks again by itself.
- **PostgreSQL: one slow query or stuck change no longer holds the others up.** A statement ends after 2 minutes, or after waiting 10 seconds for a lock, and gives its connection back. Migrations and index builds take as long as they need. To choose other limits, set `statement_timeout` and `lock_timeout` in `KY_DB_DSN` or on the server, database or role. No migration.
- **Hosted build: hidden file versions are checked after 32 days instead of 35,** in step with the storage rule. The space of a deleted file is given back once the storage confirms that it is gone, as before.
- **Logs: a database error during sign-in, or behind "temporarily unavailable", is written as its code only.**
