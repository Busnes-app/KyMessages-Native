# Incoming-call push ringing for Chat Android

Status: **approved by the owner, 11 Dec 2026** (all six decisions as recommended, §10).
Revised for council rounds 1–6 and the PR Reviewer Guide. The build follows §11.

Owner, 11 Dec: "I want push ringing added to the Android app. Once all the Android Apps are
built, we will do a copy migration to iOS."

Sections marked **Android contract** are what the KyMessages-for-Android build follows.
The rest is the server's half.

## 1. Today

- **Chat Android:** E2EE calls (P2P and LiveKit), `CallForegroundService`, picture-in-picture.
  - It notices an incoming call only from `call.state` on its socket while `MainActivity` is
    open, and shows it only as a marker on the room.
  - It has no push (no FCM or UnifiedPush dependency), no ringing, no incoming-call UI and
    no Telecom.
  - The 15-minute unread job counts unread messages only. A locked hosted keyring account
    runs nothing in the background.
- **KyMessages-Native:** browser Web Push only (`internal/api/push_handlers.go`,
  `push_subscriptions`).
  - `dispatchCallPush` sends a 60 s Web Push when the first person joins a call.
  - There is no native push, no ring state, no unanswered timeout and no push budget.
  - A native device is just a bearer `sessions` row (#110). The old `device_pairings.push_token`
    column is written but never used.
- **Cross-org calls (#112, spec open):**
  - `call_seats` keeps `tenant_id` as the room's org and adds `principal_tenant_id`, the
    participant's own org.
  - Every cross-org use re-checks `LiveCrossOrgContact`.
- **Reused patterns:**
  - Direct FCM from inside the cell: KyPost #842 (`processor/push_fcm.go`,
    `native_sender.go`, `push_budget.go`) and KyIdentity #401 (`internal/mfa/push_fcm.go`).
  - The `kyhosted` build refuses relays.
  - UnifiedPush (RFC 8291) in kypost-android and kyauth-android.

## 2. Summary

1. **A generic wake, then fetch.**
   - Every push, whether a ring or its end, is one fixed-size opaque value: `{"w":"<43 chars>"}`.
   - The app claims it over its own authenticated, pinned channel to learn what it means, and
     only then rings or stops ringing.
2. **One transport-neutral contract on the server.** FCM, UnifiedPush and, later, APNs all
   carry the same wake. Only the sender differs.
3. **Rings are fenced server state.**
   - They are created and sent through a durable outbox. Every insert and every send
     re-checks, in the same transaction, that the call generation is still active, that the
     caller is still in it, and that the cross-org contact is still live.
   - Answering, declining, hang-up, call end and the 45 s timeout end them.
4. **Abuse limits:** per call, caller, caller-and-target pair, target user, device fan-out and
   the caller's org.
5. **Android rings with a `CallStyle` notification**, registered with Core-Telecom
   `CallsManager`. It may add a full-screen intent only for an authenticated, active ring on a
   locked or non-interactive phone.
6. **The keyring rules from #17 and #18 hold.**
   - Ring work is bound to the lifecycle's session identity and epoch.
   - Stale results are dropped, and every epoch bump stops ringing synchronously.
   - No engine opens. DENIED and UNKNOWN origins never ring.

## 3. Transport per flavour

| Build | Server | Transport |
|---|---|---|
| Play (Krotri) | Hosted Krotri cell | **Direct FCM from the cell**, through the shared KySecurity Firebase project (`device-streaming-e3aa5b87`), the KyPost #842 pattern. The `kyhosted` build refuses relays. |
| Play | Self-hosted | No service account for the shared project, so not direct FCM. **At launch: UnifiedPush only** (Decision 1). The user installs a distributor such as ntfy; without one, calls don't ring (§5.7). A relay is deferred (Appendix A). |
| Fdroid, github | Any | **UnifiedPush** (RFC 8291 encrypted, the KyMessages VAPID key), the kypost-android `ChannelPush` pattern. No Google code in these flavours. |
| Any | Push not set up, or no distributor | No ringing. The 15-minute unread job stays. See §5.7. |

The Play build also accepts a UnifiedPush distributor if the user picks one in Settings →
Calls, as kypost-android does.

## 4. Server contract

### 4.1 Registration

**Android contract.**

- `PUT /api/v1/push/native` with a bearer session token. The body is
  `{transport: "fcm"|"unifiedpush", token, p256dh?, auth?, capabilities: ["ring.v1"]}`.
  - It upserts the one push target for **this session**.
  - `token` is the FCM registration token or the UnifiedPush endpoint URL.
  - `p256dh` and `auth` are required for UnifiedPush.
- `DELETE /api/v1/push/native` removes it.
- Both calls are rate limited per user, like the Web Push routes (`chatLimitRooms`).
- At most **10 targets per user**. The one with the oldest `last_ok_at` is dropped beyond that.
- A UnifiedPush endpoint is checked against private ranges at registration and again at dial
  time, as the browser endpoints are today.
- The server refuses a registration from a guest, a bot, or a session without `ring.v1`.
  - Rings go only to sessions that registered `ring.v1`.
  - That capability means an E2EE-capable member client, so old clients never ring.

### 4.2 Storage, sealing and removal

- **New table `native_push_targets`.**
  - Columns: `id`, `principal_tenant_id` (the user's own org, `users.org_id`), `user_id`,
    `session_token_hash` (UNIQUE, references `sessions` ON DELETE CASCADE), `transport`,
    `token_sealed`, `p256dh`, `auth_sealed`, `capabilities`, `generation`, `created_at`,
    `updated_at`, `last_ok_at`.
  - One row per session, so the target never outlives its session.
- **Sealed at rest with the same sealer as #114** (`internal/store/push_seal.go`, open). That
  is AES-256-GCM under `crypto.DeriveKey(KY_ENCRYPTION_KEY, label)`.
  - Labels: `kymessages/native_push_targets.token/v1` and `.../auth/v1`.
  - AAD: `native_push_targets\0<column>\0<id>`.
  - Values are stored as `v1:` plus base64url.
  - Writes are refused when there is no key. Never plaintext. This build depends on #114.
- **Rotation and refresh.** The app calls `PUT` again on every new FCM token (`onNewToken`) or
  UnifiedPush endpoint (`onNewEndpoint`), and once after each start, unlock or
  re-authentication whenever `{session_token_hash, transport, token hash}` differs from what it
  last registered **or** `registered_at` is older than 24 hours (a daily refresh that reconciles
  any server-side eviction under the 10-target cap even when the session and provider token are
  unchanged). When the session already has a row with identical `(transport, token, p256dh,
  auth)`, the upsert refreshes `updated_at` and `last_ok_at` without bumping `generation` (so
  concurrent sends' generation fence stays intact); when the row was evicted or the token/keys
  changed, the upsert inserts or replaces the row and increments `generation`.
- **Generation-fenced sender writes.**
  - A sender reads `(id, generation)` together with the token it sends to.
  - Removing the target after FCM `UNREGISTERED` or a UnifiedPush 404/410 is
    `DELETE ... WHERE id=? AND generation=?`.
  - Recording success is `UPDATE ... SET last_ok_at=now WHERE id=? AND generation=?`.
  - So a send to an old token that fails after a rotation can't delete or touch the newly
    registered target.
- **A target is live only while its session would authenticate.**
  - Before every send and every claim, the server runs the same acceptance check the bearer
    middleware uses: not revoked (`session_revocations`), not expired, and the user and org
    active.
  - When the middleware refuses a bearer token with **any** 401 (`session_revoked`,
    `session_expired` or a plain 401), it deletes that session's target in the same request.
  - So a session the server would 401 never rings, and its target does not linger.
- **Ends still reach a revoked device.**
  - Every path that deletes a target first finalizes, **in the same transaction**, every
    `ringing` ring addressed to that session as `cancelled`. These paths are revocation,
    back-channel logout, device removal, a 401 and `DELETE`.
  - Before deleting the `native_push_targets` row, the same transaction queues each ring's
    `ring_end` wake with a complete, transport-specific **delivery snapshot**, sealed into the
    outbox row (`push_wakes.target_snapshot_sealed`, using the #114 sealer: AES-256-GCM under
    label `kymessages/push_wakes.target_snapshot/v1`, AAD
    `push_wakes\0target_snapshot\0<wake_row_id>`, stored as `v1:` + base64url; writes are
    refused without `KY_ENCRYPTION_KEY`, never plaintext):
    - for `fcm`: `{transport: "fcm", token}`;
    - for `unifiedpush`: `{transport: "unifiedpush", token, p256dh, auth}` (the endpoint URL,
      P-256 public key and unsealed Web Push auth secret, immediately re-sealed in the
      snapshot) so the server can still RFC 8291-encrypt the `ring_end` wake after the target
      row is deleted.
  - The snapshot is used only for that one `ring_end` wake (the sender still applies normal
    UnifiedPush dial-time private-range checks and does not write back to
    `native_push_targets`). It is set to NULL as soon as the wake is sent, permanently dropped
    (for example `UNREGISTERED`, 404/410 or exhausted attempts), or passes `wake.expires_at`
    (60 s after the end, cleared by the 30 s sweep if never sent).
  - For a revoked or invalid session, the device receives the end and its claim gets `401`
    (such as `401 session_revoked`, Tier 1), which triggers the lifecycle's synchronous
    epoch-bump teardown (§5.4) and stops the ring at once. For an explicit
    `DELETE /api/v1/push/native` on a still-valid session, the claim returns final state
    `cancelled` with no metadata.
  - No revoked session ever gets ring state or metadata. The 401 alone is the stop signal.
- **Removal on each event.** "Ring stops" means any ringing on this device stops and no later
  ring for this session arrives (tested in §7).

| Event | Server | App | Ring stops |
|---|---|---|---|
| Sign-out | `DELETE`, then logout. Revocation also cascades. | Unregisters from the provider (`FirebaseMessaging.deleteToken` or `UnifiedPush.unregister`) and wipes its local push state. | Yes |
| 401 Tier 1 (`session_revoked`) | Already revoked; the target is gone. | As sign-out. | Yes |
| 401 Tier 2 (other 401) | The 401 itself deleted the target (above). | As sign-out, except keyring stores stay until re-auth (#422 Tier 2). | Yes |
| 401 Tier 3 (`session_expired`) | The 401 deleted the target. | Keeps its stores. After re-auth, the new session registers again. | Yes, until re-auth |
| Device removal (SSO back-channel logout, `deleteGrants`) | Revocation cascades. | Its next request gets Tier 1. | Yes |
| Uninstall or a dead token | FCM `UNREGISTERED`, or a UnifiedPush 404/410, deletes the row if its `generation` is unchanged (the KyPost rule, fenced). | n/a | n/a |

### 4.3 Rings: fenced creation, sending and ending

**Tables:**

- **`call_rings`:**
  - `id` (opaque 128-bit random id, not sequential)
  - `room_tenant_id`: the room's org, the same as `call_seats.tenant_id`; owns the call fence
    and lease.
  - `caller_tenant_id`: the initiating principal's org; charged for budgets.
  - `target_tenant_id`: the target principal's own org, the same as `principal_tenant_id`.
  - `room_id`, `call_generation`, `caller_user_id`, `target_user_id`,
    `target_session_token_hash`, `video`
  - `state`: `pending` → `ringing` → `answered|declined|cancelled|expired`
  - `expires_at` (+45 s), `created_at`, `sent_at`, `ended_at`
  - In a same-org room all three tenant fields hold the same org.
- **`push_wakes` (the outbox):**
  - `id`, `wake_hash` (SHA-256 of the wake id; claims look it up), `ring_id`,
    `target_session_token_hash`, `kind` (`ring|ring_end`), `send_after`, `attempts`,
    `sent_at`, `expires_at`.
  - **`wake_sealed`:** the raw wake id, sealed with the #114 sealer (label
    `kymessages/push_wakes.wake/v1`, AAD `push_wakes\0wake\0<id>`). A worker that restarts
    after a crash can rebuild the wake to send. The value is set to NULL as soon as the wake is
    sent, permanently dropped or expires, after which only the hash remains.
  - **`target_snapshot_sealed`:** optional one-time delivery snapshot for `ring_end` wakes
    queued by target deletion (§4.2), sealed with the #114 sealer (label
    `kymessages/push_wakes.target_snapshot/v1`, AAD `push_wakes\0target_snapshot\0<id>`). Holds
    `{transport: "fcm", token}` or `{transport: "unifiedpush", token, p256dh, auth}`. NULL for
    ordinary wakes, and set to NULL as soon as the wake is sent, permanently dropped or passes
    `expires_at` (60 s).
  - **`lease_holder`, `lease_until`, `lease_gen`:** the per-wake send lease (below).

**Call generation:**

- `call_generation` is a new value written with the first seat of each call.
- It is fenced on the owner lease's generation, as seats are today.
- Every ring, wake and ending names it.

**Create** (owner pod, in the transaction that admits the first seat and returns `Started`):

0. **Only a member starts rings.**
   - "Human member" here and below means a `users.role` of `user` or `admin` (owner, 11 Dec
     2026): bots, guests and export-only sessions never ring and are never rung. In multi
     mode calls admit only `user` (org admins are kept apart from member features), so
     there only `user` rings or is rung: no account is rung that could not answer.
   - The first seat must belong to an authenticated, active, non-bot human member of the
     room, with an authoritative `caller_tenant_id` (the member's own org).
   - A call started by a guest (the `calls/guest/{token}` or `/api/meet/{token}` paths), a bot
     or anything else creates **no** `call_rings`, no wakes and no budget charges.
   - If a member joins later, that join does not start rings: only `Started` does.
1. Pick targets: room members other than the caller who are human members, not bots, have not
   muted the room, and have a live `ring.v1` target.
   - Membership is read under each member's **own** org (`principal_tenant_id`), as #112 does.
   - When `target_tenant_id ≠ room_tenant_id`, or `≠ caller_tenant_id`,
     **`LiveCrossOrgContact(caller, target)` must hold**. Blocked or withdrawn external members
     never ring.
2. Apply the limits (§4.5). A refused target is simply not rung.
3. Insert `call_rings` (`pending`) and one `push_wakes` row per target device, in the same
   transaction. If the transaction aborts, for example when the call start fails, nothing
   rings.

**Send** (any pod's outbox worker):

- **One sender per wake.** A worker takes a wake with a compare-and-set lease:
  `UPDATE push_wakes SET lease_holder=<pod>, lease_until=now+15s, lease_gen=lease_gen+1
  WHERE id=? AND sent_at IS NULL AND (lease_until IS NULL OR lease_until<now)`.
  - It renews the lease every 5 s while sending, with `WHERE lease_gen=<its gen>`.
  - It records `sent_at` and clears `wake_sealed` and `target_snapshot_sealed` with the same
    `lease_gen` guard (and clears both if the wake is dropped or fails permanently).
  - A worker that lost its lease stops.
  - A crash between FCM accepting the wake and recording `sent_at` can resend it once after
    the lease runs out. The app's dedup (§5.3) and idempotent claims (§4.6) make that
    harmless.
- **Two send guards, by `kind`.** The guard below is for `ring` wakes. `ring_end` wakes have
  their own guard (after this list), because an end is queued *because* the ring was finalized.
- A `ring` wake is sent only after a guarded ring check in one transaction.
- The claim is
  `UPDATE call_rings SET state='ringing', sent_at=now WHERE id=? AND state IN ('pending','ringing')`.
  It succeeds only if all of these hold, read inside the same transaction:
  - the call generation is still the room's active call;
  - the caller still holds a seat in it;
  - the target has not joined;
  - **the target is still an active member of the room**, read under its own
    `principal_tenant_id`, is still a human member and not a bot, and has **not muted** it
    (`notify_mode != mute`);
  - the target session would still authenticate (§4.2);
  - `LiveCrossOrgContact` still holds for a cross-org ring;
  - `now < expires_at`.
- If any check fails, the ring becomes `cancelled` or `expired` and the wake is dropped unsent.
  A `ring_end` wake is queued for it only if the ring had already been sent (`sent_at` set).
- **The `ring_end` guard:** in one transaction, the wake is sent if:
  - its ring is in a final state (`answered|declined|cancelled|expired`);
  - the ring had been sent (`sent_at` is set; a ring never sent needs no end);
  - the wake's target session is still the ring's target and would still authenticate (§4.2);
  - `now < wake.expires_at` (60 s after the end).
  - For an end queued by a target deletion, the session-authentication check and target lookup
    are replaced by `target_snapshot_sealed` (§4.2), because the session and target row are
    gone on purpose; the sender still runs normal transport validation (including UnifiedPush
    dial-time private-range checks) and does not write back to `native_push_targets`.

  It does **not** require an active call, a seated caller or an unjoined target. Those are
  exactly what ended the ring. So answering on device A queues ends to devices B and C at once;
  when delivered promptly (the normal case on an awake/actively-ringing device), they stop well
  before their local timeout. Because `ring_end` uses `NORMAL` FCM priority (§4.4), Doze may
  still defer delivery on a sleeping device, in which case the 45 s local `expires_at` timeout
  (§5.5) bounds ringing as an accepted limitation.
- **What the guard does not promise.** The call can still end, or the target answer, between
  this commit and FCM accepting the wake, and a delivered wake can be late. So a wake **may
  arrive** after the call ended.
- **What prevents ringing is the claim** (§4.6). It re-checks everything in one transaction and
  returns the final state, so the app stops or never starts (§5.3). That stale-wake race is
  tested explicitly (§7).

**End.** Each is one transaction that sets the final state and queues a `ring_end` wake to
every device of that ring's user whose ring is `ringing`:

- **Answered:** the target user joins this call generation, from any device or the web. All of
  that user's rings for this generation become `answered`. Other members keep ringing, because
  anyone in a group may join. When answering from a push ring, the client passes `ring_id` on
  `POST /api/v1/rooms/{id}/calls/join` (§4.6) so the server atomically binds the join to that
  exact ring and `call_generation` and never starts a new call or joins a replacement one.
- **Declined:** `POST /api/v1/rings/{ring_id}/decline` (§4.6). All of that user's non-final
  rings for this generation become `declined`, and the 2-minute `(caller, target_user)`
  cooldown (§4.5) is recorded.
- **Call end or caller gone:** the call generation ends, or the caller leaves before anyone
  answers. Every ring of the generation becomes `cancelled`, in the same transaction that
  removes the last seat or evicts it.
- **Timeout:** the owner pod's timer at `expires_at` marks the ring `expired`. The caller sees
  "No answer" through `call.state`.
  `no_answer` is set when the timer's expiry leaves every ring of the generation final with
  none `answered`, and is sent only while the caller is alone in the call and nobody else has
  joined it.

**Reconcile (owner loss and crashes):**

- A sweep in every pod's 30 s lease loop ends every `pending` or `ringing` ring whose
  generation is no longer active or whose caller has no seat. It also ends any ring past
  `expires_at`.
- For rings that were sent, it queues `ring_end` wakes.
- It covers rows that exist. The send guard above covers rows that do not exist yet, so late
  rings are impossible either way.

**Retention (a sweep in the same 30 s loop):**

- `push_wakes` rows are deleted 10 minutes after `expires_at`. `wake_sealed` and
  `target_snapshot_sealed` are set to NULL as soon as a wake is sent, dropped or passes
  `expires_at` (cleared by the worker on completion and by the 30 s sweep on expiry).
- Finalized `call_rings` rows are deleted 24 hours after `ended_at`.
- Rate-limit counters live in the shared limiter under their own windows (an hour at most) and
  never need ring rows.
- Nothing about callers, targets, rooms, orgs or wakes outlives 24 hours.

**Routing (ky-kubernetes #71):**

- Create, answer and hang-up run on the owner pod, because `calls/join` and `calls/leave`
  already reach it.
- Claim (`/api/v1/wakes/{w}/claim`) and decline (`/api/v1/rings/{ring_id}/decline`) do not
  live under `/calls/`. Any pod serves them, working from the database in fenced transactions.

### 4.4 The push

**Android contract.**

- **Payload:** exactly `{"w":"<wake id>"}`. The wake id is 32 random bytes as base64url, 43
  characters.
  - A ring and a ring's end look the same and have the same size.
  - It carries no type, caller name, room id or name, user id, tenant id, call id or content.
  - A golden test asserts the exact bytes' shape (§7).
- **FCM:** data-only, `android.ttl` set to the time left in the ring (60 s for an end).
  - **No `collapse_key`.** A shared key would show FCM which end belongs to which ring.
  - A stale ring delivered after its end is harmless: its claim returns the final state.
  - Priority: `HIGH` for a ring, so it wakes through Doze, and `NORMAL` for an end, because
    Android demotes apps whose high-priority messages show nothing. **Accepted limitation:**
    `NORMAL` priority may be deferred by Doze on a sleeping device; if an end wake is deferred
    or dropped, the 45 s local `expires_at` timeout (§5.5) bounds ringing.
  - Only the hosted cell sends FCM, with the direct sender. Self-hosted servers send
    UnifiedPush only at launch.
- **UnifiedPush:** the same JSON, RFC 8291 encrypted to the device's `p256dh`/`auth` with the
  `kymessages-vapid` key. Urgency `high` for a ring and `normal` for an end.
- **What still leaks to FCM and a UnifiedPush distributor:**
  - which device gets a wake, and when;
  - how often;
  - the priority, which tells a ring from an end;
  - the TTL, which reveals the time left in a ring;
  - payload size, which is constant and so reveals only that this is a Chat wake;
  - **timing correlation:** a ring followed by an end to the same device a few seconds later
    links the two, and shows how long it rang. There is no collapse key, but timing alone
    allows this.
  - So they can infer roughly when calls start and end for a device, but not who, which room
    or what was said.
  - This is accepted metadata. Decision 1 asks the owner to accept this whole list in
    writing.

### 4.5 Limits

- Every wake sent counts. End wakes are exempt, at most one per ring.
- When a limit refuses a target, that target is not rung. The call still starts.

| Limit | Value | Key |
|---|---|---|
| Rings per target per call | 1 (no re-ring within a generation) | `(call_generation, target_user)` |
| Device fan-out per target user | 5 newest live targets | `last_ok_at` |
| Caller | 30 ringing call starts per hour | initiating principal |
| Caller → target | 6 per hour, and 2 minutes after a decline | `(caller, target_user)` |
| Target user, absolute | **20 rings per hour per target, across all callers**, first rings and repeats alike | `target_user` |
| Target user, distinct callers | at most **8 distinct callers** may ring one target per hour | `target_user` |
| Target user, repeats | a caller's second and later rings to a target within the hour share 10 of the 20 | `target_user`, `(caller, target_user)` |
| Org | 1,000 ring wakes per hour, **charged to the caller's org** (`caller_tenant_id`), also for cross-org calls. **No caller may use more than 100 of them.** The last 200 are **reserved** for callers who have used fewer than 20 wakes this hour. | `caller_tenant_id`, `(caller_tenant_id, caller)` |
| Install | none: ringing stays out of the 6 Dec install-wide push cap (owner, 11 Dec 2026); the org and caller rows bound it | n/a |
| Room size | rooms of more than 25 members never ring; they get the marker and the browser alert only | room |

Rings never draw from the 6 Dec 300 per org per hour notification budget. Group calls would
starve message notifications, or the other way round.

**The attacker's arithmetic:**

- **Exhausting the org budget.**
  - One full room rings at most 24 targets × 5 devices = 120 wakes. Nine rooms started at once
    want 1,080.
  - One caller is cut off at 100 wakes, less than one full room.
  - Eight heavy colluding callers stop at 8 × 100 = 800, which is the whole unreserved pool,
    and they can't touch the reserve because each has used 20 or more wakes.
  - The reserved 200 still serve light callers (under 20 wakes each). A 1:1 ring is at most 5
    wakes, so that is at least 40 more 1:1 rings, or 10 or more small calls, in that hour.
  - **This is not a guarantee against many colluders.** Fresh or light accounts each draw
    from the reserve, so enough of them use it up. That is the accepted residual below.
- **Flooding one target.**
  - However many callers try, the target is rung at most 20 times an hour, by at most 8
    distinct callers. Repeats can take only 10 of those 20.
  - Example: 30 colluders. The first 8 ring once each (8). Their repeats fill the 10 repeat
    slots (18 total). The other 22 colluders are refused, as are any real callers that hour.
    The target sees at most 20 rings.
  - The refused callers' calls still start. The target still gets the in-app marker and the
    browser alert, and can mute the room or block a cross-org contact.
- **Accepted residual (Decision 3):** the limits bound the **harm** (rings per target, wakes per
  org), not who gets it. Colluding members of one org, or many accepted cross-org contacts, can
  still:
  - use up the org's shared budget, including the reserve, by using many fresh, light accounts;
  - use up a target's 20 rings or 8 caller slots, and block real callers for up to an hour.
  - Every one of them is an org member or a contact the target accepted, and shows in the
    org's audit. Admins can remove members, and targets can block contacts.

### 4.6 Claiming a wake

**Android contract.**

- `POST /api/v1/wakes/{w}/claim` with the bearer session token (rate limited per user/session
  like §4.1, `Cache-Control: no-store`).
- The session must be the wake's target session, and must still authenticate (§4.2), on every
  claim.
- **A ring that is already final** (`answered|declined|cancelled|expired`) is returned
  **unchanged**: the claim never rewrites a final state. So an end wake claimed after an answer
  elsewhere returns `answered`, and the device stops silently, with no missed-call notice.
- **A ring that is not final** gets the active checks again, in one transaction, the same as the
  `ring` send guard (§4.3):
  - the call generation is still active;
  - the caller still holds a seat;
  - the target has not joined;
  - the target is still an active member of the room under `principal_tenant_id`, still
    a human member and not a bot, and has not muted it;
  - `LiveCrossOrgContact` still holds for a cross-org ring;
  - `now < expires_at`.
  - If any fails, the claim **finalizes the ring** (`cancelled` or `expired`), queues its end
    wakes, and returns the final state. So a delayed wake can never ring after a contact is
    withdrawn, the target was removed or muted the room, or the call is over.
- **200**, for the wake's target session only. The body always has `{kind, ring_id, state}`.
  - **Metadata only for a live ring:** `room_id`, `caller: {user_id, display_name}`, `video`,
    `expires_at` and `guests` are added **only** when `kind=ring`, `state=ringing` and every
    active check above has just passed. `expires_at` is Unix milliseconds (UTC).
  - A final or failed ring returns no room or caller metadata at all.
- **404** for any other session, an unknown wake, or 60 s after the wake's ring ended.
- **Idempotent, not single-use.** The same session may claim again (a retry after a network
  error) and gets the current state. The wake is bound to one session, lasts 45 s for a ring
  and 60 s for an end, and is useless to anyone else.
- **`POST /api/v1/rings/{ring_id}/decline`** with the bearer session token (rate limited per
  user/session like claim and registration, `Cache-Control: no-store`).
  - Addressed by `ring_id` rather than `w`, because the device deletes the raw wake id as soon
    as ringing starts (§5.3).
  - The session must still authenticate (§4.2; any 401 runs the target-deletion cleanup) and
    must own that exact `call_rings` row (`id = ring_id`, `target_session_token_hash = <caller
    session hash>`, `target_tenant_id = <caller org>`, `target_user_id = <caller user>`).
  - In one transaction:
    - If the ring is already final (`answered|declined|cancelled|expired`) and within 60 s of
      `ended_at`, return **200** `{ring_id, state}` unchanged (idempotent on retries; never
      rewrites `answered`/`cancelled`/`expired` to `declined` and never re-records the decline
      cooldown).
    - If the ring is non-final (`pending` or `ringing`) and `now >= expires_at`, finalize it as
      `expired`, queue `ring_end` wakes if `sent_at` is set, and return **200**
      `{ring_id, state: "expired"}` without recording a decline cooldown.
    - Otherwise (non-final and `now < expires_at`), mark all non-final rings of this user for
      the same `call_generation` as `declined`, record the 2-minute `(caller, target_user)`
      decline cooldown (§4.5), queue `ring_end` wakes to every `ringing` device of that user
      (§4.3), and return **200** `{ring_id, state: "declined"}`.
  - Never returns room or caller metadata.
  - **404** for any other session (including another device of the same user, another user or
    another org), an unknown `ring_id`, or more than 60 s after `ended_at`.
- **Answering a ring (`POST /api/v1/rooms/{id}/calls/join` with optional `ring_id`):**
  - Ordinary manual joins omit `ring_id` and keep their existing behaviour. When answering a
    push ring, the client includes `ring_id` in the JSON body so the owner pod atomically
    binds admission to the claimed call generation in the seat-admission transaction:
    - Require a `call_rings` row matching `id = ring_id`, `target_session_token_hash = <caller
      session hash>`, `target_tenant_id = <caller org>`, `target_user_id = <caller user>`,
      `room_id = {id}`, and `room_tenant_id = <room org>` (else **404**, admitting no seat and
      starting no call).
    - Require normal call-join eligibility (active non-bot member under `principal_tenant_id`,
      `LiveCrossOrgContact` for cross-org calls, open room, available capacity) and that the
      room currently has an active call whose `call_generation` equals
      `call_rings.call_generation`.
    - **First admission or idempotent retry:**
      - If `state IN ('pending', 'ringing')` and `now < expires_at`: admit the seat into that
        exact `call_generation`, mark all non-final rings of this user for this
        `call_generation` as `answered`, and queue `ring_end` wakes to that user's other
        `ringing` devices in the same transaction.
      - If `state = 'answered'` and **this exact session already holds an active `call_seats`
        row (`session_hash = <caller session hash>`) in that same active `call_generation`**:
        treat the request as an idempotent retry after a lost HTTP response and return **200**
        with the current seat/join grant (creating no new call, rings or wakes).
      - Otherwise (finalized without a seat for this session — including answered on another
        device or after leaving — expired, or call ended / replaced by a newer generation):
        finalize the ring if still non-final, queue its `ring_end` if `sent_at` is set, and
        return **409 `ring_ended`** with no metadata — admitting no seat, starting no new call,
        and creating no new `call_rings`, `ring` wakes or budget charges.
- `display_name` is the caller's server profile name, which the server already holds in
  plaintext. No message or room content is returned.
- `guests: true` when the call has guest participants (§5.6).

### 4.7 Senders, egress and keys

- **`internal/push/fcm.go`** is a copy of the KyPost #842 sender:
  - service-account JWT exchange, an access token cached until 5 minutes before expiry, one
    re-mint on 401;
  - `UNREGISTERED` means the token is stale;
  - 3 attempts on 429/5xx honouring `Retry-After`, with URL errors redacted.
- **Config:** `KY_FCM_SERVICE_ACCOUNT_FILE` (a file of 16 KiB or less, mode 0400/0440).
  - The `kyhosted` build refuses `PUSH_RELAY_URL` when it is set.
  - Any build refuses an FCM file together with a relay URL.
- **UnifiedPush sender:** reuse the existing Web Push sender, whose VAPID and RFC 8291 code is
  already there. There is no relay client at launch (Appendix A).
- **Egress:** KyMessages is already in the cell's `push` list, and the `push-egress`
  NetworkPolicy opens public TCP 443, which covers `fcm.googleapis.com` and
  `oauth2.googleapis.com`. Nothing new is needed. As with KyPost and KyIdentity, pods need an
  IPv4 route out (the 6 Dec IPv6-only node finding).
- **Owner step: the key.**
  - The `krorti-push@device-streaming-e3aa5b87` key is in the `kyidentity-fcm` and
    `kypost-fcm` Secrets today. KyMessages needs a `kymessages-fcm` Secret (key
    `service-account.json`, mounted at `/run/kymessages-fcm/`).
  - **The owner creates it. Agents never create or copy keys.**
  - The ky-kubernetes PR adds only the `PUSH_SECRETS` wiring.

## 5. Android client

**Android contract** throughout.

### 5.1 Registration

- **When it registers:**
  - an ordinary session once `ServerMode.ORDINARY` is classified in this process;
  - a hosted keyring session once it reaches Ready.
- **It never registers** a DENIED or UNKNOWN session, a guest or the demo.
- **Flavours:** Play uses `firebase-messaging` with the google-services plugin on the Play
  variant only, as kypost-android does. The non-Play variants disable its tasks and stay
  Google-free. Fdroid and github use the UnifiedPush connector only.
- **Local state:** the last registered `{session_token_hash, transport, token hash,
  registered_at}` per account (where `session_token_hash` is the SHA-256 digest of the bearer
  session token, never the raw token), in `kymessages_ui_prefs`. Whenever the session changes —
  including re-authentication after Tier 3 (`session_expired`) with an unchanged provider token
  — **or** `registered_at` is older than 24 hours (reconciling any server-side 10-target
  eviction), the app calls `PUT /api/v1/push/native` and updates the cached entry. No key that
  needs an unlocked device is involved.
- **Every wipe tier and sign-out** clears the cached registration entry; sign-out and Tier 1/2
  also unregister from the provider and wipe local push state (§4.2).

### 5.2 Components and intents

| Component | Exported | Notes |
|---|---|---|
| `KyFirebaseMessagingService` (Play) | **No** | The FCM library's own receiver, guarded by `com.google.android.c2dm.permission.SEND`, delivers to it. |
| UnifiedPush `MessagingReceiver` (Fdroid, github, optional on Play) | Yes, as the protocol requires | Acts only on a message from the distributor it registered with, whose payload decrypts under this install's RFC 8291 keys. Anything else is dropped unread. Added to the `checkExportedComponents` allowlist by name. |
| `RingActivity` (full-screen, open and Answer UI) | **No** | `showWhenLocked`, `turnScreenOn`. Started directly by its own activity PendingIntent (full-screen, notification content tap and the `CallStyle` **Answer** action — no broadcast-receiver trampoline, which Android 12+ blocks). Content-free while the keyguard is locked (§5.5). |
| `RingActionReceiver` (Decline only) | **No** | Handles the notification **Decline** action in the background (`goAsync()`) without starting an activity or requiring unlock. |
| `PendingDeclineJobService` (pending decline retries) | **No** | `permission="android.permission.BIND_JOB_SERVICE"`, `directBootAware="false"`. Expedited `JobScheduler` job (`setExpedited(true)`, `NETWORK_TYPE_ANY`, not persisted across reboot) that runs in-process retries and restarts after process death (exempt from Doze, subject to OS expedited-job quota) within the 60 s ring window; cancelled when empty or on any epoch bump. |
| Ring and call services | **No** | `foregroundServiceType="phoneCall\|microphone\|camera"`. |

- **Every PendingIntent** is explicit, `FLAG_IMMUTABLE | FLAG_ONE_SHOT`, and carries only a
  random local ring handle. It never carries `ring_id`, the wake id, a token or a credential.
  Answer, content tap and full-screen are activity PendingIntents targeting `RingActivity`
  directly (never via `RingActionReceiver`, avoiding Android 12+ notification-trampoline
  blocks); Decline is a broadcast PendingIntent targeting `RingActionReceiver`.
  `RingController` keeps an in-memory map
  `(handle, SessionIdentity, epoch) → {ring_id, room_id, caller_name, video, guests}` for the
  lifetime of the active ring in this process; a handle that is stale for the current identity
  and epoch, or whose ring has ended, does nothing. Whenever a consumed `open` or `answer`
  action returns
  to ringing without ending the call (for example when the user cancels unlock, §5.4),
  `RingController` rotates the handle and request codes, updates any open `RingActivity` to the
  new handle, and re-posts the notification by tag (`ring_id`, `setOnlyAlertOnce(true)`) with
  fresh `FLAG_IMMUTABLE | FLAG_ONE_SHOT` PendingIntents, invalidating the consumed handle.
- **Each ring and action has its own PendingIntent identity.** Android ignores extras when it
  matches PendingIntents, so the handle goes into identity fields:
  - `Intent.setIdentifier("<handle>/<answer|decline|open>")` (API 29+, within minSdk 31), which
    takes part in `filterEquals`;
  - a unique request code per ring and action, taken from a counter stored in the ring's
    `ring_slots` row.
  - So two concurrent rings never alias, and Answer or Decline can only act on its own ring.
    No URI scheme is involved.
- **No Direct Boot.** Every component has `directBootAware="false"`. Wakes before the first
  unlock after a reboot are not handled: the credential-encrypted store holding the session
  isn't mounted yet.

### 5.3 Wake handling

A wake runs in a short-lived `FirebaseMessagingService` or `MessagingReceiver`, in a process
that may be cold.

1. **Deduplicate with a state machine.**
   - A small SQLite table holds the per-install state of each wake, keyed by wake hash. It is
     kept 24 h, in no-unlock app storage, and written in transactions under one process-wide
     lock.
   - **The raw wake id is kept, sealed, until the wake is terminal.**
     - A restart must re-claim, and the claim needs the raw id, not its hash.
     - Each row has `wake_sealed`: the raw wake id sealed with a `KeystoreCipher` AES-256-GCM
       key of its own (alias `org.kysecurity.messages.ring_wakes.v1`), with the same protection
       as the session store: hardware-backed, no unlocked-device requirement, so a locked phone
       can recover it. The AAD is the wake hash.
     - `wake_sealed` is set to NULL when the wake reaches a terminal state, or is purged with
       its row. Every wipe tier and sign-out deletes the table's rows and the key.
     - A row whose `wake_sealed` won't open (key lost, tampered) becomes `ignored`.
   - **One actor acts.** All ring side effects run on one in-process `RingController` actor
     (a serial dispatcher, like `KeyringLifecycle`). Inside one process no two handlers act at
     once, and the durable state below covers process death.
   - **Holder identity:** `(owner, task_gen)`.
     - `owner` is this process's random start id.
     - `task_gen` increases with each task the actor starts. The actor knows which of its own
       `task_gen`s are still running.
   - **Wake states:**
     - `processing(lease_until, owner, task_gen)`;
     - `retry(after)`;
     - terminal `done(rang|stopped|ignored)`.
   - **Take:** a compare-and-set into `processing` with a new `(owner, task_gen)`, from any of:
     - absent;
     - `retry` past its time;
     - `processing` whose lease has expired and whose holder is gone. Gone means another
       `owner` (a dead process), or this `owner` with a `task_gen` the actor no longer runs (an
       ended or crashed task). This is how the same process retakes its own expired wake.
     - The holder renews the lease every 10 s while it works, and every write is fenced with
       `WHERE owner=<me> AND task_gen=<mine>`.
     - A holder whose renewal fails stops before its next side effect.
     - Concurrent replays can't both act.
   - **Transient failure** (network or 5xx on the claim): `processing` → `retry(after)`, with
     up to 3 attempts inside the ring window. Then it becomes terminal `ignored`, with no ring
     and no missed-call notice.
   - **Ring reservation.**
     - A `ring_slots` row holds `(ring_id, state reserved|ringing|ended, owner, task_gen,
       lease_until, ring_expires_at, ended_at)`.
     - Before any side effect, the holder reserves the ring with `INSERT ... ON CONFLICT DO
       NOTHING`. Only the reserver acts. Every later wake for that `ring_id` only drives the
       slot to `ended`.
     - When ringing starts, `RingController` allocates the PendingIntent's random local handle
       and maps `(handle, SessionIdentity, epoch) → {ring_id, room_id, caller_name, video,
       guests}` in memory for the ring's lifetime. `wake_sealed` is still cleared to NULL when
       the wake reaches `done(rang)`. Decline resolves the handle to `ring_id`, durably
       persists a session- and epoch-fenced `pending_declines` row before tearing down local
       ringing, and retries `POST /api/v1/rings/{ring_id}/decline` until success or the 60 s
       ring window ends (§5.4). Answer resolves the handle to `(ring_id, room_id)` and passes
       `ring_id` to `POST /api/v1/rooms/{room_id}/calls/join` (§4.6, §5.4). The handle entry is
       removed when the ring ends or on any epoch bump. No `room_id` or `caller_name` is
       persisted in `ring_slots` or `pending_declines`.
     - **Stale `reserved` slot (not yet rung):** a slot whose lease has expired and whose
       holder is gone (the same rule as wakes) moves to a new holder by compare-and-set on
       `(owner, task_gen)`. The new holder first compensates: it cancels the notification by
       tag and disconnects any leftover Telecom scope. It then re-claims the wake, which is
       not terminal yet and still has `wake_sealed`, and rings only if the ring is still
       current. So a task or process that dies **before** ringing can't suppress a valid ring.
     - **Stale `ringing` slot (the phone was already ringing): not recoverable, by design.**
       - Once a wake reaches `done(rang)` its raw id is gone. If the process dies mid-ring,
         Telecom ends with it and the phone stops ringing.
       - **The caller keeps ringing** until answered (on another device), timed out or
         cancelled.
       - There is no second recovery path. On the next start, the slot's holder is gone, so the
         actor compensates (cancels the notification by tag) and marks the slot `ended`. It
         never rings again.
       - **If that ring later ends unanswered, the normal end and missed handling applies:**
         the server queues an end wake for every device the ring reached (§4.3). That end
         wake has its own raw id, so it can be claimed even if it restarts the process.
         `expired` or `cancelled` posts the generic missed-call notice opening Chat's room
         list (§5.5, because no `room_id` or caller name is persisted on disk and final
         claims return no metadata); `answered` stops silently.
   - **Idempotent side effects:**
     - **Notification:** tag = `ring_id`, with a stable id stored in the slot. Posting again
       replaces it and never duplicates.
     - **Telecom:** the actor keeps `ring_id → CallControlScope` and calls `addCall` only if
       there is no entry. Telecom calls end with the process, so after a crash no stale call
       survives.
     - **Partial success is compensated** before the state moves on:
       - `addCall` succeeded but the notification failed: disconnect the call.
       - The notification posted but `addCall` failed: cancel it by tag.
       - Either way, `retry`.
     - Taking over a dead owner's wake starts by cancelling any notification with that tag.
   - **Re-enqueue.** A provider won't redeliver a wake, so the app does not wait for one.
     - On actor start (every app start, including a cold start from a later wake or
       `PendingDeclineJobService`) and whenever a task ends, the actor scans for **eligible**
       persisted wakes and `pending_declines` rows (§5.4) and schedules each as a new task.
       Eligible means `retry` past its time, or `processing` / in-flight with an expired lease
       and a gone holder, and within the ring window.
     - A wake or pending decline whose only delivery task or process died is therefore picked
       up again, at the latest on the next app start (or via `PendingDeclineJobService` for
       pending declines).
     - Past the ring window, the wake is set to `ignored`, expired `pending_declines` rows are
       deleted, and stale slots are purged as below.
   - **Retry timer.** A scan only picks up deadlines that have already passed, so the actor also
     keeps one in-process timer, set to the earliest pending deadline among:
     - `retry(after)` times (wakes and `pending_declines`);
     - `processing` / in-flight decline lease expiries of gone holders;
     - ring-window ends (for the wake `ignored` cut-off and `pending_declines` `deadline_at`).
     - The timer is re-armed whenever a task writes a state, and on actor start from the
       persisted rows. When it fires, it runs the same scan.
     - So a `retry(after)` written as a task ends fires on time, within the ring window.
     - If the process dies with a wake retry pending, the deadline is recovered at the next
       start and acted on only if the ring window is still open; a retry that would land after
       the window becomes `ignored`. For `pending_declines`, `PendingDeclineJobService`
       (`JobScheduler` expedited job, §5.4) keeps the short ≤60 s retry loop alive and restarts
       on network availability without Doze deferral (subject to OS expedited-job quota; if
       offline or OS-deferred past `deadline_at`, the row is dropped on the next start). The
       app takes no exact alarm or extra wake-lock for either.
   - **Terminal only after the action completes:**
     - `rang`, with the slot `ringing`, once both side effects succeeded;
     - `stopped`, with the slot `ended`, once teardown finished;
     - `ignored` for DENIED, UNKNOWN or a final state.
   - **Purge** (a pass on every wake and at app start):
     - wake rows 24 h after they reach a terminal state;
     - `ended` slots 24 h after `ended_at`;
     - `pending_declines` rows whose `deadline_at` has passed (and all rows on sign-out or any
       wipe tier, alongside `ring_wakes`, `ring_slots`, and the `ring_wakes.v1` key);
     - `reserved` or `ringing` slots whose holder is gone and whose `ring_expires_at` is more
       than 60 s past. They first get the same compensation as a stale `reserved` slot:
       - cancel the notification by tag;
       - disconnect any leftover `CallControlScope` the actor still holds for that `ring_id` in
         this process (a crashed task's scope can outlive the task);
       - stop the ring service if nothing else is ringing.
     - All three tables are bounded by the ring traffic of one day (`pending_declines` by the
       last 60 s).
2. Load the stored account from `SessionStore`. Its Keystore key does not require an unlocked
   device, so this works on a locked phone.
3. **Hosted keyring account:** pass `RingWake(wakeId)` to `KeyringLifecycle` (§5.4).
4. **Ordinary account:** run the per-start classification first (`SignInController`, #18).
   - `ORDINARY` → claim and act.
   - `KEYRING` → hand the session to the lifecycle, as today, then step 3.
   - `UNKNOWN` or `DENIED` → **no claim, no ring, no notification**. A DENIED origin is never
     even contacted (`AuthApi.deniesOrigin`).
   - The ring controller for ordinary sessions is keyed to the same `SessionIdentity` and to
     `SignInController`'s account generation, with the same fencing as §5.4.
5. Claim over `AuthApi` (pinned, canonical host).
   - `kind=ring` and `state=ringing` → ring.
   - `kind=ring_end`, a final state, or 404 → stop any ring for that `ring_id`.

### 5.4 Locked keyring and fencing

- **The rule from #17 stays: no engine or store opens outside `KeyringLifecycle`.**
- **`RingWake` is a lifecycle event.** It may use the stored session credential only, through
  a narrow port with `claim(wake)` and `decline(ringId)`, in any state, including Locked.
  - The port has no engine, no stores, no sync and no publishing.
  - This is the one exception to "not Ready ⇒ no background work". Ring metadata is server
    plaintext, not E2EE content (#422 §4: credentials keep non-unlock keys so push still works).
    **Decision 2.**
- **Fencing (mandatory):**
  - The actor tags each `RingWake` with the current `SessionIdentity` and lifecycle epoch, as
    it tags every other event.
  - The claim's result comes back as an event. It is applied only if the identity and epoch
    still match; otherwise it is dropped, so it can never ring.
  - Every epoch bump does the following **synchronously on the actor, before the bump
    completes**:
    - disconnects any ringing Telecom call;
    - cancels the ring and missed-call notifications for that identity;
    - stops the ring service;
    - invalidates every outstanding PendingIntent handle and cancels any pending answer;
    - deletes every `pending_declines` row for that identity, cancels `PendingDeclineJobService`
      if no rows remain, and drops any in-flight decline response.
  - Epoch bumps include sign-out, a policy change, Tier 1, 2 or 3, adopting a session, an
    account switch and `signOut` always bumping.
- **Answer:**
  1. Tapping the notification's **Answer** action launches `RingActivity` directly via its
     activity PendingIntent (no broadcast-receiver trampoline; tapping Answer inside
     `RingActivity` or via Telecom calls `RingController` directly). `RingController` verifies
     the local handle against the current `(SessionIdentity, epoch)` and resolves it to
     `{ring_id, room_id, caller_name, video, guests}`. If the handle is stale or the ring
     already ended, `RingActivity` finishes immediately and Answer does nothing.
  2. Keep the pending answer `(ring_id, room_id, SessionIdentity, epoch)` in memory on
     `RingController` (never in an exported intent).
  3. From `RingActivity`, ask the lifecycle to unlock. The subkey needs an unlocked device, so
     the system keyguard prompt shows, plus BiometricPrompt when "require device lock" is on.
     Once unlocked, hand off from `RingActivity` to `MainActivity`.
  4. At Ready — only if `(SessionIdentity, epoch)` still matches and the ring has not ended —
     call `POST /api/v1/rooms/{room_id}/calls/join` with `ring_id` (§4.6). On a transient
     network error (for example a lost HTTP response after commit), the client may retry
     `calls/join` with the same `ring_id` while `(SessionIdentity, epoch)` still matches and
     the ring has not ended locally; the server returns idempotent 200 if this session already
     holds the seat in that `call_generation`. On success, stop the ring notification, mark the
     slot `ended`, invalidate the handle and enter the call.
  - If `calls/join` returns `409 ring_ended` (or `404`), stop ringing, mark the slot `ended`,
    invalidate the handle and show "Call ended". Never retry `calls/join` without `ring_id`.
  - If an end wake or an epoch bump arrives while unlocking, cancel the pending answer
    synchronously so no `calls/join` is sent when Ready completes.
  - If the user cancels the unlock while the ring is still active, it keeps ringing until the
    timeout: `RingController` clears the pending answer, rotates the ring's local handle and
    request codes in `ring_slots` (updating any open `RingActivity` and invalidating the
    consumed handle), and re-posts the notification by tag (`ring_id`,
    `setOnlyAlertOnce(true)`) with fresh `FLAG_IMMUTABLE | FLAG_ONE_SHOT` PendingIntents so a
    second Answer tap (from the notification or `RingActivity`) works.
  - If the lifecycle is Locked for re-sign-in (Tier 2, subkey wiped), the ring shows "Sign in
    to answer". That opens sign-in, and the ring ends as missed.
- **Decline** needs no unlock and is durably retried across transport failures and process
  restarts:
  1. `RingController` verifies the local handle (or Telecom `ring_id`) against the current
     `(SessionIdentity, epoch)` and resolves it to `ring_id`. A stale handle or an already-ended
     ring is a no-op (no database write and no network call).
  2. **Persist before tearing down UI.** In one SQLite transaction in the same no-unlock
     database as `ring_wakes` and `ring_slots` (§5.3), `RingController` inserts a small durable
     `pending_declines` record keyed by `ring_id`:
     `(ring_id, session_identity, session_token_hash, owner, epoch, task_gen, lease_until,
     deadline_at, retry_after, attempts)` — where `session_token_hash` is the SHA-256 digest of
     the stored session token (never the raw bearer token, and never `room_id` or caller name),
     `deadline_at = min(declined_at + 60 s, ring_expires_at + 15 s)` (the 60-second ring
     window, inside the server's 60 s post-`ended_at` window), and `retry_after = now` — and
     marks `ring_slots` `ended` (recording local decline so a later end wake never posts a
     missed-call notice).
  3. **Schedule expedited background delivery before stopping foreground work.** Immediately
     after the transaction commits, `RingController` schedules `PendingDeclineJobService` as an
     expedited `JobScheduler` job (`setExpedited(true)`, `NETWORK_TYPE_ANY`, unique job ID, no
     `setMinimumLatency`/`setOverrideDeadline`/`setPersisted`, API 31+ within minSdk 31).
     `PendingDeclineJobService` holds the job active while `RingController` runs the short
     (≤60 s) retry loop and finishes (`jobFinished(params, false)`) once `pending_declines` is
     empty or `deadline_at` passes (returning `true` from `onStopJob` if preempted while
     unexpired rows remain). Because expedited jobs are exempt from Doze deferral (subject to
     Android's expedited-job quota), this covers both the post-teardown backoff window and a
     process kill mid-decline without taking exact alarms or a battery-optimisation exemption.
  4. **Tear down local ringing synchronously:** cancel the notification by tag, disconnect
     Telecom, stop the ring service if nothing else is ringing, invalidate the local handle and
     remove the in-memory ring record.
  5. **Deliver and retry with backoff:** `RingController` takes a compare-and-set lease
     `(owner, task_gen, lease_until)` on the `pending_declines` row and calls the port's
     `decline(ringId)` (`POST /api/v1/rings/{ring_id}/decline`, §4.6) using the session
     credential only (no engine or store; ordinary accounts require `ORDINARY` classification
     and never contact `DENIED` or `UNKNOWN` origins), tagged with `(SessionIdentity, epoch)`:
     - **Response fencing:** apply the outcome only if `(SessionIdentity, epoch)` still matches;
       otherwise drop it.
     - **`200`** (idempotent on retries, returning `declined`, `answered`, `cancelled` or
       `expired`): delete the `pending_declines` row and cancel/finish
       `PendingDeclineJobService` if no rows remain.
     - **`401`** (`session_revoked`, `session_expired` or plain 401): delete the row immediately
       (never retry), cancel/finish `PendingDeclineJobService` if empty, and pass the 401 to
       the lifecycle's 401 handler (Tier 1, 2 or 3 epoch bump).
     - **`404` or other non-retryable `4xx`** (for example `403`): delete the row (no retry)
       and cancel/finish `PendingDeclineJobService` if empty.
     - **Transient failure** (transport error including a lost HTTP response after server
       commit, `429` honouring `Retry-After` capped to `deadline_at`, or `5xx`): if
       `now >= deadline_at`, delete the row (cancelling/finishing `PendingDeclineJobService` if
       empty); otherwise schedule the next attempt with exponential backoff
       (`1 s, 2 s, 4 s, 8 s, 16 s` capped, with small jitter), deleting the row if the next
       attempt would land past `deadline_at`. Persist `(retry_after, attempts + 1)`, clear the
       lease, and re-arm `RingController`'s retry timer (§5.3) (keeping
       `PendingDeclineJobService` active/scheduled while any row remains).
     - If a wake claim for `ring_id` already observes a final server state, delete any
       `pending_declines` row for `ring_id` (cancelling/finishing `PendingDeclineJobService` if
       empty).
  6. **Process restart mid-decline (best-effort within OS expedited-job quota and network
     availability):** on actor start (via `PendingDeclineJobService`, a later wake, or app
     launch), `RingController` scans `pending_declines`:
     - Delete any row with `now >= deadline_at` (or any same-process row whose
       `(session_identity, epoch)` no longer matches) with no network call; if the phone stayed
       offline or Android's expedited-job quota deferred restart past `deadline_at`, the stale
       decline is dropped cleanly (the server expires the ring at 45 s anyway, so other devices
       still stop via normal timeout/end wake).
     - Load the stored account from `SessionStore` (no unlock required). If no account is stored
       or its `(SessionIdentity, SHA-256(sessionToken))` does not match the row's
       `(session_identity, session_token_hash)`, delete the row immediately with no network
       call.
     - For an ordinary account, run per-start classification (`SignInController`) first: `DENIED`
       deletes the row immediately without contacting the origin; `UNKNOWN` makes no network
       call; `KEYRING` hands the session to `KeyringLifecycle` first, then proceeds through
       `RingWake`; `ORDINARY` proceeds.
     - For a hosted keyring account, route through `KeyringLifecycle`'s `RingWake` port
       (`decline(ringId)`), adopting the row under the new process's `(owner, current_epoch)`
       and compare-and-set lease so concurrent triggers act once and any later epoch bump cancels
       and deletes it synchronously.
  7. **Drop on sign-out, revocation or any epoch bump:** the synchronous epoch-bump teardown
     above deletes `pending_declines`, cancels `PendingDeclineJobService`, and drops any
     in-flight decline response. Every wipe tier also deletes the table (§5.3).

### 5.5 Ringing UX (Android 12, minSdk 31, through API 37)

- **Notification:**
  - A new channel `kymessages_incoming_call`, "Incoming calls", `IMPORTANCE_HIGH`, with the
    default ringtone and vibration.
  - A `NotificationCompat.CallStyle.forIncomingCall` notification with **Answer** and
    **Decline**.
  - It is `VISIBILITY_PRIVATE`, with a content-free public version: "Incoming call" and the app
    icon. The caller's name appears only in the private version, and only after the claim
    (Decision 5).
- **`RingActivity` while locked.** `VISIBILITY_PRIVATE` redacts notifications, not an activity
  shown over the lock screen. So while `KeyguardManager.isKeyguardLocked()`:
  - `RingActivity` renders a **content-free** state: "Incoming call", the app icon, **Answer**
    and **Decline**;
  - no caller name, room or guest notice;
  - the window is `FLAG_SECURE`, so it is kept out of screenshots and recents.
  - Caller, room and the guest warning appear only after keyguard authentication, through
    `requestDismissKeyguard` success, or once the keyguard is no longer locked.
  - Android has no public API to read the user's "show sensitive content on the lock screen"
    setting, so the activity always takes the stricter path. Where that setting allows it, the
    caller's name is still shown on the lock screen, in the system-rendered private version of
    the `CallStyle` notification (Decision 5).
- **Full-screen gate.** A full-screen intent is attached only when all of these hold:
  1. the claim returned `ring`/`ringing` for the current identity and epoch;
  2. the phone is locked or the screen is off (`KeyguardManager.isKeyguardLocked` or
     `!PowerManager.isInteractive`);
  3. on Android 14+, `NotificationManager.canUseFullScreenIntent()`.
  - Otherwise the ring is a heads-up `CallStyle` notification only.
  - Settings → Calls shows "Allow full-screen calls" when the permission is denied, and opens
    `ACTION_MANAGE_APP_USE_FULL_SCREEN_INTENT`.
  - Play allows `USE_FULL_SCREEN_INTENT` for calling apps. **Owner step:** the Play Console
    declaration.
- **Telecom: Core-Telecom `CallsManager`** (`androidx.core:core-telecom`).
  - It registers each ring with `addCall` as an incoming VoIP call.
  - It gives system audio routing, including Bluetooth endpoints, plus lock-screen, watch and
    car surfaces, and correct handling of a concurrent cellular call.
  - It needs `MANAGE_OWN_CALLS` and the `phoneCall` foreground-service type
    (`FOREGROUND_SERVICE_PHONE_CALL`). The `microphone` and `camera` types stay for media.
  - The speaker toggle moves from `setCommunicationDevice` to `CallControlScope`
    `requestEndpointChange`.
- **Ring timeout:** the claim's `expires_at`. A local timer stops at the same moment if the end
  wake is late or lost.
- **Answered elsewhere:** the end wake, or a claim showing a final state, stops ringing with no
  missed-call notice.
- **Missed call:**
  - When a ring ends `expired` or `cancelled` and this device did not answer or decline:
    - if `RingController` still holds the in-memory ring record (`room_id`, `caller_name`) for
      that `ring_id` in this process, post "Missed call from {name}", and tapping it opens
      `room_id`;
    - otherwise (after a mid-ring process death, where the in-memory record is gone and the
      final end-wake claim returns no metadata, or if a claim failed), no `room_id` or caller
      name is persisted in no-unlock storage, so post generic "Missed call", and tapping it
      opens Chat's room list (`MainActivity` home).
  - It goes on a new channel, `kymessages_missed_calls` (`IMPORTANCE_DEFAULT`),
    `VISIBILITY_PRIVATE` with a content-free public version.
- **Do Not Disturb and silent mode:**
  - `CATEGORY_CALL` with the system DND rules. Calls break through only where the user's
    "calls" DND exception allows. The app maps no contacts, so by default DND silences rings.
  - The ringer mode governs sound and vibration through the channel.
- **Battery:** FCM high priority wakes the app through Doze. The app never asks for a battery
  optimisation exemption. For UnifiedPush, the distributor (for example ntfy) handles its own
  exemption.

### 5.6 Guests and E2EE

- Rings go only to members' `ring.v1` sessions (§4.1). Guests never ring: they have no account,
  sessions or push targets.
- When the claim says `guests: true`, the ring screen says "This call includes guests: not
  end-to-end encrypted". Answering then goes through the existing "Continue without end-to-end
  encryption?" consent (`CallConsent.GUESTS`).

### 5.7 No push

- With no transport, calls do not ring. That covers Play without Firebase, Fdroid without a
  distributor, and a self-hosted Play install without a UnifiedPush distributor (Decision 1).
- The 15-minute unread job and the in-app call marker stay.
- Settings → Calls shows one line: "Incoming calls ring only when push is available. Without
  it, you'll see calls when you open Chat." On Fdroid, github and self-hosted Play it adds a
  link to install a UnifiedPush distributor.
- A one-time notice appears the first time the user opens a room with a call marker.

## 6. Trust boundary

| Party | Sees | Can do |
|---|---|---|
| Google (FCM) and the UnifiedPush distributor | The device token, plus each opaque fixed-size wake's time, frequency, priority and TTL. From those, roughly when calls start and end for that device. UnifiedPush payloads are encrypted. | Delay, drop or replay wakes. A replayed wake does nothing: it is deduplicated, bound to one session and expires in 45–60 s. Dropping one means a missed ring, never a wrong one. |
| The KyMessages server | What it already sees: call membership, the caller's profile name, device sessions. Sealed push tokens at rest. | Ring a member's live sessions, within the §4.5 limits, and see answers and declines. It **cannot** read call media or messages: E2EE is unchanged. |
| A member of another org | Nothing, unless a live cross-org contact exists (#112). | Ring a member only through such a contact, re-checked at create and at every send. |
| A database dump without `KY_ENCRYPTION_KEY` | `call_rings` metadata, wake hashes, sealed tokens and sealed one-time delivery snapshots. | Nothing with the tokens, delivery snapshots or wakes. |
| Another app on the phone | Only the exported UnifiedPush receiver. | Send it messages, which are dropped unless they decrypt under this install's keys from the registered distributor. Internal components are not exported, and the PendingIntents are immutable. |
| The phone while locked | The content-free public notification ("Incoming call"), or the caller's name if the user's lock-screen setting shows private content. | Decline. Answering requires the device unlock and, for hosted accounts, the keyring unlock. |

**Residuals:**

- **Metadata:** FCM and the distributor learn device-level call timing, frequency,
  ring-versus-end priority and ring-to-end correlation (§4.4, Decision 1).
- **Colluding members of one org** can use up that org's shared ring budget and a target's
  hourly ceiling (§4.5). Accepted, for the owner to confirm (Decision 3).
- **Unwanted rings:** a server can ring a member's phone for any call it creates. That is
  inherent to having the server set up calls, and the §4.5 limits bound how often. It cannot
  make the phone join without the user's tap.
- **Delayed cancellation under Doze:** `ring_end` wakes use `NORMAL` FCM priority (and
  UnifiedPush urgency `normal`) so Android does not demote the app for silent high-priority
  pushes (§4.4). If Doze defers or drops a `ring_end` wake after an answer elsewhere or
  revocation, ringing continues until the 45-second local `expires_at` timeout (§5.5).

## 7. Tests

**Server, unit and CI (SQLite and PostgreSQL):**

- **Payload:**
  - Every wake is exactly `{"w":"<43 base64url chars>"}`, and a ring and its end have the same
    length.
  - A golden test fails on any extra key, and another checks that no tenant, room, user or call
    id appears in the encoded bytes.
- **Fake FCM endpoint** (`httptest`): JWT exchange, 401 re-mint, `UNREGISTERED` deletes the
  target, 429/5xx retries.
- **Sealing:** the row bytes never contain the token, and there are no writes without a key.
- **Fencing and races,** each with a revert proof:
  - an answer committing between the ring insert and the send guard means no wake is sent;
  - **end delivery:** a ring is sent to devices A, B and C. Answering on A finalizes it, and
    the `ring_end` guard immediately queues and sends ends to B and C while the call is still
    active; upon delivery, B and C claim the final state and stop promptly without waiting for
    the 45 s timeout. Revert proof: under the `ring` guard, the ends are dropped;
  - a ring finalized before it was ever sent queues no end;
  - **stale-wake race:** the send guard commits, then the target answers (or the call ends)
    before FCM accepts the wake. The wake is delivered, the claim returns the final state, and
    the device never rings;
  - a call that ends before the send means the ring is cancelled unsent;
  - an owner-pod crash after insert means the reconcile ends it, and no late ring;
  - a call start that aborts means no ring rows;
  - the reconcile ends rings whose generation is gone.
- **Cross-org:**
  - a target in another org rings only with `LiveCrossOrgContact`;
  - a contact withdrawn between create and send means it is not sent;
  - the budget is charged to the caller's org;
  - the tenant fields are set as §4.3 says.
  - Each has a revert proof against `SharesRoom`.
- **Limits:** each row of §4.5, including the 2-minute decline cooldown and the 5-device
  fan-out.
  - The attacker cases: one caller stops at 100 wakes; 8 heavy colluders leave the 200
    reserve; 30 callers ring one target at most 20 times from at most 8 callers.
- **Outbox:**
  - two workers racing for one wake send it once, through the lease;
  - a worker that crashes mid-send is taken over after the lease expires, rebuilding the wake
    from `wake_sealed`;
  - `wake_sealed` is NULL after send or expiry.
- **Retention:** wakes are gone 10 minutes after expiry, finalized rings 24 hours after
  ending.
- **Claim fencing:** a claim after the contact is withdrawn, the call has ended or the caller
  has left finalizes the ring and returns the final state (revert proof).
- **Final states are never rewritten:** a ring answered on device A; device B's end-wake claim
  returns `answered` unchanged (not `cancelled`), and B stops with no missed-call notice.
  Revert proof: applying the active checks to final rings turns it into `cancelled`.
- **Guests don't ring:** an admitted guest starts an empty call. No `call_rings`, no wakes,
  no ring-budget charge. The same for a bot. Revert proof without the step-0 check.
- **Revocation still delivers the end (`TestUnifiedPushRevocationDeliversRingEnd`):**
  run `go test ./internal/api ./internal/push -run TestUnifiedPushRevocationDeliversRingEnd`.
  A device is ringing over UnifiedPush (and separately over FCM), and its session is revoked by
  back-channel logout (and separately by device removal and a 401). The ring is finalized as
  `cancelled` in the same transaction before target deletion, and `target_snapshot_sealed`
  holds the sealed transport-specific snapshot (`token`, `p256dh`, `auth` for UnifiedPush;
  `token` for FCM) with no plaintext secret in the row. For UnifiedPush, the server encrypts
  the `ring_end` wake from the snapshot, delivers it to the test endpoint, and the test device
  decrypts the delivered `{"w":"..."}` payload; upon delivery, its claim gets
  `401 session_revoked` (no metadata returned) and stops the ring at once without waiting for
  the 45 s local timeout (with the 45 s local `expires_at` timeout remaining the accepted
  fallback if Doze defers a `NORMAL`-priority FCM end wake, §4.4).
  `target_snapshot_sealed` and `wake_sealed` are NULL after the send, and an unsent expired end
  wake's snapshot is cleared to NULL by the 30 s sweep after 60 s. Revert proof: omitting
  `p256dh`/`auth` from the snapshot causes UnifiedPush end delivery to fail once the target row
  is deleted.
- **Target authorization race:** the target is removed from the room, then separately mutes
  it, between ring creation and (a) the send and (b) the claim. No wake is sent; the claim
  finalizes the ring and returns no `room_id`, caller or other metadata. Each has a revert
  proof.
- **Lifecycle:** answered elsewhere ends only that user's rings; timeout.
- **Answer bound to claimed generation (`TestRingAnswerRejectsChangedGeneration`):**
  run `go test ./internal/api ./internal/chat -run TestRingAnswerRejectsChangedGeneration`.
  A call (generation 1) rings a target device, then generation 1 ends — both with no
  replacement call and with a replacement call (generation 2) starting in the same room —
  before the target calls `POST /api/v1/rooms/{id}/calls/join` with `ring_id`. The server
  rejects the join (`409 ring_ended`), admits no seat into generation 2, starts no new call
  when the room is empty, and creates no new `call_rings`, `ring` wakes or ring-budget charges.
  Separately, a `ring_id` owned by another session, user, org or room returns `404` with no
  seat or call created; a matching live generation admits the seat and marks the user's rings
  `answered` in the same transaction; retrying `calls/join` with the same `ring_id` from that
  already-seated session after a lost HTTP response returns idempotent `200` (same generation,
  no new call or wakes), while another device of the same user retrying with its unseated
  `ring_id` (or retrying after leaving or after the generation ends) returns `409 ring_ended`.
  Revert proof: omitting the `ring_id`/`call_generation` check lets the delayed Answer join
  generation 2 or start a new call and fan out wakes.
- **Decline by `ring_id` (`POST /api/v1/rings/{ring_id}/decline`):**
  - target session declines an active ring → all of that user's non-final rings for the
    `call_generation` become `declined`, `ring_end` wakes are queued to the user's `ringing`
    devices, the 2-minute `(caller, target_user)` cooldown takes effect, and
    `200 {ring_id, state: "declined"}` is returned with no room or caller metadata;
  - retrying decline on a `declined` ring is idempotent (`200 {ring_id, state: "declined"}`);
  - declining an already `answered` (or `cancelled`/`expired`) ring returns that final state
    unchanged and does not set the decline cooldown;
  - declining from another session (another device of the same user, another user or another
    org), an unknown `ring_id`, or >60 s after `ended_at` returns `404`;
  - declining on a revoked or expired session returns `401` (running the §4.2 target-deletion
    cleanup) without declining the user's other devices' rings.
- **Claims:** claim from another session gives 404; repeated same-session claims are
  idempotent.
- **Target generation:** a send to the old token that returns `UNREGISTERED` after a
  concurrent rotation leaves the new target and its `last_ok_at` untouched (revert proof
  without the generation guard).
- **401 tiers:** each tier deletes the target, a later ring to that session is never sent, and
  a ringing device gets an end wake or its claim returns 404.

**Android, unit:**

- **Wake handler:** DENIED and UNKNOWN never claim or ring; an ordinary session rings only after
  `ORDINARY` in this process; a hosted account goes only through `RingWake`; a duplicate wake
  id or ring id never rings twice.
- **Registration identity on session change and eviction refresh:** after re-authentication
  (including Tier 3 `session_expired`) creates a new session with the same FCM token or
  UnifiedPush endpoint, the cached `{session_token_hash, transport, token hash, registered_at}`
  differs and the app calls `PUT /api/v1/push/native` for the new session; after a server-side
  10-target eviction (or when `registered_at` is >24 h old) with the same session and provider
  token, the next start/unlock refreshes `PUT /api/v1/push/native` and restores the server
  target (and on the server, a refresh `PUT` with unchanged token/keys preserves `generation`
  while updating `updated_at`/`last_ok_at`); an unchanged session and token within 24 h skips
  the redundant `PUT`.
- **Dedup state machine:**
  - a transient claim failure retries and still rings;
  - concurrent replays act once;
  - a slow holder keeps its lease by renewing, so it is never retaken mid-work;
  - a dead process's wake is retaken, and its stale notification is cancelled first;
  - the same process retakes its own expired wake once the earlier task has ended, and never
    while that task is still running;
  - a stale `reserved` slot (crashed task or dead process, before ringing) is transferred by
    compare-and-set, compensated, and rings if the ring is still current;
  - **mid-ring process death is not recovered:** a wake reaches `done(rang)` and the process is
    killed while ringing. On restart the `ringing` slot is compensated and marked `ended` and
    never rings again. The later end wake for that ring (an `expired` ring) posts generic
    "Missed call" whose tap opens Chat's room list (`MainActivity` home), because no `room_id`
    or caller name is persisted on disk and final claims return no metadata; an `answered` end
    stops silently;
  - purge removes terminal wakes and `ended` slots after 24 h, and abandoned slots after their
    ring window;
  - **restart recovery, end to end:** a wake is persisted with `wake_sealed`, its first claim
    fails transiently, and the process is killed. On restart the actor unseals the raw id,
    re-claims and rings. `wake_sealed` is NULL once the wake is terminal. A row whose key is
    gone becomes `ignored`;
  - **retry timer:** a task ends by writing `retry(after = now + 5 s)`; the timer fires at
    about 5 s and the wake rings with no other app event. The same deadline persisted before a
    process restart is re-armed at actor start. A deadline past the ring window becomes
    `ignored`;
  - **single-delivery crash:** a wake is delivered once, and its task (then, separately, the
    process) dies mid-way. With no redelivery, the actor's start or task-end scan re-enqueues
    it, and it rings if still current;
  - purging an abandoned `ringing` slot in the same process disconnects its leftover Telecom
    scope and cancels its notification;
  - two wakes for one `ring_id` reserve one slot and make one `addCall`;
  - partial success (`addCall` without a notification, and the reverse) is compensated, then
    retried;
  - terminal is written only after the ring or teardown completes.
- **Fencing:** a claim completing after sign-out, a policy change or each wipe tier never
  rings. Each epoch bump disconnects Telecom and cancels notifications synchronously, with a
  RED→GREEN proof like the #17 lifecycle tests.
- **Port:** the `RingWake` port has no engine and no store (a compile-time port test like
  `PublishedEngineTest`).
- **Manifest and intents:**
  - the export allowlist names only the UnifiedPush receiver as new;
  - **two simultaneous rings:** each Answer and Decline resolves only its own ring handle (the
    PendingIntents differ by identifier and request code). Revert proof with extras-only
    handles: the second ring's action hits the first;
  - **decline after `done(rang)` (durable, session- and epoch-fenced):** once ringing starts and
    `wake_sealed` is NULL, tapping Decline resolves the PendingIntent's local handle through
    `RingController`'s `(handle, SessionIdentity, epoch) → {ring_id, room_id, caller_name,
    video, guests}` map, persists a `pending_declines` row
    `(ring_id, session_identity, session_token_hash, owner, epoch, deadline_at)` (no raw bearer
    token, no `room_id` or caller name) and marks `ring_slots` `ended` in one SQLite transaction
    **before** tearing down local ringing and invalidating the handle, schedules
    `PendingDeclineJobService`, and calls `port.decline(ringId)`
    (`POST /api/v1/rings/{ring_id}/decline`) without needing `w`; a stale handle (wrong
    identity or epoch, or an already-ended ring) is a no-op with no DB write and no network
    call;
  - **decline lost response:** the server commits `declined` (queuing `ring_end` to other
    devices and recording the 2-minute cooldown), but the HTTP response is lost before reaching
    the client; the client retries `POST /api/v1/rings/{ring_id}/decline` with backoff, receives
    idempotent `200 {ring_id, state: "declined"}`, deletes the `pending_declines` row and
    cancels `PendingDeclineJobService`;
  - **decline transient failure and 60 s window expiry:** transport errors, `5xx` and `429`
    responses retry with exponential backoff via `RingController`'s retry timer and
    `PendingDeclineJobService` until `200` (deleting the row once delivered); if failures
    persist past `deadline_at` (the 60-second ring window), the row is deleted and no further
    requests are sent;
  - **process restart mid-decline:** Decline persists `pending_declines`, schedules expedited
    `PendingDeclineJobService` (`setExpedited(true)`, `NETWORK_TYPE_ANY`, no
    latency/deadline/persisted flags) and tears down local UI, then the process is killed before
    `POST /api/v1/rings/{ring_id}/decline` completes (tested both mid-first-attempt and during
    backoff). On restart within `deadline_at` (via `PendingDeclineJobService` or actor start),
    `RingController` verifies matching `(SessionIdentity, session_token_hash)` (and `ORDINARY`
    classification for ordinary accounts; `RingWake` port for hosted accounts even while
    Locked), adopts the row under the new `(owner, epoch)`, delivers the idempotent decline
    (`200`), and deletes the row. Separately, if restart is deferred (offline or OS
    expedited-job quota) until `now >= deadline_at`, the startup scan deletes the expired row
    with zero network calls and finishes the job. Revert proof: tearing down local ringing and
    dropping the in-memory handle without persisting `pending_declines` loses the decline on
    restart within the window, leaving other devices ringing and skipping cooldown;
  - **pending decline dropped on sign-out, revocation and epoch bump:** sign-out, a `401`
    (`session_revoked`, `session_expired` or plain 401), a policy change (`DENIED`) or any epoch
    bump synchronously deletes `pending_declines`, cancels `PendingDeclineJobService`, drops any
    in-flight response, and sends no further decline requests — including after a process
    restart when `SessionStore` is empty, holds a different account, or holds a new session
    token (different `session_token_hash`) for the same account;
  - **answer sends `ring_id` and fences unlock:** notification Answer uses an activity
    PendingIntent targeting `RingActivity` directly (no `RingActionReceiver` trampoline) while
    Decline uses `RingActionReceiver`; tapping Answer resolves the local handle to
    `{ring_id, room_id}` and sends `ring_id` on `POST /api/v1/rooms/{room_id}/calls/join` at
    Ready (retrying with the same `ring_id` on a transient network error succeeds idempotently
    when the server already committed this session's seat); if `409 ring_ended` is returned,
    the app stops ringing, marks the slot `ended`, invalidates the handle and never retries
    without `ring_id`; if an end wake or epoch bump arrives during unlock, the pending answer
    is cancelled and no `calls/join` is sent;
  - **cancelled unlock refreshes Answer:** cancelling unlock while a ring is still active
    rotates the ring handle and request codes, invalidates the consumed handle, and re-posts
    the notification by tag (`ring_id`, `setOnlyAlertOnce(true)`) with fresh
    `FLAG_IMMUTABLE | FLAG_ONE_SHOT` PendingIntents so a second Answer tap unlocks and joins;
  - every ring PendingIntent is immutable and one-shot (a lint check);
  - `directBootAware=false`.
- **Full-screen gate:** never before an authenticated ring, never when the phone is unlocked
  and interactive.
- **Timeout, end wakes and missed-call rules:** including the accepted delayed-cancellation
  fallback — if a `NORMAL`-priority `ring_end` wake is deferred by Doze or dropped after an
  answer elsewhere or revocation, the local `expires_at` timer stops ringing at 45 s cleanly
  (cancelling the notification, disconnecting Telecom, and marking the slot `ended`), and any
  late end wake arriving afterward is claimed and handled silently (`answered`) or triggers
  Tier 1 cleanup (`401 session_revoked`) without re-ringing.

**Android, device on the Moto** (run `adb start-server` before taking
`/tmp/ky-android-device.lock`):

- An instrumented test drives the wake handler directly. It needs no exported test receiver.
- Checks:
  - the ring shows with the phone locked;
  - Answer leads to the keyring unlock and then joins;
  - Decline works without unlocking;
  - the full-screen intent is denied, so the ring falls back to heads-up;
  - an end wake stops the ring;
  - signing out while it rings stops it immediately;
  - **locked redaction:** with "sensitive content on the lock screen" off
    (`settings put secure lock_screen_allow_private_notifications 0`) and the phone locked, the
    ring shows `RingActivity` with no caller, room or guest text, and a screenshot of it shows
    no such text. After unlocking, the caller appears.

**Staging proof:**

- Needs the `kymessages-fcm` Secret (owner) and push on in the staging cell.
- A web caller in `staging.krotri.app` rings the Moto's Krotri Play build with Chat closed.
- Answer, then decline, then a timeout leading to a missed call, then answer on the web leading
  to the phone stopping. Recorded with screenshots.

## 8. iOS later

The server contract is transport-neutral: registration takes `transport`, the wake is
`{"w"}`, and its meaning comes from the claim. iOS adds `transport: "apns-voip"` and an APNs
sender, with no change to the wake, claim or ring states.

- PushKit requires every VoIP push to report a CallKit call immediately. So iOS reports
  "Incoming call" at once, then updates or ends it after the claim.
- End wakes must go as normal APNs pushes, never VoIP. So iOS needs the server to tell a ring
  from an end at send time, which it already does through the per-wake priority.
- Not designed here.

## 9. The other apps

The registration shape is reusable: per session, sealed, transport-neutral, removed on revoke.
Notes and Drive have no ringing need. Notes uses browser push only, and Drive has none.
**Recommendation: Chat only for now.** Lift the pattern into a shared package when a second app
needs native push (**Decision 6**).

## 10. Decisions for the owner

**All six approved by the owner as recommended, 11 Dec 2026 (~04:00 UTC).** The council's view
on each is noted.

1. **Push for self-hosted Play installs.**
   - **B (recommended, coordinator's call): UnifiedPush only at launch.** A self-hosted Play
     user installs a distributor, or calls don't ring. Hosted Play still uses direct FCM from
     the cell.
   - **A (deferred):** a public KyMessages FCM relay. The council found that the KyPost-style
     design (unauthenticated, IP-bound keys and first-sender token binding) fails behind NAT
     and lets a key squat on device tokens. What a relay would need is in Appendix A; it is not
     designed here.
   - **Owner, please confirm in writing** that FCM (hosted) and UnifiedPush distributors may see
     the §4.4 list:
     - per-device wake timing and frequency;
     - ring-versus-end priority;
     - the TTL;
     - ring-to-end timing correlation.
   - The coordinator chose B after council round 3 found the relay design unsafe as written.
   - **Owner, 11 Dec 2026: approved B**, and accepted the §4.4 metadata list (wake timing,
     frequency, priority and ring-to-end correlation).
2. **Ringing a locked account before unlock.**
   - Recommended: allow `RingWake` to claim and decline with the session credential only, in
     any keyring state, with no engine or store.
   - Identity and epoch fencing, and synchronous cancellation on every epoch bump and wipe,
     are **mandatory** (§5.4).
   - Without this, a locked hosted account cannot ring at all.
   - Council: agree, with those conditions (now in the spec).
   - **Owner, 11 Dec 2026: approved.**
3. **Ring limits.**
   - Recommended: the §4.5 table:
     - per call, caller, and caller-and-target pair (with a 2-minute cooldown after a
       decline);
     - a 5-device fan-out;
     - an absolute per-target ceiling of 20 rings an hour from at most 8 distinct callers;
     - an org budget of 1,000 an hour, charged to the caller's org, with a 100-per-caller
       share and 200 reserved for light callers;
     - no install-wide cap (owner, 11 Dec 2026: ringing stays out of the install push cap); rooms over 25 members don't ring.
   - **Owner, please accept the residual:** colluding members of one org, or many accepted
     cross-org contacts, can still use up a shared org budget and a target's hourly ceiling.
     The limits cap the harm, not who suffers it. Members are audited and removable, and
     contacts are blockable.
   - Council: disagreed with rounds 1–3 as written; this version takes in all three findings.
   - **Owner, 11 Dec 2026: approved**, including 20 rings an hour from at most 8 callers, and
     accepted the denial-of-ringing residual.
4. **Telecom.**
   - Recommended: Core-Telecom `CallsManager`, for Bluetooth and system audio routing,
     lock-screen and car or watch surfaces, and correct behaviour next to cellular calls.
   - Council: agree.
   - **Owner, 11 Dec 2026: approved.**
5. **The caller's name on the lock screen.**
   - Recommended: `VISIBILITY_PRIVATE` with a content-free public version ("Incoming call").
     The name shows only after the authenticated claim, and only where the user's lock-screen
     setting shows private content.
   - Council: agree.
   - **Owner, 11 Dec 2026: approved.**
6. **A shared push model for Notes and Drive.**
   - Recommended: no, Chat only for now; reuse the shape later.
   - Council: agree.
   - **Owner, 11 Dec 2026: approved (Chat only).**

**Owner steps (actions, not choices):**

- Create the `kymessages-fcm` Secret from the existing `krorti-push` key.
- Make the Play Console full-screen intent declaration.
- ~~Accept the §4.4 metadata list in writing (Decision 1).~~ Done, 11 Dec 2026.

## 11. Build plan

1. **KyMessages-Native:** `native_push_targets`, the registration API, sealing, and target
   deletion on 401. This depends on #114.
2. **KyMessages-Native:** `call_rings` and the `push_wakes` outbox with generation fencing,
   claim and decline, the limits, the FCM direct sender, UnifiedPush through the Web Push
   sender, and the `kyhosted` relay refusal. Cross-org fields from the start, with the
   `LiveCrossOrgContact` checks live once #112 lands.
3. **ky-kubernetes:** `PUSH_SECRETS["kymessages"]` gains `kymessages-fcm`. The owner creates
   the Secret.
4. **KyMessages-for-Android:** registration (Firebase in Play, UnifiedPush in Fdroid and
   github), the hardened components, the wake handler, dedup, and `RingWake` with fencing.
5. **KyMessages-for-Android:** the ring UX with Core-Telecom, the full-screen gate, missed
   calls, the Settings → Calls status, and the device tests.

Rough size: server 4–5 days, Android 5–6 days, staging proof 1 day.

## Appendix A. Later: an FCM relay for self-hosted Play installs

Not designed. Council round 3 found the KyPost-style relay unsafe for ringing. A future relay
needs at least:

- **A durable server identity, or owner approval.**
  - Per-server keys must not be bound to a public IP, because NAT and CGNAT share one IP and
    supersede each other's keys.
  - It needs a registered, long-lived server identity (for example a key pair the server
    proves possession of), or an approval step, with rotation and revocation.
- **Device-authorized token binding and rebinding.**
  - A device token must be bound to a server only with the device's consent, for example a
    binding signed by a key the app holds, presented at registration.
  - Rebinding (a new server, or reinstall) must also be authorized by the device.
  - So the first server to see a token can't squat on it.
- **An aggregate relay budget.** A global and a per-device limit across all server keys, so
  minting keys can't bypass a per-key limit.
- **The same payload lock** (`{"w"}` only) and the §4.4 metadata disclosure, plus which server
  sent each wake.
