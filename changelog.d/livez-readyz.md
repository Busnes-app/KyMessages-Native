Added

- **`/livez` and `/readyz` for probes.** `/livez` says that the process answers. `/readyz` now also looks at the database and answers 503 `database_down` once it has not answered for 30 seconds, so a short failover takes no server out of service. Use them instead of `/api/settings`.
