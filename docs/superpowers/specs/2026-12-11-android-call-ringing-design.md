# Incoming-call push ringing for Chat Android

Status: draft for owner approval, 11 Dec 2026. **No code until the owner approves.**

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
- **Reused patterns:**
  - Direct FCM from inside the cell: KyPost #842 (`processor/push_fcm.go`,
    `native_sender.go`, `push_budget.go`) and KyIdentity #401 (`internal/mfa/push_fcm.go`).
  - The `kyhosted` build refuses relays.
  - UnifiedPush (RFC 8291) in kypost-android and kyauth-android.

## 2. Summary

1. **Wake, then fetch.**
   - A push carries only `{t, w, v}`: a type, an opaque single-ring wake id and a version.
   - The app wakes, fetches the ring over its own authenticated, pinned channel, and only
     then decides whether to ring and whose name to show.
2. **One transport-neutral contract on the server.** FCM, UnifiedPush and, later, APNs all
   carry the same wake. Only the sender differs.
3. **Rings are server state.**
   - The first `calls/join` creates one ring per target device.
   - Answering, declining, hang-up and the 45 s timeout end the rings and push a cancel wake.
4. **Android rings with a `CallStyle` notification and a full-screen intent**, registered
   with Core-Telecom `CallsManager`.
5. **The keyring rules from #17 and #18 hold.**
   - The wake never opens an engine.
   - DENIED and UNKNOWN origins never ring.
   - Answering a locked hosted account goes through `KeyringLifecycle`'s unlock.

## 3. Transport per flavour

| Build | Server | Transport |
|---|---|---|
| Play (Krotri) | Hosted Krotri cell | **Direct FCM from the cell**, through the shared KySecurity Firebase project (`device-streaming-e3aa5b87`), the KyPost #842 pattern. The `kyhosted` build refuses relays. |
| Play | Self-hosted | No service account for the shared project, so not direct FCM. **Decision 1**: a public KyMessages FCM relay (recommended), or UnifiedPush and poll only. |
| Fdroid, github | Any | **UnifiedPush** (RFC 8291 encrypted, the KyMessages VAPID key), the kypost-android `ChannelPush` pattern. No Google code in these flavours. |
| Any | Push not set up, or no distributor | No ringing. The 15-minute unread job stays. See §5.6. |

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
- A UnifiedPush endpoint is checked against private ranges at registration and again at dial
  time, as the browser endpoints are today.
- The server refuses a registration from a guest, a bot, or a session without
  `ring.v1`. Rings go only to sessions that registered `ring.v1`. That capability means an
  E2EE-capable member client, so old clients never ring.

### 4.2 Storage and sealing

- **New table `native_push_targets`.**
  - Columns: `id`, `tenant_id`, `user_id`, `session_token_hash` (UNIQUE, references
    `sessions` ON DELETE CASCADE), `transport`, `token_sealed`, `p256dh`, `auth_sealed`,
    `capabilities`, `created_at`, `updated_at`, `last_ok_at`.
  - One row per session, so the session's lifetime is the target's lifetime.
- **Sealed at rest with the same sealer as #114** (`internal/store/push_seal.go`, open). That
  is AES-256-GCM under `crypto.DeriveKey(KY_ENCRYPTION_KEY, label)`.
  - Labels: `kymessages/native_push_targets.token/v1` and `.../auth/v1`.
  - AAD: `native_push_targets\0<column>\0<id>`.
  - Values are stored as `v1:` plus base64url.
  - Writes are refused when there is no key. Never plaintext. This build depends on #114.
- **Rotation.** The app calls `PUT` again on every new FCM token (`onNewToken`) or UnifiedPush
  endpoint (`onNewEndpoint`), and once after each start or unlock if what it last registered
  differs. The upsert replaces the row.
- **Removal:**

| Event | What happens |
|---|---|
| Sign-out | The app sends `DELETE`, then logs out. Revoking the session also cascades the row. |
| 401 Tier 1 (`session_revoked`) | The server already revoked the session, so the row is gone. The app wipes its local push state. |
| 401 Tier 2 (other 401) | The app wipes its local push state. The server row dies with the session (revocation, or the expiry sweep in `sqlstore.go`, `DELETE FROM sessions WHERE expires_at < ?`, cascades). |
| 401 Tier 3 (`session_expired`) | The sender skips sessions past `expires_at`. The expiry sweep deletes them. The app registers again after re-auth. |
| Device removal (SSO back-channel logout, `deleteGrants`) | Session revocation cascades. |
| Uninstall or a dead token | FCM `UNREGISTERED`, or a UnifiedPush 404/410, deletes the row (the KyPost rule). |

### 4.3 Ring lifecycle

- **Trigger.**
  - When `calls/join` returns `Started` (the first joiner), the owner pod creates one ring per
    target. That is the same place `dispatchCallPush` runs today.
  - **Targets:** every push target of every other room member who is `role=user`, not a bot,
    has not muted the room, and has `ring.v1`.
  - The Web Push call alert stays as it is for browsers.
- **Table `call_rings`.**
  - Columns: `wake_hash` (SHA-256 of the wake id, so the raw id is never stored), `tenant_id`,
    `room_id`, `call_generation`, `caller_user_id`, `target_user_id`,
    `target_session_token_hash`, `video`, `state` (`ringing|answered|declined|cancelled|expired`),
    `expires_at` (+45 s), `created_at`.
  - Rows are deleted 24 h after they end.
- **Ends.** Each end pushes a cancel wake (§4.4) to that user's other ringing targets:
  - **Answered elsewhere:** the target user joins the call, from any device or the web.
    That user's other rings become `answered`. Rings for other members keep ringing: in a
    group, everyone may join.
  - **Declined:** `POST /api/v1/rings/{wake}/decline` ends that user's rings.
  - **Caller gone:** the call ends, or the caller leaves before anyone answers, and every ring
    for the call becomes `cancelled`.
  - **Timeout:** at `expires_at` the ring becomes `expired`. The caller's UI shows "No answer"
    through `call.state`.
- **Owner pod (ky-kubernetes #71).**
  - `calls/join` and `calls/leave` already reach the room's owner pod, so the owner pod
    creates rings and ends them on answer or hang-up.
  - Decline and fetch live under `/api/v1/rings/`, not `/calls/`, so any pod serves them. They
    work from `call_rings` in the database and send their own cancel wakes.
  - Timeout runs on the owner pod's timer. As a backstop, a sweep added to every pod's 30 s
    lease loop expires overdue rings, and every fetch checks `expires_at`. A lost owner pod never leaves a
    phone ringing past 45 s.

### 4.4 The push

**Android contract.**

- **Payload:** exactly `{"t":"ring"|"ring_end","w":"<wake id>","v":"1"}`.
  - The wake id is 128 random bits, base64url.
  - **No** caller name, room id or name, user id, tenant id, call id or content.
  - A test asserts the exact key set (§7).
- **FCM:** data-only, `android.priority: HIGH`, `android.ttl` set to the time left in the
  ring. `ring_end` uses normal priority, the same `collapse_key` as its ring, and a 60 s TTL.
  - The hosted cell uses the direct sender.
  - Self-hosted servers use the relay if Decision 1 is A. The relay sees only this payload.
- **UnifiedPush:** the same JSON, RFC 8291 encrypted to the device's `p256dh`/`auth` with the
  `kymessages-vapid` key. Urgency `high` for `ring`.
- **Budgets:**
  - Rings do **not** draw from the 6 Dec notification budget (300 per org per hour). One group
    call can ring dozens of devices, so a shared budget would starve message notifications and
    sign-in approvals, or block calls.
  - **Decision 3** proposes a separate ring budget: 1,000 ring wakes per org per hour.
  - Cancel wakes are exempt, because each is paired with one ring.
  - Rings share the 20,000 per install per day limit.
  - A room with more than 25 members never rings; it shows the marker and the browser alert
    only.

### 4.5 Fetch

**Android contract.**

- `GET /api/v1/rings/{wake}` with the bearer session token.
  - **200** `{state, room_id, caller: {user_id, display_name}, video, expires_at, guests}`,
    only to the session the ring targets.
  - **404** for any other session, an unknown wake, or an ended ring past a 60 s grace.
  - **410** once the ring has ended, with `state`, so a late wake stops ringing.
- The wake id is therefore single-ring, single-session and short-lived. Replaying it from
  another device or after the ring yields nothing.
- `display_name` is the caller's server profile name, which the server already holds in
  plaintext. The fetch returns no message or room content.
- `guests: true` when the call has guest participants (§5.5).

### 4.6 Senders, egress and keys

- **`internal/push/fcm.go`** is a copy of the KyPost #842 sender:
  - service-account JWT exchange, an access token cached until 5 minutes before expiry,
    one re-mint on 401;
  - `UNREGISTERED` means the token is stale;
  - 3 attempts on 429/5xx honouring `Retry-After`, with URL errors redacted.
- **Config:** `KY_FCM_SERVICE_ACCOUNT_FILE` (a file of 16 KiB or less, mode 0400/0440).
  - The `kyhosted` build refuses `PUSH_RELAY_URL` when it is set.
  - Any build refuses an FCM file together with a relay URL.
- **UnifiedPush and relay sender:** reuse the existing Web Push sender, whose VAPID and RFC 8291
  code is already there. The relay client is a copy of KyPost's register-then-send client.
- **Egress:** KyMessages is already in the cell's `push` list, and the `push-egress`
  NetworkPolicy opens public TCP 443, which covers `fcm.googleapis.com` and
  `oauth2.googleapis.com`. Nothing new is needed. As with KyPost and KyIdentity, pods need an
  IPv4 route out (the 6 Dec IPv6-only node finding).
- **Owner step: the key.**
  - The `krorti-push@device-streaming-e3aa5b87` service account key is in the `kyidentity-fcm`
    and `kypost-fcm` Secrets today. KyMessages needs a `kymessages-fcm` Secret (key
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
- **Local state:** the last registered `{transport, token hash}` per account, in
  `kymessages_ui_prefs`. No key that needs an unlocked device is involved.
- **Sign-out and the 401 tiers** follow §4.2.

### 5.2 Wake handling

A wake runs in a short-lived `FirebaseMessagingService` or `MessagingReceiver`, in a process
that may be cold.

1. Load the stored account from `SessionStore`. Its Keystore key does not require an
   unlocked device, so this works on a locked phone. It does not work before the first unlock
   after a reboot, because credential-encrypted storage is not mounted yet. Then: no ring.
2. **Hosted keyring account:** pass `RingWake(wakeId)` to `KeyringLifecycle`, the only owner of
   hosted sessions. See §5.3.
3. **Ordinary account:** run the per-start classification first (`SignInController`, #18).
   - `ORDINARY` → fetch and ring.
   - `KEYRING` → hand the session to the lifecycle, as today, then step 2.
   - `UNKNOWN` or `DENIED` → **no ring, no notification**. A DENIED origin is never even
     contacted (`AuthApi.deniesOrigin`).
4. Fetch `GET /api/v1/rings/{w}` over `AuthApi` (pinned, canonical host). Ring only on 200
   `state=ringing`. `ring_end`, or a 410, stops any ring for `w`.

### 5.3 Locked keyring

- **The rule from #17 stays: no engine or store opens outside `KeyringLifecycle`.**
- `RingWake` is a new lifecycle event. It may use the stored **session credential only**,
  through a narrow port with `fetchRing(wake)` and `declineRing(wake)`, in any state, including
  Locked.
  - The port has no engine, no stores, no sync and no publishing.
  - This is the one explicit exception to "not Ready ⇒ no background work". Ring metadata is
    server plaintext, not E2EE content (#422 §4: credentials keep non-unlock keys so push still
    works). **Decision 2** confirms it.
- **Answer:**
  1. Open `MainActivity` over the lock screen (`showWhenLocked`, `turnScreenOn`).
  2. Ask the lifecycle to unlock. The subkey needs an unlocked device, so the system keyguard
     prompt shows, plus BiometricPrompt when "require device lock" is on.
  3. At Ready, call `calls/join`.
  - If the user cancels the unlock, it keeps ringing until the timeout.
  - If the lifecycle is Locked for re-sign-in (Tier 2, subkey wiped), the ring shows "Sign in
    to answer". That opens sign-in, and the ring ends as missed.
- **Decline** needs no unlock: `declineRing` uses the session credential only.

### 5.4 Ringing UX (Android 12, minSdk 31, through API 37)

- **Notification:**
  - A new channel `kymessages_incoming_call`, "Incoming calls", `IMPORTANCE_HIGH`, with the
    default ringtone and vibration.
  - A `NotificationCompat.CallStyle.forIncomingCall` notification with **Answer** and
    **Decline** and a full-screen intent to the ring screen.
  - It shows the caller's name only after the §4.5 fetch, with "Incoming call" as the public
    lock-screen version until then.
- **Full-screen intent:**
  - Declare `USE_FULL_SCREEN_INTENT`. On Android 14+, check
    `NotificationManager.canUseFullScreenIntent()`.
  - When it is denied, the call still rings as a heads-up `CallStyle` notification. Settings →
    Calls shows "Allow full-screen calls" and opens
    `ACTION_MANAGE_APP_USE_FULL_SCREEN_INTENT`.
  - Play allows this permission for calling apps. **Owner step:** the Play Console declaration.
- **Telecom: Core-Telecom `CallsManager`** (`androidx.core:core-telecom`), as recommended in
  **Decision 4**.
  - It registers each ring with `addCall` as an incoming VoIP call.
  - It gives system audio routing, including Bluetooth endpoints, plus lock-screen, watch and
    car surfaces, and correct handling of a concurrent cellular call.
  - It needs `MANAGE_OWN_CALLS` and the `phoneCall` foreground-service type
    (`FOREGROUND_SERVICE_PHONE_CALL`) for the ring and the call. The existing `microphone` and
    `camera` types stay for media.
  - The speaker toggle moves from `setCommunicationDevice` to `CallControlScope`
    `requestEndpointChange`.
- **Ring timeout:** the server's `expires_at`. A local timer stops at the same moment if the
  cancel wake is late.
- **Answered elsewhere:** `ring_end` or a 410 stops ringing, with no missed-call notice.
- **Missed call:**
  - When a ring ends by timeout or caller hang-up and this device did not answer or decline,
    post "Missed call from {name}", or "Missed call" if the fetch failed.
  - It goes on a new channel, `kymessages_missed_calls` (`IMPORTANCE_DEFAULT`), private on the
    lock screen, and tapping it opens the room.
- **Do Not Disturb and silent mode:**
  - `CATEGORY_CALL` with the system DND rules. Calls break through only where the user's
    "calls" DND exception allows. The app maps no contacts, so by default DND silences rings.
  - The ringer mode governs sound and vibration through the channel.
- **Battery:** FCM high priority wakes the app through Doze. The app never asks for a battery
  optimisation exemption. For UnifiedPush, the distributor (for example ntfy) handles its own
  exemption.

### 5.5 Guests and E2EE

- Rings go only to members' `ring.v1` sessions (§4.1). Guests never ring: they have no account,
  sessions or push targets.
- When the fetch says `guests: true`, the ring screen says "This call includes guests: not
  end-to-end encrypted". Answering then goes through the existing "Continue without end-to-end
  encryption?" consent (`CallConsent.GUESTS`).

### 5.6 No push

- With no transport (Play without Firebase, Fdroid without a distributor, or a self-hosted Play
  install under Decision 1 B), calls do not ring.
- The 15-minute unread job and the in-app call marker stay.
- Settings → Calls shows one line: "Incoming calls ring only when push is available. Without
  it, you'll see calls when you open Chat." On Fdroid it adds a link to install a UnifiedPush
  distributor.
- A one-time notice appears the first time the user opens a room with a call marker.

## 6. Trust boundary

| Party | Sees | Can do |
|---|---|---|
| Google (FCM) and the UnifiedPush distributor | That a device got a `ring` or `ring_end` wake at a time, plus the device token. FCM sees the payload, but it is only `{t, w, v}`. UnifiedPush payloads are encrypted. | Delay, drop or replay wakes. A replayed wake fetches nothing (single session, 45 s). Dropping one means a missed call, never a wrong one. |
| The KyMessages relay (Decision 1 A) | The same as FCM, plus which self-hosted server sent it. | The same as FCM. It never learns names, rooms or ids. |
| The KyMessages server | What it already sees: call membership, the caller's profile name, device sessions. Sealed push tokens at rest. | Ring a member's devices and see answers and declines. It **cannot** read call media or messages: E2EE is unchanged. |
| A database dump without `KY_ENCRYPTION_KEY` | `call_rings` metadata and sealed tokens. | Nothing with the tokens. |
| Another device or session of a different user | Nothing. | Fetch returns 404 for any wake not addressed to its own session. |
| The phone while locked | The caller's name on the ring screen after the authenticated fetch (Decision 5). | Decline. Answering requires the device unlock and, for hosted accounts, the keyring unlock. |

**Residual:** a server can ring a member's phone for any call it creates. That is inherent to
having the server set up calls. It cannot make the phone join without the user's tap.

## 7. Tests

- **Server, unit and CI:**
  - The payload has exactly the keys `{t, w, v}`. A golden test fails on any extra key, and
    another checks that no tenant, room, user or call id appears in the encoded bytes.
  - A fake FCM endpoint (`httptest`): JWT exchange, 401 re-mint, `UNREGISTERED` deletes the
    target, 429/5xx retries.
  - Sealing: the row bytes never contain the token, and there are no writes without a key.
  - Ring lifecycle:
    - answered elsewhere cancels only that user's other targets;
    - decline;
    - the caller hangs up;
    - timeout;
    - owner-pod loss (backstop expiry);
    - fetch from another session returns 404;
    - fetch after the end returns 410.
  - Budgets, the 25-member cap, and guest and bot targets refused.
- **Android, unit:**
  - The wake handler: DENIED and UNKNOWN never fetch or ring; an ordinary session rings only
    after `ORDINARY` in this process; a hosted account goes only through `RingWake`.
  - The `RingWake` port has no engine and no store (a compile-time port test like
    `PublishedEngineTest`).
  - Timeout, `ring_end` and 410 stop the ring. Missed-call rules.
- **Android, device on the Moto:**
  - Run `adb start-server` before taking `/tmp/ky-android-device.lock`.
  - An instrumented test drives the wake handler directly. It needs no exported test receiver,
    so the release export allowlist stays unchanged.
  - Checks: the ring shows with the phone locked; Answer leads to the keyring unlock and then
    joins; Decline works without unlocking; the full-screen intent is denied, so the ring falls
    back to heads-up; it stops on `ring_end`.
- **Staging proof:**
  - Needs the `kymessages-fcm` Secret (owner) and push on in the staging cell.
  - A web caller in `staging.krotri.app` rings the Moto's Krotri Play build with Chat closed.
  - Answer, then decline, then a timeout leading to a missed call, then answer on the web
    leading to the phone stopping. Recorded with screenshots.

## 8. iOS later

The server contract is transport-neutral: registration takes `transport`, and the wake is
`{t, w, v}`. iOS adds `transport: "apns-voip"` and an APNs sender, with no change to the wake,
fetch or ring states.

- PushKit requires every VoIP push to report a CallKit call immediately. So iOS reports
  "Incoming call" at once, then updates the caller after the fetch.
- `ring_end` must go as a normal APNs push, never VoIP.
- Not designed here.

## 9. The other apps

The registration shape is reusable: per session, sealed, transport-neutral, cascade on revoke.
Notes and Drive have no ringing need. Notes uses browser push only, and Drive has none.
**Recommendation: Chat only for now.** Lift the pattern into a shared package when a second app
needs native push (**Decision 6**).

## 10. Decisions for the owner

1. **Push for self-hosted Play installs.**
   - **A (recommended):** add a public KyMessages FCM relay, built like the KyPost and
     KyIdentity relays: per-server key, `/register` then `/send`.
   - **B:** UnifiedPush only. Play users install a distributor or don't ring.
   - A is the only way self-hosted Play users ring without extra apps. The relay sees only
     `{t, w, v}`. The hosted build still refuses relays.
2. **The ring exception to the lifecycle's "nothing before Ready".**
   - Recommended: allow `RingWake` to fetch and decline rings with the session credential
     only, in any keyring state, with no engine or store.
   - Without it, a locked hosted account cannot ring at all.
3. **The ring budget.**
   - Recommended: separate from the 300 per org per hour notification budget. 1,000 ring wakes
     per org per hour; cancels exempt; the 20,000 per install per day limit shared.
   - Rooms of more than 25 members don't ring.
4. **Telecom.**
   - Recommended: Core-Telecom `CallsManager`, for Bluetooth and system audio routing,
     lock-screen and car or watch surfaces, and correct behaviour next to cellular calls.
   - The alternative, a plain `CallStyle` notification with our own audio routing, is less work
     now but gives a worse call experience and more Bluetooth bugs.
5. **The caller's name on the lock screen.**
   - Recommended: show it after the authenticated fetch, as phones do, following the system
     "hide sensitive content" setting.
   - The alternative is "Incoming call" until the phone is unlocked.
6. **A shared push model for Notes and Drive.**
   - Recommended: no, Chat only for now; reuse the shape later.

**Owner steps (actions, not choices):**

- Create the `kymessages-fcm` Secret from the existing `krorti-push` key.
- Make the Play Console full-screen intent declaration.
- If Decision 1 is A, approve the new relay hostname.

## 11. Build plan (after approval)

1. **KyMessages-Native:** `native_push_targets` plus the registration API, sealed. This
   depends on #114.
2. **KyMessages-Native:** `call_rings`, the ring lifecycle, fetch and decline, the FCM direct
   sender, UnifiedPush through the Web Push sender, budgets, and the `kyhosted` relay gate.
3. **ky-kubernetes:** `PUSH_SECRETS["kymessages"]` gains `kymessages-fcm`. The owner creates
   the Secret.
4. **KyMessages-for-Android:** registration (Firebase in Play, UnifiedPush in Fdroid and
   github), the wake handler and `RingWake`.
5. **KyMessages-for-Android:** the ring UX with Core-Telecom, missed calls, the Settings →
   Calls status, and the device tests.
6. **Relay (if Decision 1 is A):** a KyMessages route on the self-hosted relay pattern.

Rough size: server 3–4 days, Android 4–5 days, staging proof 1 day.
