Before you update

- **`kymessages invalidate-grants` needs stopped servers.** In multi-tenant mode it now takes `-replicas-stopped`, which confirms that every replica is stopped, as `resume-storage-reports` does. Otherwise it refuses while KyMessages runs against the database; after a crash it waits up to half a minute. Change scripts that call it.
