# KyMessages product definition

KyMessages is a native team chat, voice/video calling, and KyCalendar meeting server built as a
single Go binary with an embedded React/TypeScript web application (PWA). Setup and operation:
[README](../README.md). Disaster recovery: [RESTORE.md](RESTORE.md). Installer boundary:
[INSTALLER_SETUP.md](INSTALLER_SETUP.md). Reverse proxy and media networking:
[Reverse_Proxy_Networking.md](Reverse_Proxy_Networking.md).

Build native previews from source until the first release. Native releases publish attested
container images at `ghcr.io/busnes-app/kymessages`. Historical Matrix-era specifications are
archived under `docs/superpowers/`.

## Promise and audience

**Private team conversations, calls, and meetings on infrastructure you control.**

- **Single-organization deployments** run with `KY_TENANCY_MODE` unset or set to `single`,
  using SQLite or PostgreSQL. First boot locks the database to its tenancy mode.
- **Planned multi-organization deployments** use one KyIdentity org per paid plan (Personal,
  Couple, Family, Business). Enterprise gets a dedicated single-tenant install.
  This release refuses `KY_TENANCY_MODE=multi` and databases already locked to `multi`.
  The multi-tenant contracts below remain under development until the final phase of
  [the tenancy build](superpowers/specs/2026-11-23-tenancy-design.md).
  Built so far, for multi mode: migrations under a PostgreSQL lock, background jobs leased to one
  replica, secrets every replica shares, the capsule scheduler off in `multi` (PostgreSQL tooling
  backs it up), browser SSO start limits shared by every replica, a meeting ID space per
  org, and meeting guest sessions in PostgreSQL, and attachments stored per org on one shared
  volume. Room-routed calls and owner recovery are implemented under the startup gate; hosted media qualification is pending. Each org's attachments count against its
  KyIdentity storage pool; a full pool refuses new attachments only ("Your plan's storage is
  full"), never reading, deleting, text or calls. While KyIdentity cannot be reached, attachments
  are accepted up to the last known limit for 24 hours. Object storage is not built.
- **Invite-only:** accounts come from KyIdentity (OIDC + signed directory sync webhooks) or local
  admin provisioning in single-tenant mode. No public sign-up. External guests can join only
  scheduled or instant meeting rooms through time-bounded guest links with host-approved lobby
  admission.
- **Ky-integrated:** KyIdentity sign-in and real-time offboarding, KyCalendar meeting room sync,
  KyRecovery sealed server backups, and the KyMessages operator console.

## What ships

**Messaging & realtime.**
- Direct messages, group channels, threads, reactions, mentions (`@username`, `@here`, `@channel`),
  typing indicators, read receipts, unread badges, and message search that runs on the device: each
  browser indexes the messages it has read in IndexedDB, encrypted at rest, and deletes the index
  with its encryption keys (below). A browser finds only what it has read. The server has no search endpoint.
- The web app keeps a message, encrypted in the browser, until the server confirms it. After a
  reload it goes out by itself within 5 minutes of pressing Send; later, when it was refused or not
  encrypted yet, or when someone was added to the conversation since, it waits for Retry or Dismiss. Sign-out deletes what is kept. Edits, the Android app and
  guests in a meeting keep nothing; a guest is asked before leaving mid-send.
- Room messages and edits are end-to-end encrypted by the web client (Olm + Megolm, E2 of
  `docs/superpowers/specs/2026-11-22-e2ee-design.md`): each browser is a device with its own
  keys, members' sessions may post only `e2ee_room_v1` envelopes, and the server stores
  ciphertext it cannot open. Bots are devices too (E4): the server refuses plaintext from
  everyone, and a bot's device gets room keys only once its owner vouches for it ("Your bots",
  after comparing the code the bot shows); its messages read "Bot, verified by its owner".
  Files and thumbnails are encrypted in the browser (E5). Older messages show "Sent before
  encryption" (a bot's older ones "Not encrypted (bot)"), older files "File not encrypted";
  meeting guests cannot read members' messages. Not released: no encryption
  release is published until E1-E5 ship together. E3 now shares room keys only with devices
  signed by the member's pinned master identity and present on its signed device list;
  an unverified device cannot send new encrypted messages. Because the server cannot read
  an encrypted message, the `mentions` notification mode does not fire for one.
- Unreleased E3 identity/recovery: hybrid ML-DSA-65 + Ed25519 master signatures, tenant-bound
  device verification, colleague fingerprint pins, a recovery key, X-Wing sealed session-key
  backups and two-layer QR device transfer. The server stores public keys and ciphertext only;
  private master and backup seeds stay on verified devices, wrapped under the recovery key.
  A member with a KyIdentity account signs a lost device out there, under "Where you are signed in":
  it can then no longer read or send anything new here, and signing out that one device is enough
  ("Verify a device" says so).
  The screens that set up encryption say that it has not been independently audited.
  Native and browser crypto use the ky-primitives version pinned in `go.mod`; both browser cores build from source.
- Unreleased E7 post-quantum room keys: each browser device's X-Wing (ML-KEM-768 + X25519) key
  is vouched for by the master key, and room keys sent to it are sealed to that key inside Olm,
  so recorded key mail stays closed to someone who later breaks X25519. Bots verify these
  devices; a bot's own X-Wing key is still to come (spec §3.2).
- Export: a member can save the messages and files of the rooms they are in as zip files with pages
  to read and JSON for other programs, opened in their browser (Preferences; administrators:
  Settings). A new browser reads the history with the hosted account's key, without becoming a
  device. What cannot be read is listed; rooms the member has left are not included.
- Native WebSocket fan-out (`/api/v1/ws`) with presence and immediate revocation disconnects.
- File and image attachments stored on local disk (`KY_ATTACHMENTS_DIR`) with SHA-256 content
  hashing, per-upload/per-user/per-tenant quotas, inline image thumbnails, and encrypted backup
  mirroring. Known limit: if deleting a message is interrupted right after its rows are removed,
  its files can no longer be downloaded but can stay on the server's disk (#177).
- Incoming room webhooks are removed: rooms are becoming end-to-end encrypted, and the server cannot
  encrypt for a webhook. `/api/v1/webhooks/in/{id}` answers `410 gone` to every sender; integrations
  post through a bot (Bots & Agents). Migration 52 left an audit row (`webhook.removed`) per live
  webhook.

**Voice, video & KyCalendar meetings.**
- Hybrid calling: direct peer-to-peer WebRTC (signaled over `/api/v1/ws`) for 1:1 / small calls,
  with optional LiveKit SFU (`KY_LIVEKIT_URL`, `KY_LIVEKIT_API_KEY`, `KY_LIVEKIT_API_SECRET`) for
  larger group calls and automatic escalation. A direct call that a network blocks ends after about
  20 seconds, or after 50 when nobody answers it, and says why; `kymessages blocked-calls` shows per day how many direct calls
  two people tried, how many of them that were, their share and the pairs of people, without names (both in single mode too). In multi mode a direct call takes 4 people with video or 6
  with voice only (`KY_CALL_DIRECT_MAX_VIDEO`, `KY_CALL_DIRECT_MAX_VOICE`); LiveKit calls are not
  limited by this, and a camera that needs the move there stays off until it worked. A hosted cell can
  have several call servers (`KY_CALL_SERVERS_FILE`), one active, switched by hand with
  `kymessages call-server` after a test call ([Call_Servers.md](Call_Servers.md)). In multi mode
  an app must state that it knows these rules, or it is told to reload or update. The web app says
  before an account's first call, to guests before they join, and to members
  when a guest is in the call, that people in a direct call can see each other's IP address.
- KyCalendar meeting sync (`PUT`/`DELETE /api/meetings/{id}`, signed with the KyCalendar pair secret, contract B: organizer as `sub` + `issuer`)
  creates meeting-scoped rooms with scheduled time windows, attendee resolution, and external
  guest links (`/api/meet/{token}`) gated by an interactive waiting-room lobby.
- Chat from mail and calendar: `POST /api/suite/chat` (`kypost.chat.open`, `kycalendar.chat.open`)
  answers a same-org colleague's `#dm=<user id>` link, which the PWA opens as a direct message.
  Signed suite requests carry `org_id` only in `KY_TENANCY_MODE=multi`, and every event ID is
  recorded in a shared replay ledger (`suite_replay_events`). Contract:
  [the tenancy spec §4](superpowers/specs/2026-11-22-tenancy-design.md).
- Coarse colleague status for mail and calendar: `POST /api/suite/presence/lookup` (up to 50
  same-org people), fed by KyPost out-of-office (`/out-of-office`), KyCalendar busy blocks
  (`/calendar`) and the user's own switch and manual status (`/me`). Sharing off hides the user
  and drops every input; reply text, event titles and last-active times are never stored.
- Instant meetings (`POST /api/v1/meetings`) and room guest invite links
  (`POST /api/v1/rooms/{id}/meeting/guest-link`) for ad-hoc external calls.

**Web Push notifications & PWA.**
- Installable Progressive Web App with a service worker (`web/public/sw.js`) and RFC 8291/8292
  Web Push delivery (`internal/push`) using a self-generated or operator-supplied VAPID P-256 key
  (`data/vapid.key` or `KY_VAPID_PRIVATE_KEY`, `KY_VAPID_SUBJECT`; disable with
  `KY_PUSH_ENABLED=false`).
- Hosted, a message's notification says only "New message", and an incoming call's names the caller.
  Self-hosted, a message's names its sender, and the room if the user chose that in this browser.
- Per-room notification preferences (`all`, `mentions`, `mute`), push subscription management
  (`/api/v1/push/*`), and automatic pruning of stale `404`/`410` browser endpoints.
- Only current room members with active human accounts in an active org get a push. A message's
  sender and room, and the text "New message" (never its content), pass through the browser
  vendor's push service, encrypted to
  the browser (RFC 8291). Signing out, offboarding, org suspension and a restore remove
  subscriptions.
- Native Chat apps can be rung for incoming calls (spec 2026-12-11): a member's call start
  wakes the other members' registered devices with an opaque `{"w":"..."}` push (FCM on the
  hosted cell, UnifiedPush through the Web Push sender), and the app claims the wake to learn
  who is calling. Guests and bots never ring; browsers are unchanged.

**Sign-in, tenancy & offboarding.**
- Somebody who opens Chat seconds after their organization was made is signed in: the server then
  reads KyIdentity's organization list at once. When the list can't be read, a page says that the
  organization is being set up and goes on by itself; after 3 minutes it offers "Try again".
- KyIdentity back-channel logout (`POST /api/sso/kyidentity/logout`) ends one IdP session
  and its paired-device sessions and bound notification registrations by `sid`, or all of a
  subject's sessions when `sid` is omitted.
  Shared replay records and issuance fences work across replicas, including a first sign-in
  whose local account has not yet been provisioned. Configure this URI on the
  OAuth client. Existing sessions, pairings and notification registrations stay on upgrade.
  Legacy sessions have no IdP sid: a sid logout also ends every unbound session for its verified
  subject and org. New suite sign-ins require and retain the IdP sid.
- Signed `user.mfa_reset` ends sessions, MFA challenges, device pairings and push
  subscriptions even when role/status are unchanged or a newer profile event arrived first. The
  sessions end as expired: the apps keep their data and ask for a new sign-in. A reset that says when
  it happened (`ky_event_at`) leaves sign-ins from more than 10 seconds later alone. A changed role (directory, SCIM or hosted
  sign-in) ends them the same way.
- A browser deletes its encryption keys, unsent messages and search index when something ended its
  session: a sign-out, "Revoke sessions", a new password, two-step sign-in or another role; at the
  latest when it next opens Chat, also when that is by a new sign-in. When the session only ran out (hosted: 8 hours idle or 24 hours;
  self-hosted: 7 days) or the org is paused, it keeps them, hosted for 30 days by the server's clock, so
  signing in again goes on with the same device. Self-hosted there is no time limit: no keyring brings the
  key back there. Another person signing in there deletes them before Chat opens. A browser that cannot learn the reason
  (its cookies are gone, the server was restored) keeps them the same way. Until a deletion that is due has
  worked, Chat does not open in that browser and says so. The push subscription and the choice to show
  room names in notifications go with them.
  Its cookies stay 30 days longer than the session, also after a sign-out, hosted and self-hosted, and open
  nothing by then. Signing in again in the same browser replaces its session: one browser has one.
  Reset replay is tracked independently so a duplicate preserves subsequent sign-ins. Reset, deletion and installer-managed
  directory events compare the account's org binding before acting.
- Primary sign-in via KyIdentity OIDC (`KY_KYIDENTITY_*`) with PKCE and step-up freshness checks
  for privileged console actions.
- Signed KyIdentity directory webhooks (`POST /api/sso/kyidentity/sync`) synchronize user creation,
  profile updates, deactivation, deletion, MFA resets, and — in `KY_TENANCY_MODE=multi` — org
  lifecycle events (`org.suspended`, `org.unsuspended`, `org.deleted`). Each carries KyIdentity's
  per-org `revision`; one at or below the last applied revision changes nothing, so a delayed
  event never undoes a newer one, and deletion is never undone. Tenant status is read from the
  primary database, never a read replica.
- Deactivating or deleting an account, or deleting an org, immediately revokes sessions, push
  subscriptions and active WebSocket connections. An org that is only suspended, scheduled for
  deletion or otherwise not active is blocked just as completely (API calls, WebSockets, calls,
  push, guest meeting links), but its members' sessions stay: they work again, within their normal
  lifetime, once the org is active. Bot tokens end with the suspension; owners issue new ones
  after a resume.
- Turning KyMessages off in KyIdentity, for an org or for everyone (`ky_reason: "org_not_active"` on
  each person's directory update, either mode), blocks each person the same way and keeps their
  sessions until it is on again. A logout with that reason that finds neither the org nor the person
  blocked yet ends the sessions it names as expired, so they are refused even if the update is late or lost. Bots differ: turning it off for one org also makes the org not active,
  which ends its bot tokens, while turning it off for everyone only pauses them. Losing access for the person's own reasons still revokes.
- No new session, MFA challenge or pairing is issued to an inactive org, including one in flight
  when the suspension lands. Org suspension or deletion also ejects that org's meeting guests, waiting or admitted, from the
  lobby, their sockets and their calls on every server instance.
- In `KY_TENANCY_MODE=multi`, KyIdentity's org list is the authority for each org's status: every
  replica re-reads it in full at start and daily, and incrementally every 5 minutes. An org listed
  as `deleted` has all its data purged (blobs, then rows); the org record stays so it cannot come
  back. The purge waits until all the org's sessions have ended. If that takes over an hour, the
  log says `[TENANCY] ALERT: deleted org <id> has waited <time>` every 5 minutes: look for
  `[TENANCY] ALERT: org <id> stays offline`, which gives the cause, since none of that org's data is
  removed until it is solved. The other orgs are not affected. When the sync itself has failed for
  5 minutes, `/readyz` says `"tenancy_sync":"failing"` (still 200; at 24 hours it answers 503): watch
  for that text. An org the list stops naming is held offline with its data kept, never purged, and a
  sanity guard stops a short or empty list from taking many orgs offline.
- Probes: `/livez` for liveness (the process answers) and `/readyz` for start-up and readiness. `/readyz` answers
  503 `database_down` once the database has not answered for 30 seconds. `/api/settings` is no probe:
  it hides database errors and answers 200 when the directory is out of date.
- In `KY_TENANCY_MODE=multi`, KyIdentity's `user.erased` (a member used Delete everything) deletes
  that person's data: account, bots, attachments, and owned rooms or DMs nobody else uses.
  Shared rooms pass to their longest-standing room admin, else longest-standing member; other
  members' messages and files stay. Disabled members retain their shared content. Their messages in
  rooms others still use stay as "deleted message" tombstones with no text, name or files.
  All of it is hidden at once; the rows then go in batches, which takes minutes for hundreds of
  thousands of messages and goes on by itself. If one takes over an hour, `/readyz` says
  `"erasures":"overdue"` (still 200) and the log says `[ERASURE] ALERT`.
  An opaque subject tombstone permanently prevents reprovisioning, including a subject this
  install never held. Restore reconciliation applies erasures before admitting listed orgs. A
  sign-in with an `export_only` token (the org is scheduled for deletion, or suspended while
  KyIdentity's directory says `export: true` for it; KyMessages still on for it either way) signs an existing member
  in for one hour, only to read their own rooms, files and key backup for an export in the browser.
- In `KY_TENANCY_MODE=multi`, every user account is bound immutably to `(sub, org_id)`, tokens or
  webhooks without `org_id` are refused, cross-org `org_id` reassignment is rejected with HTTP 409
  and audited (`sso.org_mismatch`), and inbound SCIM (`/scim/v2/*`) is forced off (404).
- In `KY_TENANCY_MODE=multi`, customer orgs have no administrators. The app role
  `kymessage.admin` in KyIdentity makes an administrator, only in the staff org named by
  `KY_STAFF_ORG_ID` (unset: no administrators). Each sign-in decides it anew, so giving or taking
  the role works from the next sign-in, which ends the earlier ones; and the console refuses any account bound to another org or to an inactive
  staff org. Per-org pages (Agents, Media policy) need a staff-org administrator and answer 403
  to an account with no org. Multi-mode sign-in redirects to Krotri Account and exposes no local
  password routes. The audit log is install-wide, so
  staff can see the usernames of every org's members in it. The console shows no message content.
- Single-tenant web sign-in asks for email when KyIdentity is configured. Addresses on suite
  domains can continue to KyIdentity with an email hint or explicitly use a local password.
  Other domains go to the regular username/password form. Without KyIdentity configuration,
  the original form stays in place. Local operator login retains mandatory initial password
  replacement and optional TOTP MFA with recovery codes.

**Agents (bots).**
- Admins can provision native bot/agent accounts (`agent-<name>`) owned by an organization member,
  minting one-time scoped bearer tokens with generated skill configs for supported agent runtimes.
- A bot reads and posts through `agent-skill/kymessages/scripts/kybot.py` (vodozemac and
  `cryptography`), an end-to-end encrypted device whose keys stay with the bot; its owner vouches
  for each device with their master key, and revoking the bot removes its devices.
- Agents inherit their owner's organization (`org_id`), follow their owner's offboarding state,
  auto-expire after 90 days of inactivity, and cannot join voice/video calls.
- A bot's token also ends when its owner signs out their other sessions, has their sessions revoked by an
  administrator, or changes or resets their password in KyIdentity. The bot account, its rooms and its messages stay; an
  admin issues a new token; an owner who is an admin signs in again first. An ordinary sign-out ends no bot token, and neither does anything of an owner with a local account.

**Backups & disaster recovery.**
- Sealed server capsules to KyRecovery and/or `KY_BACKUP_DIR` on schedule or on demand: SQLite
  snapshot (`data/ky_server.db`), `data/encryption.key`, `data/attachments.key`, `data/vapid.key`,
  `data/recovery.pub`, and installer credentials when present.
- Encrypted incremental attachment mirror in `KY_BACKUP_DIR/attachments` opened only by the
  capsule's `data/attachments.key`.
- Offline restoration via `kymessages restore` and `kymessages restore-attachments`, which
  atomically invalidate pre-backup sessions, MFA challenges, device pairings, and push
  subscriptions before the server returns to service.

**Operator console.**
- Built-in admin UI (`/console`) with 10-minute fresh-sign-in step-up and full audit logging:
  overview metrics, user/session management, agent management, media/call policy, branding
  (product name, logo, accent), KyIdentity sync health, backup schedules/drills, and read-only
  audit logs. Audit records are kept 365 days in multi mode and without a limit in single mode
  (`KY_AUDIT_RETENTION_DAYS`).

## Out of scope

- Matrix protocol / Synapse / MAS / Element Web / server-to-server federation (retired; see
  `docs/superpowers/` for historical records).
- A released end-to-end encryption claim, for now: encrypted rooms (E2) and identity/recovery
  (E3), bot devices (E4) and file encryption (E5) are built, but no release says "end-to-end
  encrypted" until the hostile review of E1-E5 (spec §11) is done; calls (E6) are not built
  (`docs/superpowers/specs/2026-11-22-e2ee-design.md` §10). Messages and files from before the
  upgrade are stored readable by the operator.
- Call recording or third-party hosted calling SaaS.


## Planned hosted bots

[D16](superpowers/specs/2026-11-29-member-owned-bots-design.md) requires member-owned
bots paired as encrypted devices before hosted launch. The verified customer account
holder manages their org's bots and raises its default caps (5 per member and 50 per org)
through the customer portal, without administrator access. Self-hosted bot creation is
unchanged.

## Planned guest-meeting qualification

Owner-approved hosted suite priority 3 (2026-11-23), after critical tenancy, isolation,
reliability, security and launch/startup gates: validate existing KyMessages meeting capability,
then scope external-person browser invitation/join links, screen sharing and host controls.
This extends the existing product; it does not create another meetings product or expand the
third-party installer catalog. Existing link/lobby/call/screen-sharing code is not evidence of
hosted qualification. The [existing tenancy plan §15](superpowers/specs/2026-11-23-tenancy-design.md#15-owner-approved-guest-meeting-planning)
records the acceptance inventory and still-unselected host permissions, limits and guest-media
encryption contracts. Guest confinement and the existing call-encryption release gate remain.

No first-party password manager is planned; compatibility with existing managers is sufficient
and no new integration is required. VPN/AI are optional, with no new work requested.
