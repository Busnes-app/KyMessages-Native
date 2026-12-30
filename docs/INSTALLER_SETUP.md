# KyMessages installer boundary

Run `/app/kymessages apply-setup --file /app/data/installer/bundle.json` inside the selected
running container (any absolute path; stock Compose's writable data directory is `/app/data`).
`--check` compares retained authority/config and its runtime snapshot without audits, account
changes, migrations, or key creation. `--capabilities` reads no configuration. The setup CLI reads
`KY_DATA_DIR` (default `./data`); it must match the running server.

## With the stock Compose files

A refusal prints `product setup refused or is busy (a refusal's reason is in the server log: ...)`;
`docker logs kymessages` shows `[INSTALLER] setup refused: <reason>`. Each start re-applies the
stored setup, so a conflicting environment override added later stops the server with
`Installer configuration unavailable: ...`. Setup refuses to replace an operator's explicit choice:

- Leave `KY_SCIM_ENABLED`, `KY_SCIM_TOKEN`, `KY_BACKUP_KEEP`, and `KY_BACKUP_DEPOSIT_INTERVAL`
  unset in `.env`; Compose passes them only when set. Setup turns inbound SCIM off.
- `KY_KYIDENTITY_ISSUER`, `KY_KYIDENTITY_CLIENT_ID`, `KY_KYIDENTITY_SECRET`, and
  `KY_KYIDENTITY_HMAC_SECRET` must be unset or equal to the setup's values.
- `KY_BACKUP_DIR` is `/app/backups`, the container's writable backup location; a setup
  `backup.directory` must be `/app/backups` or omitted.
- Leave `KY_TENANCY_MODE` unset or set it to `single`. Startup refuses `multi` until the
  tenancy build is complete. A database already locked to `multi` also refuses to start with
  this release. Preserve its data and its `tenancy.mode` setting for a release that supports it.
- KyPost and KyCalendar pair automatically through KyIdentity's suite directory. To pin a pair
  instead, set `KY_KYPOST_URL` + `KY_KYPOST_SECRET_FILE` (or `KY_KYCALENDAR_URL` +
  `KY_KYCALENDAR_SECRET_FILE`) together: an `https://host[:port]` origin and a file holding at
  least 32 bytes. `GET /api/admin/kypost` and `/api/admin/kycalendar` show the pair's state,
  never its secret.

## Setup bundle contract (`ky.product-setup/1`)

The common `ky.product-setup/1` service name is `kymessage`, distinct from the default product and
capsule name `KyMessages`. Inputs include:

- `setupId` UUID
- `sso`: canonical HTTPS issuer, client ID, protected absolute client/directory credential paths,
  and exact callback URL (`<KY_APP_URL>/api/sso/kyidentity/callback`)
- At least one dedicated `admins` identity and optional `everyday` identities, each with exact
  issuer, subject, and a valid unique username.

Credential files must be process-owned regular `0600` files; inputs carry file paths, never
plaintext secrets. Use a dedicated OIDC client with assigned users only and a directory webhook
that emits app role `kymessage.admin` for console administrators.

Configuration, new subjects, ownership, and native SQL audit commit atomically in one transaction.
Existing account names/subjects and conflicting configuration are refused, never adopted. The
setup envelope is immutable; a rerun inspects it without creating duplicate accounts or audits.
A drifted, offboarded, or missing owned identity requires explicit operator resolution and is
never silently repaired.

Committed configuration awaiting runtime activation reports `pending: activation/restart`.
`apply-setup --restart` requests a graceful server shutdown over private IPC so HTTP requests,
WebSocket connections, and detached work drain cleanly before the container restart policy brings
the server back up. KyQuickStart verifies the activated snapshot before reporting success.

## Authentication, directory sync & revocation

- Sign-in requires a verified OIDC ID token matching the exact owned issuer, subject, username,
  and role. Global admin claims, email, and username alone do not grant console access.
  Missing protected credential files fail closed.
- Independent local recovery administrators retain their native login and mandatory password
  replacement rules in single-tenant deployments.
- `POST /api/installer/directory` (and `/api/sso/kyidentity/sync`) accepts signed SCIM User
  desired-state events. Canonical positive `meta.version` revisions and body/event
  digests are stored transactionally so exact retries are idempotent and stale/conflicting
  revisions fail cleanly (422). A temporary failure answers 503 with `Retry-After`; the same delivery
  may be sent again.
  So does a missing or unreadable setup, directory record or credential on this server, or an
  assigned account whose sign-in was changed here, and the event applies once that is repaired. A
  removal applies whatever role the account has here now, or if it is gone; only giving access needs
  the account and the role setup assigned. The log then names the cause: `setup missing`, `setup
  unreadable`, `credential unavailable`, `retained state unreadable` or `store failed`.
- Offboarding (`active: false` / deletion) and `user.mfa_reset` immediately
  revoke active sessions, MFA challenges, device pairings, Web Push subscriptions, and live
  WebSocket connections in the same revocation flow, preventing in-flight sign-ins or pairings
  from minting grants afterwards. After `user.mfa_reset` the sessions answer `session_expired`, so apps
  keep their data and only sign in again; with `ky_event_at`, when the reset happened, sign-ins from more than 10 seconds later stay. Deletion retains `deleted` status permanently; later activation
  is refused.
- `GET /api/installer/network` exposes only client address, header trust, and scheme with
  `Cache-Control: no-store`, sharing `KY_TRUSTED_PROXIES` resolution with rate limiting, sessions,
  and audit logs.

## Backups with installer credentials

Managed sealed capsules include the installer client/directory credential files and their recorded
path map (`installer/credential-paths.json`). Restore those protected files (`0600`, process-owned)
to their original locations before restarting the restored server. Both the console and the CLI
commands (`deposit`, `export-capsule`, `backup-drill`) load the stored setup and seal these
credentials; `backup-drill` exits non-zero if any check fails.
