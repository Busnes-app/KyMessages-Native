# SSO

## Purpose
Provides KyIdentity sign-in (OpenID Connect) and KyIdentity's signed directory sync webhooks. There is no generic OIDC or SAML provider.

## Ownership
Owns the application adapters around KyIdentity OAuth/OIDC login and the HMAC-SHA256 signed directory sync webhooks. `syncstatus.go` owns the webhook record and the rejection counters.

## Local Contracts
- Org-list `quotas` is a JSON object: optional integer `max_upload_bytes` (1 KiB–100 MiB) and `max_pending_user_bytes` (1 KiB–2^53 bytes); omitted keys use install safety limits and configured values only narrow them. Unknown keys, null, noninteger or out-of-range values suspend that org rather than silently relaxing limits. Fixing a conflicting snapshot requires a newer org revision. The shared storage pool is independent. Explicit deleted listings retain a tombstone even for an org never held locally.

- `VerifyLogout` accepts only RS256 `logout+jwt` for the configured issuer/client, with a
  two-minute iat/exp window, jti, subject, back-channel event and no nonce/token_use.
  Multi mode requires a canonical org_id; the database compares it with the subject's account.
  `LogoutClaims.Reason` (`ky_reason`) is `LogoutOrgNotActive` when the org caused the logout,
  and `LogoutSignInAgain` when KyIdentity was restored from a backup or asks only for a new sign-in.
  `LogoutClaims.Restored` (`ky_restored`, only JSON `true` and only with `LogoutSignInAgain`) says nothing but the
  restore ended it. `LogoutClaims.Marker` reads a sid that names no session:
  `agents.<unix seconds>.<64 hex>` is the person's bot tokens; another word in that form is a newer KyIdentity's and ends
  nothing. A real KyIdentity sid is 64 hex digits, and any other sid (another provider's may contain a dot) is an ordinary one. It checks with
  the discovery and keys `ReadLogoutKeys` read last (its own copy, used for five minutes, no client secret) and
  never waits for the network. `ErrLogoutUnchecked` says nothing about the token: read the keys and check
  again. A token naming an unknown key is invalid only if the keys were read after it arrived.
- `revokeTenant` is the one sweep of an org that stopped serving (webhook and tenancy sync): a
  deleted org's members lose their sessions (`DeleteUserSessions`, `OnUserRevoked`), any other org's
  keep them (`PauseUserGrants`, `OnUserPaused`). One that runs out of time is kept in memory for a
  minute (`tenantSweep`), so the next sync goes on with the members not tried yet, then those that
  failed (`TestTenancySyncFinishesALargeOrgOverSeveralTries`).
- An inactive `user.created` or `user.updated` with `ky_reason: "org_not_active"` (KyIdentity turned
  this app off for the person's org or for everyone, in either mode; the org itself stays active) makes
  an active person `store.UserPaused` (a disabled one stays disabled) and revokes nothing; `OnUserAppOff` then ends sockets and calls. If that
  fails the delivery fails, and its repeat, although already applied, runs it again while the person is
  still paused (`TestAppTurnedOffRepeatsTheNotice`). The stored role stays until an active update brings one. That update lifts the pause; any other
  reason, or none, revokes as usual, also after a pause (`TestAppTurnedOffKeepsSessionsUntilAccessEnds`,
  `TestInactiveUpdateForAnotherReasonRevokes`, `TestAppTurnedOffInSingleMode`).
- `user.mfa_reset` uses `ResetDirectoryMFA`: independent reset replay record, credential fence
  and all grant/push deletion commit together without a profile upsert. The sessions end as expired (401
  `session_expired`), so apps keep their data. Newer profile events
  cannot suppress an unseen reset; duplicate reset delivery preserves a later sign-in. Restore
  generations permit newly reused revisions while keeping old event IDs spent. A reset for a
  person without an account (never held, or deleted) is acknowledged, so that it holds nothing up in KyIdentity; sign-ins that
  began before it end without an account or session (`TestResetBeforeTheFirstSignInEndsOneUnderWay`).
  `ky_event_at` (whole Unix seconds, a JSON number) says when the reset happened: only what was
  signed in with an ID token issued up to `EventCutoff` ends, 10 seconds later (`eventClockMargin`: KyIdentity's servers
  date both by their own clocks; added there and nowhere else), and a sign-in under way counts by its token
  too (`TestLateReset…`). Missing, no such number, before 2020 or more than `syncauth.DefaultWindow` in the future: everything ends.
  An ID token whose `iat` is missing or as far in the future is refused (`TestSignInNeedsAPlausibleIssueTime`).
  The other events carry it as well and ignore it: a person who has no access has no newer sign-in to keep. Both reset and deletion compare an existing
  account's org_id before writing. Managed directory events apply the same binding check.
- An inactive `user.created` or `user.updated`, whatever its reason, and a `user.deleted` for a person
  without an account go to `FenceDirectorySubject`: event ID, revision and the same fence, never an
  account, whoever has the username here (`TestRemovalOfAPersonWithoutAnAccountCreatesNone`). An
  active update creates the account later.
- An event that found no account and then `store.ErrSubjectHasAccount` (a first sign-in or another replica created it
  meanwhile) is applied once more in the same delivery, under `lockSync`; a second time it is a 503 with nothing spent
  (`TestEventEndsAFirstSignInThatFinishedMeanwhile`, `TestCreationBesideTheFirstSignInLeavesOneAccount`,
  `TestEventThatMissesTheAccountTwiceIsRepeated`). A sign-in that finds one goes on with it and every usual check
  (`createSSOUser` in `internal/api`, `TestFirstSignInChecksAnAccountThatAppeared`).
- An inactive update without a `userName` (KyIdentity sends no profile with some removals) frees the username: the account is `removed:<user ID>` until an active update names it again, and keeps its display name, or the username when it had none. One with a `userName` keeps it, and so does a paused person, with their address. Nobody is switched on as `removed:`: an active event whose name another account in use holds, or without a name, is then refused as `ErrSyncUsernameConflict` and stays unspent; an inactive one that still reports the old name is applied without a conflict entry (`TestNobodyInUseHasARemovedName`). Somebody new with an old name gets no special notice in a new conversation: their display name and safety number tell them apart (`TestRemovalWithoutAUsernameFreesIt`; who takes a name over: `internal/store/AGENTS.md`, `TestUsernameMovesOnFromAnAccountNotInUse`).
- `KyIdentityClient.HandleSyncWebhook` implements KyIdentity's suite-webhook contract: a bare SCIM 2.0 User body verified with `ky-primitives/syncauth` (event type and ID are signed headers, ±5 minutes) before any local change. Events: `user.created`, `user.updated` (`active:false` deactivates), `user.mfa_reset`, `user.deleted` and, in multi mode, `user.erased`; others (and `user.erased` in single mode) are ignored with success.
- `user.erased` (multi mode) is the bare inactive SCIM user with `org_id` (canonical UUID, else 400) and no `meta`. Under `lockSync` it erases every account the subject had: its current row and each kept in `user_subjects` (`ErasureTargets`). An accepted subject gets a permanent `erased_subjects` fence even when never held; a known different-org binding is acknowledged without change (audited `sso.org_mismatch`). Repeats retain the same fence and cleanup targets. Otherwise it calls `OnUserErased` (the API's `eraseUser`: the short first step, which hides everything), and then, without the lock, its `finish` until no row is left; an error or the deadline fails the delivery (503) so KyIdentity retries.
- Tenancy sync (`tenancy_sync.go`, multi mode) applies the erased feed before org admission. `ApplyTenantDirectory` enforces the listed revision, including disabled apps as suspended and explicit deletion as terminal. See [tenancy design §7](../../docs/superpowers/specs/2026-11-23-tenancy-design.md#7-lifecycle-gaps) for the missing-org guard and startup freshness rules.
- A sync that fails after it read the whole org list returns an `AfterListError`: `Opens(org)` says whether that list lets this server serve the org, though it may not be applied yet. A first sign-in waits only then or when the list was not read (`internal/api/sso_first_minute.go`).
- Checkpoints cover erasures whose first step is committed (the rest goes on by itself and must not hold up the org list) and whole org revisions (all ties). The daily full job keeps separate progress; incremental ticks can build on it. A full retry checks membership against a fresh, fully paged list from zero, revisiting previously marked missing orgs even below the write checkpoint. Startup reads from zero without changing daily progress. An unchanged incremental tick reads state and pending revocations together and refreshes the freshness stamp at most once a minute.
- A full read (daily or startup) loads `TenantSyncSnapshot` once and skips each org `listedOrgUnchanged` finds already applied exactly as listed (revision, lifecycle revision, status, enablement, valid quotas, region, effective status for the served cells, no missing mark or pending revocation; a stored deletion with its region; another cell's org with no tenant row). Refused quotas, restored suspended rows and conflicting snapshots are applied as before. A batch of only skipped orgs defers its checkpoint to the next write or the end (`TestTenancyFullReadAppliesOnlyChangedOrgs`, `TestCellsDroppedCellSuspendsUnchangedOrg`).
- Sync times (`tenancy.kyidentity_synced_at`, `tenancy.full_sync_at`) are stamped from the database clock (`StampTenancySynced`, `FinishTenancyFullSync`), never a replica's own; an incremental tick also re-stamps a time it finds in the future. Ages are measured on the database clock too (`store.TenancySettingAge`; the tick's re-stamp check uses `TenancySyncState`'s `store.TenancyDBNowKey`), so no replica's wall clock enters a decision. `SyncAgeFresh(age)` is fresh when `-SyncAgeTolerance` (1 s, sub-second rounding) ≤ age < `StartupSyncMaxAge`; a time further ahead of the database clock is not fresh (logged), an unset or unparseable one is not fresh, and a future `full_sync_at` leaves the daily read due (`TestTenancyFreshnessUsesTheDatabaseClock`).
- `StartupSync(ctx)` runs the read synchronously; `StartupSyncWithin(ctx, wait)` (what `cmd/server` uses) waits at most `wait`, then serves on a `tenancy.kyidentity_synced_at` younger than `StartupSyncMaxAge` while the read finishes under ctx, and with none waits for the read; its channel closes when the read ends. The freshness fallback (`lastSyncAge`) reads on `context.WithoutCancel` plus its own 10 s deadline, never the failed read's spent context (`TestTenancyStartupServesOnRecentSyncWhileReadIsSlow`, `TestTenancyStartupWithoutRecentSyncWaitsForTheRead`).
- With `TenancyConfig.Cells`, `applyListedOrg` skips an org of another cell that has no tenant row, records the listed `home_region` otherwise (another cell's org is suspended). The staff org keeps its listed region and is never skipped; the store admits it in every cell. Both `org.deleted` webhooks (`HandleSyncWebhook`) and directory sync (`applyListedOrg`) refuse deleting `TenancyConfig.StaffOrgID` (`ErrSyncStaffOrgProtected`, rejection reason `staff_org_protected`, audited `tenancy.staff_org_delete_refused`).

- Hosted keyring handoff: `BuildKeyringAuthURL` adds a validated X-Wing `keyring_pk` (`keyringhandoff.WithKeyringPK`; `BuildAuthURL` is unchanged), and `BuildNativeKeyringAuthURL` additionally takes the client-supplied PKCE `S256` challenge and optional `fresh` (`prompt=login&max_age=0`) for Android native flows; `ExchangeCode` wraps OAuth `invalid_grant` responses with `ErrCodeExpired`. The ID token's `keyring_handoff` claim fills `IdentityClaims.KeyringHandoff` and `KeyringOrgID` (present only on authorizations that carried `keyring_pk`); `ClientID` is the OAuth client that signed in. The callback/native exchange in `internal/api` binds these to the session.
- ID tokens' `export_only` claim fills `IdentityClaims.ExportOnly`; the API limits such a sign-in to exporting (`internal/api/AGENTS.md`). `listedExport` decides from the listed org whether its members may export (this app still enabled, and `deletion_scheduled`, or `suspended` with KyIdentity's `export: true`; `TestListedExport`), stored with the snapshot (`TenantDirectoryEntry.Export`). The SCIM `id` is the OIDC `sub`. Self-hosted, a role named exactly `admin` anywhere in `roles` maps to admin (KyIdentity sorts them by name, so the primary one is only the first), no such role to user (`TestDirectoryAdminRoleAnywhere`). Hosted, the directory never touches the role (a new account is a user; `TestHostedDirectoryLeavesTheRoleAlone`): the ID token's `roles`, a list of names (`IdentityClaims.Roles`), decide it at each sign-in (`internal/api/AGENTS.md`). Unauthenticated is 401, a body without `id` or `meta.version` is 400.
- An acknowledged delivery (applied, superseded or duplicate; the same set that wakes the sweep) writes `kyidentity_webhook_last` (`WebhookRecordKey`, `WebhookRecord{at, kind}`) on a detached 5 s context. `syncstatus.go` is its only writer; a failed write is logged, never a failed delivery. Refused deliveries (`ErrSyncUnauthorized`, `ErrSyncMalformed`, `ErrSyncUsernameConflict`) are counted in memory only (`Rejections()`: count since start, last time, last reason); bodies are never kept. Reasons: `not_configured` (secret unset or shorter than `syncauth.MinKeyBytes`), `bad_signature` (missing or not matching), `stale` (outside ±5 minutes), `bad_headers` (event type, ID or timestamp missing or unparseable), `malformed` (signed, but not a usable SCIM user), `username_conflict` (signed, but a `user.created` whose username another account holds).
- A username another account holds (`store.ErrUsernameTaken`, exact case, including a write that lost a race) is never merged into or alters that account, and is logged once (without usernames) and audited `sso.sync_conflict` (resource the opaque subject, details `subject="..."`, plus `user_id="..."` on an update). Other refusals reach neither the database nor the audit log.
  - When an active event would create the account it is `ErrSyncUsernameConflict` naming the username: 409, counted as `username_conflict`, nothing written (the event stays unspent). KyIdentity sends a refused `user.created` once more as `user.updated` (event ID `<id>:update`), which gets the same 409, and does not repeat a refused update, so recovery is manual: rename the local account (`KY_ADMIN_USERNAME` only applies to an empty database) or change the KyIdentity user, then press Resync Directory on the system in KyIdentity, which sends the user as a new event.
  - On `user.updated` only the rename is refused: the user keeps its stored username and everything else (status, role, email, name) applies, sessions and the tokens of the person's bots are revoked on a status or role change in the same transaction as the profile and the event ID (`store.ApplyDirectoryProfile`; a failure leaves the event unspent, so its redelivery makes the whole change), `onUserEnded` (live sockets, calls) runs after the commit, `onUserCheck` instead for an event that applied nothing (`endLive`: maybe a repeat after a failed `onUserEnded`), and the delivery is acknowledged. A deactivation or downgrade carried with a clashing rename can never be dropped, and a 409 here would be a permanent refusal for KyIdentity, losing it. `ErrSyncUnauthorized` wraps its cause with `%w`, so reasons are told apart with `errors.Is`. A delivery that fails on the database (503; 500 for `store.ErrCommitUnknown`) is neither recorded nor counted.
- PKCE with `S256` is enforced on all OAuth/OIDC authorization requests.
- New ID-token sign-ins require provider signature, issuer, audience, expiry, one-time nonce,
  nonempty sid and iat before claims are trusted; the verified binding is retained in the session.
- OAuth discovery, authorization URLs, PKCE parameters, code exchange, and token verification are delegated to `golang.org/x/oauth2` and `coreos/go-oidc`; application code only maps verified claims.
- Login does not require `auth_time`, but a plausible signed one (positive, not after `iat`
  or now) becomes `IdentityClaims.AuthenticatedAt`, the session's credential time for
  step-up; the callback time never stands in for it. `BuildAuthURL` with `fresh` adds
  `prompt=login` and `max_age=0`. A `login_hint` goes only to the configured KyIdentity
  issuer’s own authorization origin.
- `MayOpen(sub)` asks suitedir `Apps` (`GET /api/suite/apps?sub=`): true when the list is non-empty, which KyIdentity gives only an active user who may open the calling app. `ErrSuiteOff` without KyIdentity; any other error is returned, and callers fail closed (`pair/verify`). A client in ctx (`oidc.ClientContext`) makes the call.
- `SuiteEmailDomains` uses `SuiteRequest` to read the admin-set `/api/suite/email-domains` list with app credentials and a two-second deadline. Send neither the email nor its domain. Unavailable or malformed lists become empty; routing is advisory.
- Every IdP call (discovery, keys, code exchange) uses a client with `idpTimeout` (10 s) unless the caller's context carries one (`oidc.ClientContext`, tests); discovery also runs under that deadline, so a hung IdP cannot queue sign-ins behind the flow's discovery mutex (`TestDiscoveryAgainstAHungIdPTimesOut`).
- Profile and deletion events are ordered by KyIdentity's per-user revision (`meta.version` `W/"n"`), never by timestamp or arrival. Updates apply one at a time (`lockSync`, which waits no longer than the delivery's context) and only through `ApplyDirectoryProfile`/`CreateDirectoryUser`/`DeleteDirectoryUser`, which apply only a revision newer than the subject's persisted one; equal or older revisions (outbox retries, delayed deliveries) succeed without effect, across restarts and after deletion. Deletions of subjects with no local account still record their revision. `-1` is KyIdentity's post-restore resend and resets the order. Because a reset lowers the stored revision, every delivered event ID is also spent, applied or refused, atomically with the write in `directory_sync_events`; a redelivered event is acknowledged without effect even across a reset. An ID goes 14 days after a sweep first saw it, but only where the revision alone keeps an old message from changing anything: KyIdentity's revisions are times in milliseconds (since 23 December 2026; such a version sends no `-1`), and the ID came after the last `-1`. All others stay (`TestDirectoryMessagesAfterTheCleanUp`). Status or role changes end the user's sessions: as revoked for somebody who is no longer active, as expired (sign in again) for somebody in another role.

- Managed setup requires verified issuer/sub ownership and reads the client credential
  from its protected reference per flow. Login redirects can reuse the configured issuer's
  discovery metadata after this check; the exchange still uses current discovery, and logout
  one at most five minutes old.
  Native global roles, email and usernames do not authorize managed account creation or
  administration.
- In managed mode the suite sync route uses the installer directory handler: positive
  canonical revisions, exact duplicate digest acceptance, stale/conflicting refusal and
  app claim `kymessage.admin`. Native unmanaged webhook behavior remains independent.

- Every tenancy sync sweeps the orgs in `tenant_pending_revocations`: those waiting before it reads the lists, within half of its time, and those the lists (or missing detection) took offline after them. One that fails or hangs does not fail the sync: it logs `ALERT: org … stays offline`, keeps its row, which refuses the org even when it is listed as active again, and is tried again by the next sync, which begins at another waiting org (`rotated`; `sweepPending`, `TestTenancySyncGoesOnPastAStuckOrg`). Only the `org.deleted`/lifecycle webhook answers with the failure, so KyIdentity sends it again.

## Verification
- `go test -v ./internal/sso/...`

## Child DOX Index
None.
