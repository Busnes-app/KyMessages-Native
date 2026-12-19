# Call key rotation v2: same-slot overwrite (amends E2EE §7)

Date: 2026-12-19. Status: **design for council and owner review; nothing here is built.** It
amends the calls section of `2026-11-22-e2ee-design.md` (§7, E6) and applies to the
calls in `2026-12-10-cross-org-calls-design.md` (§5 "Calls"). Every other §7 rule is unchanged.
Baseline: KyMessages-Native `origin/main` at `47a4f16`, KyMessages-for-Android `main` at
`9f0b3e3`. Every file reference was read there.

## 0. Why this changes, and the owner's decision

- **Today, rotation moves to a new slot.** Each participant's key goes in key-ring slot
  `generation % 16`. A rotation mints generation + 1, so the sender's frame cryptors must
  move to the next slot (`web/src/rtc/callE2EE.ts` `rotate`, `SfuKeys.install`; Android
  `CallKeys.mintRotationLocked`, `RawCallKeyProvider.setSendKey`).
- **livekit-android 2.32 removes the way Android does that.** On an SFU call, LiveKit's
  `E2EEManager` owns the sender `FrameCryptor`s. It sets their key index only when a track is
  published. Android moved them with `RawCallKeyProvider.syncRoomLocalSendKeyIndex`, which
  reads the private `frameCryptors` field and otherwise falls back to
  `E2EEManager.addPublishedTrack`. 2.32 makes `addPublishedTrack` internal. That leaves only the
  private field, and the council found that path could leave a sender on its previous key
  without any error (KyMessages-for-Android #27, REWORK 3/10). There is no public replacement;
  the upstream request is livekit/client-sdk-android#1106. P2P calls are not affected: Android
  owns those cryptors and `FrameCryptor.setKeyIndex` is public.
- **Owner decision (19 Dec 2026):** take livekit-android 2.32 for its post-quantum DTLS
  (X25519MLKEM768 by default), which matters more than brief media blips. Rotation becomes
  **overwrite the key in the sender's current slot** through the public
  `FrameCryptorKeyProvider.setKey(participant, sameIndex, newKey)`. A `FrameCryptor` reads its
  participant's key for its index on every frame, so existing cryptors pick up the new key with
  no private API.

### 0.1 What clients do today

This is `web/src/rtc/callE2EE.ts` `CallKeys`. Android's `CallKeys.kt` mirrors it.

- **A fresh key per call.** `start()` calls `rotate(false)`, which mints generation 1 from
  `crypto.getRandomValues`. No key carries over between calls or meetings.
- **Rotation on every roster change.** `setMembers` calls `rotate` whenever a member peer joins
  **or** leaves. A join rotation means a newcomer never gets a key that encrypted media from
  before it joined. A leave rotation means a departed peer's key stops being used.
- **On a leave, sending already pauses until delivery.** `rotate(true)` calls
  `frames.suspendSend()` before any await: junk key in the SFU slot, no P2P send key. It then
  awaits `deliver` to every known device (seal, then signal, per peer, in parallel). Only then
  does it call `setSendKey` with the new generation. It does **not** wait for receivers to
  acknowledge or install the key. Receivers drop every remaining sender's keys on the same
  departure, and install each new key once its `gone` lists name every departed peer.
- **On a join there is no pause.** The sender keeps sending under the old key while it
  delivers, then switches.
- **Every rotation moves to a new slot** (`generation % 16`, generation + 1). That is the step
  §1 changes.

So a partial "pause and sync" already exists on leave: pause until the key is sent, not until
it is acknowledged. This amendment keeps that pause. It changes the slot, and it changes the
send order so every key leaves at once (§1.2). §3 decides whether to also wait for acks.

## 1. Same-slot overwrite rotation

### 1.1 The rule: generations step by 16

A sender's first key keeps generation 1, as today. **Every later key adds 16 (`KEY_RING`) to
the generation** instead of 1. The slot stays `generation % 16`, so every key the sender ever
uses lands in the same slot (slot 1), and the frame trailer's key index never changes.

This keeps the wire format as it is. `kymessages.call_key.v3`, its fields, the HPKE info (which
binds the generation) and the frame format are unchanged. A receiver, old or new, already sets a
peer's key at `generation % 16` and takes only a newer generation, so it overwrites the same
slot. Generations stay well inside each client's integer range: web checks
`Number.isSafeInteger`, and Android's `Int` allows about 134 million rotations per call.

### 1.2 Protocol, step by step

Who mints, and when (unchanged): **every participant mints its own key**, fresh and random for
each call, at join and whenever the member roster it sees changes (anyone joins or leaves). No
one mints a key for anyone else. The join rotation stays: it keeps a newcomer from decrypting
media sent before it joined, even if it later gets that media from the SFU.

On a roster change, the sender:

1. **Before any await, on a departure only:** overwrites its own slot with a random junk key
   nobody holds (`suspendSend`, as today). From this point no frame is encrypted under a key a
   departed peer was given. It drops every remaining peer's receive keys (junk over all 16
   slots, as today).
2. Mints the next generation (+16) and a fresh 256-bit key, before any await (as today).
3. **Seals the key to every current member device first, then sends all of them in the same
   tick** (`{v:1,t:"key",sealed}` on the `e2ee_key` slot, unchanged). Today each key is sent
   as soon as its own seal finishes. Sending them together means no receiver installs the key
   long before the sender switches. With a shared slot, an early install drops the sender's
   frames that are still under the old key (join case).
4. **Switches at once:** `setSendKey(generation, raw)` writes the new key into the same slot.
   On web it goes through `SfuKeys`/`CallFrames`. On Android it is
   `rtcKeyProvider.setKey(self, slot, raw)`, with no `setKeyIndex` call and no reflection. A
   newer roster change while sealing makes this key stale, and it is not used (as today:
   `generation === this.generation`). A seal that fails is retried twice (unchanged). Its
   receiver stays without the key until the retry lands. It never gets the old one.
5. **Forces a keyframe** on its video senders when the first acknowledgement arrives, and again
   when all are in or after 1 s, whichever comes first. That is at most two per rotation, and
   only where the platform exposes a keyframe request (§2.3).

The receiver:

1. **On a departure:** drops every remaining sender's keys at once (unchanged).
2. **On a key message:** opens it (`CallCrypto.open`, unchanged checks: this call and room, a
   current verified device of the sender's user, a newer generation only). It installs the key
   only once its `gone` lists name every departed peer, asking for the rest if needed
   (unchanged). The install overwrites the slot at `generation % 16`.
3. **After installing,** sends `{v:1,t:"ack",generation}` to that sender on the `e2ee_key` slot.
   This message is new. It is neither secret nor trusted. It names only a generation. A forged
   or missing ack changes when keyframes are requested and what telemetry records, never which
   key is used. Old clients ignore it: web `parseWire` and Android `CallKeyWire.parse` return
   nothing for an unknown `t`.

Join rotations (no departure) skip sender step 1. The old key stays allowed until the switch,
because only current members hold it.

### 1.3 The 16-slot ring

- **Senders:** a new sender uses one slot for the whole call.
- **Receivers still need the ring:**
  - during rollout, old senders still move to a new slot on each rotation;
  - `keyRingSize` must match on every client. It bounds the key index, and the slot formula
    `generation % 16` depends on it. Changing it would break compatibility with old clients;
  - `dropPeer` still writes junk over all 16 slots.

  It stays 16.
- **Out-of-order frames:** with one slot per sender, a receiver holds one key per new sender.
  The web P2P "last four keys" (`KEPT`) no longer helps them. A frame encrypted under the old
  key that arrives after the receiver installed the new key fails authentication and is
  dropped. That is the same handling as any frame that does not open. Under the old scheme it
  would have opened. This only affects frames reordered across the key delivery, and §2
  measures it.
- **Pre-distribution can't work in one slot.** A receiver holds one key per slot. If it installs
  the new key early, the frames the sender still encrypts under the old key fail. So "send the
  key early, keep using the old one until everyone has acked, then switch" (make-before-break)
  needs two slots. A sender whose index can't move (Android SFU on 2.32) can't do that. §3
  compares the options that remain.

### 1.4 Platforms and mixed versions

| Sender ↓ / receiver → | Old web or Android 2.31 | New web, desktop or Android 2.32 |
|---|---|---|
| **Old** (+1 per rotation, moves slot) | Today's behaviour | Works: the receiver installs at `generation % 16`, any slot |
| **New** (+16, same slot) | Works: the old receiver installs at `generation % 16`, which is the same slot, so it overwrites | Works |

- **Web (PWA):**
  - `CallKeys.rotate` steps by 16.
  - It seals to all devices, then sends to all, then switches (§1.2 step 3).
  - It sends and handles `ack`.
  - `SfuKeys` and `FrameCipher` need no index change. They already key everything by
    `index % KEY_RING`.
  - Web updates on reload, so it goes first.
- **Desktop:** `kymessages-desktop` is an Electron placeholder that will wrap the web client.
  It must run the web `CallKeys` and `SfuKeys` unchanged, not a fork. Any native desktop
  client later follows this section like Android.
- **Android:**
  - Takes livekit-android 2.32 **only together with** the +16 step. A 2.32 build that still
    moves slots must not ship: its SFU senders would stay on their first slot while its key
    messages name another, so no one could read its media.
  - `syncRoomLocalSendKeyIndex` and every reflective access to `E2EEManager` are deleted.
  - `RawCallKeyProvider.setSendKey` refuses (throws, and the call ends) a slot other than the
    sender's first. A later code path that steps by 1 then fails loudly, instead of sending
    frames under an index the receivers don't use.
  - P2P links use the same rule, so `CallKeys` has one behaviour.
- **No version bump and no flag day.** Old and new clients read each other's keys and frames.
  The §7 rollout rule ("no window that speaks both formats") is not affected, because the format
  does not change.
- **If #1106 lands upstream:** the design stays as it is. It does not depend on moving a
  sender's index (see Q7).

### 1.5 Fail-closed rules

These hold for every implementation PR. Each needs a test that fails with its guard reverted
(§5).

1. **Never plaintext.** Encryption is on before anything is published. Android keeps
   `discardFrameWhenCryptorNotReady = true` and never calls `FrameCryptor.setEnabled(false)` or
   `E2EEManager.enableE2EE(false)`. Web keeps `sfuGuard.ts`. A sender with no key, or only a
   junk key, emits nothing readable, never clear frames.
2. **Never send on a departed member's key once rotation is required.** The junk overwrite
   (§1.2 sender step 1) runs synchronously when the client applies the roster update, before
   any await. Only a key minted after that update replaces it, and that key went only to the
   members in the updated roster.
3. **Nothing writes an old key back.**
   - A key whose import started before a later suspend or install is discarded (the `cuts`
     counter in `SfuKeys`/`CallFrames`; Android `setKey` is synchronous).
   - LiveKit's own key replay stays off on web (`getKeys()` returns `[]`).
   - On Android, nothing calls `setKey` for our own identity except `setSendKey`,
     `suspendSend` and `dispose`.
4. **If the overwrite fails, media stops.** If `setKey` on the sender's own slot throws, or the
   provider was disposed, the client unpublishes its tracks and leaves the call with an error.
   It never carries on.
5. **Receivers fail closed (unchanged).** A frame that does not open is dropped
   (`failureTolerance = -1`, no ratchet, no key written off). A key is installed only when its
   `gone` lists name every departed peer.
6. **An ack never moves a key.** Only the sender's own roster changes mint, send or switch keys.
   An ack, forged or real, can only trigger the bounded keyframe request in §1.2 step 5.

## 2. The drop

### 2.1 What receivers experience

When a sender switches keys, each receiver can't decrypt that sender's frames until it has
installed the new key. Those frames **fail authentication and are dropped** (with
`failureTolerance -1`, nothing is written off or ratcheted). That is the drop. For receiver *r*
and sender *s*:

- **Departure:** the drop starts when *s* writes junk, or when *r* drops *s*'s keys if that
  comes first. It ends when *r* installs *s*'s new key, or when *s* switches if that comes later.
  The sender switches as soon as its keys are sent, so the drop is about *r*'s signalling
  latency, plus install time, minus the media path latency.
- **Join:** the drop is the gap between *s* switching and *r* installing, in either order. If
  *r* installs first, *s*'s remaining old-key frames fail. If *s* switches first, its new-key
  frames fail until *r* installs. Sending all keys together and switching at once (§1.2 step 3)
  keeps this small.
- **Audio:** Opus frames stand alone. Audio comes back on the first frame after the install, and
  the jitter buffer conceals the gap.
- **Video:** a dropped frame breaks the decoder's reference chain. Video comes back at the next
  keyframe after the install. The decoder's own keyframe request (PLI, forwarded by the SFU)
  gives one eventually. A keyframe the sender forces after acks (§1.2 step 5) gives one sooner.
  A keyframe sent before *r* has installed the key is itself dropped.
- **Several departures close together** (for example, the end of a meeting): each one supersedes
  the rotation in flight, so the drops overlap rather than add up.

### 2.2 Test plan that measures it

**Automated (Linux CI, nightly and on demand; its numbers are stored as artifacts):**

- **Setup:**
  - `livekit-server --dev` in a container, with `room.auto_create: false`, and the
    KyMessages server in test mode.
  - Three to five headless Chromium clients via Playwright, using
    `--use-fake-device-for-media-stream` with a fixed tone and a moving test pattern.
  - SFU calls with E2EE on.
- **Events:**
  1. One member leaves.
  2. One member joins.
  3. Five members leave within 3 s.
  4. A leave during 5% packet loss (`tc netem` on one receiver's namespace).
- **Measured at each receiver, from `getStats()` sampled every 50 ms:**
  - From `inbound-rtp` audio: `concealedSamples`, `concealmentEvents` and `packetsLost`.
  - From `inbound-rtp` video: `framesDecoded`, `freezeCount`, `totalFreezesDuration`,
    `keyFramesDecoded`, `pliCount` and `framesDropped`.
  - From LiveKit: each `EncryptionError` / decryption-failure event, with its timestamp.
  - The time of the client's own `setPeerKey` (install), and the sender's switch time, logged
    with a shared clock (one host).
- **Results:**
  - **Audio gap:** from the last audio frame decoded under the old key to the first decoded
    under the new key.
  - **Video gap:** the freeze around the rotation, from the last frame decoded before it to
    the first frame decoded after the next keyframe.
  - **Keyframe recovery:** from the install to `keyFramesDecoded` going up.
  - **Failed frames:** how many frames failed authentication per rotation.
- **Assertions:**
  - The security checks are exact: §5.1 items 1–3 hold in this run too.
  - The timing checks are loose regression bounds (audio gap < 2 s, video gap < 5 s). Tighter
    targets come from the staging run.

**Staging (before each platform's PR merges, then on each LiveKit upgrade):**

- **Participants:**
  - Chrome on wired Ethernet (the fast receiver);
  - Safari on macOS;
  - an Android phone on Wi-Fi (livekit-android 2.32 build);
  - a slow receiver: Chrome behind `netem` with 150 ms one-way delay, 30 ms jitter, and 1%,
    then 5%, loss; and an Android emulator with its network shaped to match.
- **Matrix:** each event above, 20 runs each.
  - Run it on SFU and on P2P (two or three participants).
  - Run it with forced keyframes on and off.
  - Run it with immediate switch and with pause-and-sync (§3), behind a development-only
    setting.
- **Android:** the receiver logs `FrameCryptionState` transitions (`ok`, `decryptionFailed`,
  `missingKey`) with timestamps, plus the same `getStats` fields through LiveKit's stats API.
- **Report:** p50 and p95 for the audio gap, the video gap, keyframe recovery and failed frames,
  per receiver class. Also record whether any receiver needed more than one PLI to recover.
- **Proposed acceptance (Q5):**
  - **Audio gap p95:** ≤ 300 ms on a fast receiver, ≤ 800 ms on a slow one.
  - **Video gap p95:** ≤ 1 s on a fast receiver, ≤ 2.5 s on a slow one.

  If immediate switch misses these, the measured numbers decide between the options in §3.

### 2.3 Forcing a keyframe

- **Web P2P with `RTCRtpScriptTransform`:** `RTCRtpScriptTransformer.generateKeyFrame()`.
- **livekit-client SFU:** no public call. Rely on the receivers' PLI.
- **Android:** no public sender call in livekit-android. Rely on PLI.

If the staging numbers show PLI recovery is too slow, the implementation PR may add a platform
call where one exists. It may not reach into LiveKit internals to do so.

## 3. Pause and sync, compared with an immediate switch

**Pause and sync:**

1. On rotation, the sender pauses: junk key in its slot, or the track muted, or a blank track.
   Either way, nothing readable is sent.
2. It sends the new key and waits until every remaining member device acks, or until a timeout
   *T*.
3. It switches, resumes, and forces a keyframe.

**Immediate switch** (§1.2): switch as soon as the keys are sent, and force a keyframe on acks.
On a leave, this is today's behaviour (§0.1): pause until delivery, not until acks.

| | Immediate switch (+ keyframe on ack) | Pause and sync |
|---|---|---|
| Audio gap at receiver *r* | *r*'s own delivery and install time | The slowest receiver's install time, plus its ack, capped at *T*, for **every** receiver |
| Video gap | Install, then the next keyframe (forced on the first ack, or PLI) | The same end point. The first frame after resume is a keyframe everyone acked can decode |
| Join rotations | Small gap (§2.1) | Adds a pause the old scheme never had: the old key was still allowed, so pausing gains nothing, and in one slot there is no make-before-break (§1.3) |
| Frames failing authentication | Some, during each receiver's gap | Almost none (nothing readable is sent while paused) |
| Acks | Optional: they only trigger keyframes and telemetry | Required. The sender must track the roster against acks per generation, restart the wait on every roster change, and handle devices that never answer |
| Ack never comes | No effect on others: that receiver catches up when its key arrives | Everyone waits until *T*. Then the receiver that has not acked can't decrypt until its key lands. That is fail-closed and acceptable, but it costs every other receiver *T* |
| Security | The same in both: no frame is sent under a key a departed peer holds once the departure is applied (§1.5 rule 2). Neither design trusts acks with a key decision. A forged ack under pause and sync only ends the wait early; a held-back ack (the server can delay signals) stretches it to *T*. Neither leaks a key | (same) |

With one slot, pausing can only make each receiver's gap longer: every receiver waits for the
slowest one. Its one benefit, a clean keyframe at resume, is also available to the immediate
switch by forcing a keyframe on the first ack.

**Recommendation: immediate switch, with these additions:**

- suspend at once on a departure (already the rule);
- seal to all devices, then send to all, then switch in the same tick;
- send acks, and force at most two keyframes per rotation from them.

Pause and sync stays a development-only setting for the §2.2 comparison. If the staging numbers
show that immediate switch misses Q5's video target and pause and sync meets it, switch to a
hybrid for **departures only**: pause, wait for acks up to *T* = 500 ms, switch, keyframe. Join
rotations stay immediate.

## 4. The risk of not rotating when someone leaves

The owner's question: "If it is a meeting and everyone in the meeting is in the same org, is
there harm from not rotating keys?"

### 4.1 What a departed participant still holds

A participant who leaves (*D*) holds every remaining sender's current call key: the raw 32
bytes, until its client wipes them. Without rotation, *D* can:

- **Read** every frame those senders send for the rest of the call, if *D* can get the frames.
- **Forge** frames that receivers take as a sender's, if something will deliver them as that
  sender's track. AES-GCM under a shared per-sender key authenticates "someone holding the
  key", not the sender.

The key alone gives nothing. *D* also needs the encrypted media.

### 4.2 How *D* could get the encrypted media

- **SFU calls, with an honest server.**
  - On leave or removal, the server disconnects *D* from LiveKit (`RemoveParticipant`,
    `internal/chat/calls.go` `leaveSingle` / `evictSingleParticipant`).
  - **`RemoveParticipant` does not revoke the join token.** Tokens are stateless HS256 JWTs
    (`internal/rtc/livekit.go` `JoinToken`, `DefaultTokenTTL` 15 min), scoped to the LiveKit
    room and *D*'s peer ID, with `canSubscribe` true.
  - The LiveKit room lives on while the call does. The server retires it (new epoch,
    `DeleteRoom`) only when the last guest leaves (`revokeRoomGuestsSingle`), not when a member
    leaves.
  - So a modified client that kept its token can reconnect to the same room under the same
    identity until the token expires, and receive every published track. It would not be on
    the KyMessages call roster.
  - LiveKit can also hand a connected client refreshed tokens. The implementation PR must check
    whether that extends the window, and pin the answer in a test.
  - With rotation, what *D* gets this way can't be decrypted. Without rotation, it can.
- **SFU calls, with a malicious or compromised SFU or server operator.** The SFU can forward any
  track to anyone at any time, whatever tokens say. Frame encryption exists because the SFU is
  not trusted. Without rotation, the confidentiality of the rest of the call rests on the SFU
  never passing it to anyone who once held a key. With rotation, it doesn't.
- **P2P calls.**
  - *D*'s links are closed, and each remaining link's SRTP is keyed by its own DTLS handshake.
    A TURN relay sees only that SRTP.
  - So *D* gets frames only if the signalling server also stood in the middle of a remaining
    link's DTLS (the fingerprints pass through it) and forwarded the frames to *D*. Frame
    encryption exists for that case too.
- **What the server can already do (§7 accepted residual risk):**
  - The server decides the roster. It can delay a rotation by hiding a departure, or show
    someone to one participant only.
  - But keys go only to members on the roster each client sees, so with rotation, continued
    access needs *D* to appear as present.
  - **Without rotation, *D* reads on while shown as gone.** Rotation turns covert listening
    into visible presence.

### 4.3 By case

- **Same-org member, voluntary leave:**
  - If *D* is still a member of the room, *D* could rejoin and be shown, and get fresh keys
    legitimately. So the extra exposure from not rotating is mostly that *D* listens
    **without being shown**.
  - The routes are: a kept token for up to about 15 minutes (on SFU), or the server or operator
    forwarding media.
  - Harm: small for a trusted colleague, but real for a meeting whose later part should not
    reach them (for example, the last item of a meeting where people leave first so it can be
    discussed).
  - The client also **cannot verify "voluntary"**. Only the server says why someone left. If
    rotation depended on the reason, a server that labels a removal as a voluntary leave could
    turn rotation off.
  - The org, on the other hand, is in the signed statements (`(alg, tenant, user, …)`).
- **Same-org member, removed or kicked:** *D* is no longer entitled to the media. Without
  rotation, *D* reads the rest of the call by either route. Rotation is required.
- **Cross-org member:**
  - Cross-org calls are 1:1 at launch, so a leave ends the call.
  - In later group calls, the other org's people are trusted less, and their consent can be
    withdrawn (Block, Leave, policy off). Rotation is required.
- **Guest:**
  - Today a guest has no call key. A call with a guest is not frame-encrypted, and the server
    retires the LiveKit room when the last guest leaves.
  - Once guest keys exist (X-Wing, §7 "Guests"), the server mints the guest's link, so the guest
    is the least trusted participant. Rotation is required.
- **A departed device compromised:**
  - Call keys are held only in memory and are never stored.
  - At leave, the client overwrites its LiveKit and transform slots with junk (`close`,
    `dispose`) and drops its maps. The raw bytes may remain in memory until the runtime frees
    them.
  - A device compromised after the leave without rotation yields the current keys, still
    useful for the rest of the call to anyone who also has the media. With rotation, it yields
    keys no frame uses any more.
  - A device compromised during the call yields everything it held, rotation or not.

### 4.4 Policy options and residual risk

| Policy | Residual risk |
|---|---|
| **A. Rotate on every departure** (today's rule; recommended) | A drop on every leave (§2). The server can still delay a rotation by hiding a departure, which keeps *D* visible (§7 accepted risk). |
| **B. Rotate on removal, cross-org and guest departures only. Skip a same-org voluntary leave** | *D* can covertly read the rest of the call, given SFU access (a kept token for about 15 min, or the operator). The server picks the reason, so it can make any departure skip rotation. That turns the §7 accepted risk ("delay a rotation") into "cancel a rotation without showing *D*". |
| **C. As B, but a skipped rotation is made up within a short time *X*, or at the next roster change, whichever comes first** | As B, but bounded to *X*. It still relies on the server's reason. Coalescing several leaves saves little: under A, close-together rotations already overlap (§2.1). |
| **D. Also rotate on a schedule (every *N* minutes)** | It bounds a one-time key leak (a memory read) to *N*. It doesn't help when a remaining participant is compromised, because they get every new key anyway. It costs one drop every *N* minutes for everyone. |

**Recommendation: A, with no schedule (not D).** The drop is brief and will be measured (§2).
B and C save one brief drop per leave. In exchange they let the server decide, invisibly,
whether a departed participant keeps reading. That is what frame encryption is meant to prevent.

Separately from rotation, and cheap, reduce *D*'s SFU window when the server is honest:

- **Removal:** on a removal (not a voluntary leave), retire the LiveKit room as is done for the
  last guest. Everyone reconnects once, but removals are rare.
- **Detection:** a client that sees a LiveKit participant whose identity is not on the call
  roster logs it, and shows it on the call screen.

See Q4.

## 5. Security and test requirements for the implementation PRs

There is one PR each for web (desktop reuses it) and Android, plus an optional server PR (Q4).
Each test below must fail when its guard is reverted, and the PR states that proof.

### 5.1 Security tests (all platforms that apply)

1. **Never sends on a departed member's key.**
   - Setup: a `CallKeys` unit test with a recording sink, over three, then five, peers, with a
     departure applied at every point of a rotation in flight: before the seal, between seals,
     after the send, before the switch, and during an async import.
   - Assertion: every frame encrypted after the departure is applied uses either the junk key
     or a key whose generation was minted after it and was sealed only to members of the updated
     roster.
   - Coverage: web `FrameCipher` (P2P) and `SfuKeys` with a fake worker; Android `CallKeys` with
     `RawCallKeyProvider` on a fake native provider.
2. **Same slot, end to end, against real LiveKit cryptors.**
   - **Web:** a Playwright test with Chromium, livekit-client and `livekit-server --dev`.
   - **Android:** an instrumented test that extends `FrameCryptorDeviceInteropTest`, on 2.32.
   - **Steps:** publish, rotate once on a join and once on a departure, and capture the
     encrypted frames at a test receiver.
   - **Assertion:** after the departure's junk write, a receiver holding only the old key
     decrypts **zero** frames, and one holding only the new key decrypts every frame after the
     switch.
   - **Why:** this proves that `setKey` on the same index takes effect for existing sender
     cryptors in LiveKit's own code. That is the property the owner's decision relies on.
3. **No private API.**
   - A CI check on Android fails on reflection into `io.livekit` classes
     (`getDeclaredField`, `setAccessible`), and on any call to `FrameCryptor.setKeyIndex` for an
     SFU sender.
   - `RawCallKeyProvider.setSendKey` throws for a slot other than the sender's first, and a test
     pins that.
4. **Never plaintext.**
   - Setup: frames captured during the junk window, before the first key, and during a
     reconnect.
   - Assertion: all of them carry the frame trailer, and none decodes as clear Opus or VP8.
   - Android keeps `discardFrameWhenCryptorNotReady = true`, and a test fails if it changes.
5. **No old key written back.**
   - A key import that started before a suspend, or before a later install, is never written
     (the web tests exist; Android needs equivalents).
   - An older generation is never installed after a newer one.
   - A reconnect does not replay an old send key.
6. **Mixed versions.**
   - Pin today's `CallKeys` and `FrameCipher` as fixtures.
   - Test interop both ways: a new sender (+16) with an old receiver, and an old sender (+1)
     with a new receiver, on P2P and SFU.
   - Extend `call-frame-vectors.json` with a same-slot rotation vector.
7. **Acks are harmless.**
   - Forged, duplicate, stale and out-of-order acks never cause a mint, a send, a switch or a
     key resend.
   - They cause at most two keyframe requests per rotation.
   - Old clients ignore `t:"ack"` (a parser fixture on each platform).
8. **Overwrite failure stops media.** A provider that throws or is disposed during `setSendKey`
   or `suspendSend` ends with the tracks unpublished and the call left with an error.
9. **Server (only if Q4 is accepted):**
   - Removal retires the LiveKit room and advances the epoch.
   - Against a fake SFU with `auto_create: false`, a departed member's kept join token is
     refused by the retired room (the cross-org spec's §12 5b harness).
   - A voluntary leave does not retire the room.

### 5.2 Drop tests

1. The automated run in §2.2 is part of the web PR. The Android PR adds an emulator run
   against the same `livekit-server --dev` setup.
2. Each PR attaches its staging results (§2.2): p50 and p95 for the audio gap, the video gap,
   keyframe recovery and failed frames, per receiver class, plus immediate switch against
   pause and sync. The PR does not merge if it misses the accepted targets (Q5) without an
   owner exception.
3. A regression bound in CI (audio < 2 s, video < 5 s) fails the build if rotation breaks
   recovery entirely. An example is a receiver that never recovers video because no keyframe
   ever follows the install.

### 5.3 Spec text to update when built

In `2026-11-22-e2ee-design.md` §7, the following must change when this is built:

- "receivers keep each sender's last four keys": true only for old senders;
- "rotation is a new key": now a new key in the same slot, generation + 16;
- the livekit-android version.

## 6. Open questions for the owner

1. **Rotate when a same-org member leaves voluntarily?** **Recommended: yes, always rotate on
   any departure (policy A).** Skipping it lets the server decide, invisibly, whether a
   departed colleague keeps reading. That is what frame encryption guards against. The cost is
   a brief drop, which §2 measures.
2. **Immediate switch, or pause and sync?** **Recommended: immediate switch, with keyframes
   forced from acks.** Use pause and sync, for departures only with *T* = 500 ms, only if
   staging shows the immediate switch misses the video target and pause and sync meets it.
3. **Rotate on a schedule?** **Recommended: no.** Rotation already happens at every join and
   leave. A schedule only bounds a one-time key leak, and costs everyone a drop every period.
4. **Server-side reduction of a departed member's SFU window?** **Recommended:**
   - Yes for removals: retire the LiveKit room and advance the epoch, as for the last guest.
   - Yes: clients log and show a LiveKit participant who is not on the roster.
   - No for voluntary leaves: a reconnect for everyone on every leave costs more than the
     rotation already gives.
5. **Acceptance targets for the drop?** **Recommended:** an audio gap p95 of at most 300 ms on
   a fast receiver and 800 ms on a slow one, and a video gap p95 of at most 1 s fast and 2.5 s
   slow, measured as in §2.2.
6. **Keep rotating when someone joins?** **Recommended: yes.** Without it, a newcomer who gets
   the encrypted media from earlier in the call (through the SFU) can read it. A join's drop is
   the smallest case (§2.1).
7. **If livekit/client-sdk-android#1106 adds a public way to move a sender's key index, go back
   to new-slot rotation?** **Recommended: no.** Same-slot is one rule on every platform, and it
   depends on no SDK internals. Revisit only if staging shows make-before-break on joins (two
   slots and acks) is worth its complexity.
