# Call key rotation v2: same-slot overwrite (amends E2EE §7)

Date: 2026-12-19, revision 2. Status: **design for review and owner decisions; nothing here is
built.** Implementation starts only after the owner answers §6. It amends the calls section of
`2026-11-22-e2ee-design.md` (§7, E6) and applies to the calls in
`2026-12-10-cross-org-calls-design.md` (§5 "Calls"). Every other §7 rule is unchanged.

**Baseline.** Every file reference below was read at these revisions:

| Component | Revision |
|---|---|
| KyMessages-Native (server and web) | `origin/main` `47a4f16`; web `package.json` 0.4.3 |
| livekit-client (web SFU) | 2.25.0 (`web/package-lock.json`), tag `v2.25.0` |
| livekit-server (CI and the documented deployment) | v1.13.11 (`.github/workflows/ci.yml:441`) |
| KyMessages-for-Android | `main` `9f0b3e3`; `versionName` 0.1.0; livekit-android 2.31.0 (`gradle/libs.versions.toml:20`) |
| livekit-android target | v2.32.0, which uses webrtc-sdk `150.7871.10` (branch `m150_release`) |

Neither KyMessages repository has a release tag or a GitHub release yet (checked 18 Dec 2026),
so the "released" versions in §5.4 are these commits. If a release tag exists when an
implementation PR is opened, that PR pins the tag instead and says which one.

## 0. Why this changes, and the owner's decision

- **Today, rotation moves to a new slot.** Each participant's key goes in key-ring slot
  `generation % 16`. A rotation mints generation + 1, so the sender's frame cryptors must move to
  the next slot (`web/src/rtc/callE2EE.ts:361-371` `rotate`, `web/src/rtc/sfuE2EE.ts:46-52`
  `SfuKeys.install`; Android `CallKeys.kt:434-441` `mintRotationLocked`,
  `RawCallKeyProvider.kt:59-69` `setSendKey`).
- **livekit-android 2.32 removes the way Android does that.** On an SFU call, LiveKit's
  `E2EEManager` owns the sender `FrameCryptor`s and sets their key index only when a track is
  published. Android moves them with `RawCallKeyProvider.syncRoomLocalSendKeyIndex`
  (`RawCallKeyProvider.kt:165-202`), which reads the private `frameCryptors` field and otherwise
  falls back to `E2EEManager.addPublishedTrack`. 2.32 makes `addPublishedTrack` internal. That
  leaves only the private field. A review of KyMessages-for-Android #27 found that this path can
  leave a sender on its previous key without any error. There is no public replacement; the
  upstream request is livekit/client-sdk-android#1106. P2P calls are not affected: Android owns
  those cryptors, and `FrameCryptor.setKeyIndex` is public.
- **Owner decision (19 Dec 2026):** take livekit-android 2.32 for its post-quantum DTLS
  (X25519MLKEM768 by default), which matters more than brief media blips. Rotation becomes
  **overwrite the key in the sender's current slot** through the public
  `FrameCryptorKeyProvider.setKey(participant, sameIndex, newKey)`. A `FrameCryptor` looks up its
  participant's key for its index on every frame (§1.3), so existing cryptors pick up the new key
  with no private API.

### 0.1 What clients do today

This is `web/src/rtc/callE2EE.ts` `CallKeys`. Android's `CallKeys.kt` follows it, with the
differences noted.

- **A fresh key per call.** `start()` calls `rotate(false)`, which mints generation 1 from
  `crypto.getRandomValues` (`callE2EE.ts:249-251`, `361-363`). No key carries over between calls.
- **Rotation on every roster change.** `setMembers` calls `rotate` whenever a member peer joins
  **or** leaves (`callE2EE.ts:254-289`). A join rotation means a newcomer never gets a key that
  encrypted media from before it joined. A leave rotation means a departed peer's key stops being
  used.
- **On a leave, sending pauses until delivery.** `rotate(true)` calls `frames.suspendSend()`
  before its first await (`callE2EE.ts:368`). It then awaits `deliver` to every known device,
  which seals and then signals, per peer, in parallel (`callE2EE.ts:369`, `374-392`). Only then
  does it call `setSendKey` with the new generation (`callE2EE.ts:370`). It does **not** wait for
  receivers to acknowledge or install the key.
- **Each key is signalled as soon as its own seal finishes** (`callE2EE.ts:381-382`), not
  together. A seal that throws is retried after `RETRY_MS` = 1 s, up to three tries
  (`callE2EE.ts:220`, `383-391`). `rotate` awaits the retries too, so one failing seal holds the
  switch, and on a leave keeps the sender dark for every receiver, for up to about 2 s plus the
  seal times. A device not on its user's signed list gets no key and no error on web
  (`seal` returns `undefined`, `callE2EE.ts:381-382`). On Android a `null` seal is treated as an
  error, retried, and then reported through `onError` (`CallKeys.kt:482-498`).
- **Receivers drop every remaining sender's keys on a departure** (`callE2EE.ts:264-267`), and
  install a sender's new key only once its `gone` lists name every departed peer
  (`callE2EE.ts:348-359`).
- **On a join there is no pause.** The sender keeps sending under the old key while it delivers,
  then switches.
- **Every rotation moves to a new slot** (`generation % 16`, generation + 1). That is the step §1
  changes.

**Opening and installing a key are asynchronous on web, so the bookkeeping and the slot are not
updated together.**

- `CallCrypto.open` is async (`callE2EE.ts:312`). `check` records the generation in `taken`
  *before* it awaits the install (`callE2EE.ts:357-358`).
- The install goes through `KeyFanout.setPeerKey` (`callE2EE.ts:87-90`) to each sink:
  - `CallFrames.install` derives the AES key on the main thread (`await frameKey`) and only then
    posts it to the frame worker (`callE2EE.ts:130-135`).
  - `SfuKeys.install` imports the key material (`await material`) and then emits it to LiveKit
    (`sfuE2EE.ts:46-52`). LiveKit posts it to its worker. The worker runs messages one at a time
    (`AsyncQueue`, livekit-client `src/e2ee/worker/e2ee.worker.ts:29`, `56-57`), and each
    `setKey` awaits a second derivation (`deriveKeys`) before it writes the slot
    (`ParticipantKeyHandler.ts:170-184`).
- A cut (`suspendSend`, `dropPeer`) bumps the `cuts` counter and posts its message at once
  (`callE2EE.ts:137-140`, `sfuE2EE.ts:58-70`). The counter stops an install that was still
  importing from being posted after the cut. The cut itself takes effect only when the worker
  reaches it, after any messages already queued and, in LiveKit's worker, after its own
  derivation.
- So on web, for a short time, `taken` and `latest` name a generation whose key is not yet in
  the slot, and a cut the page has applied is not yet in effect where frames are encrypted.
  §1.3 defines what that means for sending.
- **Android differs:** opening is async (`Dispatchers.IO`, `CallKeys.kt:325-331`), but the
  install (`checkPeer`, `CallKeys.kt:414-432`) calls the native `setKey` synchronously while
  holding `CallKeys.lock`. The native provider derives and writes the key under its own mutex
  before it returns (`frame_crypto_transformer.h:167-178`, `326-338`). On Android the
  bookkeeping and the slot change together.

So a partial "pause and sync" already exists on leave: pause until the key is sent, not until it
is acknowledged. This amendment keeps that pause. It changes the slot (§1.1), changes how keys
are sent (§1.2), defines the send barrier (§1.3), and adds acknowledgements and resends (§1.4).

## 1. Same-slot overwrite rotation

### 1.1 The rule: generations step by 16

A sender's first key keeps generation 1, as today. **Every later key adds 16 (`KEY_RING`) to the
generation** instead of 1. The slot stays `generation % 16`, so every key the sender ever uses
lands in the same slot (slot 1), and the frame trailer's key index never changes.

This keeps the wire format as it is. `kymessages.call_key.v3`, its fields, the HPKE info (which
binds the generation) and the frame format are unchanged. A receiver, old or new, already sets a
peer's key at `generation % 16` and takes only a newer generation, so it overwrites the same
slot. Web already refuses a generation that is not a safe non-negative integer
(`web/src/crypto/engine.ts:847`). Android parses it as an `Int` and refuses anything outside
`0..Int.MAX_VALUE` (`CryptoEngine.kt:2002-2016`). §1.5 adds a tighter bound for both.

### 1.2 Protocol, step by step

Who mints, and when (unchanged): **every participant mints its own key**, fresh and random for
each call, at join and whenever the member roster it sees changes (anyone joins or leaves). No
one mints a key for anyone else. The join rotation stays: it keeps a newcomer from decrypting
media sent before it joined, even if it later gets that media from the SFU.

Call the moment the client applies a roster update **A**. On a roster change, the sender:

1. **At A, before any await, on a departure only:** cuts its send key (`suspendSend`, as today:
   junk key in the SFU slot, no P2P send key) and drops every remaining peer's receive keys (junk
   over all 16 slots, as today). Where this takes effect, and what can still go out under the old
   key, is §1.3.
2. **At A:** mints the next generation (+16) and a fresh 256-bit key (as today).
3. **Seals in parallel, then sends in one batch.** It starts a seal for every current member
   device. The batch closes when every first attempt has settled (sealed, refused or thrown), or
   `SEAL_DEADLINE` = 1500 ms after A, whichever comes first. When the batch closes it signals
   every key sealed so far in one synchronous loop (`{v:1,t:"key",sealed}` on the `e2ee_key`
   slot, unchanged). A key sealed after the batch closed is signalled as soon as it is ready, if
   its generation is still current. A seal that throws is retried (`RETRY_MS`, three tries, as
   today) and signalled when it lands, but **the switch no longer waits for retries**.
   - Batching does **not** synchronize receivers. Each receiver installs at its own time:
     signalling latency through the server, plus opening, plus the install (§0.1). The batch only
     removes the spread between seal times from each receiver's gap (§2.1).
4. **Switches when the batch closes:** `setSendKey(generation, raw)` writes the new key into the
   same slot. On web it goes through `SfuKeys`/`CallFrames`. On Android it is
   `rtcKeyProvider.setKey(self, slot, raw)`, with no `setKeyIndex` call and no reflection. A newer
   roster change while sealing makes this key stale, and it is not used (as today:
   `generation === this.generation`).
5. **Tracks acknowledgements** and resends or requests keyframes as in §1.4.

The receiver:

1. **On a departure:** drops every remaining sender's keys at once (unchanged).
2. **On a key message:** opens it (`CallCrypto.open`, unchanged checks: this call and room, a
   current verified device of the sender's user). It accepts the key only if its generation is
   newer than the newest it holds for that sender **and inside the window in §1.5**. It installs
   the key only once its `gone` lists name every departed peer, asking for the rest if needed
   (unchanged). The install overwrites the slot at `generation % 16`.
3. **After the install has been handed to every sink** (the `setPeerKey` promise has resolved),
   sends `{v:1,t:"ack",generation}` to that sender on the `e2ee_key` slot, but only if the sender
   said in its hello that it takes acks (§1.4). On web, a resolved `setPeerKey` means the key
   was posted, not yet written (§0.1). The ack therefore says "installed or about to be", and
   nothing depends on it being exact.
4. **Recovers a lost key by itself (new, works with old senders).** If a sender's track is
   receiving packets but no frame from it has opened for `STALL_MS` = 2000 ms, the receiver sends
   that sender its `{v:1,t:"device",device_id}` hello again, at most once every 5 s per sender.
   Every sender, old or new, answers a hello from a member by sealing and sending its current key
   (`callE2EE.ts:299-305`, `CallKeys.kt:293-299`, `315-317`). A duplicate of a key the receiver
   already holds changes nothing (`callE2EE.ts:317-321`).

Join rotations (no departure) skip sender step 1. The old key stays allowed until the switch,
because only current members hold it.

### 1.3 The send barrier

A departed peer *D* was entitled to media until the server removed it. The client learns of the
departure later, at A, and the cut in step 1 takes effect later still. Neither the old design
nor this one can stop every frame under *D*'s key at A, so the old claim that "from this point no
frame is encrypted under a key a departed peer was given" is withdrawn. This section states what
is guaranteed instead.

**Each frame goes through three stages:**

1. **Key lookup:** the cryptor reads the send key for its index.
2. **Encryption** under that key.
3. **Transport:** the encrypted frame is packetized, paced, sent, and may be retransmitted on
   NACK from the RTP packet history. Every copy carries the same ciphertext.

**Barrier point B:** the moment the cut is in effect where key lookup happens.

| Path | Where lookup happens | B | In flight at B |
|---|---|---|---|
| Web P2P, `RTCRtpScriptTransform` | Frame worker, `FrameCipher.transform` reads `this.send` and then awaits `crypto.subtle.encrypt` (`frameCrypto.ts:109-113`) | The worker handles `{op:"suspend"}` (`frameWorker.ts:20-26`), after messages already queued | At most one frame per sender transform: the stream runs one frame at a time (`frameCrypto.ts:123-131`) |
| Web P2P, legacy encoded streams | Same code on the page (`callE2EE.ts:119-122`) | A (the cut is applied synchronously) | At most one frame per sender stream |
| Web SFU, livekit-client 2.25.0 | LiveKit's worker, `encodeFunction` reads `getKeySet()` and `getCurrentKeyIndex()`, then awaits `crypto.subtle.encrypt` (`FrameCryptor.ts:478-575`, lookup at 501 and 515, encrypt at 560) | The worker's queued `setKey` for the junk key finishes its `await deriveKeys` and writes the slot (`ParticipantKeyHandler.ts:170-184`) | At most one frame per sender track |
| Android, SFU and P2P (webrtc-sdk `m150_release`) | Native `FrameCryptorTransformer`. `Transform` posts each sender frame to the cryptor's own thread (`frame_crypto_transformer.cc:478-506`). `encryptFrame` takes the key set under the handler's mutex, then encrypts synchronously (`frame_crypto_transformer.cc:508-648`, lookup at 549-564) | When `rtcKeyProvider.setKey` returns (synchronous, under the provider's mutex, `frame_crypto_transformer.h:326-338`), so B = A | At most one frame per cryptor, already holding the old key set |

**Guarantees:**

1. **Every frame whose key lookup comes after B uses the junk key, or a key minted after A and
   sealed only to members of the updated roster.** Since lookup follows capture and encoding,
   **no media captured after B is ever under the old key**, whenever it is transmitted.
2. **The frames under the old key are exactly the ones whose lookup came before B.** That is the
   frames encrypted before B, plus at most one per sender cryptor that was mid-encryption at B.
3. **The transport may send those frames after B.** The pacer queue drains in tens of
   milliseconds normally, and longer under congestion. NACK retransmissions resend the same
   bytes. Neither adds media captured after B.

**What *D* can still decrypt, measured in media time:** everything captured before B. Beyond what
*D* was entitled to, that is the time from the server's removal to A (signalling to this client,
which the server controls: the §7 accepted risk), plus B − A.

- **B − A is zero on Android and on legacy-streams web.**
- **On web with a worker, B − A is one `postMessage` hop plus whatever is queued ahead of the
  cut, plus one HKDF derivation on SFU.** The proposed bound is **B − A ≤ 50 ms at p99**,
  measured as in §5.2 test 1. A PR that misses it does not merge without an owner exception
  (Q5).

**The client cannot do better without stopping the encoder synchronously, and no platform offers
that.** Muting a track or replacing it is asynchronous too, and a muted frame under the old key
leaks nothing anyway. So the design bounds the exposure instead of claiming none, and §5.2
test 1 checks which key every captured frame used.

### 1.4 Acknowledgements, resends and keyframes

**Capability.** A new client adds `caps:["ack"]` to its hello: `{v:1,t:"device",device_id,caps}`.
Old parsers ignore the extra field (`callE2EE.ts:201`, `CallKeys.kt:134-137`), and old clients
never send it. A sender expects acks only from devices whose latest hello carried `"ack"`. With
old receivers it behaves as today and relies on the receiver's own recovery (§1.2 receiver
step 4).

**The ack.** `{v:1,t:"ack",generation}`. It is not secret, and it is not authenticated beyond
the relay. The server stamps the sender of every call signal from the authenticated socket
(`internal/chat/calls.go:1127-1172`, `fromPeer` at 1143-1157), so a participant cannot ack on
another's behalf. The relaying server can forge, delay or drop acks, as it can any signal. Old
clients ignore an `ack`: web `parseWire` and Android `CallKeyWire.parse` return nothing for an
unknown `t` (`callE2EE.ts:197-206`, `CallKeys.kt:133-153`).

**Sender state, per rotation (generation *g*) and per ack-capable device *d*:**

| State | Entered when | Leaves when |
|---|---|---|
| `SEALING` | Rotation at A | Seal done and signalled → `SENT`; seal refused or failed after three tries → `FAILED` |
| `SENT(n)` | Key signalled; *n* = sends so far (1 to 3) | A valid ack for *g* from *d* → `ACKED`. No ack within `ACK_TIMEOUT · 2^(n−1)`, with `ACK_TIMEOUT` = 1000 ms, and *n* < 3 → re-seal the current key and send again → `SENT(n+1)`. No ack after the third send → `UNACKED` |
| `ACKED`, `UNACKED`, `FAILED` | (final) | A newer rotation or *d* leaving discards every state for *g* |

- **A valid ack** names the current generation and comes from a current member peer with a device
  in `SENT`. Any other ack is ignored: stale or future generation, unknown peer, a device already
  `ACKED`, a peer that never advertised `"ack"`. A late ack after `UNACKED` moves the state to
  `ACKED`, for telemetry only.
- **A resend re-seals** (a new Olm message for the same `CallKey`). It never replays the old
  ciphertext. The receiver treats it as the same key again and changes nothing
  (`callE2EE.ts:317-321`, `CallKeys.kt:343-354`), then acks again.
- **Keyframes:** at most two per rotation, and only where the platform can force one (§2.3).
  - The first comes at the first valid ack, or `KF_DEADLINE` = 1000 ms after the switch if no
    ack has come by then.
  - The second comes when every ack-capable device is `ACKED` or `UNACKED`, if that is more than
    250 ms after the first.
  - With no acks at all, there is exactly one, at the deadline.
- **`UNACKED` and `FAILED` do nothing further** except telemetry (`call_key_unacked`,
  `call_key_seal_failed`). That receiver catches up through its own stall recovery (§1.2
  receiver step 4) or at the next rotation.

**What an ack can and cannot do.** An ack never mints, sends or switches a key, and never changes
which key encrypts a frame. Only the sender's own roster changes do that. It can only:

1. **Stop a resend.** A forged ack can therefore keep a key from being resent. That is no more
   than the server can already do by dropping the key message, and the receiver's stall recovery
   still works.
2. **Trigger a keyframe**, bounded at two per rotation.
3. **End a pause-and-sync wait early, if that option is ever chosen (§3).** Receivers that have
   not installed the key yet then drop frames until they do. That is no more than the server can
   already do by delaying the key.
4. **Feed telemetry.**

A keyed ack (a MAC under the new key) would stop the server from faking an install. It is not
proposed, because it buys nothing the server cannot already do by dropping or delaying signals.

**Lost, delayed and duplicated acks:**

- A lost ack costs at most two extra seals and moves the keyframe to the deadline.
- A delayed ack arriving after a resend is ignored if the device is already `ACKED`.
- A duplicate is ignored.

### 1.5 Generation window

A sealed key with a far-future generation would be accepted, and every later real key, being
older, would then be ignored. That sender's media would stay unreadable for the rest of the call.
Only a current verified device of the sender's own user can seal such a key (§1.2 receiver step
2). A client bug can produce one too.

**New receivers enforce two bounds:**

- **Ceiling:** `generation ≤ GEN_MAX` = 2^20 (1,048,576) for every key. That allows 65,535 rotations
  for a new sender (+16) and about a million for an old one (+1). Both are far beyond any real
  call, and both stay well inside Android's `Int` and web's safe integers.
- **Forward window:** once the receiver holds a key from that sender, it accepts a new one only if
  `newest < generation ≤ newest + GEN_AHEAD`, with `GEN_AHEAD` = 4096. That allows 256 missed
  new-style rotations, or 4096 old-style ones. A receiver misses a sender's generations only when
  rotations supersede each other while sealing, or while its signalling is down. Every roster
  change also reaches the receiver, which asks for and gets the sender's newest key.
- The first key from a sender has no baseline, so only the ceiling applies. A receiver that joins
  late takes the sender's current key, whatever it is.

**When a key exceeds either bound:** the receiver drops the message after opening it. It does
not install it, does not update `latest` or `named`, does not ack and does not ask. It records
`call_key_out_of_window` with the sender and the size of the jump, and keeps its current key.
That sender's real keys keep working.

**Senders:** a new sender never mints above `GEN_MAX`. One that would has to leave the call and
join again, which starts a fresh key state at generation 1. This cannot happen in practice. It is
tested with a lowered constant.

**Residual risk:**

- An honest sender whose rotations ran more than `GEN_AHEAD` past what this receiver last
  installed stays unreadable to it until the receiver leaves and joins again. That needs a
  signalling outage spanning 256 of that sender's rotations.
- A malicious device of the sender's own user can still push the sender's generation forward by
  up to `GEN_AHEAD` per accepted key.
- Old receivers do not enforce the window until they update.

### 1.6 The 16-slot ring

- **Senders:** a new sender uses one slot for the whole call.
- **Receivers still need the ring:**
  - during rollout, old senders still move to a new slot on each rotation;
  - `keyRingSize` must match on every client. It bounds the key index, and the slot formula
    `generation % 16` depends on it. Changing it would break compatibility with old clients;
  - `dropPeer` still writes junk over all 16 slots.

  It stays 16.
- **Out-of-order frames:** with one slot per sender, a receiver holds one key per new sender. The
  web P2P "last four keys" (`KEPT`, `frameCrypto.ts:15`, `91-97`) no longer helps them. A frame
  encrypted under the old key that arrives after the receiver installed the new key fails
  authentication and is dropped. That is the same handling as any frame that does not open. Under
  the old scheme it would have opened. This only affects frames reordered across the key
  delivery, and §2 measures it.
- **Pre-distribution can't work in one slot.** A receiver holds one key per slot. If it installs
  the new key early, the frames the sender still encrypts under the old key fail. So "send the
  key early, keep using the old one until everyone has acked, then switch" (make-before-break)
  needs two slots. A sender whose index can't move (Android SFU on 2.32) can't do that. §3
  compares the options that remain.

### 1.7 Platforms and mixed versions

| Sender ↓ / receiver → | Old web (`47a4f16`) or Android (`9f0b3e3`, 2.31) | New web, desktop or Android 2.32 |
|---|---|---|
| **Old** (+1 per rotation, moves slot) | Today's behaviour | Works: the receiver installs at `generation % 16`, any slot. The window allows +1 steps |
| **New** (+16, same slot) | Works: the old receiver installs at `generation % 16`, which is the same slot, so it overwrites. It ignores `ack` and `caps` | Works |

§5.4 proves each cell.

- **Web (PWA):**
  - `CallKeys.rotate` steps by 16, batches its sends, and switches without waiting for retries
    (§1.2).
  - It sends and handles `ack` and `caps`, enforces §1.5, and runs stall recovery.
  - `SfuKeys` and `FrameCipher` need no index change. They already key everything by
    `index % KEY_RING`.
  - Web updates on reload, so it goes first.
- **Desktop:** `kymessages-desktop` is an Electron placeholder that will wrap the web client. It
  must run the web `CallKeys` and `SfuKeys` unchanged, not a fork. Any native desktop client
  later follows this section like Android.
- **Android:**
  - Takes livekit-android 2.32 **only together with** the +16 step. A 2.32 build that still moves
    slots must not ship: its SFU senders would stay on their first slot while its key messages
    name another, so no one could read its media.
  - `syncRoomLocalSendKeyIndex` and every reflective access to `E2EEManager` are deleted.
  - `RawCallKeyProvider.setSendKey` refuses (throws, and the call ends) a slot other than the
    sender's first. A later code path that steps by 1 then fails loudly, instead of sending
    frames under an index the receivers don't use.
  - A track republished after a reconnect gets its key index from
    `getLatestKeyIndex(self)` (`RawCallKeyProvider.kt:151-152`). With one slot per sender that
    is always the first slot, so the race between rotation and publishing that the #27 review
    raised (`AndroidCallMediaBackend.kt:360`) can no longer pick a wrong index. §5.2 test 4
    covers it.
  - P2P links use the same rule, so `CallKeys` has one behaviour.
- **No version bump and no flag day.** Old and new clients read each other's keys and frames.
  The §7 rollout rule ("no window that speaks both formats") is not affected, because the format
  does not change. `ack` and `caps` are optional additions that old clients ignore.
- **If #1106 lands upstream:** the design stays as it is. It does not depend on moving a sender's
  index (see Q7).

### 1.8 Fail-closed rules

These hold for every implementation PR. Each needs a test that fails with its guard reverted
(§5).

1. **Never plaintext.** Encryption is on before anything is published. Android keeps
   `discardFrameWhenCryptorNotReady = true` and never calls `FrameCryptor.setEnabled(false)` or
   `E2EEManager.enableE2EE(false)`. Web keeps `sfuGuard.ts`. A sender with no key, or only a
   junk key, emits nothing readable, never clear frames.
2. **The send barrier holds (§1.3).** The cut runs synchronously at A, before any await. Every
   frame whose key lookup comes after B uses the junk key or a key minted after A. Only a key
   minted after A replaces the junk key, and that key went only to members of the updated
   roster.
3. **Nothing writes an old key back.**
   - A key whose import started before a later suspend or install is discarded (the `cuts`
     counter in `SfuKeys`/`CallFrames`; Android `setKey` is synchronous).
   - LiveKit's own key replay stays off on web (`getKeys()` returns `[]`, `sfuE2EE.ts:36-38`).
   - On Android, nothing calls `setKey` for our own identity except `setSendKey`,
     `suspendSend` and `dispose`.
4. **If the overwrite fails, media stops.** If `setKey` on the sender's own slot throws, or the
   provider was disposed, the client unpublishes its tracks and leaves the call with an error. It
   never carries on.
5. **Receivers fail closed (unchanged).** A frame that does not open is dropped
   (`failureTolerance = -1`, no ratchet, no key written off). A key is installed only when its
   `gone` lists name every departed peer, and only inside the §1.5 window.
6. **An ack never moves a key** (§1.4). Only the sender's own roster changes mint, send or switch
   keys.

## 2. The drop

### 2.1 What receivers experience

When a sender switches keys, each receiver can't decrypt that sender's frames until it has
installed the new key. Those frames **fail authentication and are dropped** (with
`failureTolerance -1`, nothing is written off or ratcheted). That is the drop.

For receiver *r* and sender *s*, all times on the sender's clock:

| Symbol | Meaning |
|---|---|
| *S* | When *s* switches |
| *σ_r* | When *s* signals *r*'s key. With batching, *σ_r* = *S* for every key sealed by the batch deadline |
| *d_r* | Signalling latency to *r* through the server |
| *o_r* | *r*'s time to open and install the key (§0.1) |
| *m_r* | Media latency from *s* to *r* |

*r* installs at *I_r* = *σ_r* + *d_r* + *o_r*. A frame sent at time *t* arrives at *t* + *m_r*.
Frames sent between *S* and *I_r* − *m_r* fail, whichever order those two come in.

- **Join:** the drop lasts |*I_r* − *m_r* − *S*|.
  - If *r* installs before the switch reaches it, *s*'s last old-key frames fail.
  - If the switch reaches *r* first, the new-key frames fail until *r* installs.
  - With the batch, the drop is about *d_r* + *o_r* − *m_r*: signalling and media take similar
    paths, so it is mostly *o_r*. Without the batch it also carried the spread of seal times,
    which includes a one-time-key claim over the network for a device with no Olm session.
- **Departure:** the drop starts when *s* writes junk (B, §1.3), or when *r* drops *s*'s keys if
  that comes first. It lasts until *I_r* − *m_r* on *r*'s side. The sender switches when the
  batch closes, at most `SEAL_DEADLINE` after A.
- **Delayed key:** the drop for *r* grows by the delay. Other receivers are not affected.
- **Reordered keys:** a key older than one *r* already holds is ignored (§1.5, and as today). *r*
  stays on the newer key. If the older one was the current key, *r* recovers when its stall
  recovery fetches the current key (§1.2 receiver step 4).
- **Failed key** (seal refused, three failed tries, or a lost signal): *r* drops *s*'s frames until
  its stall recovery fetches the key, at most `STALL_MS` + one hello round trip after frames
  stop opening. Repeated failures are retried every 5 s while the sender's track stays live.
- **Audio:** Opus frames stand alone. Audio comes back on the first frame after the install, and
  the jitter buffer conceals the gap.
- **Video:** a dropped frame breaks the decoder's reference chain. Video comes back at the next
  keyframe after the install. The decoder's own keyframe request (PLI, forwarded by the SFU)
  gives one eventually. A keyframe the sender forces (§1.4, §2.3) gives one sooner. A keyframe
  sent before *r* has installed the key is itself dropped.
- **Several departures close together** (for example, the end of a meeting): each one supersedes
  the rotation in flight, so the drops overlap rather than add up.

### 2.2 Test plan that measures it

**Automated (Linux CI, nightly and on demand; its numbers are stored as artifacts):**

- **Setup:**
  - `livekit-server` v1.13.11 in a container, with `room.auto_create: false`, and the
    KyMessages server in test mode.
  - Three to five headless Chromium clients via Playwright, using
    `--use-fake-device-for-media-stream` with a fixed tone and a moving test pattern.
  - SFU calls with E2EE on.
- **Events:**
  1. One member leaves.
  2. One member joins.
  3. Five members leave within 3 s.
  4. A leave during 5% packet loss (`tc netem` on one receiver's namespace).
  5. A leave while one receiver's key signal is delayed by 2 s (a test hook in the relay).
  6. A leave while one receiver's key signal is dropped (recovery through §1.2 receiver
     step 4).
- **Measured at each receiver, from `getStats()` sampled every 50 ms:**
  - From `inbound-rtp` audio: `concealedSamples`, `concealmentEvents` and `packetsLost`.
  - From `inbound-rtp` video: `framesDecoded`, `freezeCount`, `totalFreezesDuration`,
    `keyFramesDecoded`, `pliCount` and `framesDropped`.
  - From LiveKit: each `EncryptionError` / decryption-failure event, with its timestamp.
  - Each client's A, B (§5.2 test 1's instrumentation), switch time, install time and acks,
    logged with a shared clock (one host).
- **Results:**
  - **Audio gap:** from the last audio frame decoded under the old key to the first decoded
    under the new key.
  - **Video gap:** the freeze around the rotation, from the last frame decoded before it to the
    first frame decoded after the next keyframe.
  - **Keyframe recovery:** from the install to `keyFramesDecoded` going up.
  - **Failed frames:** how many frames failed authentication per rotation.
  - **B − A**, per client.
- **Assertions:**
  - The security checks are exact: §5.1 tests 1–3 and §5.2 test 1 hold in this run too.
  - The timing checks are loose regression bounds (audio gap < 2 s, video gap < 5 s, and
    recovery after a dropped key signal < `STALL_MS` + 3 s). Tighter targets come from the
    staging run.

**Staging (before each platform's PR merges, then on each LiveKit upgrade):**

- **Participants:**
  - Chrome on wired Ethernet (the fast receiver);
  - Safari on macOS;
  - an Android phone on Wi-Fi (livekit-android 2.32 build);
  - a slow receiver: Chrome behind `netem` with 150 ms one-way delay, 30 ms jitter, and 1%,
    then 5%, loss; and an Android emulator with its network shaped to match.
- **Matrix:** events 1–4 above, 20 runs each.
  - Run it on SFU and on P2P (two or three participants).
  - Run it with forced keyframes on and off.
  - Run it with immediate switch and with pause and sync (§3), behind a development-only
    setting.
- **Android:** the receiver logs `FrameCryptionState` transitions (`ok`, `decryptionFailed`,
  `missingKey`) with timestamps, plus the same `getStats` fields through LiveKit's stats API.
- **Report:** p50 and p95 for the audio gap, the video gap, keyframe recovery and failed frames,
  per receiver class and per event, and p99 of B − A per platform. Also record whether any
  receiver needed more than one PLI to recover.
- **Proposed acceptance (Q5):**
  - **Audio gap p95:** ≤ 300 ms on a fast receiver, ≤ 800 ms on a slow one.
  - **Video gap p95:** ≤ 1 s on a fast receiver, ≤ 2.5 s on a slow one.
  - **B − A p99:** ≤ 50 ms on web; 0 on Android (asserted, not measured).

  §3 says how the numbers decide between immediate switch and pause and sync.

### 2.3 Forcing a keyframe

- **Web P2P with `RTCRtpScriptTransform`:** `RTCRtpScriptTransformer.generateKeyFrame()`.
  - The frame worker already forces one on every new send key (`frameWorker.ts:24-25`). That one
    goes out before most receivers have installed the key, so it is usually dropped.
  - P2P receivers already ask for a keyframe at the first frame that opens after a drop, and at
    most once a second while frames do not open (`frameWorker.ts:31-45`).
  - The ack-driven keyframes in §1.4 add a worker message (`{op:"keyframe"}`) on top of these.
- **livekit-client SFU:** no public call. Rely on the receivers' PLI.
- **Android:** no public sender call in livekit-android. Rely on PLI.

So on SFU and Android, acks drive resends and telemetry only. If the staging numbers show PLI
recovery is too slow, the implementation PR may add a platform call where one exists. It may not
reach into LiveKit internals to do so.

## 3. Pause and sync, compared with an immediate switch

**Pause and sync:**

1. On rotation, the sender pauses: junk key in its slot (§1.3), so nothing readable is sent.
2. It sends the new key and waits until every ack-capable member device is `ACKED` (§1.4), or
   until `T` = 500 ms after the batch closes.
3. It switches, resumes, and forces a keyframe where it can.

**Immediate switch** (§1.2): switch when the batch closes, with acks driving resends and
keyframes. On a leave this is today's behaviour (§0.1), minus the wait for retries.

| | Immediate switch | Pause and sync |
|---|---|---|
| Audio gap at receiver *r* | *r*'s own drop (§2.1) | The slowest ack-capable receiver's ack time, capped at *T*, for **every** receiver |
| Video gap | Install, then the next keyframe (forced on the first ack where possible, or PLI) | The same end point. The first frame after resume can be a keyframe that every acked receiver decodes |
| Join rotations | Small gap (§2.1) | Adds a pause the old scheme never had. The old key was still allowed, so pausing gains nothing, and in one slot there is no make-before-break (§1.6) |
| Frames failing authentication | Some, during each receiver's gap | Fewer: nothing readable is sent while paused |
| Acks | Optional: resends, keyframes and telemetry | Required to end the wait before *T* |
| An ack never comes (old receiver, lost or held back) | No effect on others. That receiver recovers by resend or stall recovery | Everyone waits until *T*. The receiver that has not acked drops until its key lands |
| Forged ack | Can stop a resend (§1.4) | Can also end the wait early. Receivers without the key drop until they install it |
| Security | The same in both. §1.3 holds either way. Neither design trusts acks with a key decision, and neither leaks a key | (same) |

With one slot, pausing can only make each receiver's gap longer, because every receiver waits for
the slowest one. Its one benefit, a clean keyframe at resume, is available to the immediate
switch on web P2P too, through the first-ack keyframe.

**Recommendation: immediate switch, with:**

- the cut at A on a departure (already the rule);
- sealing in parallel, sending in one batch and switching when it closes (§1.2);
- acks for resends and at most two keyframes per rotation;
- receiver stall recovery.

Pause and sync stays a development-only setting for the §2.2 comparison.

**When to switch departures to pause and sync.** The decision is measurable. Departures (only)
move to pause and sync, with *T* = 500 ms, if all three of these hold in the staging matrix
(§2.2) for departure events:

1. **Immediate switch misses a target.** For at least one receiver class, its video gap p95 or
   audio gap p95 misses the Q5 target, in two consecutive staging runs.
2. **Pause and sync meets every target.** Its video gap p95 and audio gap p95 meet the Q5 targets
   for every receiver class in the same runs.
3. **The fast receiver doesn't pay too much.** Pause and sync raises the fast receiver's audio
   gap p95 by no more than 200 ms over immediate switch.

Otherwise departures stay on immediate switch. Join rotations stay on immediate switch in either
case. The choice is made per release from these numbers, not adapted at run time.

## 4. The risk of not rotating when someone leaves

The owner's question: "If it is a meeting and everyone in the meeting is in the same org, is
there harm from not rotating keys?"

### 4.1 What a departed participant still holds

A participant who leaves (*D*) holds every remaining sender's current call key: the raw 32 bytes,
until its client wipes them. Without rotation, *D* can:

- **Read** every frame those senders send for the rest of the call, if *D* can get the frames.
- **Forge** frames that receivers take as a sender's, if something will deliver them as that
  sender's track. AES-GCM under a shared per-sender key authenticates "someone holding the key",
  not the sender.

The key alone gives nothing. *D* also needs the encrypted media.

### 4.2 How *D* could get the encrypted media

Two different things limit an SFU participant, and they must not be confused:

- **Stopping new joins:** whether *D* can connect to LiveKit again.
- **Removing someone already connected:** whether a live connection is cut.

The token TTL governs only the first, and only partly.

**What the server does today, single-instance mode.** This is the release target: `multi` is
refused (`docs/PRODUCT.md:21`).

- **Tokens.**
  - A join mints a LiveKit JWT with `DefaultTokenTTL` = 15 min (`internal/rtc/livekit.go:19`,
    `75-98`; issued at `internal/chat/calls.go:423`, and on migration at `calls.go:1439`).
  - It is a stateless HS256 token for the LiveKit room and *D*'s peer ID, with `canSubscribe`
    true.
  - The server keeps no list of issued tokens and cannot revoke one.
- **LiveKit refreshes the token of every connected participant.** livekit-server v1.13.11 sends a
  fresh token every 5 minutes. Each one is valid for 10 minutes, or for what remains of the
  original token if that is longer (`pkg/service/roommanager.go:62-63`, `781`, `1161-1185`).
  - So **a 15-minute token is not a 15-minute access limit.** While *D* is connected, its client
    always holds a token valid for at least 5 more minutes, for as long as the call lasts.
  - When *D* is removed, the refreshes stop. The newest token it holds stays valid for 5 to 10
    minutes after removal, or up to 15 minutes if *D* is removed within 5 minutes of joining.
- **Removing someone connected.**
  - Every departure goes through `leaveSingle` (`calls.go:885-989`). It queues a durable eviction
    (`calls.go:921-942`) and then calls `RemoveParticipant` (`calls.go:991-1002`;
    `livekit.go:122-131`). Failed evictions are retried by the drain (`call_cleanup.go:49-52`).
  - `RemoveParticipant` closes the live connection. It does not revoke any token, and LiveKit
    lets the same identity connect again with any unexpired one.
- **Retiring the room.**
  - Single mode retires the LiveKit room only when it removes guests. It advances the epoch,
    creates a new room and moves the members (`revokeRoomGuestsSingle`, `calls.go:666-780`,
    epoch at 725), and the drain calls `DeleteRoom` (`call_cleanup.go:55-61`;
    `livekit.go:112-118`).
  - A member's departure does not retire the room. The room also outlives a removal: LiveKit
    deletes it only once it is empty (`empty_timeout` 60 s, `departure_timeout` 20 s,
    `livekit.go:101-109`).
- **Deployment requirement.** A retired room stays retired only if LiveKit runs with
  `room.auto_create: false`. The operator guide requires this
  (`docs/Reverse_Proxy_Networking.md:140`). The code cannot enforce it.
- **Multi-instance mode (not released) already retires on every departure.** Removing any seat
  advances the call's epoch and room name and queues a room-level eviction
  (`internal/store/call_routing.go:190-226`). The drain then calls `DeleteRoom`, not
  `RemoveParticipant` (`call_cleanup.go:49-61`).

**So, on SFU calls with an honest server in single mode:** a modified client that kept its newest
token can connect to the same room under the same identity for 5 to 15 minutes after removal,
and receive every published track. It would not be on the KyMessages call roster. With rotation,
what it receives can't be decrypted. Without rotation, it can.

- **SFU calls, with a malicious or compromised SFU or server operator.** The SFU can forward any
  track to anyone at any time, whatever tokens say. Frame encryption exists because the SFU is
  not trusted. Without rotation, the confidentiality of the rest of the call rests on the SFU
  never passing it to anyone who once held a key. With rotation, it doesn't.
- **P2P calls.**
  - *D*'s links are closed, and each remaining link's SRTP is keyed by its own DTLS handshake. A
    TURN relay sees only that SRTP.
  - So *D* gets frames only if the signalling server also stood in the middle of a remaining
    link's DTLS (the fingerprints pass through it) and forwarded the frames to *D*. Frame
    encryption exists for that case too.
- **What the server can already do (§7 accepted residual risk):**
  - The server decides the roster. It can delay a rotation by hiding a departure, or show someone
    to one participant only.
  - But keys go only to members on the roster each client sees, so with rotation, continued
    access needs *D* to appear as present.
  - **Without rotation, *D* reads on while shown as gone.** Rotation turns covert listening into
    visible presence.

**Why a removal-versus-leave label can't decide rotation.**

- **Today no such label reaches the call.**
  - Removing a member from a room (`handleChatRemoveMember`,
    `internal/api/chat_handlers.go:657-670`) calls the same `calls.Leave` as a socket disconnect
    (`calls.go:1105-1124`).
  - A voluntary leave (`handleCallLeave` → `LeaveCall`, `internal/api/call_handlers.go:195-212`)
    goes through the same `leaveSingle`.
  - The `call.state` a client receives lists only the peers still present, with no reason
    (`CallStatePayload` and `CallPeerState`, `internal/chat/protocol.go:101-129`).
- **A label could reach clients in two ways:**
  - a new `reason` field in `call.state`;
  - or the client could match the departure against the room event the server already publishes
    on removal (`room.member` with `action: "removed"`, `chat_handlers.go:690-696`).
- **Neither can be trusted.** Both are written and relayed by the server. Neither is signed by
  the person who removed *D*, and no such signature exists in the protocol. A server that wanted
  *D* to keep listening would label a removal as a leave, or leave out the room event.
- **So rotation never depends on the reason.** Any departure rotates (§4.4). The server may use
  the reason it knows for its own actions, such as retiring the room on removal (Q4), because
  there it acts on its own knowledge.

### 4.3 By case

- **Same-org member, voluntary leave:**
  - If *D* is still a member of the room, *D* could rejoin and be shown, and get fresh keys
    legitimately. So the extra exposure from not rotating is mostly that *D* listens **without
    being shown**.
  - The routes are: a kept token for 5 to 15 minutes after the leave (SFU, single mode, §4.2),
    or the server or operator forwarding media.
  - Harm: small for a trusted colleague, but real for a meeting whose later part should not reach
    them (for example, the last item of a meeting where people leave first so it can be
    discussed).
  - The client **cannot verify "voluntary"** (§4.2). If rotation depended on the reason, a server
    that labels a removal as a voluntary leave could turn rotation off.
  - The org, on the other hand, is in the signed statements (`(alg, tenant, user, …)`).
- **Same-org member, removed or kicked:** *D* is no longer entitled to the media. Without
  rotation, *D* reads the rest of the call by either route. Rotation is required.
- **Cross-org member:**
  - Cross-org calls are 1:1 at launch, so a leave ends the call.
  - In later group calls, the other org's people are trusted less, and their consent can be
    withdrawn (Block, Leave, policy off). Rotation is required.
- **Guest:**
  - Today a guest has no call key. A call with a guest is not frame-encrypted, and the server
    retires the LiveKit room when it removes guests (§4.2).
  - Once guest keys exist (X-Wing, §7 "Guests"), the server mints the guest's link, so the guest
    is the least trusted participant. Rotation is required.
- **A departed device compromised:**
  - Call keys are held only in memory and are never stored.
  - At leave, the client overwrites its LiveKit and transform slots with junk (`close`,
    `dispose`) and drops its maps. The raw bytes may remain in memory until the runtime frees
    them.
  - A device compromised after the leave without rotation yields the current keys, still useful
    for the rest of the call to anyone who also has the media. With rotation, it yields keys no
    frame after B uses (§1.3).
  - A device compromised during the call yields everything it held, rotation or not.

### 4.4 Policy options and residual risk

| Policy | Residual risk |
|---|---|
| **A. Rotate on every departure** (today's rule; recommended) | A drop on every leave (§2). The server can still delay a rotation by hiding a departure, which keeps *D* visible (§7 accepted risk). Media captured before B stays readable to *D* (§1.3). |
| **B. Rotate on removal, cross-org and guest departures only. Skip a same-org voluntary leave** | *D* can covertly read the rest of the call, given SFU access (a kept token for 5 to 15 minutes in single mode, or the operator). The server picks the reason, so it can make any departure skip rotation (§4.2). That turns the §7 accepted risk ("delay a rotation") into "cancel a rotation without showing *D*". |
| **C. As B, but a skipped rotation is made up within a short time *X*, or at the next roster change, whichever comes first** | As B, but bounded to *X*. It still relies on the server's reason. Coalescing several leaves saves little: under A, close-together rotations already overlap (§2.1). |
| **D. Also rotate on a schedule (every *N* minutes)** | It bounds a one-time key leak (a memory read) to *N*. It doesn't help when a remaining participant is compromised, because they get every new key anyway. It costs one drop every *N* minutes for everyone. |

**Recommendation: A, with no schedule (not D).** The drop is brief and will be measured (§2). B
and C save one brief drop per leave. In exchange they let the server decide, invisibly, whether a
departed participant keeps reading. That is what frame encryption is meant to prevent.

Separately from rotation, and cheap, shrink *D*'s SFU window when the server is honest:

- **Removal:** on a removal (not a voluntary leave), retire the LiveKit room in single mode, as is
  done when guests are removed. Everyone reconnects once, but removals are rare. Multi mode
  already does this on every departure (§4.2).
- **Detection:** a client that sees a LiveKit participant whose identity is not on the call
  roster logs it, and shows it on the call screen.

See Q4.

## 5. Security and test requirements for the implementation PRs

There is one PR each for web (desktop reuses it) and Android, plus an optional server PR (Q4).
Each test below must fail when its guard is reverted, and the PR states that proof.

### 5.1 Security tests (all platforms that apply)

1. **Key attribution at the barrier.**
   - Setup: a `CallKeys` unit test with a recording sink, over three, then five, peers, with a
     departure applied at every point of a rotation in flight: before the seal, between seals,
     after the batch closes, before the switch, and during an async import.
   - Every encrypted frame the test captures is tried against every key the test knows (each
     generation's key and the junk key), and labelled with the one that opens it.
   - Assertions:
     - every frame whose key lookup came after B (§1.3) opens only under the junk key or a key
       minted after A and sealed only to members of the updated roster;
     - the frames that open under the old key are exactly those whose lookup came before B, and
       at most one per sender cryptor was mid-encryption at B.
   - Coverage: web `FrameCipher` (P2P, worker and legacy streams) and `SfuKeys` with LiveKit's
     worker; Android `CallKeys` with `RawCallKeyProvider` on a fake native provider, and on the
     real one in §5.1 test 2.
2. **Same slot, end to end, against real LiveKit cryptors.**
   - **Web:** a Playwright test with Chromium, livekit-client 2.25.0 and `livekit-server`
     v1.13.11.
   - **Android:** an instrumented test that extends `FrameCryptorDeviceInteropTest`, on 2.32.
   - **Steps:** publish, rotate once on a join and once on a departure, and capture the
     encrypted frames at a test receiver.
   - **Assertion:** after B, a receiver holding only the old key decrypts **zero** newly encrypted
     frames (a NACK retransmission of a frame encrypted before B is recognised by its original RTP
     sequence number and excluded). One holding only the new key decrypts every frame after the
     switch. Every frame's trailer carries the sender's first slot.
   - **Why:** this proves that `setKey` on the same index takes effect for existing sender
     cryptors in LiveKit's own code. That is the property the owner's decision relies on.
3. **No private API.**
   - A CI check on Android fails on reflection into `io.livekit` classes (`getDeclaredField`,
     `setAccessible`), and on any call to `FrameCryptor.setKeyIndex` for an SFU sender.
   - `RawCallKeyProvider.setSendKey` throws for a slot other than the sender's first, and a test
     pins that.
4. **Never plaintext.**
   - Setup: frames captured during the junk window, before the first key, and during a
     reconnect.
   - Assertion: all of them carry the frame trailer, and none decodes as clear Opus or VP8.
   - Android keeps `discardFrameWhenCryptorNotReady = true`, and a test fails if it changes.
5. **No old key written back.**
   - A key import that started before a suspend, or before a later install, is never written (the
     web tests exist; Android needs equivalents).
   - An older generation is never installed after a newer one.
   - A reconnect does not replay an old send key.
6. **Generation window (§1.5).**
   - Out-of-window keys are refused, at `newest + GEN_AHEAD + 1` and at `GEN_MAX + 1`, and as a
     first key above `GEN_MAX`.
   - In-window keys are accepted, at exactly `newest + GEN_AHEAD` and at `GEN_MAX`.
   - After a refused far-future key, the sender's next real key (+16, or +1 for an old sender) is
     installed and its frames open.
   - A refused key writes no slot and changes no `latest` or `named`. It sends no ack and no ask,
     and records `call_key_out_of_window`.
   - A sender at `GEN_MAX` (constant lowered in the test) leaves and joins again instead of
     minting above it.
7. **Acks are harmless (§1.4).**
   - Forged, duplicate, stale, future-generation and out-of-order acks, and acks from a peer that
     never advertised `"ack"`, never cause a mint, a switch, or a key sent to anyone not a current
     member.
   - At most they stop a resend for that device, and they cause at most two keyframe requests
     per rotation.
   - Old clients ignore `t:"ack"` and `caps` (a parser fixture on each platform, against the
     pinned revisions).
8. **Overwrite failure stops media.** A provider that throws or is disposed during `setSendKey`
   or `suspendSend` ends with the tracks unpublished and the call left with an error.
9. **Server (only if Q4 is accepted):**
   - A removal retires the LiveKit room and advances the epoch in single mode.
   - Against a fake SFU with `auto_create: false`, a departed member's kept join token, and a
     token from LiveKit's refresh, are both refused by the retired room (the cross-org spec's §12
     5b harness).
   - A voluntary leave does not retire the room.
10. **The token window is pinned.** Against livekit-server v1.13.11, a test records that a removed
    participant's newest refreshed token still connects to an unretired room (documenting §4.2),
    and that it fails once the room is retired. A LiveKit upgrade that changes either result fails
    this test and needs §4.2 updated.

### 5.2 Race tests at the key-exposure boundary

1. **A frame paused between lookup, encryption and transport.**
   - **Web:** a test hook in each worker wraps `crypto.subtle.encrypt` with a gate:
     - for our frame worker, a test build of `frameWorker.ts`;
     - for LiveKit's, a wrapper loaded before `livekit-client/e2ee-worker`, as `sfuGuard.ts` is.
   - It holds one frame after its key lookup, applies the departure (A), waits for B, and then
     releases the frame.
   - **Assertions:**
     - the held frame is under the old key;
     - every frame whose lookup came after B is not;
     - B − A is recorded (the instrumented worker posts the time it applied the cut).
   - **Transport:** the same test holds an encrypted frame in a fake packetizer queue past B.
     It asserts that the bytes sent later are identical to the bytes encrypted before B (no
     re-encryption under either key), and that nothing encrypted after B is under the old key.
   - **Android:** an instrumented test feeds frames into a sender `FrameCryptor` from one thread
     while another calls `suspendSend`. Each output frame is labelled by key as in §5.1 test 1,
     with the time its `Transform` was called. Assertions:
     - no frame whose `Transform` started after `setKey` returned is under the old key;
     - at most one frame per cryptor was under the old key while `setKey` ran.
2. **Rapid roster changes.**
   - Ten changes within 100 ms: leaves, joins, and the same peer leaving and coming back.
   - Assertions:
     - only the newest generation is ever switched to;
     - no key is signalled to a peer that had left when it was minted;
     - every intermediate key that was signalled went only to members of its own roster;
     - the sender ends on the newest key with every receiver installed or recovering.
   - Run it on web and Android, with seals completing in random order.
3. **Missing devices.**
   - A member with no hello yet gets no key until its hello arrives, then gets the current key.
   - A device not on its user's signed list gets no key, causes no error on either platform, and
     is recorded.
   - A one-time-key claim failure is retried three times and then recorded, without holding the
     switch (§1.2 step 3).
   - Each case runs on web and on Android. Today the two differ (§0.1), and the PRs make them
     match.
4. **Reconnect during an overwrite.**
   - **Web SFU:** a LiveKit reconnect, which attaches a fresh `SfuKeys` sink through
     `KeyFanout.attach` (`hybridCall.ts:1291-1311`), placed:
     - between the cut and the switch: the new sink gets no send key, so frames are dropped,
       never readable;
     - between the start of the switch's import and its end: the new key arrives once, and no
       old key is replayed.
   - **Android:** a Room reconnect that republishes tracks during a rotation. The republished
     cryptor uses the first slot, and the key in that slot is the junk key or the newest.
   - **Signalling reconnect during a rotation:**
     - Android re-delivers through `resyncAfterReconnect` (`CallKeys.kt:370-382`);
     - web recovers through stall recovery (§1.2 receiver step 4), or through its rejoin path
       (`hybridCall.ts:216-240`);
     - no receiver stays without the current key for longer than `STALL_MS` + 5 s.

### 5.3 Delivery and acknowledgement tests

1. **Delayed key.** One receiver's key arrives 2 s late. Only that receiver's drop grows. It
   installs and acks on arrival. The sender resends once at `ACK_TIMEOUT`, and the duplicate
   changes nothing.
2. **Reordered keys.** Generations *g* and *g* + 16 (and *g*, *g* + 1 from an old sender) are
   delivered in reverse. The receiver keeps the newer one and ignores the older, and no slot ever
   holds the older key after the newer.
3. **Failed delivery.**
   - A key signal dropped by the relay: ack-capable receivers get it again through resends.
   - An old receiver, or one whose resends are all dropped: it gets the key through stall
     recovery, within `STALL_MS` + one hello round trip.
4. **No ack ever arrives.**
   - The relay drops every ack. The sender:
     - switches when the batch closes, not later;
     - resends exactly twice per device, at 1 s and 3 s after the first send;
     - forces exactly one keyframe, at `KF_DEADLINE`;
     - records `call_key_unacked`.
   - Media keeps flowing to every receiver that installed the key.
5. **Lost, delayed and forged acks.**
   - A lost first ack followed by a real second one leads to `ACKED` after one resend.
   - A delayed ack after `UNACKED` changes telemetry only.
   - A forged ack for a device that has not installed the key stops its resends, and that device
     recovers through stall recovery.
6. **The batch deadline.** One seal hangs. The batch closes at `SEAL_DEADLINE`, the other keys
   are signalled, and the sender switches. The late key is signalled when its seal finishes,
   only if its generation is still current.

### 5.4 Old and new versions: exact interop proofs

Pinned versions:

| Role | Revision |
|---|---|
| Legacy web | KyMessages-Native `47a4f16` (web 0.4.3, livekit-client 2.25.0) |
| Legacy Android | KyMessages-for-Android `9f0b3e3` (0.1.0, livekit-android 2.31.0) |
| New | Each PR's head. Android on livekit-android 2.32.0 |

Either is replaced by a release tag if one exists when the PR is opened (see the baseline).

**Fixtures:**

- **Web:** `CallKeys`, `CallFrames`, `FrameCipher` and `SfuKeys` copied from `47a4f16` into a
  test-only `web/src/rtc/legacy/`. A check fails if their content stops matching the blobs at
  that commit.
- **Android:** `CallKeys.kt` and `RawCallKeyProvider.kt` from `9f0b3e3` in the test source set,
  with the same check. The 2.31 frame path is exercised through a P2P `FrameCryptor` with
  `setKeyIndex`, the slot-moving behaviour of the old build.
- **Shared transcripts:** a new `call-key-rotation-vectors.json` beside `call-frame-vectors.json`.
  Each transcript is a sequence of keys (sender generation, raw key, delivery order) and frames
  (key used, expected result at the receiver). Both platforms replay every transcript, so web and
  Android are held to the same results.

**Cases.** Each runs in both directions and on P2P and SFU, unless stated:

1. **Old sender (+1) → new receiver:** generations 1 to 40. The slot wraps from 15 to 0 twice.
   Every frame under the installed key opens. Frames under the previous key still open where the
   receiver keeps them (P2P `KEPT`).
2. **New sender (+16) → old receiver:** generations 1, 17, …, 1 + 16 × 40, always slot 1.
   - Receivers: the legacy web P2P receiver (`KEPT` 4), the legacy `SfuKeys`, and the legacy
     Android provider.
   - Every frame under the installed key opens, and old-key frames after the install fail, as
     §1.6 says.
3. **Reordered keys:** for each pair above, the last two keys are delivered in reverse. The
   receiver ends on the newer key. For an old sender, frames under the skipped key fail until
   stall recovery, and the transcript lists exactly which.
4. **Frames reordered across a switch:** five old-key frames arrive after the install.
   - New sender: all five fail at every receiver.
   - Old sender to a P2P receiver (legacy or new): all five open (`KEPT`).
   - Old sender to an SFU receiver: all five open (different slot).
5. **Wraparound at the boundary:**
   - an old sender at generation 15 → 16 → 17 (slots 15, 0, 1) to a new receiver that already
     holds a new sender's key in slot 1: the two senders' rings stay separate;
   - a new sender's generation 1 + 16 × k never leaves slot 1 for any k up to `GEN_MAX`.
6. **Mixed call:** legacy web, new web, legacy Android and new Android in one SFU call, then in a
   three-way P2P call. One join and one departure. Every pair, both directions, opens the other's
   frames after its install. The four §5.1 test 1 assertions hold for the new senders.
7. **Window against old senders:** a legacy sender's honest +1 sequence, with up to 4096 skipped
   generations, is always accepted. A new receiver never refuses an honest old sender.
8. **Optional messages:** legacy receivers given `ack` and `caps` (in hellos) behave exactly as
   without them, and a new sender with only legacy receivers never waits on or resends for acks.

### 5.5 Drop tests

1. The automated run in §2.2 is part of the web PR. The Android PR adds an emulator run against
   the same `livekit-server` setup.
2. Each PR attaches its staging results (§2.2): p50 and p95 for the audio gap, the video gap,
   keyframe recovery and failed frames, per receiver class, plus p99 of B − A, and immediate
   switch against pause and sync. The PR does not merge if it misses the accepted targets (Q5)
   without an owner exception.
3. A regression bound in CI (audio < 2 s, video < 5 s, recovery after a dropped key signal
   < `STALL_MS` + 3 s) fails the build if rotation breaks recovery entirely. An example is a
   receiver that never recovers video because no keyframe ever follows the install.

### 5.6 Spec text to update when built

In `2026-11-22-e2ee-design.md` §7, the following must change when this is built:

- "receivers keep each sender's last four keys": true only for old senders;
- "rotation is a new key": now a new key in the same slot, generation + 16, inside the §1.5
  window;
- the departure barrier: state §1.3's guarantee and bound, not "no frame after the departure";
- the `ack` message, `caps` in the hello, and receiver stall recovery;
- the livekit-android version.

## 6. Open questions for the owner

1. **Rotate when a same-org member leaves voluntarily?** **Recommended: yes, always rotate on any
   departure (policy A).** Skipping it lets the server decide, invisibly, whether a departed
   colleague keeps reading. The client cannot verify the reason (§4.2). The cost is a brief drop,
   which §2 measures.
2. **Immediate switch, or pause and sync?** **Recommended: immediate switch, with batched sends,
   ack-driven resends and keyframes, and receiver stall recovery (§1.2, §1.4).** Move departures
   only to pause and sync, with *T* = 500 ms, if and only if the three criteria in §3 hold.
3. **Rotate on a schedule?** **Recommended: no.** Rotation already happens at every join and
   leave. A schedule only bounds a one-time key leak, and costs everyone a drop every period.
4. **Server-side reduction of a departed member's SFU window?** **Recommended:**
   - Yes for removals in single mode: retire the LiveKit room and advance the epoch, as for
     guests. Multi mode already does this on every departure.
   - Yes: clients log and show a LiveKit participant who is not on the roster.
   - No for voluntary leaves in single mode: a reconnect for everyone on every leave costs more
     than the rotation already gives. A kept token then reaches only media it cannot decrypt.
5. **Acceptance targets?** **Recommended:**
   - an audio gap p95 of at most 300 ms on a fast receiver and 800 ms on a slow one;
   - a video gap p95 of at most 1 s fast and 2.5 s slow;
   - a send barrier with B − A p99 of at most 50 ms on web (zero on Android).

   All are measured as in §2.2.
6. **Keep rotating when someone joins?** **Recommended: yes.** Without it, a newcomer who gets the
   encrypted media from earlier in the call (through the SFU) can read it. A join's drop is the
   smallest case (§2.1).
7. **If livekit/client-sdk-android#1106 adds a public way to move a sender's key index, go back to
   new-slot rotation?** **Recommended: no.** Same-slot is one rule on every platform, and it
   depends on no SDK internals. Revisit only if staging shows make-before-break on joins (two
   slots and acks) is worth its complexity.
8. **Generation window values (§1.5)?** **Recommended:** `GEN_MAX` = 2^20 and `GEN_AHEAD` = 4096
   (256 new-style rotations).
   - Larger values weaken the protection against a far-future key.
   - Smaller ones raise the chance that an honest sender lands outside the window after a long
     signalling outage.
