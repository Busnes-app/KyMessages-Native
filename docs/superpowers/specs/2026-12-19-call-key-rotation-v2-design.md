# Call key rotation v2: same-slot overwrite (amends E2EE §7)

Date: 2026-12-19, revision 4. Status: **accepted and built.** On 19 Dec 2026 the owner accepted
every recommended answer in §6. Built in: the web client (`web/src/rtc/callE2EE.ts`,
`callStall.ts`), the server's Q4 part (KyMessages-Native PR #144), and Android
(KyMessages-for-Android, on livekit-android 2.32). §7 of `2026-11-22-e2ee-design.md` now states
the built rules (§5.6). The file references below are the pre-build baseline. It amends the calls section of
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
are sent (§1.2), defines the send barrier (§1.3), adds acknowledgements and resends (§1.4),
bounds generations (§1.5), and states which roster every key follows (§1.9).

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
   - **The switch is a delivery decision, not a roster check.** The new key was sealed for the
     roster this sender has applied. A departure that the server has made but not yet told this
     sender about is not reflected in it, however long the sender waits. `SEAL_DEADLINE` and every
     other client timer only decide when the sender switches. They cannot shorten the server's
     removal-to-notification delay Δ_n. §1.9 bounds that case.
5. **Tracks acknowledgements** and resends or requests keyframes as in §1.4.

The receiver:

1. **On a departure:** drops every remaining sender's keys at once (unchanged).
2. **On a key message:** opens it (`CallCrypto.open`, unchanged checks: this call and room, a
   current verified device of the sender's user). It accepts the key only if it passes §1.5
   (ceiling, step, newer, and within that sender's budget). It installs the key only once its
   `gone` lists name every departed peer, asking for the rest if needed (unchanged). The install
   overwrites the slot at `generation % 16`.
3. **After the install has been handed to every sink** (the `setPeerKey` promise has resolved),
   sends `{v:1,t:"ack",generation,device_id}` to that sender on the `e2ee_key` slot, with its own
   device ID, but only if the sender's current hello carried `"rot2"` (§1.4). On web, a resolved
   `setPeerKey` means the key was posted, not yet written (§0.1). The ack therefore says
   "installed or about to be", and nothing depends on it being exact.
4. **Recovers a lost key by itself (new, works with old senders).**
   - **Stall:** over the last `STALL_MS` = 2000 ms, `getStats()` shows one of the sender's inbound
     tracks receiving packets (`packetsReceived` grows) but decoding nothing (`framesDecoded` for
     video; `totalSamplesReceived − concealedSamples` for audio). It is sampled every `POLL_MS` =
     500 ms. This is the same `inbound-rtp` statistic on every platform and path: a frame that
     does not open never reaches the decoder.
   - **Key mismatch or not:** the stall test alone also matches a decoder failure or audio that is
     all concealment, with every frame opening. So a stall counts as a **key-mismatch stall** only
     if the E2EE layer also reported frames from that sender that failed to open during the same
     window:
     - web P2P: frames the `FrameCipher` drops because they do not open (`onFrame(false)`,
       `frameCrypto.ts:123-131`), counted per sender in the worker;
     - web SFU: LiveKit's encryption-error events for that participant (a frame that fails to
       decrypt or has no key);
     - Android: the sender's receiving `FrameCryptor` reporting `ERROR_DECRYPTION_FAILED` or
       `MISSING_KEY`.

     Any other stall is a **decode stall**: the frames open, but the decoder outputs nothing or
     audio is all concealment. It sends no recovery hello, earns no budget (§1.5) and is recorded
     as `call_media_stalled`. The keyframe that video needs after an install is §1.4's and §2.3's
     job. Nothing below bounds a decode stall.
   - **Recovery hello:** on a key-mismatch stall, the receiver sends that sender its hello again,
     `{v:1,t:"device",device_id,caps,have}` (§1.4, §1.5), at most once every `HELLO_EVERY` = 5 s
     per sender while the stall lasts, within the call-wide limit and backoff of §5.7. Every
     sender, old or new, answers a hello from a member by sealing and sending its current key
     (`callE2EE.ts:299-305`, `CallKeys.kt:293-299`, `315-317`). The answer follows §1.9: only the current generation, only to the current device
     record. A duplicate of a key the receiver already holds changes nothing
     (`callE2EE.ts:316-321`).
   - **Recovery time:** `RECOVERY_MAX` = `STALL_MS` + `POLL_MS` + 2 s = 4.5 s is a **target for a
     key-mismatch stall only**, from the first frame that fails to open to the first that opens
     (measured on audio). It holds only if the relay adds no delay and the sender is still in the
     call and answers hellos. The 2 s covers the hello, a seal (including a one-time-key claim),
     the key's relay, and the open and install. With a relay delay of *d* each way it is
     `RECOVERY_MAX` + 2*d*. It is not a bound on media recovery in general: a decode stall is
     outside it. **If the relay withholds the hello or the key, recovery is unbounded.** The
     server can always deny media (§7 accepted risk). Video also needs a keyframe after the
     install (§2.1). §5.3 test 3 asserts the target.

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
*D* was entitled to, that is Δ_n + (B − A):

- **Δ_n** runs from the server's removal of *D* to A at this sender. The server and the network
  set it, not this client (§1.9 lists what it is made of). The batch deadline (§1.2 step 3) does
  not enter into it.
- With an honest server, no new key reaches *D* after its removal: the relay stops forwarding to
  it at that moment (§1.9). A malicious server can hide the departure for as long as it likes
  (the §7 accepted risk).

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

**Capability.** A new client adds `caps:["rot2"]` to its hello:
`{v:1,t:"device",device_id,caps}`. `rot2` says that this client steps by 16 in one slot (§1.1)
and sends and takes acks. A recovery hello also carries `have` (§1.5). Old parsers read only
`device_id` from a hello (`callE2EE.ts:201`, `CallKeys.kt:134-137`), and old clients never send
these fields. A sender expects acks only from a device whose current hello carried `"rot2"`. With
old receivers it behaves as today and relies on the receiver's own recovery (§1.2 receiver
step 4).

**The ack.** `{v:1,t:"ack",generation,device_id}`, where `device_id` is the acking device's own
ID, as in its hello. It is not secret, and it is not authenticated beyond the relay. Old clients
ignore it: web `parseWire` and Android `CallKeyWire.parse` return nothing for an unknown `t`
(`callE2EE.ts:197-206`, `CallKeys.kt:133-153`).

**Ack identity.** An ack belongs to the pair (peer ID, device ID):

- **Peer ID:** the server stamps `from_peer_id` from the authenticated socket
  (`internal/chat/calls.go:1127-1173`, `fromPeer` at 1143-1149). It finds the peer by user, so a
  participant cannot ack as another user's peer, but any device of the same user can send as that
  user's peer.
- **Device ID:** taken from the ack. The pair must equal the sender's **current device record**
  for that peer: the record set by the peer's latest hello, which is the device the key for the
  generation was sealed to (`devices.get(peer)`, `callE2EE.ts:303`, `379`; `CallKeys.kt:296`,
  `476`).
- **Superseded records:** a hello that names a different device for the same peer ID replaces the
  record. That happens when the same user's other device or a reloaded page joins, because the
  server keeps one peer per user and reuses its peer ID (`calls.go:287-297`). Every ack state for
  the old device is discarded, and acks naming it are ignored from then on. A hello that names the
  same device again (a recovery hello) updates `caps` and `have` and keeps the state.
- **What is not proven:** `device_id` is claimed, not signed. Another device of the same user, or
  the relay, can name the current device. Either can already drop or delay the key itself, which
  is all a false ack can achieve (below).

**Sender state, per rotation (generation *g*) and per device record (peer ID, device ID) of a
`rot2` device:**

| State | Entered when | Leaves when |
|---|---|---|
| `SEALING` | Rotation at A | Seal done and signalled → `SENT`; seal refused or failed after three tries → `FAILED` |
| `SENT(n)` | Key signalled; *n* = sends so far (1 to 3) | A valid ack for *g* from this record → `ACKED`. No ack within `ACK_TIMEOUT · 2^(n−1)`, with `ACK_TIMEOUT` = 1000 ms, and *n* < 3 → re-seal the current key and send again → `SENT(n+1)`. No ack after the third send → `UNACKED` |
| `ACKED`, `UNACKED`, `FAILED` | (final) | A newer rotation, the peer leaving, or its record being superseded discards every state for *g* |

- **A valid ack** names the current generation, comes from a current member peer, names that
  peer's current device record, which advertised `"rot2"`, and finds that record in `SENT`. Any
  other ack is ignored: a stale or future generation, an unknown peer, a superseded or unknown
  device, a record already `ACKED`, a record without `"rot2"`. A late ack after `UNACKED` moves
  the state to `ACKED`, for telemetry only.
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

### 1.5 Generation acceptance

A sealed key with a far-future generation would be accepted, and every later real key, being
older, would then be refused. That sender's media would stay unreadable.

**Who can produce such a key.** A key from peer *P* opens only if a current verified device of
*P*'s user sealed it (`CallCrypto.open(user, …)`, `callE2EE.ts:312`; `CallKeys.kt:325-331`). The
relay finds *P* by user (`calls.go:1143-1149`), so any device of that user can send as *P*. The
source is therefore *P*'s own user: a client bug, or a compromised device of that user. Such a
device can already join as that user and take over *P*'s seat, because the server keeps one peer
per user (`calls.go:287-297`). So these rules contain bugs, bound how far anyone can push a
sender's generation, and always leave a way back. They do not try to stop a sender's own user
from denying that sender's media.

**State at a new receiver, per sender peer ID**, cleared when that peer leaves (`forget`,
`callE2EE.ts:335-342`): `newest`, the newest generation accepted, and `budget`, counted in
rotations.

**A key with generation *g* from *P* is accepted only if all of these hold:**

1. **Ceiling:** *g* ≤ `GEN_MAX` = 2^20.
2. **Step:** if *P*'s current hello carries `"rot2"`, then *g* ≡ 1 (mod 16), the only
   generations a new sender mints. An old sender may use any generation.
3. **Newer, within budget:** `newest` < *g* ≤ `newest` + 16 × `budget`. The first key from *P*
   has no `newest`, so only rules 1 and 2 apply to it.

Accepting *g* spends ⌈(*g* − `newest`) / 16⌉ rotations of budget: one for a new sender's +16, and
one for an old sender's +1.

**Budget: forward jumps are rate-limited.** Budget starts at `BUDGET_START` = 4 when the first
key from *P* is accepted. It grows by:

- **1 for each member who joins or leaves** in a roster update this receiver applies. A sender
  mints one generation per roster update it applies (§1.2), including updates superseded while
  sealing, and every participant applies the same server updates. So an honest sender never needs
  more budget than the receiver has earned, give or take updates still in flight, which
  `BUDGET_START` covers.
- **8 for each recovery hello** this receiver sends to *P* (§1.2 receiver step 4, at most one
  every 5 s, and only during a key-mismatch stall of *P*'s media).

So over a call, *P*'s accepted generation at this receiver can advance by at most
16 × (4 + *J* + 8*H*), where *J* counts the joins and leaves this receiver applied and *H* the
recovery hellos it sent to *P*. Reaching `GEN_MAX` takes about 65,000 rotations of budget: with
no roster changes, over 11 hours of continuous stall.

**A refused key** is dropped after opening. It is not installed. It changes no `newest`, `named`
or budget. It sends no ack and no ask. The receiver records `call_key_refused` with the sender,
the rule that failed and the size of the jump.

**Recovery, by case:**

- **Behind:** an honest key is refused for budget, because this receiver missed more roster
  updates than `BUDGET_START` covers, for example during a signalling outage. *P*'s media
  stalls, and recovery hellos start (§1.2 receiver step 4). Each one earns 8 rotations and is
  answered with *P*'s current key. That key is accepted after at most ⌈(gap − budget) / 8⌉
  hellos, where the gap is counted in rotations.
- **Ahead:** `newest` is above anything *P* will send, because *P*'s user sealed a key *P* does not
  use, or *P* restarted its key state under the same peer ID. *P*'s real keys are refused as
  older, and recovery hellos start. A new receiver's recovery hello carries `have`: its
  `newest` for *P*.
  - A new sender that gets a hello whose `have` is above its own current generation rotates at
    once. It mints a fresh key, with no departure and no cut, at the smallest generation
    ≡ 1 (mod 16) above `have`, but at most 256 (16 rotations) above its own. It does so at most
    once every `JUMP_EVERY` = 15 s, and sends the key to every current member, as in any rotation
    (§1.9). Other receivers take it within their budget, or after at most two recovery hellos
    (16 rotations of budget).
  - **Jump cap:** a sender counts the generations it has added by `have` jumps beyond its own
    +16 step, per call, in the same state as its generation. Once that total reaches
    `JUMP_TOTAL` = 4096 (256 rotations, 16 full jumps), it ignores `have` for the rest of the
    call and records `call_key_jump_capped`. The count resets only with the key state itself, at
    a rejoin, which also restarts the generation at 1. A receiver still ahead then recovers
    through *P*'s own rotations passing `newest`, or a baseline reset (below).
  - The relay can forge `have`, since a hello is not authenticated beyond the relay. So it can
    make *P* rotate at most once every 15 s, by at most 256 generations each time, and by at most
    `JUMP_TOTAL` over the call. Jumps alone therefore never bring *P* near `GEN_MAX`: that still
    takes about 65,000 rotations driven by roster updates (below). That is a denial of service,
    which the relay can already cause by dropping keys.
  - An old sender ignores `have`. A new receiver that is ahead of an old sender recovers when that
    sender's generation passes `newest`, or at a baseline reset.
- **Baseline reset:** a sender's state at a receiver resets only when its peer ID changes. When
  *P* leaves, the receiver's `forget` drops *P*'s state. If *P*'s user joins again after the
  removal, the server gives it a fresh peer ID (`calls.go:295-297`), which starts with no
  baseline. A receiver that leaves and joins again starts with no baseline for every sender.
  **Nothing else resets a baseline, in particular no hello.** So within one peer ID, a key older
  than one already accepted is never taken again, whatever the relay replays.
- **Ceiling at the sender:** a new sender never mints above `GEN_MAX`. One that would leaves the
  call and joins again by itself, which gives it a fresh peer ID and key state, and records
  `call_key_gen_max`. It is tested with a lowered constant. With the jump cap, only roster
  updates can bring a sender there: at least (`GEN_MAX` − `JUMP_TOTAL`) / 16 ≈ 65,280 of them in
  one call.
  - **No in-call reset.** A fresh baseline without leaving would need a fresh peer ID. The server
    issues one only on a join after removal (`calls.go:295-297`), and a media-only reconnect
    keeps the peer ID, so every receiver would refuse the restarted generations as older. Adding
    one needs a server change, and is not proposed for a case only fabricated roster churn can
    reach.

**Residual risk:**

- *P*'s own user (a bug or a compromised device) can make *P*'s media unreadable to a receiver
  until a jump or a reset. It could already do that by taking *P*'s seat.
- With an old sender, a receiver that is ahead stays so until that sender passes `newest` or
  either side rejoins. The same holds for a new sender once its jump cap is spent.
- **Generation ceiling:** a server that fabricates about 65,000 roster updates in one call pushes
  a sender to `GEN_MAX`. That sender then leaves and rejoins, a drop for its media. The server
  can already deny media, and every one of those updates costs it a rotation at every client.
- A device that rejoins the same call starts with no baseline, as today. The relay could hand it
  an older key that was sealed to the same device earlier in the call. Q10 asks whether to keep
  a generation floor across rejoins.
- Old receivers do not enforce any of this until they update.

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
| **Old** (+1 per rotation, moves slot) | Today's behaviour | Works: the receiver installs at `generation % 16`, any slot. §1.5 charges each +1 one rotation of budget, and never applies the step rule (no `"rot2"`) |
| **New** (+16, same slot) | Works: the old receiver installs at `generation % 16`, which is the same slot, so it overwrites. It ignores `ack`, `caps` and `have`, and never sends `have`, so it never triggers a jump | Works |

§5.4 proves each cell.

- **Web (PWA):**
  - `CallKeys.rotate` steps by 16, batches its sends, and switches without waiting for retries
    (§1.2).
  - It sends and handles `ack`, `caps` and `have`, enforces §1.5 and §1.9, and runs stall
    recovery.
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
  - `CallKeys.kt` gets the same §1.4, §1.5 and §1.9 rules as web, from the same transcripts
    (§5.4).
- **No version bump and no flag day.** Old and new clients read each other's keys and frames.
  The §7 rollout rule ("no window that speaks both formats") is not affected, because the format
  does not change. `ack`, `caps` and `have` are optional additions that old clients ignore.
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
   `gone` lists name every departed peer, and only if it passes §1.5.
6. **An ack never moves a key** (§1.4). Only the sender's own roster changes, and the §1.5
   jump, mint, send or switch keys.
7. **Keys follow the roster (§1.9).** Every key a sender seals is its current generation, sealed
   to the current device record of a peer in its applied roster. No request can make it seal an
   older generation.

### 1.9 Which roster a key follows

**What the server already enforces (single mode, the release target):**

- **Removal and relay use one map under one lock.** `leaveSingle` deletes the peer from the call's
  live peer map under `m.mu` (`calls.go:945`). The relay reads the same map under the same lock,
  and forwards a signal only if the sending user's peer and the target peer are both in it
  (`handleSignal`, `calls.go:1137-1154`). From the moment of removal, the relay forwards nothing
  to or from the removed peer: no hello, key, ask or ack. Delivery after that check is
  asynchronous (`calls.go:1173`), so a signal checked just before the removal can arrive just
  after it.
- **A removed peer ID never returns.** A join by a user who is not in the call gets a fresh
  `peer_<UUIDv7>` (`calls.go:295-297`). Only a user still present keeps its peer ID
  (`calls.go:287-294`). So a peer ID names one continuous membership, and a stale signal that
  names a removed peer can never match a later one.
- **No call roster version exists.** `call.state` carries `epoch`, but that counts media changes
  (mode, migration, guest revocation: `calls.go:361`, `725`, `1053`, `1218`, `1310`), not
  membership. The event's `MembershipGen` belongs to the chat room, not the call
  (`calls.go:1358-1385`). The relayed signal carries no version (`CallSignalPayload`,
  `internal/chat/protocol.go:132-139`).

**The client's binding: a sender's generation is its roster epoch.** A sender mints a new
generation at every change to its applied roster (§1.2 step 2). So for generation *g*,
roster(*g*) is the member set the sender applied at the mint, and it stays the same while *g* is
current. Every message that carries a key seals the current *g*, which the HPKE info binds. That
covers the batch send, a resend (§1.4), a jump (§1.5), and the answer to a hello or an ask. The
key goes to a device whose peer is in roster(*g*) and whose record is current:

- `deliver` already checks this (`current()`: the same record and generation, `callE2EE.ts:379`;
  `CallKeys.kt:476`).
- Records exist only for members. A hello from a non-member is parked and never answered
  (`callE2EE.ts:295-297`; `CallKeys.kt:286-290`). A departure deletes the record
  (`callE2EE.ts:335-342`).
- A hello and an ask name no generation. **A request can only ever obtain the sender's current
  key**, so a delayed or replayed request cannot fetch an older one.

**Every ordering of a stale request against a departure:**

| Case | Result |
|---|---|
| Requester *R* left, and the sender has applied it | *R* is not a member. Its hello is parked and never used, because *R*'s peer ID never returns. No reply |
| *R* left, and the server removed it, but the sender has not applied it yet | The sender seals its current *g* to *R*. The relay drops the reply, because *R* is no longer in the map. If the reply was checked before the removal, *R* was still a member then, and *g* is a key *R* was sent anyway as a member of roster(*g*). Its exposure is the Δ_n bound below |
| *R* is a member. Another peer *D* left, and the sender rotated to *g′* | *R* gets *g′*, since *R* is in roster(*g′*) |
| *R*'s user changed devices under the same peer ID | Only the current record gets keys. Acks from the old device are ignored (§1.4) |
| An ask that names departed peers | Answered with the current key only once none of them is a member (unchanged, `callE2EE.ts:307-310`) |

**So no new field and no server change are needed (Q9).** A roster version stamped by the relay
would add nothing that the relay's own gate does not already enforce. The relay is also the only
source of the roster, so a server that lied about one would lie about the other (§7 accepted
risk).

**The bound that remains: Δ_n, from removal to notification.** Between the server's removal of
*D* and the moment a sender applies it (A), the sender keeps encrypting under a key *D* may hold.
No client timer can shorten that: the client learns of the removal only when the server tells it.
With an honest server, the relay gate stops new keys from reaching *D* at its removal, so *D*'s
extra exposure is Δ_n + (B − A) of media (§1.3). In single mode, Δ_n is made of these steps, in
order (`calls.go:945-986`):

1. for the call's starter only, a database update that cancels rings (`calls.go:977-981`);
2. on SFU calls, LiveKit's `RemoveParticipant` (`calls.go:983-985`), under an HTTP timeout of
   10 s (`internal/rtc/livekit.go:56`). It disconnects *D* from the SFU before anyone is told, so
   after it returns, only a kept token reaches the media (§4.2);
3. a membership-generation read, under a 2 s timeout (`calls.go:1358-1372`), then the room
   publish (`calls.go:1374-1385`);
4. delivery over the socket, then the client's handling up to A.

Δ_n is normally a few milliseconds on P2P and one LiveKit round trip on SFU. It reaches about
12 s when LiveKit or the database is slow. This design does not change it, and §2.2 measures it.
Multi-instance mode is not released (`docs/PRODUCT.md:21`). Its relay has the same membership
check (`internal/chat/room_calls.go:670-676`), and its removal path must be checked against this
section before that mode ships.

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
  recovery fetches the current key (§1.2 receiver step 4), within `RECOVERY_MAX`.
- **Failed key** (seal refused, three failed tries, or a lost signal): *r* drops *s*'s frames until
  its stall recovery fetches the key: within `RECOVERY_MAX` = 4.5 s of the first failed frame when
  the relay adds no delay, plus 2*d* with a relay delay *d* each way, and unbounded if the relay
  withholds it (§1.2 receiver step 4). Recovery hellos repeat from every 5 s, with backoff (§5.7).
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
  - The §5.0 events: each client's A and B, the server's removal time R_s, each frame's C(n)
    and key, plus switch time, install time and acks, logged with a shared clock (one host).
- **Results:**
  - **Audio gap:** from the last audio frame decoded under the old key to the first decoded
    under the new key.
  - **Video gap:** the freeze around the rotation, from the last frame decoded before it to the
    first frame decoded after the next keyframe.
  - **Keyframe recovery:** from the install to `keyFramesDecoded` going up.
  - **Failed frames:** how many frames failed authentication per rotation.
  - **B − A**, per client.
  - **Δ_n** = A − R_s, per client (§1.9).
  - **Recovery time:** from the first frame that fails to the first that opens, for events 5
    and 6.
- **Assertions:**
  - The security checks are exact: §5.1 tests 1–3 and §5.2 test 1 hold in this run too.
  - The timing checks are loose regression bounds: audio gap < 2 s, video gap < 5 s, and
    recovery after a dropped key signal (event 6) ≤ `RECOVERY_MAX`. Tighter targets come from the
    staging run. Δ_n is recorded, not asserted: the client cannot change it.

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
  per receiver class and per event, p99 of B − A per platform, and p50 and p99 of Δ_n on P2P
  and on SFU. Also record whether any receiver needed more than one PLI to recover.
- **Proposed acceptance (Q5):**
  - **Audio gap p95:** ≤ 300 ms on a fast receiver, ≤ 800 ms on a slow one.
  - **Video gap p95:** ≤ 1 s on a fast receiver, ≤ 2.5 s on a slow one.
  - **B − A p99:** ≤ 50 ms on web; 0 on Android (asserted, not measured).
  - **Recovery after a lost key, p95:** ≤ `RECOVERY_MAX` = 4.5 s.

  §3 says how the numbers decide between immediate switch and pause and sync.

### 2.3 Forcing a keyframe

- **Web P2P with `RTCRtpScriptTransform`:** `RTCRtpScriptTransformer.generateKeyFrame()`.
  - The frame worker already forces one on every new send key (`frameWorker.ts:24-25`). That one
    goes out before most receivers have installed the key, so it is usually dropped.
  - P2P receivers already ask for a keyframe at the first frame that opens after a drop, and at
    most once a second while frames do not open (`frameWorker.ts:31-45`).
  - The ack-driven keyframes in §1.4 add a worker message (`{op:"keyframe"}`) on top of these.
- **Chromium, both frame paths:** its transformer has no `generateKeyFrame()`. The page asks each
  video sender with `setParameters(p, {encodingOptions: [{keyFrame: true}]})`, once per key: when
  every member in the call has acknowledged it or is given up on, at the latest `KF_DEADLINE`
  after the switch. A browser that does not read the option is not asked again. Without a request
  a receiver on encoded streams asks only after 3 s without a decodable frame.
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
  - **Built since (Q4 accepted):** a removal (a moderator's, or an account revocation) now
    retires the current room of the chat room's active call in single mode through
    `CallManager.Remove`, the same way, whether or not the removed user is still seated, so a
    token kept after leaving the call reaches no live room. A restart ends the calls it left open
    and retires their rooms before serving. A voluntary leave still does not retire. The text above
    describes the baseline; the contract is in `docs/agents/root-contracts.md`.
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

### 5.0 Instrumented events

Every test and run below records the same events, on one clock (one host):

| Event | Meaning | Web | Android |
|---|---|---|---|
| A | The client applies a roster update | `CallKeys.setMembers` entry | `CallKeys.setMembers` entry |
| B | The cut is in effect where key lookup happens (§1.3) | P2P worker: a test build posts the time it applied `{op:"suspend"}`. Legacy streams: B = A. SFU: a wrapper loaded before LiveKit's worker (as `sfuGuard.ts` is) records when the junk key's `crypto.subtle.deriveKey` resolves, before LiveKit writes the slot (`utils.ts:98-112`, `ParticipantKeyHandler.ts:170-184`). The recorded B is never later than the real one, so the test errs toward failing | `rtcKeyProvider.setKey` returns |
| C(n) | Frame *n* is captured | The test source stamps *n* (a canvas or track generator) | The test capturer stamps *n* |
| L(n) | The send key is looked up for frame *n* | P2P: a test-build hook at the `this.send` read (`frameCrypto.ts:110`). SFU: the wrapper's first `crypto.subtle.encrypt` call for the frame, which is exact because LiveKit makes it with no await after the lookup (`FrameCryptor.ts:501-560`) | Not observable without patching webrtc-sdk: the lookup is inside native `encryptFrame` (`frame_crypto_transformer.cc:549-564`) |
| K(n) | The key frame *n* is under | The test receiver tries every key it knows | Same |
| R_s | The server removes the peer | A server test hook at `calls.go:945` | Same |

The receiver recovers *n* from the frame's RTP timestamp, which the encoder derives from the
capture time.

**The cross-platform assertions use C(n), the same event on both platforms.** Lookup follows
capture, so "captured after B" implies "looked up after B". Every platform asserts:

- every frame with C(n) after B has K(n) = the junk key or a key minted after A (§1.3
  guarantee 1);
- per cryptor, K is monotonic: once one frame is under the junk key or a new key, no later frame
  is under the old key.

L(n) adds the in-flight check (§1.3 guarantee 2) where it can be observed: on web, at most one
frame per cryptor has L(n) before B and is encrypted after B. On Android that holds by
construction: one cryptor thread, and one read of the key set per frame under the handler's
mutex (`frame_crypto_transformer.cc:508-648`). The Android tests assert the two C(n) statements
only, and no Android assertion uses a different event.

### 5.1 Security tests (all platforms that apply)

1. **Key attribution at the barrier.**
   - Setup: a `CallKeys` unit test with a recording sink, over three, then five, peers, with a
     departure applied at every point of a rotation in flight: before the seal, between seals,
     after the batch closes, before the switch, and during an async import.
   - Every encrypted frame the test captures is tried against every key the test knows (each
     generation's key and the junk key), and labelled with the one that opens it.
   - Assertions: the §5.0 statements. Here the recording sink is the cryptor, so L(n) is observed
     directly on both platforms, and the test also asserts that the frames under the old key are
     exactly those with L(n) before B, with at most one per sender cryptor mid-encryption at B.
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
6. **Generation acceptance (§1.5).**
   - **Refused:** *g* = `GEN_MAX` + 1, as a first key and later; a `rot2` sender's *g* that is not
     ≡ 1 (mod 16); *g* ≤ `newest`; *g* one rotation beyond `newest` + 16 × `budget`.
   - **Accepted:** *g* exactly at the budget edge, and at `GEN_MAX`.
   - **Budget:** starts at 4; earns 1 per member joining or leaving and 8 per recovery hello;
     spends ⌈(*g* − `newest`) / 16⌉ per accepted key. A scripted poisoner sealing as the sender's
     user never moves `newest` by more than 16 × (4 + *J* + 8*H*) over a call.
   - **Behind:** a receiver that missed 20 of a sender's rotations takes its current key after at
     most ⌈(20 − budget) / 8⌉ recovery hellos, and its frames open.
   - **Ahead:** a receiver holding a key above the sender's generation sends `have`. The sender
     jumps once, by at most 256 generations, and the receiver installs the jump key and its frames
     open. Forged `have` values cause at most one jump per 15 s. An old sender ignores `have`.
   - **Jump cap:** forged `have` values, one every 15 s over a simulated 24 h, add at most
     `JUMP_TOTAL` generations at the sender. After the cap, a hello with `have` mints nothing and
     records `call_key_jump_capped`, and a receiver still ahead opens frames again once the
     sender's rotations pass its `newest`. A rejoin resets the count with the generation.
   - **Reset:** only a new peer ID resets a baseline. After any number of hellos, an older key
     from the same peer ID is still refused.
   - A refused key writes no slot and changes no `newest`, `named` or budget. It sends no ack and
     no ask, and records `call_key_refused`.
   - A sender at `GEN_MAX` (constant lowered in the test) leaves and joins again by itself instead
     of minting above it, records `call_key_gen_max`, and every receiver opens its frames under
     the new peer ID.
7. **Acks are harmless (§1.4).**
   - Forged, duplicate, stale, future-generation and out-of-order acks, acks from a peer whose
     record lacks `"rot2"`, and acks that name a superseded or unknown device never cause a mint,
     a switch, or a key sent to anyone not a current member.
   - After a hello names a new device for the same peer ID, an ack naming the old device is
     ignored, and the old device's states are gone. A hello naming the same device keeps them.
   - At most they stop a resend for that device, and they cause at most two keyframe requests
     per rotation.
   - Old clients ignore `t:"ack"`, `caps` and `have` (a parser fixture on each platform, against the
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

11. **Keys follow the roster (§1.9).**
    - **Server (Go):** after `leaveSingle` removes a peer, `handleSignal` forwards nothing to or
      from it, for every kind and both directions. A user who joins again after removal gets a new
      peer ID, and a user still present keeps it. The `call.state` broadcast comes after the
      removal and after `RemoveParticipant`, in that order (documenting Δ_n, §1.9).
    - **Client (web and Android):** a hello from a removed peer gets no reply, whether it arrives
      before or after the departure is applied. A member's hello delayed past a departure gets
      only the newest generation, sealed to its current record. No hello, ask or ack makes a
      sender seal anything but its current generation.

### 5.2 Race tests at the key-exposure boundary

1. **A frame paused between lookup, encryption and transport.**
   - **Web:** a test hook in each worker wraps `crypto.subtle.encrypt` with a gate:
     - for our frame worker, a test build of `frameWorker.ts`;
     - for LiveKit's, the §5.0 wrapper.
   - It holds one frame after L(n), applies the departure (A), waits for B, and then releases the
     frame.
   - **Assertions (web):** the held frame is under the old key; the §5.0 statements hold; B − A is
     recorded.
   - **Transport (web):** the same test holds an encrypted frame in a fake packetizer queue past
     B. It asserts that the bytes sent later are identical to the bytes encrypted before B (no
     re-encryption under either key), and that nothing captured after B is under the old key.
   - **Android:** an instrumented test captures frames with a test capturer into a sender
     `FrameCryptor` while another thread calls `suspendSend`. It asserts the same §5.0 C(n)
     statements as web, on the same events: no frame with C(n) after B (the return of `setKey`) is
     under the old key, and K is monotonic per cryptor.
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
     - no receiver stays without the current key for longer than `RECOVERY_MAX` after its
       signalling is back.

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
     recovery, within `RECOVERY_MAX` (4.5 s) of its first failed frame with no injected relay
     delay, and within `RECOVERY_MAX` + 2*d* with an injected delay *d* each way.
   - A relay that drops every hello and key: the receiver sends recovery hellos with the §5.7
     backoff, stops after `HELLO_UNANSWERED` unanswered ones, and records `call_key_stalled`. The
     test asserts no recovery bound, as §1.2 states.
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
7. **Budget against old senders:** a legacy sender's honest +1 sequence through 40 roster
   updates, including updates superseded while sealing, is always accepted by a new receiver
   that applied the same updates. A new receiver never refuses an honest old sender.
8. **Optional messages:** legacy receivers given `ack` (with `device_id`), and `caps` and `have`
   in hellos, behave exactly as without them. A legacy sender given `have` does not jump. A new
   sender with only legacy receivers never waits on or resends for acks.

### 5.5 Drop tests

1. The automated run in §2.2 is part of the web PR. The Android PR adds an emulator run against
   the same `livekit-server` setup.
2. Each PR attaches its staging results (§2.2): p50 and p95 for the audio gap, the video gap,
   keyframe recovery and failed frames, per receiver class, plus p99 of B − A, and immediate
   switch against pause and sync. The PR does not merge if it misses the accepted targets (Q5)
   without an owner exception.
3. A regression bound in CI (audio < 2 s, video < 5 s, recovery after a dropped key signal
   ≤ `RECOVERY_MAX`) fails the build if rotation breaks recovery entirely. An example is a
   receiver that never recovers video because no keyframe ever follows the install.

### 5.6 Spec text to update when built

In `2026-11-22-e2ee-design.md` §7, the following must change when this is built:

- "receivers keep each sender's last four keys": true only for old senders;
- "rotation is a new key": now a new key in the same slot, generation + 16, accepted under §1.5;
- the departure barrier: state §1.3's guarantee and its Δ_n + (B − A) bound, not "no frame after
  the departure";
- the `ack` message and its identity, `caps` and `have` in the hello, receiver stall recovery
  for key-mismatch stalls with `RECOVERY_MAX` and the §5.7 limits, the `JUMP_TOTAL` cap, and
  §1.9's roster binding;
- the livekit-android version.

### 5.7 Recovery hello limits

Required in both PRs. The values are proposals that each PR confirms in its tests.

- **Call-wide limit:** at most `HELLO_CALL_MAX` = 4 recovery hellos in any 5 s across all
  senders, so many stalled senders at once cannot flood the relay or the senders' seals.
  Stalled senders share the limit in turn, oldest stall first.
- **Backoff:** per sender, the interval doubles from `HELLO_EVERY` = 5 s after each unanswered
  hello, up to 40 s. A hello is answered when a key from that sender opens, whether §1.5 accepts
  it or refuses it, so the Behind case (§1.5) still earns its budget.
- **Stop:** after `HELLO_UNANSWERED` = 6 unanswered hellos to a sender, the receiver stops and
  records `call_key_stalled`. It starts again, with the interval reset, on the next roster update
  or when that sender's frames open again and later stall.
- **Tests:**
  - **Several stalls at once:** five senders' keys dropped together. The hellos never exceed
    the call-wide limit, every sender gets one within 10 s, and each receiver recovers once its
    keys are delivered.
  - **Decode failure without a key mismatch:** every frame opens but the decoder outputs
    nothing (a corrupted payload under the right key), and separately audio that is all
    concealment. No recovery hello is sent, no budget is earned, and `call_media_stalled` is
    recorded, not `call_key_stalled`.
  - **Backoff and stop:** with every key dropped, hellos go out at 5, 10, 20, 40 and 40 s
    intervals and stop after the sixth. A roster update restarts them.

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
   - a send barrier with B − A p99 of at most 50 ms on web (zero on Android);
   - recovery from a key-mismatch stall (§1.2) within `RECOVERY_MAX` = 4.5 s at p95, with no
     added relay delay. Decode stalls are not targeted.

   All are measured as in §2.2. Δ_n is reported, not targeted: the client cannot change it.
6. **Keep rotating when someone joins?** **Recommended: yes.** Without it, a newcomer who gets the
   encrypted media from earlier in the call (through the SFU) can read it. A join's drop is the
   smallest case (§2.1).
7. **If livekit/client-sdk-android#1106 adds a public way to move a sender's key index, go back to
   new-slot rotation?** **Recommended: no.** Same-slot is one rule on every platform, and it
   depends on no SDK internals. Revisit only if staging shows make-before-break on joins (two
   slots and acks) is worth its complexity.
8. **Generation acceptance values (§1.5)?** **Recommended:** `GEN_MAX` = 2^20,
   `BUDGET_START` = 4, 1 rotation of budget per join or leave, 8 per recovery hello, jumps of at
   most 256 generations, at most once every 15 s, and at most `JUMP_TOTAL` = 4096 generations of
   jumps per sender per call.
   - More budget per hello makes recovery after an outage faster, and lets a sender's own user
     push its generation forward faster.
   - Less budget makes an honest receiver that missed roster updates wait for more hellos.
9. **Bind key replies to the roster without a server change (§1.9)?** **Recommended: yes.** The
   relay already forwards signals only between peers in the live call, under the lock that
   removes them, and never gives a removed peer ID back. Each sender's generation serves as its
   roster epoch. A relay-stamped roster version would add nothing, because the relay is also the
   source of the roster. Δ_n, the server's removal-to-notification delay, stays as it is and is
   measured (§2.2).
10. **Keep a generation floor across a rejoin of the same call (§1.5)?** A device that leaves and
    rejoins has no baseline, so the relay could hand it an older key that was sealed to it
    earlier in the call. **Recommended: accept it for now.** The replayed key is one the device
    already held, so it learns nothing new. Its only effect is a key-mismatch stall, which stall
    recovery ends, and which the relay can already cause by dropping keys. The floor is cheap if
    wanted: one integer per sender peer ID (the newest accepted generation) in local storage
    keyed by `call_id`, written on each accepted key, deleted when the call ends, and checked on
    rejoin. Its cost is a new ahead case: a sender that restarted its key state under the same
    peer ID while the device was away is refused until a `have` jump, within `JUMP_TOTAL`.
