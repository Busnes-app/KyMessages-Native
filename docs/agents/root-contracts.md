## User Preferences

- Hosted suite direction (owner, 2026-11-23): finish critical tenancy, isolation, reliability,
  security and launch/startup gates first. Then validate and qualify guest-ready meetings in
  this existing KyMessages product: external-person browser invitation/join links, screen
  sharing and host controls. Existing implementation is not hosted qualification. Scope and
  unresolved product decisions live in [the existing tenancy plan §15](../superpowers/specs/2026-11-23-tenancy-design.md#15-owner-approved-guest-meeting-planning).
  The third-party installer catalog's video-call exclusion does not exclude this approved
  native scope. No second meetings product, first-party password manager or password-manager
  builder; compatibility with existing managers is sufficient, with no mandatory new
  integration. VPN/AI remain optional with no new work requested. Preserve guest confinement
  and evidence-based encryption claims; surface distinct product decisions before selecting
  their contracts.
- Bootstrap passwords and passwords installed by `init-admin` must be replaced before privileged use. Operator resets atomically end sessions (as expired: apps keep their data and only sign in again), MFA challenges, device pairings and the account's bot tokens. Untouched existing accounts are not retroactively flagged.

When the user requests a durable behavior change, record it here or in the relevant child AGENTS.md

- Container network IP configuration belongs to Compose: the optional
  `docker-compose.static-ip.yml` overlay requires `KY_CONTAINER_IP` and `KY_NETWORK_SUBNET`.
  Preserve existing overlays when updating `COMPOSE_FILE`; the base keeps automatic addressing.
- `docker-compose.proxy.yml` names the network `kymessages-net`, publishes no port and sets
  `KY_ENV=production`; `scripts/check-compose-proxy.sh` checks it, including with the static-IP
  overlay. Guide: [docs/Reverse_Proxy_Networking.md](../Reverse_Proxy_Networking.md).
- Voice and video calls use native WebRTC signalling (`internal/rtc`) with configurable STUN
  (`KY_STUN_URLS`) and an optional LiveKit SFU (`KY_LIVEKIT_URL`, `KY_LIVEKIT_API_KEY`,
  `KY_LIVEKIT_API_SECRET`). KyCalendar meeting rooms (signed with the KyCalendar pair secret) admit external
  guests from a waiting room during the meeting. Hosted (room-routed) calls with only members
  follow single mode's escalation rules, since their SFU calls are end-to-end encrypted (E6 PR 2).
  With a guest (`hasGuest`), `CallManager.callMode` keeps them within the P2P budget: a join past
  it is `ErrCallFull` (409 `call_full`), and escalate requests and ICE failures are refused
  (`ErrEscalationRefused`).
- A removal is not a leave (call key rotation v2, Q4): a room owner, room admin or account admin
  removing someone from a room (`handleChatRemoveMember`, not a self-leave) and an account
  revocation call `CallManager.Remove`/`RemoveUser`. Leave, `LeaveCall` and a closed socket keep
  the room, and so does a self-leave's departure of the leaver's bots (`RemovedIDs`; bots cannot
  join calls). Multi mode retires on every departure already. In single mode (`call_removal.go`):
  - A removal retires every LiveKit room of the chat room the user was handed a token for and,
    when the user is seated in the active call, its current room (and any room still being
    retired). Both are read after the fence. Removing a member neither seated nor recorded
    holds no token and leaves the call alone (`TestSingleRemoveNeverJoinedMemberKeepsRoom`). If
    the record cannot be read, the removal retires the call's current room as for a seated user
    (`RemoveUser` then visits every room with a call) and returns the error
    (`TestSingleRemovalRetiresRoomWhenIssuedLookupFails`). `RemoveUser` fences the user from every
    room, reads the issued-room record once, and does this for every room the user is seated in,
    was handed a token for, or belongs to (`ListUserRoomIDs`) while it has an active call; a
    member room with neither is skipped (`TestSingleRemoveUserVisitsOnlyRoomsWithWork`).
  - Every recorded room is queued durably before the live work, so no later failure leaves one
    live: a moderator's removal (`RemoveRoomMemberRetiringCalls`; a self-leave uses
    `RemoveRoomMemberWithBots`) queues the retirement and block of every room each departing
    user holds a token for in the membership removal's own transaction, which fails (membership
    kept, 500, the caller retries) if that cannot be written. A revocation (`RemoveUser`), whose
    account change committed elsewhere, queues them after the fence (`QueueUserCallRemovals`);
    if that fails it returns the error and retries the queueing (1 s doubling to 10 s,
    `scheduleRevocationRetry`) until written, then runs again; a restart retires every recorded
    room anyway. The reconciliation drain deletes queued rooms the live path did not
    (`TestRemoveRoomMemberRetiringCallsIsAtomic`,
    `TestSingleRemovalQueuesEveryIssuedRoomWithTheMembership`,
    `TestSingleRevocationRetriesQueueingEveryIssuedRoom`).
  - Every room a token is minted for is recorded durably first (`call_issued_rooms`, migration 85;
    `CallManager.recordIssued` in `Join` before `JoinToken` and in `sendMigrations` before the
    minting lock; a store error mints nothing). A removal reads the record after fencing the
    user, so it finds every room a token it let through names, however the user left, and across
    a restart. A room's record goes only in the transaction that confirms it deleted
    (`ClearCallEviction` of its room row). A call's end (`endCallSingle`:
    `EndCallSessionRetiringRooms`) queues every room it recorded in the transaction that ends the
    session and deletes them, leaving failures to the reconciliation drain; startup queues every
    recorded room, not only each open session's latest. Multi mode records nothing.
  - Each record and queued room names the LiveKit server it is on (migration 86, `rtc.ServerID`),
    and only that server's answer clears it (`CallManager.sfuServer`). A removal whose room is on
    another server, or with LiveKit unset, queues it, drops the user from the call and returns
    `ErrCallRetirementHeld` (503 `call_retirement_pending`, `"removed": true`).
    - A server is its origin (`rtc.ServerID`: scheme, host and port, no path). Only a Twirp
      `not_found` (HTTP 404 with that code, `rtc.APIError`) is "not found"; any other answer is an
      error and clears nothing.
    - An older version's records name no server. The configured server's `DeleteRoomFound`
      clears such a room when it had it. Its "not found" proves nothing (the room may be on a
      server used before), so the room stays queued with its blocks and is retried after a
      pause from 1 minute doubling to 24 hours (`DeferUnrecordedCallRoom`); a removal reports it
      pending (`ErrCallRetirementHeld`). It holds up neither the start, nor new calls in its
      chat room, nor another member's removal (unless they held a token for it).
    - Every drain skips held rooms; a targeted one (meeting, erasure, purge) then returns that
      error too. Meeting changes (closing a meeting, KyCalendar's close, issuing or revoking guest
      links) drain only the meeting room's queue (`CallManager.DrainRoomCleanup`; the store's
      `PendingCallEvictionsOn` with `roomIDs`), after the change is stored: a room held in
      another chat room never holds them up, and one held in that meeting's room makes only the
      confirmation 503, the change stays (`TestMeetingChangesWaitOnlyForTheirOwnChatRoom`).
      Erasure, purge and the org's guest switch drain the whole org. The startup drain logs one warning per kind with its count and the command
      (no room names) and serves; a room on the configured server that cannot be retired still
      fails startup.
    - Each single-mode start records its server (`store.CallServerSettingKey`).
    - `kymessages forget-call-server` drops what no running server can confirm: `-url <URL>` a
      server shut down for good (never the configured one or the one the last start recorded),
      or `-unrecorded` the rooms with no server, whatever is configured, applied only with
      `-earlier-servers-shut-down -confirm`. It takes the `single_instance` lease (refusing while
      an instance runs) and `ForgetCallRooms` checks it again in its transaction; it counts
      first and is audited.
    - Tests: `TestCallRetirementWaitsForTheServerThatIssuedTheRoom`,
      `TestUpgradeAndServerSwitchKeepOlderRoomsUntilForgotten`,
      `TestNormalUpgradeClearsOlderRoomsTheServerStillHas`,
      `TestStartupFailsWhileTheIssuingServerDoesNotAnswer`,
      `TestCallRetirementWithLiveKitOffWaitsUntilTheServerIsForgotten`,
      `TestForgetCallServerCommand`, `TestForgetCallServerNeedsTheInstanceStopped`,
      `TestFoundOnlyOnTwirpNotFound`.
    - Operators: docs/Reverse_Proxy_Networking.md. A crash between a removal and its room's
      deletion leaves the room reachable until the next start retires it.
  - The call's room name and epoch persist in `call_sessions` (`livekit_room`, `epoch`), but
    single mode holds active calls only in memory and does not rebuild them, and serves one
    instance per database (`single_instance` lease, below). So startup
    (`StartupDrainCallEvictions` → `CallManager.EndOrphanedCalls` →
    `EndOrphanedCallSessions`) ends every call session still open and queues its room and every
    recorded issued room, and the startup drain deletes those rooms before serving (or startup
    fails). A token from before a
    restart reaches no live room, and a call after it never reuses a room name (new call ID).
  - The user is fenced in memory for the removal (`Join`, `admitSeat`, `sendMigrations` and the
    retirement's survivors skip them by user ID). The retirement and a block are queued together
    in `pending_call_evictions` (`QueueCallRemoval`: the room row with `peer_id` '', and a block
    row `peer_id = CallRemovalMarker(roomID, userID)`). The peer is dropped from memory whatever
    LiveKit answers, the epoch advances, survivors migrate (`member_removed`) and the old room is
    deleted even if the survivors' setup failed. Clearing the room row clears its blocks; the
    drain never sees block rows.
  - Every single-mode LiveKit room name carries the epoch it was created at (`mediaRoom`,
    `ky_<call>_e<epoch>`), and every move into SFU (`enterSFULocked`: join, escalation, media
    update) advances the epoch first, so a retired room's name is never created again, not
    even after a removal cleared the room of a call that had stepped down to P2P
    (`TestSingleRetiredRoomNameNeverRecreated`).
  - Room retirements of one call are serialized by its retirement lock (`lockRetirement`:
    removals, guest revocations, the drain's preparation and retries), taken before `m.mu`.
    Retiring the call's current room always moves it to a new epoch and room, even while an
    earlier replacement awaits setup, and a room whose creation finishes after a later
    retirement or step-down moved past it is deleted at once (`discardStaleRoom`) with nothing
    minted for it (`TestSingleOverlappingRemovalsNeverRevivePendingRoom`).
  - Migration tokens are minted under the lock removal fences under, after a last check of the
    call's epoch and room and of each peer's seat and fence, so a removal is either fenced first
    (no token) or retires the room the token names; the join path's `admitSeat` likewise refuses
    a token for a room the call has left.
  - Until the old room is deleted, `Join` (before and after seating) and migration tokens refuse
    a blocked user (`CallRemovalsPending`; a store error refuses too) with
    `ErrCallRetirementPending`, 503 `call_retirement_pending`. A failed deletion is retried after
    1 s, doubling to at most 10 s (`scheduleRetirement`), as well as by the reconciliation and
    startup drains. If the block could not be queued, the retry holds the in-memory fence.
  - `Remove` returns an error when a step failed; the removal route answers 503
    `call_retirement_pending` with `"removed": true` (the membership removal stands), and a
    revocation returns it to its caller. The join route re-reads membership after `Join` and
    takes a seat back out (as a removal, no token sent) if a removal committed meanwhile.
  - Tests: `call_removal_single_test.go`, `call_removal_issued_test.go`, `call_removal_fail_test.go`,
    `call_removal_restart_test.go` (chat and api), `call_removal_test.go`,
    `call_removal_access_test.go`, store `call_removal_test.go`.
- `chat.Hub.Dispatch` sends an event that carries `user_id` only to that user's sockets, even when
  it also names a room (call signals, call migrations with their LiveKit token, lobby decisions);
  only events without `user_id` fan out to a room (`TestHubUserEventWithRoomReachesOnlyThatUser`).
## Tenancy

- Permanent retained-version removal (owner, 2026-11-24) is an original-uploader operation requiring fresh KyIdentity sign-in. Existing attachment-delete permissions do not suffice. The selected contract is in [the tenancy plan §9.4](../superpowers/specs/2026-11-23-tenancy-design.md#94-backup-copy-and-deletion); keep its member-facing action inactive until enforced and verified. Required erasure/org purge still removes every affected version and replica copy.
- Multi mode stores attachments in S3 when `KY_ATTACHMENTS_S3_*` is set (`blobs.S3Store`, sealed per org/key; single mode refuses the variables). A member's message delete keeps the bucket's version, charged to the org (migration 66, `retained_attachment_versions`) until the bucket removes it: with `KY_ATTACHMENTS_RETAINED_VERSION_TTL` set (the `kyhosted` build defaults it to 768h, the hosted bucket's 32-day noncurrent expiry; otherwise off, so the charge stays until explicit removal) a version retained at least that long becomes eligible, and the attachment sweep releases its charge only once a read-only version listing confirms it gone. Expiry never deletes a version (hosted app keys may not; only the bucket lifecycle does); it re-hides a recorded version that is still current. Erasure, org purge, upload rollback and unsent-upload cleanup call `Erase`/`DeletePrefix`. In delete mode (`KY_ATTACHMENTS_S3_ERASURE=delete`, the default outside the hosted build) they remove every version at once. In lifecycle mode (the hosted default; hosted app keys may not delete a version) they hide every current object and stay pending until a version listing shows the bucket's 32-day lifecycle removed it; a person's erasure is recorded complete, and an org purged, only then (the hosted build refuses `delete`). A `user.erased` answer means accepted: the rows are gone and every blob is durably queued. Release builds refuse multi startup; the private `kyhosted` build starts only in multi mode, and every build refuses multi without S3. Not built: the verified download cache, the admin reachability answer and provider-replica erasure.
- Cells (KyIdentity C1–C5, K22 §6.2): multi mode requires `KY_CELLS` (≤32 home-region slugs; `KY_REGION` is refused) and writes it to `served_cells` at every start. Directory readiness, which every way in requires, also requires the org snapshot's `home_region` to be a served cell; the listing never creates another cell's org and suspends one already present. The staff org is served by every cell. S3 object keys start `<KY_ATTACHMENTS_S3_PREFIX>/cells/<home_region>/` (prefix default `kymessages`, one segment, so apps can share a bucket). No database or schema per org.
- Hosted multi mode requires S3-compatible object storage only; there is no disk-volume fallback.
  Org-layout disk constructors are internal migration/isolation fixtures while startup is gated.
- Org suspension (fsn1 S6): KyIdentity sends apps no `org.*` webhook, so the leased
  `tenancy_sync` job reads the org list every 10 s (`tenancyPollEvery`; the daily full read
  gets its own 5-minute lease and deadline). In multi mode `AuthenticateRequest` refuses a
  session or bot token of an org that is not active (`auth.ErrOrgInactive`, 403 `org_not_active`), a live
  socket's per-ping check closes it, and push skips the org (`ListPushRecipients`); the sync then ends its
  sockets, calls and bot tokens but keeps its sessions. Resume: the same sessions work again; owners
  reissue bot tokens. Only a deleted org's sessions end (`session_revoked`). A person the app was
  turned off for (`store.UserPaused`, both modes) is refused the same way.
- Only `KY_TENANCY_MODE=single` (default) can start until the final tenancy build phase.
  Preserve the first-boot `tenancy.mode` database lock, including on refused startup.
  Exercise the multi-tenant contracts below through internal constructors. Product contract: [docs/PRODUCT.md](../PRODUCT.md).
- Signed suite peer routes (`/api/suite/*`, `/api/meetings/*`) follow the `org_id` wire contract in
  `docs/superpowers/specs/2026-11-22-tenancy-design.md` §4: required canonical UUID in `multi`,
  refused (even `""`/`null`) in `single`, cross-org callers and targets answered exactly like
  unknown ones. Event IDs go to the shared `suite_replay_events` ledger; a 429/503 releases them.
  Suite presence (`internal/presence` decoders, `store.PresenceStore` keyed by tenant and user)
  serves `/api/suite/presence/{lookup,out-of-office,calendar,me}`.
- End-to-end encryption (`docs/superpowers/specs/2026-11-22-e2ee-design.md`): `web/crypto` is a
  Rust wasm-bindgen wrapper over vodozemac. Its generated build `web/src/crypto/pkg` must equal
  `web/crypto/build.sh` output (pinned Rust in `rust-toolchain.toml`, `wasm-bindgen-cli` 0.2.130;
  CI job "Crypto core"). The key server (`internal/api/e2ee_handlers.go`, `store.E2EEStore`)
  holds public keys and Olm ciphertext only; devices sign `api.E2EEDeviceSigned` and
  `api.E2EEOneTimeKeySigned` strings, which clients verify again. Encrypted rooms (E2): the web
  client (`web/src/crypto/engine.ts`, `web/src/chat/e2ee.ts`) sends only `e2ee_room_v1`; the
  server refuses `plain_v1` and plaintext uploads from everyone, bots included (E4,
  `api.CodeE2EERequired`), and the CSP's one script exception is `'wasm-unsafe-eval'` for the
  crypto cores. Bots are devices (E4): `agent-skill/kymessages/scripts/kybot.py`, trusted only
  through their owner's master-signed device list (`kymessages.bot-devices.v1`). No release is
  published before the hostile review of E1-E5 (spec §10, §11).
- E3 identity and recovery is post-quantum (spec §3.1, §9.1; PQC Stack Plan ky-primitives#80):
  `ky-primitives/{xwing,hybridsig}` (pinned in `go.mod`) and `internal/e2eeid` run natively on the server.
  `scripts/build-pqwasm.sh` builds the pinned shared `cmd/pqwasm` command with the product wire
  adapter `internal/e2eeid/pqwasm/identity.go` into ignored `web/src/pqc/pqc.wasm` (Go 1.27.4).
  npm test/build/dev generate both Go and Rust cores; no `.wasm` is tracked, including in dist.
  CI's web job builds the complete dist artifact (with generated WASM cores) for the browser
  regression job; tracked JS/types/dist still pass sync checks, so Go/Postgres/smoke/security jobs
  run in parallel against the committed dist. Clients share room keys only with devices their member's pinned master key signed. Migration 68 holds master
  keys, cross-signatures, the X-Wing key backup and QR pairings; no private key reaches the server.
- E7 post-quantum room keys (spec §3.2): each device's X-Wing key, vouched for by
  `kymessages.device.v3` (migration 73), and room keys sealed to it inside Olm
  (`kymessages.room_key.v2`); a device once seen with a key is never sent one without it. The
  bot verifies v3 and never downgrades; its own X-Wing key is E7 PR 2.
- Only the staff org (`KY_STAFF_ORG_ID`) holds administrators (`config.TenancyConfig.MayAdminister`,
  enforced at sign-in and in the `admin` middleware): whoever's ID token carries the app role
  `kymessage.admin`, decided anew at each sign-in; the directory never sets it. Multi-mode browser sign-in uses
  KyIdentity only; password and local MFA routes are not registered. See `internal/api/AGENTS.md`
  for sign-in routing.
- Org lifecycle webhooks apply in KyIdentity's per-org `revision` order
  (`ChatStore.ApplyTenantLifecycle`; deletion is terminal). Tenant status is read from the
  primary. Grant issuance (`withPassword`) locks an org-bound account's active tenant row, and
  suspension publishes `tenant.revoked` so every pod drops that org's meeting guests.
- Every route that names a user or room answers another org's ID exactly like an unknown one,
  and no live event crosses orgs (`TestMultiTenantCrossOrgUserPaths`). The resume event is
  `org.resumed`; `org.unsuspended` stays accepted until KyIdentity confirms the name.
  Cross-org calls (consented, by exact email, same home region) are proposed, not built:
  `docs/superpowers/specs/2026-12-10-cross-org-calls-design.md`. Until built, this rule holds.
- The shared multi-server install (every paid plan is an org), replica safety, attachments in
  S3-compatible storage and the per-org storage pool are designed in
  `docs/superpowers/specs/2026-11-23-tenancy-design.md`. Its PR 2 (migration lock, job leases,
  shared secrets, capsule scheduler off) PR 3 (shared sign-in limits and proof-of-work,
  per-org meeting IDs, guest sessions in PostgreSQL) PR 5 (the blob interface, the org
  layout on a shared volume, its store-ID check and the flat-blob relocation) PR 7 (the org
  storage pool, to KyIdentity's `POST /api/suite/storage` grant contract) PR 1a (`export_only`
  tokens limited to the export routes, `user.erased` deletes a person's data) and PR 1b (tenancy sync from KyIdentity's
  org and erased lists, the start-up check, the leased org purge) are built. PR 4 room-call
  runtime is implemented under the startup gate; hosted media qualification remains. Not built:
  PR 6 (S3), PR 8 (multi-region). It extends the 2026-11-22
  spec, whose §4 wire contract stays authoritative.
- Migration 64 supplies fenced room ownership, opaque call-seat linkage and durable SFU room retirement for calls across replicas. A revocation retires the old media address before it can be reused for new credentials; erasure/purge completion waits for cleanup. Multi-mode runtime adds room-addressed HTTP/WS calls with the same edge room key, 90-second ownership leases renewed by the 30-second reconciliation tick, and call_sessions recovery with fresh media epochs/seats. Global chat sockets remain separate. Once a P2P participant has a room socket, its join refresh asks existing session-bound peers to resend any unanswered offer. Joins retain an existing SFU mode; only delayed step-down retires its media before P2P. Transport-only room-call disconnects allow a 20-second recovery window; rejoin cancels/fences the old peer timer, and failed departure cleanup rearms one bounded timer for retry. Explicit leave and primary revocation bypass that window. A new hosted call and its first authorized seat commit together. Failed external setup ends that new call and drains media cleanup; a failed durable end retains explicit owner-local end intent and is retried before another join. Ending calls are excluded from public snapshots and live metrics. Primary reconciliation publishes reduced call rosters before external cleanup, even without a media epoch change. When it removes the last cached peer, it publishes an inactive empty roster and commits the durable call end before discarding the cache; an end failure remains retryable, and the next join starts a new call. A freshly recovered owner still permits existing-call rejoin. The startup gate remains closed pending complete storage and launch qualification.
- Multi-mode PostgreSQL call events (`call.signal`, `call.migrate`, `call.state`) retain their full payload up to 128 KiB through 2 KiB notification chunks. Decoding holds at most 128 incomplete events (16 MiB), for 10 seconds, and preserves user targeting. Incomplete/corrupt events never reach clients. Single-mode notifications are unchanged; an ordinary message event over the limit becomes a slim refetch frame naming its room, `seq` and message `id`, so clients fetch an edited row again exactly. Room-owner routing uses the separate room-addressed call socket; this transport preserves its cross-replica recipient fence.
- Migration 65 binds every shared guest admission to its exact invitation hash. Primary guest reads, admission, call grants and seat reconciliation verify the current invite, room and scheduled window independently of bus cleanup; unverifiable pre-65 shared bindings re-knock. Single mode keeps its in-memory guest path.
- Multi-mode org admission requires an authoritative, active/enabled KyIdentity directory snapshot. Verified ID tokens and user events never admit an org; stale/conflicting snapshots cannot widen access. Per-app upload and staged-user safety limits narrow install bounds independently of the shared pool. A non-active snapshot persists pending revocation before any newer snapshot can restore access (`internal/store/tenant_directory.go`, migration 62).
- Erased KyIdentity subjects remain permanently fenced in `erased_subjects` (migration 63), including those never provisioned locally. Account creation/reactivation cannot pass that fence; restore reconciliation applies the erased feed before org admission. Shared-room ownership passes to the longest-standing room admin, else member; only owned rooms with no remaining member are deleted.
- Single mode must not change: `TestSingleTenantGolden` replays a fixed single-mode script and
  compares it with `internal/api/testdata/single-tenant-golden.txt`, recorded before the tenancy
  build. Regenerate (`-update-golden`) only for an intended single-mode change.
## Installer setup

- `kymessages apply-setup` is the container-local installer boundary; see
  [docs/INSTALLER_SETUP.md](../INSTALLER_SETUP.md) for protected inputs and deployment gates.
  Stock Compose sets nothing setup refuses: SCIM and backup retention/interval pass through
  only when `.env` sets them (`TestStockComposeEnvironmentAcceptsInstallerSetup`).
- Common envelope service `kymessage` owns new exact KyIdentity subjects and immutable
  configuration; it preserves the native product/capsule name `KyMessages`.
## Verification

- Merge gate `Go build, vet & tests (SQLite)` requires every application CI job in `.github/workflows/ci.yml` to succeed on pull requests and merge-queue candidates.

CI (`.github/workflows/ci.yml`) runs on every push and pull request:
- `make lint` equivalent: gofmt, `go vet`, `go mod tidy`/`verify`, and `scripts/check-compose-proxy.sh`, and `scripts/check-release-required.sh` (every CI job is in both publishers' `REQUIRED` lists), and `scripts/check-build-tags.sh` (the `kye2e` and `kyhosted` tags only in the gate files and their tests; no build tags in release build inputs; the hosted gate vetted and tested, and its page's script checksums; `-tags kye2e,kyhosted` does not compile), and `scripts/check-pqc-tls.sh` (no `CurvePreferences` in non-test Go code, no `tlsmlkem` overrides outside tests/docs, and `TestOutboundPQTLS` passes normally and under `GODEBUG=fips140=on`)
- `go test -race` with coverage on SQLite across `./...`, and `go test -race` against PostgreSQL 18 dynamically scoped to packages importing `internal/testdb` or referencing `KY_TEST_POSTGRES_DSN` (30-minute package budgets for the full API integration suite)
- Bounded fuzzing (`go test -fuzz=… -fuzztime=Nx`, one step per target) of `FuzzClientIP`,
  `FuzzParseTrustedProxies`, `FuzzValidateName` and `FuzzNormalizePNG`; a crasher kept under
  `testdata/fuzz/<Target>/` replays in the normal test run
- Frontend vitest suite, then typecheck/build plus a check that committed `web/dist` matches source, untracked files included (it is embedded in the binary)
- Crypto cores: `web/src/crypto/pkg` (Rust/vodozemac) and `web/src/pqc` (Go/WASM, with the
  `internal/e2eeid` and imported ky-primitives tests run under `GOOS=js GOARCH=wasm`) rebuilt; tracked wrappers are diffed, WASM stays untracked
- `govulncheck` and `npm audit --audit-level=high`
- `scripts/backup-acceptance.py` starts its own loopback process and disposable
  SQLite/local-copy directories. It exercises real scheduler ticks (~3 minutes),
  live schedule changes, local-destination failure/retry timing, pruning and
  shutdown. Time injection changes only its scratch database's last-attempt row.
  No live identity or recovery destination is contacted. CI's smoke job runs it.
- `scripts/smoke-test.sh`: runs the built binary and asserts CLI, auth, session, and SPA behavior
- Docker image build and container HTTP check; `scripts/check-release-build.sh` proves the image's binary has no `kye2e` or `kyhosted` tag and refuses a complete multi config (the release workflow runs it before pushing)
- Chromium and Firefox regressions against the built server: production CSP/worker, themes, responsive layout, sign-in landing in chat with Settings reached from its rail, the Create channel modal, the chat modals and their teammate and search pickers by keyboard, proof-of-work sign-in on a second server, and the Health, Audit (with Directory & SCIM reached from it by keyboard), Overview, Backup and Settings branding (rename by keyboard, logo upload and resets) pages; these checks remain release gates.
- Container builds use `npm ci`. CI builds/runs `kymessages:ci` and publishes nothing.
  `.github/workflows/release-image.yml` publishes the operator tags: on a published release `vX.Y.Z`
  it requires every version source (`internal/config/config.go`, `web/package.json`, both
  `web/package-lock.json` entries) to equal X.Y.Z and every ci.yml job, by name, to have passed
  on the tagged commit, then pushes `:X.Y.Z` (SBOM, provenance), attests and verifies it, and
  moves `:stable` only forward and never to a prerelease. `.github/workflows/publish-main.yml`
  runs when ci.yml completes for a push to `main` and publishes `:<40-char commit sha>` (the
  hosted build's base, ky-kubernetes `docs/HOSTED-BUILD.md`) only if that commit is still main's tip,
  every ci.yml job passed on it by name and the tag does not exist yet (never overwritten); it runs
  `check-release-build.sh` before pushing, then attests and verifies with `--signer-workflow` that
  workflow, `--source-ref refs/heads/main` and `--source-digest <sha>`. It moves no other tag.
  A new ci.yml job joins both workflows' `REQUIRED` lists; their action pins match KyPulse's.
  Keep the deployed identity gates explicit.

`make lint` and `make ci` need docker compose v2.24 or later and jq for
the compose checks. Run the same checks locally with `make ci` (`tidy-check lint test-race test-web smoke`); add `make test-postgres` when a Postgres instance is available.
## Child DOX Index

- [internal/config/AGENTS.md](../../internal/config/AGENTS.md): Configuration management and environment loader.
- [internal/store/AGENTS.md](../../internal/store/AGENTS.md): Pluggable database abstraction layer (SQLite & PostgreSQL).
- [internal/crypto/AGENTS.md](../../internal/crypto/AGENTS.md): Cryptographic primitives (AES-256-GCM, HMAC, SHA-256, randomness, PKCE).
- [internal/e2eeid/AGENTS.md](../../internal/e2eeid/AGENTS.md): E3 identity formats (master key statements, recovery key, key backup, QR transfer) shared with the browser.
- [internal/auth/AGENTS.md](../../internal/auth/AGENTS.md): Authentication, MFA (TOTP), recovery codes, sessions, and CAPTCHA.
- [internal/sso/AGENTS.md](../../internal/sso/AGENTS.md): KyIdentity OIDC sign-in and signed directory webhooks.
- [internal/scim/AGENTS.md](../../internal/scim/AGENTS.md): SCIM 2.0 user and group provisioning engine.
- [internal/branding/AGENTS.md](../../internal/branding/AGENTS.md): Product name validation and PNG normalisation behind console settings.
- [internal/health/AGENTS.md](../../internal/health/AGENTS.md): Per-request component health probes (service, database, optional LiveKit).
- [internal/blobs/AGENTS.md](../../internal/blobs/AGENTS.md): Local chat attachment blob store: confined keys, atomic writes, sniffed MIME types.
- [internal/push/AGENTS.md](../../internal/push/AGENTS.md): Web Push: VAPID key, payload encryption, endpoint validation and the bounded delivery pool; the direct FCM sender.
- [internal/backup/AGENTS.md](../../internal/backup/AGENTS.md): Product-side adapters over `ky-primitives/recoveryclient`: payload collection, attachment mirroring, drill checks, settings and sealer glue.
- [internal/devices/AGENTS.md](../../internal/devices/AGENTS.md): 90-second ephemeral QR device pairing and push registration.
- [internal/testdb/AGENTS.md](../../internal/testdb/AGENTS.md): Test-only isolated database provisioning (SQLite or PostgreSQL).
- [internal/api/AGENTS.md](../../internal/api/AGENTS.md): HTTP REST API endpoints, routing, and middleware.
- [agent-skill/AGENTS.md](../../agent-skill/AGENTS.md): The `kymessages` skill for chat agents (OpenClaw, Hermes Agent) and the console's config blocks.
- [web/AGENTS.md](../../web/AGENTS.md): React 19 + TypeScript + Vite PWA frontend and KySecurity design system.

`cmd/server` owns the scheduler: `backupLoop` builds the server capsule's `RunConfig` and the client once
and returns with `scheduler disabled: ...` if that fails, because a run that never stamps its
attempt would log and audit the same failure every minute forever; it audits that once as
`admin.backup_scheduler`, and backup status reports it as `scheduler_error`. Each tick `backupTick`, when due, takes
`backup.Lock` (busy: logged, unstamped, retried next tick) and runs the
server capsule. After a successful capsule run, `backupTick`, `deposit` and the HTTP run route also mirror chat attachments (`backup.MirrorAttachments`, `internal/backup/AGENTS.md`); a mirror failure is logged and never fails the capsule. The `deposit`, `backup-drill`, and `export-capsule` commands open through `openForSeal`, which loads the stored installer setup as `runServer` does, so a managed console's credentials are sealed (`TestCLISealIncludesInstallerCredentials`); they seal the server capsule under `backup.Lock` (exiting while it is held); `backup-drill` exits non-zero when a check fails (`TestBackupDrillFailureIsAnError`). `export-capsule` refuses an existing `-out` and writes through a synced temporary file hard-linked into place.
The loop closes its `done` channel
only where it returns, between runs, and `runServer` cancels and waits on that channel after
`httpServer.Shutdown` and before the store closes, then waits on `api.Server.WaitDetached()` for
the pair, pin-key, unpair, deposit, export and drill handlers, which detach or run long and can outlive
`Shutdown`. In `KY_TENANCY_MODE=multi` (refused at startup in this release; `internal/config`) the capsule scheduler returns at once (`backup.MultiTenantOff`, which backup status reports as `scheduler_error`; no audit row), and each other loop runs a tick only while it holds that job's `job_leases` row (`leasedJobs`: jobs `maintenance`, `agent_expiry`, `attachment_sweep`; lease three ticks, renewed each tick; `maintenance` also runs `PruneShared` in multi mode, keeping idle guest sessions while `KeepIdleGuests`; `poolLoop` runs `pool_report`, and `leasedLoop` runs `tenancy_sync` and `org_purge` every 5 minutes and `erasures` every 10 s, in multi mode only; every replica also runs `dbPoolLoop`, which logs PostgreSQL pool counts once a minute when callers waited for a connection, and in multi mode the `pool_grants` loop, which retries the storage grants that replica could not store yet every 10 s). A multi-mode start runs `StartupTenancySync` (read deadline `tenancyStartupReadTimeout`, 5 min) and waits `tenancyStartupWait` (1 min) for it: past that, or when KyIdentity cannot answer, it serves on a sync any replica recorded in the last 24 h while the read finishes in the background (joined before the store closes, with the other background work); with no such sync it waits for the read and fails startup if the read fails. It then calls `EnforceTenancyFreshness`: while serving, tenant traffic fails closed (503 `tenancy_stale`, `/readyz` 503) once no replica has recorded a sync for 24 h (`internal/api/AGENTS.md`). A single-mode start first takes the database's `single_instance` job lease (`claimSingleInstance`: 30 s, renewed every 10 s, released at shutdown), waiting up to 32 s for a lapsed holder and otherwise refusing to start (`ErrSecondInstance`), because single mode keeps live state in memory and its startup ends every call session left open; run exactly one single-mode instance per database (`TestSingleInstanceLease`). Call operations are fenced on confirmed ownership (`Server.FenceCalls(lease.Held)` → `CallManager.SetServingCheck`): `Held` is false once a renewal finds another holder, or once no renewal has succeeded for a whole TTL counted from the start of the last successful acquisition (a renewal error inside the TTL is retried; past it the lease stays lost even if a later renewal succeeds). Without it `Join` (at its start, before its token is minted, and in `admitSeat`), `ForceEscalate`, `sendMigrations` (under `m.mu`, before any token) and `EndOrphanedCalls` refuse with `chat.ErrNotServing` (HTTP 503 `calls_unavailable`, `writeCallsNotServing`), and `Lost` ends `runServerWithConfig` with `errInstanceLeaseLost` so the process exits non-zero and the platform restarts it (`TestSingleInstanceLeaseLossFencesCalls`, `TestSingleInstanceLeaseTakenOverIsLostAtOnce`, `TestCallsRefusedOnceNotServing`). Every start also runs `StartupDrainCallEvictions` before binding HTTP, synchronously draining all `pending_call_evictions` batches (such as pre-upgrade guest rooms queued by migration 79) from LiveKit and failing startup if cleanup cannot complete. Single mode passes `everyReplica` and runs every tick as before. `kymessages invalidate-grants` runs `InvalidateRestoredGrants` on the configured database, for a PostgreSQL restore (docs/RESTORE.md, multi section), clearing restored grants along with KyIdentity sync freshness/cursors, active customer org admission, and cached storage pool grants so even a <24h backup requires a fresh KyIdentity sync before serving. `kymessages resume-storage-reports -replicas-stopped` (multi mode only) is the step after it: `ResumePoolReports` lets every org's storage reports start again (`TestResumeStorageReportsCommand`, `TestPoolReportsResumeAfterARestore`).
`maintenanceLoop` sweeps expired device pairings, expired suite replay IDs
(`suite_replay_events`), the IDs of directory messages 14 days after a sweep first saw them (`directorySweep`; those from before the first sweep or a KyIdentity restore stay, and all of a KyIdentity whose revisions are not times) and to-device mail older than `api.E2EEMailboxTTL` (30 days), and, with `KY_AUDIT_RETENTION_DAYS`
(365 in multi mode, else 0: never), up to 1,000 audit rows older than that (`auditSweep`: again after an hour once fewer were left), every
minute, each with a 30-second deadline; `agentExpiryLoop` revokes idle or inactive-owner bot tokens every hour; `attachmentSweepLoop` expires staged attachments older than `KY_ATTACHMENTS_PENDING_TTL` and, when `KY_ATTACHMENTS_RETAINED_VERSION_TTL` is set, reconciles retained versions retained at least that long (inclusive) against the bucket, at start and every 15 minutes. All background loops join the backup scheduler's wait before the same shutdown drain finishes. Nothing writes
into a closed store. Both waits run under one `backupWaitTimeout`
context (20m) -- a context, not a timer channel,
which delivers once and would leave the second wait unbounded; the HTTP drain is `shutdownTimeout`
(5s). `docker-compose.yml` grants a `stop_grace_period` (21m) above their sum, so the guarantee holds
in the shipped deployment instead of assuming a supervisor grace period;
`TestComposeGracePeriodCoversTheShutdownBudget` keeps the three in step. Past the deadline the
work is abandoned with a log line rather than killed silently.

`cmd/server/restore.go` delegates custodian handling and extraction to recoveryclient,
requires a regular nonempty `data/ky_server.db` and a valid 32-byte deployment key,
then opens the offline SQLite snapshot (running migrations; a schema from a newer build is refused and the extraction removed), invalidates
restored grants (sessions, MFA challenges, device pairings, push subscriptions, meeting guest sessions, and active agent tokens) and closes it before reporting success. Before extraction it resolves symlinked parents and checks the real path up to `/`: an existing target must be a non-symlink directory owned by the current user, each ancestor owned by the current user or root, and none group- or world-writable except a root-owned sticky ancestor (`/tmp`). It creates an absent target (`os.Mkdir`, so the parent must exist; a target that appears meanwhile is refused), opens an `os.Root` on it, checks the opened directory against the target rule and the path (`checkTarget`), and refuses a nonempty target without touching it. A library failure is rolled back by the library; only a created target is then removed. After extraction it requires the path to still name that directory. A later failure removes what was extracted through the handle, never by path (and the target itself if restore created it).
`restore-attachments -mirror <KY_BACKUP_DIR>/attachments -data-dir <restored>/data -to <KY_ATTACHMENTS_DIR>` decrypts the attachment mirror with the restored `data/attachments.key`; until it runs, downloads answer 404.
Users sign in again with fresh suite authentication. Root owns this policy and `docs/RESTORE.md`.

The KyRecovery wire contract is `kyrecovery-server/zero_code_pairing_handoff_spec.md` (v2.0.0, sealed-capsule deposit); the product half is `ky-primitives/recoveryclient`, wired through `internal/backup` and `internal/api` so every server built on this base inherits it. Operator documents: `README.md` covers the source-built local preview and configuration; `docs/RESTORE.md` covers the tested SQLite and attachment restore.
The K80/K81 deployment is owned by `busnes.app/ky-kubernetes`.
