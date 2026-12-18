# Storage Layer

## Purpose
Provides the unified Database Abstraction Layer (DAL) supporting pluggable backends (SQLite zero-CGO default and PostgreSQL enterprise) with automated dialect-aware migrations.

## Ownership
Owns data models, store interfaces (`UserStore`, `SessionStore`, `DeviceStore`, `GroupStore`, `AuditStore`, `SettingsStore`, `AgentStore`), dialect translations, and schema migrations.

## Local Contracts
- Migration 84 (`perf_scale_indexes`) drops redundant `idx_messages_room_seq` and unused `idx_messages_tenant_created`, adds partial `idx_e2ee_otk_available ON e2ee_one_time_keys(user_id, device_id, key_id) WHERE fallback = 0 AND claimed = 0`, adds `rooms.membership_gen BIGINT NOT NULL DEFAULT 0`, and sets PostgreSQL `fillfactor = 80` on `room_members` and `sessions`.
- Scale hot-path store contracts (`perf_scale_test.go`): `GetSessionWithUser` loads session + user in one primary JOIN; `BatchValidateActiveSessions` validates active non-agent sessions and distinct orgs in chunked primary queries; `SQLStore` caches `installer.config` presence/value (invalidated on `ApplyInstaller` commit); `GetTenant` evaluates status and `directory_ready` via `LEFT JOIN` without repeating `directoryReadySQL`; `ResolveDMRoomPeerNames` batches DM peer resolution in one query; `SharesRoomWithUsers` batches shared-room membership checks (preserving `currentMemberSQL` bot-owner rules); `ListActiveCallRoomIDs` returns active (`ended_at IS NULL`) call room IDs for a tenant's rooms in one query on `idx_call_sessions_active`; `E2EEStore.GetDevices` loads named tenant devices in one query and `SendToDeviceCapped` batches PostgreSQL advisory locks (single sorted `MATERIALIZED` CTE), `GROUP BY` cap verification on `idx_e2ee_to_device_recipient`, and multi-row `INSERT`; `UpdateReadCursor` returns `(cur, advanced, err)` (single PG CTE / zero-write on no-op); `CreateMessage` uses a single-statement PG CTE when `ReplyToID == ""`, no attachments, and `!SkipMemberCheck`; `rooms.membership_gen` increments atomically inside membership-changing transactions (`AddRoomMember`, `RemoveRoomMemberWithBots`, `UpsertMeeting`, `EnsureChannelMeetingGuest`, `EraseUser`), is returned alongside existing room/message writes (`CreateMessage`, `EditMessage`, `DeleteMessage`, `GetRoomMember`), and is checked from the primary by `ListUserRoomGens`, `BatchListUserRoomGens`, and `VerifyRoomMembers`; `HasPushSubscriptions` checks `push_subscriptions` directly on the primary (never caching empty locally across replicas), `ListRoomPushTargets` combines tenant, room, member, user and push subscription checks in one primary query, and `TouchPushSubscription` throttles writes to 1 hour; `ExpireDueRings` checks open due rings via a read-only `EXISTS` before starting a write transaction.
- Migration 74 adds `sessions.keyring_expected` (0 none, 1 expected, 2 declined) and `session_keyring_bindings` (`token_hash`, `binding`, `expires_at`). `SetKeyringBinding` writes both in one transaction and sweeps expired rows; `ClaimKeyringBinding` is one `DELETE … RETURNING` gated on `expires_at`, so a binding is returned once and never after 60 s. `DeleteSession` and a restore drop the rows. The binding holds only public coordinates and a spent code, and is never logged.
- Migration 75 (`native_keyring_flows_and_revocations`) adds `sso_native_flows` (18-min TTL, stores `SHA-256(keyring_pk)` and IPv4 `/32`+`/24` or IPv6 `/64`+`/56`+`/48` prefix columns with hierarchical quotas and fair eviction respecting a 60 s minimum age floor so floods never evict or lock out fair-share callers) and `session_revocations` (100-day `token_hash` tombstones, longer than the 90-day native credential cap, with the owning `user_id` and `sso_sid`; revocation by `ApplySSOLogout`, `DeleteUserSessions` or `RevokeSessionToken` also upgrades expiry tombstones to revoked so `GetSession` returns `ErrSessionRevoked` vs `ErrSessionExpired` vs `ErrNotFound`). Erasure (`EraseUser`) and `PurgeTenantRows` blank the tombstones' `user_id` and `sso_sid` (the token hash keeps its answer). Restore clears both tables.
- Migration 77 (`session_and_agent_ceilings`) adds `sessions.{hard_expires_at,idle_ttl_secs,last_active_at,session_kind}`, `device_pairings.parent_hard_expires_at`, and `agents.{expires_at,token_revision}` (backfilling existing active bots to `created_at + 90 d`, or `now + 90 d` if already older, so none become silently invalid on upgrade; in multi-tenant databases where `tenancy.mode = 'multi'`, recording migration time in `sessions.last_active_at` on pre-migration rows without shortening `expires_at` so existing native `kyn_` sessions keep their 7-day default while legacy browser sessions enforce 8 h idle / 24 h hard deadlines from that baseline, and dropping pre-migration pending `device_pairings` with no `parent_hard_expires_at`). `GetSession`, `CleanExpiredSessions` and `PutCallSeat` enforce both `expires_at` and `hard_expires_at` (with conditional expiry deletion in `GetSession` so a stale read cannot delete a concurrently renewed sliding session); `TouchSession` slides `expires_at` forward monotonically and never past `hard_expires_at`; `ClampSessionCeiling` persists ceilings and `session_kind` onto legacy session rows; `ExpireSessionToken` deletes and tombstones expired legacy sessions. `SetAgentToken` matches `token_hash`, `token_state`, and monotonic `token_revision` (incrementing `token_revision` on every transition so concurrent revokes beat stale reissues), persists optional `expires_at` and resets `last_used_at` atomically on active rotation, clears `expires_at` on revoke/expire, and when `invalidateDevices` is set removes `e2ee_devices` and clears `e2ee_bot_devices` while advancing its `epoch` (seeding epoch 1 when absent and the owner holds a master key) in the same transaction so concurrent pre-renewal vouches cannot commit; restore clears `agents.expires_at` and bumps `token_revision`.
- Migration 79 (`tenant_allow_meeting_guests`) adds `tenants.allow_meeting_guests` defaulted off (`0`) for every org, existing orgs included, and revokes pre-upgrade `meeting_guests`, clears `meeting_guest_sessions`, and rotates/queues both guest SFU `call_seats` (`session_hash=''`) and single-tenant active SFU meeting calls with active guest links for LiveKit room retirement while keeping human grants and internal-only calls intact. `UpsertMeeting` (when adding/keeping guest keys) and `CreateMeetingGuest` check `tenants.allow_meeting_guests` under a tenant row lock (`FOR SHARE` on PostgreSQL; writer lock on SQLite) and return `ErrMeetingGuestsOff` when off. `UpdateTenantPolicy` / `SetTenantAllowMeetingGuests` atomically revoke active `meeting_guests`, queue SFU retirement for active single-tenant meeting calls and multi-tenant guest `call_seats`, and delete `meeting_guest_sessions` when turning the switch off, and refuse turning it on (`ErrCallCleanupPending`) inside the same row-locked transaction while `pending_call_evictions` has rows for that tenant; `QueueCallEviction` durably records SFU evictions in `pending_call_evictions` until cleared; `RetireStaleCallMedia` runs after external `CreateRoom` and queues that exact room when its call has ended, its epoch moved or its seat (a guest seat also needs the switch on) is gone, so a room recreated after a disable is deleted again and no token is minted for it; `liveGuestInviteSQL` and `GuestSessionStore.Create` also require `tenants.allow_meeting_guests = 1`.
- Migration 80 (`audit_hardening_e2ee_keys_and_guest_seq`) keeps devices with the earliest registration for both identity keys. An earliest `created_at` tie between users stops the upgrade for operator resolution. Within one user, the smallest device ID wins a tie. The migration bounds legacy native `mtg_<UUIDv7>` meetings with a `guest-1` or short `invite-` key and no windows to 24 hours from room creation, preserving KyCalendar schedules and existing windows. It sets admitted guests’ history floor to their tenant room’s current `last_seq` and leaves waiting guests at zero. It adds unique indexes on `e2ee_devices(curve25519)` and `e2ee_devices(ed25519)` (conflicts map to `ErrE2EEKeyMismatch` in `UpsertDevice`), and adds `meeting_guest_sessions.admitted_after_seq` (captured atomically from `rooms.last_seq` under the room lock on initial `GuestSessionStore.Admit`). `RemoveRoomMember` / `RemoveRoomMemberWithBots` atomically remove any bots owned by the departing user from `room_members` before moderator succession, and membership reads (`GetRoomMember`, `ListUserRooms`, `ListUserRoomIDs`, `SharesRoom`, `MessageStates`, `CreateMessage`) require a bot's owner to also be a member of the room. `ApplyTenantLifecycle`, `ApplyTenantDirectory`, `DeletedUnpurgedTenants`, `PurgeAttachmentBatch`, `PurgeTenantRows` and `MarkTenantPurged` refuse deleting or purging `DefaultTenantID` or the stored staff org (`tenancy.staff_org_id`). `CreateMeetingGuestCapped` checks the final window end inside the insertion transaction (`ErrMeetingExpired` once past). `EnsureChannelMeetingGuest` (one ad-hoc guest meeting room per channel, revoking expired keys on window rollover), `RevokeMeetingGuest` and `RevokeAllMeetingGuests` bound ad-hoc guest links and handle transactional revocation and call-seat queueing.
- Migration 81 (`e2ee_canonical_keys`, Go hook `dropNonCanonicalE2EEKeys`) removes E2EE rows whose base64 text is not canonical (`e2eeid.DecodeB64`). It never rewrites one, because signatures cover the uploaded text and a rewritten identity key could collide under the unique indexes.
  - Any one non-canonical `e2ee_master_keys` field (the backup public key alone is enough) clears the identity the way a reset does. Its key backup, pairings, the bot lists it vouched for (deleted) and its devices' cross-signatures go too, then the row.
  - A non-canonical device `curve25519`, `ed25519`, `xwing_key` or self-`signature` deletes the device with its `e2ee_one_time_keys` (fallback keys too) and inbound `e2ee_to_device` rows. These are deleted by name, not relying on the SQLite `foreign_keys` pragma, and valid senders' mail goes with them.
  - A non-canonical device cross-signature alone is cleared.
  - A bot list with non-canonical `devices` or `signature` whose owner keeps their identity is emptied (`devices = '[]'`, `signature = ''`) with `epoch + 1` kept as a floor, the state `SetAgentToken` leaves on renewal, so the owner vouches again above any epoch colleagues saw. Both advance the epoch with a checked `CASE`: a list already at the BIGINT limit keeps that epoch rather than overflow (a PostgreSQL error that would fail the upgrade, a silent REAL on SQLite) or go back (`TestAgentRenewalRejectsConcurrentVouch` case C).
  - One-time keys, backup sessions, pairings and mail with non-canonical text are deleted.
  - It logs one line of per-table counts (`e2ee_bot_devices` deleted, `e2ee_bot_devices.cleared` emptied), never identifiers. The line is written before the migration commits, so the counts hold only once v81 is recorded.
  - The loss is permanent (a downgrade does not undo it). The CHANGELOG entry tells operators to drain queued mail on the old service before stopping writers, and to keep a tested snapshot for rollback only. A capsule restore deletes all to-device mail and pairings (`InvalidateRestoredGrants`), so only a stopped database copy keeps queued mail. It also says how each client re-enrols: web automatically, the bot on `init`, an identity by setting up encryption again, and Android only after clearing its storage, which erases its local keys.
  - Tests: `TestE2EECanonicalKeysMigration81`, `TestE2EECanonicalKeysMigration81IdentityTables`, and `TestE2EEBotListClearedByMigrationIsVouchedAgainAboveTheFloor` (API). Tests of migration 80 run through v80 only (`RunThrough`).
- Migration 80 records the channel in `meetings.source_room_id`, unique per tenant for reusable guest rooms. Every link grant (`EnsureChannelMeetingGuest`, `CreateMeetingGuestCapped`) first re-reads the guest switch under the tenant lock (`ErrMeetingGuestsOff`, `TestLinkGrantsRefuseWhileGuestSwitchOff`); each grant and lobby admission (`GuestSessionStore.Admit`) recheck the grantor's current membership inside their transaction, under the room lock removal takes; a member removed first gets `ErrNotFound`. Bots never count as moderators in succession or in the next-issuer promotion. Derived membership requires current source membership. After the last moderator leaves, the next link issuer becomes owner even if already a member. Otherwise issuing a link preserves the existing role. Channel removal also removes the derived grant, retires seats, transfers moderation and clears the former organizer grant in one transaction. `RemoveRoomMemberWithBots` returns the affected rooms for post-commit notifications.
- `AddRoomMember` checks the bot owner's membership in the insert itself. On PostgreSQL the insert holds qualifying membership rows with `FOR KEY SHARE` through commit. Removals take `FOR NO KEY UPDATE` on the room to serialize succession while permitting foreign-key checks. SQLite serializes the conditional write.
- Migration 66 adds `retained_attachment_versions`, independent of live user/attachment rows, and `attachments.version_id` (the object-store version; empty on disk). `DeleteMessage` moves each posted attachment with a version into it in the same transaction (`retainVersionsTx`), snapshotting the uploader's ID/provider/subject; disk rows retain nothing, so single mode is unchanged.
- Pool snapshots and quota admission include retained bytes without a time cutoff; staged-user usage does not. Erasure discovers/queues retained files even after their live rows disappear. `ClearPendingBlobDeletes` is called only after `Erase` and drops the retained charge with the queue entry; `PurgeTenantRows` drops the org's retained rows before the prefix delete that erases them. There is no member-facing permanent-removal action. Hosted expiry (`KY_ATTACHMENTS_RETAINED_VERSION_TTL`) only reads and releases: `DueRetainedVersions(cutoff, checkedBefore, limit)` lists rows with `retained_at <= cutoff` (inclusive) and `checked_at <= checkedBefore`, least recently checked first, with `Referenced` for a live attachment under the key; `RecordRetainedVersionChecks(released, kept, at)` deletes released rows (the API confirmed the version gone from the bucket) and stamps kept rows' `checked_at`, in one transaction per group, and returns how many rows it actually released, so concurrent records count one release once. Both are idempotent and take no quota lock, because they only lower usage; neither queues blob-delete or erasure work (`TestRetainedVersionChecks`, `TestUnreleasedVersionStaysErasable`). Migration 82 (`retained_version_checks`) adds `retained_attachment_versions.checked_at` and its `(checked_at, retained_at)` index.
- Retained-version integration must preserve immutable original-uploader provenance independently of live attachment/account rows. Member-removal writes must bind that provenance and the tenant to the verified caller; current attachment-delete permissions cannot replace it. API owns fresh KyIdentity authentication. Required erasure/purge cleanup still covers every version and replica copy.
- Migration 65 retains `meeting_guest_sessions.invite_hash`. Unknown old shared bindings and their guest seats are invalidated after queueing the exact issued SFU targets; human grants/seats are preserved. No current token is guessed onto an old principal. Guest creation verifies the current link before replacing a row; reads, admission, call-seat issuance and pruning verify its token hash, room closure and active scheduled window on the primary. A revoked/reissued guest key cannot revive old sessions even when notifications/cleanup were missed. Room non-key locks serialize knock/admission with closure. Single-mode product sessions remain in memory. Upgrade and current-invite/replay/schedule/concurrency regressions exercise both backends.
- `RecoverCallSession` runs under the new room-owner generation, retaining call identity/sticky policy while transactionally queueing every old SFU address and seat, then advancing the media epoch. Another org, expired owner or old process cannot recover/write that record. Peers rejoin with verified current sessions; SQL never restores SDP, media keys or an old bearer. `CallSeats` supplies opaque primary linkage for runtime reconciliation. Ephemeral rollback/departure also fences the exact peer/session/media epoch under its owner lease, so late work cannot retire a replacement; authoritative user/guest revocations retain their principal-wide cleanup path. Hosted `CloseMeeting` queues the old media/seat targets, ends calls, advances/expires ownership and deletes guest admissions in its existing transaction; returned guest IDs are internal post-commit revocation data, omitted from JSON. Single/default closure keeps its existing path. These methods use migration 64 without another schema slot.
- `CreateOwnedCallSession` commits a hosted call and its first authorized seat in one transaction, reusing the principal/session, tenant, owner and membership fences of `PutCallSeat`. Refused initial admission rolls back the call; single-mode `CreateCallSession` keeps its existing behavior. `TestRoomCallInitialSeatFailureLeavesNoOrphan` exercises the runtime boundary.
- Migration 64 adds room-bound `call_room_owners` leases on the database clock, opaque `call_seats`, and durable `pending_call_evictions` independent of deleted account/room rows. Expiry/release advances the owner generation; stale owners cannot create/update/end calls or issue seats. Owned call writes require authoritative active org admission; human/guest seat issuance also locks its active principal and requires room membership/admission. Each seat retains the actual issued SFU address/media epoch, so concurrent revocations cannot substitute a later unissued address. Queueing removes an exact `DELETE RETURNING` snapshot before advancing media metadata in the same transaction; time-based pruning cannot delete a seat without retaining cleanup. A new SFU credential is refused while retired cleanup remains for its org. Human seats bind the verified primary session hash; session deletion triggers on both backends atomically retire its seats/media (SID logout, logout, expiry and account cascade). Another valid session is unaffected. A slot cannot silently replace another peer/session; it must first retain old cleanup, and a stale epoch cannot issue a seat. Session expiry is compared as decoded time, preserving historical SQLite timezone representations. Dedicated administrators and password-restricted accounts cannot get hosted everyday call seats. Single-mode calls have no owner and keep the original write behavior.
- Revocation, room departure and erasure retain SFU cleanup before deleting seats, advance the persisted media epoch/address, and refuse a stale write which would restore the old address. Cleanup retires the old SFU room; peer/user IDs attribute completion without names or media. `ClearPendingBlobDeletes` waits for both blob and call cleanup before the sole erasure audit. Purge retains every old SFU room before call rows disappear and refuses `MarkTenantPurged` while cleanup remains; room-owner/seat rows cascade with rooms. Offline restore expires/advances owner leases, removes seats and queues known multi-mode SFU rooms before ending restored calls. All three new tables join the purge inventory; permanent erased-subject fences remain exempt.

- Multi-mode erasure hands owned rooms to the longest-standing remaining room admin, else the longest-standing member; an existing surviving owner stays owner. Channel roles are assigned at join, so `joined_at` measures their tenure, with user ID breaking ties. There is no editor role. Wrong-org and erased actors cannot inherit ownership; disabled members retain their content and ownership. Room locks use ID order and serialize concurrent departures/erasures. Only DMs and owned rooms with no remaining member are deleted, with their blobs in the same durable cleanup workflow. Empty-room selection excludes the full retained erasure actor set, including still-active bot rows, so completion never depends on actor iteration order or a prior deactivation call. Other members' messages/files and exactly-once completion audits remain intact.

- Migration 63 adds immutable `erased_subjects (subject, org_id, erased_at)` tombstones for KyIdentity subjects, retained across account/org deletion. Backfill uses exact `user_subjects` + `user_erasure_state` provenance and deactivates any restored account; inconsistent cross-org provenance fails migration. `RememberErasedSubject` checks all retained bindings, records every current account ID, and deactivates before cleanup. Unknown accepted subjects are fenced too.
- Native user INSERT/reactivation triggers refuse fenced org-bound subjects, including installer and delayed directory writes. PostgreSQL user creation and erasure share an identity advisory lock; updates serialize on the existing account row. SQLite acquires its writer before erasure binding reads. Single-mode org-less accounts keep their existing behavior. A stale directory event is acknowledged without provisioning; tombstones survive revision resets and event replay.

- Migration 62 adds `tenant_directory`, the verified per-app org snapshot. `ApplyTenantDirectory` serializes with upload admission and grant issuance, rejects conflicting same-revision snapshots, ignores older revisions and keeps deletion terminal. Non-active snapshots queue durable grant cleanup; a newer active snapshot cannot restore access before cleanup completes. Org-bound multi-mode grants and uploads need an active, enabled, valid snapshot at least as new as the tenant lifecycle revision. ID-token/user-event tenant creation alone confers no access.
- Migration 69 adds `messages.original_body`. `EditMessage` is one `UPDATE … WHERE deleted_at IS NULL RETURNING original_body`, so a concurrent delete or erasure always wins (no row: `ErrNotFound`). The update keeps the current body as `original_body` only for an `e2ee_room_v1` message with attachments that was never edited: a genuine first envelope, which holds the files' keys, since edits never repeat them. Plaintext and already-edited rows (pre-E5) keep none. `DeleteMessage` and erasure clear it (`TestChatStoreEditNeverRevivesATombstone`). The update also names the sender, and `edited_at` only moves forward (one more than the last when within a millisecond), so every version is ordered (`TestChatStoreEditsAreStrictlyOrdered`).
- Migration 70 adds `pending_blob_deletes.not_before`. Unattributed entries (`user_id` empty) are upload intents (`QueueUploadIntent`, exactly one unclaimed intent consumed in the same transaction as `CommitAttachmentWithQuota` inserts the attachment) and staged removals (`DeleteStagedAttachment`, `PurgeOrphanAttachments`, queued with the row). `DuePendingBlobDeletes` returns due entries, leasing unattributed ones (`user_id` holds a unique `~sweep:` claim, `not_before` the lease end). Only the matching claim can clear a leased entry. A commit whose intent is leased or gone refuses with `ErrAttachmentInvalid`. `ErrAttachmentNotCommitted` identifies failures before the transaction attempted commit, including quota and authorization refusals. `QueueLateUploadCleanup` makes those published blobs eligible for a fresh sweep. Erasure entries keep their person and are never leased (`TestChatStoreUploadIntentsAndQueuedRemovals`, `TestChatUploadCommitWaitsForSweepClaim`).
- Migration 71 adds `e2ee_bot_devices` (E4): per bot, the device list its owner's master key signed (`devices` JSON, `owner_user_id`, `owner_version`, `epoch`, `signature`). `PutBotDevices` checks the proof against the owner's master row at that version, held in the write's transaction, and only raises the epoch within one owner identity (compare-and-swap); expected 0 inserts, or replaces a list another owner or master version signed, so an owner who reset their identity can vouch again. `DeleteUserDevices` removes a user's devices with their keys and mail (agent revocation).
- Migration 67 adds `tenant_directory.home_region` and `served_cells` (`SetServedCells`, replaced at each multi start). `directoryReady`/`cellServedSQL` add the C5 cell check to readiness, upload admission and `ApplyTenantDirectory` (an unserved cell is effective `suspended`, with a pending revocation); `served_cells` empty means no cells configured (single mode, tests); the staff org (`tenancy.staff_org_id`) is served by every cell under its own stored region. `home_region` is immutable once set: a differing value is `ErrInvalidInput` at any revision, while an empty one (a pre-67 snapshot) is filled in even at the same revision. `PoolUsages` reports only ready orgs. `TenantHomeRegion` feeds the S3 key prefix.
- Per-org `max_upload_bytes` and `max_pending_user_bytes` narrow install safety limits under the quota lock, at reservation and commit. SQLite acquires its writer before quota reads, avoiding concurrent deferred read-to-write upgrades; PostgreSQL keeps the per-tenant advisory lock.

- Web Push endpoint ownership changes require both stored subscription keys to match (decoded base64url); comparison and transfer commit in one transaction, with a PostgreSQL row lock. A mismatch returns `ErrInvalidInput` without changing the subscription. Same-owner registration may refresh keys. Push registration locks the active user before its session, matching logout's user/session order so the foreign-key check cannot deadlock a SID sweep.
- Migration 76 adds `native_push_targets` (`native_push.go`): one row per session (`session_token_hash` UNIQUE, FK to `sessions` ON DELETE CASCADE, so revocation, expiry, logout, `deleteGrants`, restore and org purge all remove it, and so does every bearer 401, which only ever follows a session row's deletion). `token_sealed` and `auth_sealed` are sealed like the Web Push secret with labels `kymessages/native_push_targets.token/v1` and `.../auth/v1`, AAD `native_push_targets\0<column>\0<id>`; without a key `UpsertNativePushTarget` writes nothing. Re-registering identical transport, token and keys only refreshes `updated_at`/`last_ok_at`; any change (or a row that won't open) replaces them and bumps `generation`, keeping `id`. Beyond `maxPerUser` the user's oldest `last_ok_at` go. The upsert locks the active user then the session, like `UpsertPushSubscription`. `principal_tenant_id` is the user's own normalized org.
- Migration 78 (`call_rings.go`, `call_rings_create.go`, `call_rings_ends.go`, `push_wakes.go`; spec 2026-12-11 §4.3–§4.6) adds `call_rings` (one row per rung device: random 128-bit hex `id`, `room_tenant_id`/`caller_tenant_id`/`target_tenant_id`, `call_generation` = the `call_sessions.id`, `state` `pending→ringing→answered|declined|cancelled|expired`, Unix-ms times, UNIQUE `(call_generation, target_session_token_hash)`) and the `push_wakes` outbox (`wake_hash` = SHA-256 hex of the 43-character wake id, UNIQUE `(ring_id, kind)`, `lease_holder`/`lease_until`/`lease_gen`). Neither has an FK: ends outlive sessions and calls. `wake_sealed` (label `kymessages/push_wakes.wake/v1`, AAD `push_wakes\0wake\0<id>`) and `target_snapshot_sealed` (`.../target_snapshot/v1`, `push_wakes\0target_snapshot\0<id>`) are NULLed once a wake is sent, dropped or expired; without a key nothing rings. The payload is exactly `WakePayload(w)` = `{"w":"<w>"}`.
  - Every state change is a compare-and-set on `state IN ('pending','ringing')`; final states are never rewritten. Every ring writer locks in the order users, sessions, `native_push_targets`, `call_rings`, `push_wakes` (`DeleteUser` locks the user before finalizing its sessions), and writes first (SQLite's writer).  Within `call_rings`, PostgreSQL writers that end several rings lock them in id order first (`endRingsTx`), decline and answer lock the target's rings of the call before their own (`lockRingGroupTx`), and a bulk session delete locks all its targets, then all its rings, in id order before finalizing each session, so two devices acting at once never deadlock.
  - `RingSeats` carries seat facts: nil reads `call_seats` in the transaction (multi mode); single mode passes the CallManager's in-memory peers (nil there sees no seat: fail closed). Cross-org rings fail closed (`liveCrossOrgContact`) until #112.
  - Create (`CreateCallRings`, or `CreateOwnedCallSessionRinging` in the call-start transaction) checks in-tx an active human (`ringRoleSQL`: `role` user or admin in single mode; only user in multi mode, where calls admit only user, so an admin is never rung and the send guard cancels a ring whose target became one; never bot) caller member of the room's org seated in the room's active call, rooms of ≤25 members, targets with a live `ring.v1` target whose session authenticates (not muted, active, org ready), 5 newest devices per user, and every §4.5 limit in `attempt_counters` on both engines (PostgreSQL serializes ring writers per caller org); it charges only rings it inserts. Ringing has no install-wide cap (owner, 11 Dec 2026). A target already seated in the call is skipped before any charge. An answer (`AnswerRing`, `PutCallSeatForRing`) also needs the caller still seated, else the ring ends `cancelled`.
  - Multi mode: `PutCallSeat` answers the user's rings for that call, `QueueOwnedCallSeatRemoval` of the caller and `EndOwnedCallSession`/`EndCallSession`/hosted `CloseMeeting` cancel them, each in its own transaction; `PutCallSeatForRing` binds a ring_id join to exactly that generation, writing the call session, the answer and the seat in one transaction (a refused answer changes nothing). Single mode admits the peer first and answers after (`AnswerRing` for a ring_id join, `RingTargetJoined` for a plain join to a running call); until then the peer is hidden from `RingSeats`, so a concurrent guard or claim cannot cancel the ring as "joined". Single mode calls `RingTargetJoined`, `CancelCallRings` and `AnswerRing`.
  - Worker: `DueWakes` → `LeaseWake` (15 s; returns the attempt count) → `GuardWake` (ring or ring_end guard; `ErrWakeDropped` finalizes and drops) → `MarkWakeSent`/`RetryWake`/`DropWake` fenced by `lease_gen`; `DeleteNativePushTargetIfGeneration`/`MarkNativePushTargetOK` only with a delivery's `TargetID`/`TargetGeneration` (empty for snapshot ends). `ClaimWake` and `DeclineRing` follow §4.6 (60 s after `ended_at` they are `ErrNotFound`). `ExpireDueRings` (~1 s; returns the calls it left with every ring final, none `answered`: "No answer", via `noAnswerTx`) and `SweepRings` (30 s, returning its own expiries' "No answer" calls the same way; `CallNoAnswer` rebuilds one call's outcome for a recovering owner; an expiry by a claim, decline or send guard inside `ringTx` records its call generation per transaction (`recordNoAnswer`), queued on commit and rechecked by the next `ExpireDueRings` in its own transaction, so two writers that each saw the other's ring open are still reported (a repeat report only re-sends the same state): reconcile, NULL expired sealed values, wakes go 10 min after expiry, final rings 24 h after ending).
  - `finalizeSessionRingsTx` runs before every session delete (`DeleteSession`, `RevokeSessionToken`, `expireSession`, `expireSessionIfExpired` (idle or hard ceiling), `deleteGrants`, `CleanExpiredSessions`, `ApplySSOLogout`, `DeleteUser`) and `finalizeTargetRingsTx` before every target delete (`DeleteNativePushTarget`, the per-user cap): ringing rings become `cancelled` and their ends carry a sealed transport snapshot; pending ones end without one. A dead token (`DeleteNativePushTargetIfGeneration`), restore, org purge and erasure end or drop rings without ends.
- `push_subscriptions.auth_secret` is sealed at rest (`push_seal.go`): AES-256-GCM under a key derived from `DatabaseConfig.EncryptionKey` (the `<DataDir>/encryption.key` master) with label `kymessages/push_subscriptions.auth_secret/v1`, AAD bound to table, column and row id, stored as `v1:`+base64url. `store.Open` seals leftover plaintext rows idempotently (compare-and-set per row); reads accept both forms. Without a key a write is refused, never stored plain, and a sealed row is skipped on read (logged by id).
- Migration 51 adds IdP issuer/sid/issuance/generation to sessions and device pairings, permanent
  `sso_logout_events` replay IDs and `sso_revocations` fences. Preserve existing sessions,
  pairings and push subscriptions on upgrade; the new binding columns default to unbound.
  Changing this upgrade policy requires owner approval. Push registrations retain the verified
  originating session's sid; a sid logout removes matching bound registrations atomically.
- `SSOGeneration` reads the primary before code exchange. `ApplySSOLogout` persists fences
  by verified issuer/subject/org even before local provisioning. It and grant issuance lock a
  shared `sso_identities` row before the user row. Existing accounts must match subject/org
  before the issuer/jti, fence and matching grant revocation commit together. Subject fences
  (`sso_subject_revocations`) survive account creation/deletion; credential reset fences remain
  keyed by local user ID. A sid targets that IdP session plus every unbound
  session of the verified subject/org; another subject or org is unaffected. Unbound pairings
  remain until subject logout/MFA reset, but cannot mint a session past a sid fence.
  A subject logout revokes every grant and push subscription. Issuance holds the same user row through its
  fence check. The shared generation orders in-flight callbacks independently of pod clocks.
- `ResetDirectoryMFA` spends each unseen reset independently of profile revision ordering,
  with a new credential snapshot, subject fence and grant/push deletion. `directory_mfa_resets`
  deduplicates reset revisions per directory restore generation (reset -1 uses the event ID).
  An accepted profile/deletion resend at revision -1 advances that generation atomically;
  global event IDs remain spent across generations. Delayed resets for a deletion tombstone
  are recorded and acknowledged without recreating the user. Managed MFA resets share the
  ledger and do not rewrite a profile or advance its revision. `ApplyInstallerDirectory` requires the narrowed org_id and
  compares it even on a duplicate before changing authority or accepting the event.

- `AuditStore.ListAuditRecords(offset, limit, prefixes...)` pages newest first by `id`; prefixes match the
  literal action start (`substr`, not LIKE) and the count covers only matching rows.
- `AuditStore.LatestAuditRecord(action)` reads the latest inserted row for one
  exact action, returning `ErrNotFound` when absent. Migration 13 indexes `(action,
  id)`; insertion order handles timestamp ties/backwards clocks without scanning
  unrelated activity. Backup status reads this append-only source, not a second
  shared last-result setting.
- `CompletePasswordChange` atomically compares the old password, updates a flagged local account, clears the flag, deletes sessions/MFA challenges/device pairings and records `auth.password_changed`. Session/MFA/pairing issuance locks the same user row against the verified hash and, for an org-bound account, the `tenants` row while it is active, so a suspension either refuses the grant or sweeps it; MFA challenges persist the creation-time password hash, and consumption returns that snapshot to reject stale completions. Migration 4 discards preexisting challenges because their credential snapshot is unknown.
- `ResetAdminPassword` reactivates a local administrator with the replacement flag set and shares the atomic grant purge and audit path with `CompletePasswordChange`; it also works for disabled accounts.
- `InvalidateRestoredGrants` runs only on an offline restored database: atomically
  delete sessions, MFA challenges, device pairings, push subscriptions and meeting guest
  sessions (a restored admission would readmit a removed guest), revoke active agent
  tokens, clear KyIdentity tenancy sync freshness and both incremental and daily checkpoints, mark active
  customer `tenants` `suspended` until a fresh KyIdentity sync re-admits them (leaving
  `default`, `tenancy.staff_org_id`, terminal `deleted` rows, and immutable `erased_subjects`
  tombstones intact), clear cached storage pool grants (`pool_ceiling_bytes`,
  `pool_expires_at`, `pool_reported_bytes`, preserving `pool_seq` and `pool_required_seq`),
  and audit `restore.grants_invalidated`. Users sign in again.
- Migrations 5–12 and 17–19 built the retired messaging stack; migration 21 drops its tables
  (children first), `messaging.*` audit rows and the three `messages_*` backup settings, and
  is idempotent. Migrations are append-only: keep their SQL.
- SQLite file-URI directory setup decodes the URI path; never create a literal
  `file:` directory. This permits read/write-only restoration of paths with reserved
  characters without accidentally opening a different database.
- `UpdateProfile` writes only username, email, display name, role and status. SCIM and the KyIdentity webhook use it so a stale read cannot revert a concurrent password change or recovery-code redemption. `ListUsers` filters by one exact `UserFilter` field, and by `sso_provider` when `UserFilter.Provider` is set.
- `DeleteUserSessions` deletes the user's sessions, MFA challenges, device pairings and E3 QR pairings (`e2ee_pairings`, pending or sealed) in one transaction (`deleteGrants`, shared with the password paths): a pending challenge or pairing would otherwise mint a session, or hand out the account's encryption keys, after a SCIM or directory revocation.
- TOTP enrolment: `SetPendingTOTP` writes the encrypted secret only on a local account with TOTP off; `EnableTOTP` turns it on only if the stored secret is still the one confirmed, stores the recovery-code digests and deletes every grant in the same transaction; `DisableTOTP` clears secret and codes. Each is `ErrNotFound` from any other state. No migration: the columns exist since v1.
- `CreateUser`, `CreateDirectoryUser` and `ApplyDirectoryProfile` check the username against every other row first (inside the directory transaction) and return `ErrUsernameTaken` (wraps `ErrAlreadyExists`) on both engines; a refused directory write rolls back with its event ID. A write that loses a race to a concurrent insert meets the UNIQUE constraint instead; `uniqueError` maps that engine error (SQLite `users.username`, Postgres `users_username_key`) to `ErrUsernameTaken` too, any other unique violation to `ErrAlreadyExists` (`unique_internal_test.go`).
- `GetLocalUserByUsername` returns only `sso_provider = 'local'` rows, preferring an exact-case match. Usernames are unique only case-sensitively, so password login and `init-admin` must never resolve an SSO row.
- Migrations 15 and 16 add `directory_sync_state` (provider, subject, last applied directory revision). It is deliberately not a users column: it outlives deletion as a tombstone. Migration 16 discarded earlier timestamp-based rows and added `directory_sync_events`, the permanent set of delivered directory event IDs per provider (applied or superseded). It grows by one row per directory change, which is small for the target team size. `ApplyDirectoryProfile`, `CreateDirectoryUser` and `DeleteDirectoryUser` advance it with a conditional upsert and write the user in the same transaction.
- `DirectoryStatuses(provider)` maps each subject to its user status, or `deleted` for a tombstone row with no user. Subjects are not unique: of several rows, a non-active status wins (fail closed). Owned dedicated administrators project as inactive without changing their console role or independent local operators.
- Migration 20 renames the stored suite provider `kysignon` to `kyidentity` in `users.sso_provider`, `directory_sync_state` and `directory_sync_events`; its SQL is idempotent.
- Migration 14 rebuilds `device_pairings` without the six-digit code column; pending pairings (90 s) are dropped on upgrade.
- Migration 24 replaces the legacy `agents` table with the native chat bot/agent registry (`AgentStore`): `user_id`, unique `username`, `owner_user_id`, SHA-256 `token_hash`, and `token_state` (`active` with a non-empty hash; `revoked` or `expired` with an empty hash, enforced on every write). It never stores a plaintext token. `SetAgentToken` and `DeleteAgent` answer `ErrNotFound` for no row.
- Migration 31 adds the end-to-end encryption key server (`E2EEStore`): `e2ee_devices`
  (identity keys never change; a different upload is `ErrE2EEKeyMismatch`), `e2ee_one_time_keys`
  keyed by `(user_id, device_id, fallback, key_id)` because vodozemac numbers one-time and
  fallback keys with separate counters, and the `e2ee_to_device` mailbox. `ClaimOneTimeKey`
  marks one key per call `claimed` (a tombstone, so a retried upload cannot republish it; the
  rows go with the device), never the same key twice (`FOR UPDATE SKIP LOCKED` on PostgreSQL);
  while keys remain but are all locked by other claims it retries with a short backoff (2 s
  budget), and only with none left does it return the live fallback key, without deleting it. A new fallback key retires the old one as a tombstone, so a stale retry cannot restore a retired fallback. `AddOneTimeKeys` enforces its cap
  after the insert inside the transaction, so a retried upload never trips it; on PostgreSQL it
  first locks the device row (`FOR UPDATE`) so concurrent uploads cannot both pass the cap. Mail has no
  cursor: `ToDevice` returns the oldest unacknowledged rows and `AckToDevice` deletes exactly the
  IDs named, because PostgreSQL IDs commit out of order. Migration 54 adds each mail row's sender device keys (`sender_curve25519`, `sender_ed25519`, `sender_signature`, copied at send time), so mail from a device deleted since stays verifiable; older rows carry empty keys, which clients refuse. Only public keys and ciphertext are stored.
- Migration 73 (E7): `e2ee_devices.xwing_key`, set by `SignDevice` with a v3 cross-signature and never changed or dropped (`ErrE2EEKeyMismatch`; a reset keeps it), and `e2ee_to_device.sender_xwing_key`, copied at send time like `sender_master_signature`.
- Migration 68 (E3, `e2ee_identity.go`): `e2ee_master_keys` (one row per user: hybrid master
  key, self-binding, X-Wing backup key and its signature, recovery-key wraps, sealed pin set and
  counter, `version`), `e2ee_devices.master_signature`/`master_version`, `e2ee_key_backup`
  (`(user, version, room, sender_key, session)`, the lowest `first_index` wins, capped per call
  by session count and sealed bytes, bytewise `COLLATE "C"` key columns on PostgreSQL), the
  master-signed device list columns with the reservation of its next epoch
  (`device_list_reserved`, `_until`, `_epoch`), `backup_generation`, and `e2ee_pairings`
  (QR pairings, unique per `(tenant_id, user_id)`, carrying the `master_version` they were opened
  under). `PutMasterKey` is compare-and-swap on `version`; a first setup drops a row the user left
  in another org; a replacement deletes the backup, pairings, pins and device list and clears
  every cross-signature in the same transaction. Pin, device-list and backup writes and
  `SignDevice` run `fenced`: they lock the master row at (tenant, user, version) and call the
  caller's `Proof` with its key before writing, all in one transaction. `ReserveDeviceList` (fenced
  on its `Proof` too) holds
  the next epoch for one digest until it lapses and returns it (`E2EEReservation`; the same
  digest keeps its epoch, another gets one above every epoch granted, and a refusal names the
  holder's lapse); `PutDeviceList` publishes at exactly that epoch under a reservation of its
  digest live by its `now()`, read after the master row is locked, ending it. `DeletePairingUnsealed` deletes only a pairing with nothing sealed. A backup
  write must name the current `backup_generation`, which `DeleteBackup` bumps; every insert and
  replacement must fit the caps, and the others are returned as `Refused` indexes. A
  PostgreSQL schema test asserts the backup key columns collate `C`.
  Backup reads and deletes name the tenant too. `CreatePairing` checks the version and the
  initiator's cross-signature in its transaction. `ListMasterKeys` reads public columns only;
  `PutPins` and `PutDeviceList` are compare-and-swap within the caller's org. Backup writes lock
  the master row on PostgreSQL. `ConsumePairing` is one `DELETE … RETURNING`.
  All four cascade from `users`; restore deletes pairings and keeps the rest.
- `store.Open(ctx, cfg)` initializes and auto-migrates the configured database backend. On
  PostgreSQL `migrations.Run` holds `pg_advisory_lock(hashtext('kymessages:migrate'))` on one
  connection for the whole run and reads `schema_migrations` under it, so replicas starting
  together apply each migration once (`TestConcurrentRunsAllSucceed`). SQLite takes no lock.
- E2EE owns migrations 53–54 after merged webhook removal 52; tenancy starts at 55.
  Migration 55 adds `job_leases (name, holder, expires_at)`. `AcquireLease(name, holder, ttl)`
  is one conditional upsert that wins only when the lease is free, expired or already the
  holder's; it reads the database clock (Unix ms), never a replica's (`TestJobLeaseHandover`). `ReleaseLease`
  deletes only its exact holder's row, so an expired writer cannot release a successor.
  Multi-mode maintenance prunes expired lease rows, including crashed pool exchanges.
- Migration 56 rekeys `meetings` by `(tenant_id, id)`; `meeting_windows` and `meeting_guests`
  gain `tenant_id` and reference `meetings (tenant_id, id)`. It rebuilds and renames the three
  tables, one SQL for both engines (`TestMeetingsPerTenantKeyKeepsData`). Every meeting query
  matches `tenant_id`, and `UpsertMeeting` takes `pg_advisory_xact_lock` on the pair first.
- Migrations 57–58 add multi mode's shared state: `attempt_counters` (`BumpAttempt`,
  `AttemptState`), `pow_spent` (`SpendPoW`) and `meeting_guest_sessions`
  (`GuestSessions()`: keyed by the secret's SHA-256, one live session per tenant, meeting and
  guest key, 4 h expiry). `seen_at` is on the database clock: each replica `Touch`es the guests
  it holds sockets for every quarter of the leave grace, and a leave timer (`DeleteIfUnseen`) ends a
  session only when nobody touched it for the same window reads use, 1.25 × the grace
  (`TestSharedLobbyOverlappingSocketsAcrossReplicas`, `TestSharedLobbyPollingAfterDisconnect`).
  Departure does not depend on that timer: `BySecret`, `ByID`, `InRoom` and `Admit` accept a
  session only if `seen_at` is within `live` (the lobby passes 1.25 × the leave grace), so a
  replica that exits or a failed delete cannot keep an admission usable. Every authenticated
  guest request atomically validates and refreshes the session with `BySecret`, so a waiting guest who only polls stays listed
  (`TestSharedLobbyAdmissionLapsesWithoutAnyReplica`). The socket check for a guest connected to this replica refreshes the session before reading it, so a database outage longer than the window does not drop a connected guest (`TestSharedLobbyConnectedGuestSurvivesAnOutage`). `PruneShared` deletes rows nobody touched
  for 10 minutes. `PruneShared` deletes
  expired rows; the leased maintenance loop runs it in multi mode only.
  `migrations.Run` refuses with `ErrNewerSchema` a database whose `schema_migrations` holds a
  version above this build's newest (image rollback, or a capsule from a newer build), before
  running anything. It takes only `sqlite` or `postgres`/`postgresql` and picks its placeholder
  from that.
- `GetAllSettings` returns any row scan error rather than omitting the row. `SetSettingOnce` stores a value only when the key is unset and returns the stored one, so the first replica wins (`blobs.store_id`).
- Migration 59 adds the org storage pool to `tenants`: `pool_seq` (each report's sequence,
  `NextPoolReport`, which takes it and the usage snapshot in one transaction, so it rises across replicas and a later sequence never carries an older total), and KyIdentity's latest grant
  (`pool_ceiling_bytes`, `pool_expires_at` in Unix ms, `pool_reported_bytes`). `SetPoolGrant`
  applies only to the latest numbered report; a stale response records `pool_required_seq`, invalidates growth grants and pauses reports for that org. Only explicit offline operator reconciliation (`RaisePoolSeq`) releases it; the reporter never follows a newer writer automatically.
  With `AttachmentQuotaLimits.Pool`, `ReserveAttachmentQuota` and `CommitAttachmentWithQuota`
  check the org's usage plus the new bytes against the unexpired ceiling under the tenant lock:
  `ErrPoolFull`, or `ErrPoolUnavailable` with no grant or an expired one. Single mode never sets
  `Pool` and never reads the columns.
- Migration 61 adds `tenants.missing_since` and `tenants.purged_at` (`tenancy_sync.go`). The org
  purge deletes a deleted org's attachment rows in batches (`PurgeAttachmentBatch`,
  `DeleteAttachmentRows`), then every other row child first (`PurgeTenantRows`, under the upload
  commit's tenant lock). Retained charges, `pending_blob_deletes` and every accepted erasure's
  state (`user_erasure_state`, `user_erasure_actors`, `user_subjects`) outlive it. The last step,
  `MarkTenantPurged`, is called only after the caller confirmed the org's whole blob prefix empty;
  in one transaction under the tenant lock it refuses while any queued blob delete
  (`ErrObjectCleanupPending`) or SFU cleanup (`ErrCallCleanupPending`) remains, then drops the
  retained charges, records every still-pending erasure of the org complete (audited
  `sso.user_erased`, once), deletes the erasure workflow rows (the `erased_subjects` fence stays)
  and marks the org purged (audited `tenancy.org_purged`). `EraseUser` and `DeactivateForErasure`
  take the same lock and do nothing for a purged org, so a stale erasure cannot recreate state.
  Migration 83 (`hosted_erasure_state`) adds `tenants.purge_check_after` (`DuePurgeTenants(now)`,
  least recently deferred first; `DeferTenantPurge`), `tenants.purge_started_at`
  (`StartTenantPurge`, for the upload settle window) and `pending_blob_deletes.uploader_id`.
  `QueueUploadIntent` refuses a deleted org (`ErrForbidden`); `TenantQueuedBlobDeletes` counts an
  org's queued deletes. `DeferPendingBlobDeletes(refs, until)` makes queued deletes due again only
  at `until`, keeping each entry's owner (an erasure's person, or a sweep's claim). The `tenants`
  row stays as a tombstone. With `ActiveUploader`, a commit also needs its org active, so an upload
  in flight when its org is deleted commits nothing. `ApplyTenantLifecycle` clears
  `missing_since`. Room webhooks go by the `rooms` cascade (the E2EE build drops that table); a new
  table with `tenant_id` must join `PurgeTenantRows`.
- Every `pending_blob_deletes` insert keeps the blob's uploader (`uploader_id`) independent of the
  entry's owner (`user_id`: an erasure's person, empty for an intent or staged removal, or a sweep
  claim): upload intents and late cleanups take it from the request, staged removals and erasure
  queueing from the attachment row (another person's file in a room an erasure removes included),
  retained copies from their uploader. `ErasureBlobs` finds the person's (and their bots') entries by
  owner or uploader; and `ClearPendingBlobDeletes` records an erasure complete only when no queued
  entry is owned by the person or uploaded by them or one of their bots, the org is not deleted
  (its erasures complete in `MarkTenantPurged`), and no queued entry of the org has an unknown
  (empty) uploader, besides the retained and SFU checks (`TestHostedErasureWaitsFor*`,
  `TestUnknownUploaderBlocksErasureCompletion`). Migration 83 backfills `uploader_id` from a
  surviving retained copy or attachment row of the key and leaves the rest empty
  (`TestHostedErasureStateBackfillsUploaders`). `AdmitUpload(reservation, key, uploader,
  activeUploader, notBefore)` is an upload's last step before it writes its object: under the tenant
  lock it requires the reservation (erasure deletes it), the org not deleted and, in multi mode, the
  uploader active, and queues the intent with its uploader in the same transaction
  (`TestAdmitUploadSerializesWithErasure`); `QueueUploadIntent` remains for tests and tools.
- A tenant directory snapshot never changes a recorded `home_region`, not even with the org's
  deletion; a deleted org with none takes it from a later snapshot, without reactivation
  (`TestTenantHomeRegionSurvivesDeletionAndCanBeRepaired`).
- `ErasureBlobs` and `EraseUser` (`erase.go`, multi mode `user.erased`) delete one person's data:
  account (sessions, MFA, presence and push cascade), pairings, reservations, reactions,
  memberships, owned bots and their content/accounts, staged and posted attachments, and every DM whose
  other members are all gone; their messages elsewhere become tombstones (`body`, `sender_name`
  emptied, `deleted_at` set, row kept). KyIdentity first records `RememberErasedSubject`; the API then runs `DeactivateForErasure` (status
  `deleted`) and drops every grant, then `EraseUser` removes the rows and, in the same
  transaction, queues every blob they named (and every retained copy) in `pending_blob_deletes`.
  The API does no storage work itself: the multi-mode attachment sweep drains the queue
  (`DuePendingBlobDeletes`, `ClearPendingBlobDeletes`), each object within its own deadline.
  `ErasureBlobs` lists what an erasure covers (tests and tools). Both are idempotent and need no
  account row. The completion audit `sso.user_erased` names only `user:<id>` and commits once,
  when every queued object it waits for is confirmed absent (see the uploader bullet above).
- `HoldUploadIntent(key, until)` keeps an upload's intent after its object write failed and makes
  it due only at `until` (the API uses twice the object-operation limit): a write that failed at
  the client may still land, so only a later exact-key listing by the sweep may clear the intent,
  and until then the uploader's erasure and the org's purge wait
  (`TestHosted*WaitsForAWriteThatFailedAtTheClient`).
- `user_erasure_actors` retains the human and owned bot IDs before deactivation. Every actor's messages, memberships and attachments join the same durable workflow, with pending blob deletes attributed to the human owner and one completion audit. Actor IDs outlive removed agent/account rows so retries remain complete. `DeleteAgent` records the exact owner-to-bot association in that table atomically before ordinary registry removal, using the live owner or retained `user_subjects` mapping; a later erasure therefore includes previously removed bots. No ownership is inferred from usernames or audit text.
- Migration 60 (`erasure_state`) adds `pending_blob_deletes` and `user_subjects (provider, subject, user_id, org_id)`: `DeleteDirectoryUser`
  and `EraseUser` record an org-bound account's mapping before its row goes, so an erasure after
  `user.deleted`, a repeat, or a recreation under a new ID still finds every account the person had (`ErasureTargets`; the key is provider, subject and user ID). Single-mode
  accounts (no org) are never recorded.
- `AttachmentQuotaLimits.ActiveUploader` (multi mode) makes `CommitAttachmentWithQuota` refuse
  (`ErrForbidden`) an uploader whose account no longer serves.
- `PurgeOrphanAttachments` returns `BlobRef`s (tenant and key), and `AttachmentTenant` returns a blob key's org, because the multi-mode blob layout needs each blob's org.
- `EnsureTenant` provisions a tenant row with an empty `display_name` (never copying the tenant UUID); `SetTenantDisplayName` records a human org name when supplied.
- SQLite runs in WAL mode with foreign keys enabled.
- PostgreSQL queries are rebound dynamically from standard positional parameters.
- MFA challenges and device pairings are consumed with database state transitions that permit exactly one successful use.
- Recovery-code hash updates use optimistic concurrency so simultaneous redemption cannot reuse a code.

- Installer config, owned identities, authority changes, durable revision/digest fences and
  native SQL audit commit together. Common setup retains the full immutable envelope;
  checks and reruns do not write or reactivate revoked accounts.
- Directory offboarding and `user.mfa_reset` replace a managed row's `password_hash` (it holds
  no password) with a random value in the revoking transaction, so session, MFA-challenge and
  pairing creation fenced on an earlier snapshot fail. `CreatePairing` takes that snapshot too.
- Native user/settings writers cannot change installer-owned authority. Managed browser
  sessions require the exact retained issuer/subject/user/role binding. Directory deletion
  retains the row as `deleted`; it cannot be reactivated.

- Shared leave timers rearm while a disconnected guest keeps polling. The eventual database delete emits one departure and evicts the call seat; deterministic scheduler callbacks cover polling beyond the first timer and later inactivity.
- `user_erasure_state` tracks pending and completed erasures. `ClearPendingBlobDeletes` commits each completion and its sole `sso.user_erased` audit together, only when all of that user's queued deletes are gone. Replays retain completion; retries read their queued keys through `ErasureBlobs`.

- Migration 61 atomically queues missing-org grant revocation with suspension in `tenant_pending_revocations`. Pending cleanup fences primary tenant reads, grant issuance and upload commits even if a lifecycle event resumes the org; only successful revocation removes the fence. Purge also deletes `user_erasure_state`.

## Verification
- `go test -v ./internal/store/...`
- `migrations/migrations_test.go` builds a v16 database through the test-only
  `RunThrough` seam (`export_test.go`) and checks migrations 17, 19, 20 and 21 on both engines,
  and the newer-schema refusal through `Run` and `store.Open`.

## Child DOX Index
None.
