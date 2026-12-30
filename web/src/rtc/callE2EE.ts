// Call end-to-end encryption (E6, spec §7): each participant's own call key, sealed over Olm to
// each other member's device on the `e2ee_key` signal, and the frame transforms that use it.
import { frameWorker } from './workers';
import { applyMessage, FrameCipher, frameKey, KEY_RING, type FrameOptions, type MediaKind, type WorkerMessage } from './frameCrypto';

import { OLD_CALL_CLIENT, type CallKey } from '../crypto/engine';

/** The device's Olm side (chat/e2ee.ts `callCrypto`): trust is decided there, per message. */
export interface CallCrypto {
  deviceId: string;
  /** The key sealed to that device, or undefined when it is not on its user's final signed list. */
  seal(to: { user_id: string; device_id: string }, key: CallKey): Promise<string | undefined>;
  /** Opens a sealed key from a current, verified device of fromUser; throws otherwise. */
  open(fromUser: string, sealed: string): Promise<CallKey>;
}

export const UNSUPPORTED_BROWSER =
  'This browser cannot encrypt calls end to end, so it cannot join. Use a current Chrome, Edge, Firefox or Safari.';

type ScriptTransformCtor = new (worker: Worker, options: FrameOptions) => unknown;
type LegacySender = RTCRtpSender & { createEncodedStreams?: () => { readable: ReadableStream; writable: WritableStream } };
type LegacyReceiver = RTCRtpReceiver & { createEncodedStreams?: () => { readable: ReadableStream; writable: WritableStream } };

const scriptTransform = (): ScriptTransformCtor | undefined =>
  (globalThis as { RTCRtpScriptTransform?: ScriptTransformCtor }).RTCRtpScriptTransform;
const legacyStreams = (): boolean =>
  typeof RTCRtpSender !== 'undefined' && 'createEncodedStreams' in RTCRtpSender.prototype;

/** Whether this browser can transform encoded frames; a call is never offered without it. */
export const framesSupported = (): boolean => scriptTransform() !== undefined || legacyStreams();

const b64 = (b: Uint8Array) => btoa(String.fromCharCode(...b)).replace(/=+$/, '');
const unb64 = (s: string) => Uint8Array.from(atob(s), (c) => c.charCodeAt(0));

// The clear header sizes (frameCrypto.ts) are VP8's; packetizers for H.264 and AV1 parse the
// payload, which is ciphertext here, so encrypted video is VP8 only.
function onlyVP8(t: RTCRtpTransceiver): void {
  const codecs = RTCRtpReceiver.getCapabilities?.('video')?.codecs ?? [];
  const keep = codecs.filter((c) => /^video\/(vp8|rtx|red|ulpfec)$/i.test(c.mimeType));
  if (keep.some((c) => /vp8$/i.test(c.mimeType))) t.setCodecPreferences(keep);
}

/** Asks video senders for a key frame through their parameters, where the browser knows the option:
 * one that does reads it during the call. One that does not is asked once, which changes nothing there. */
export function keyFrameAsker(): (senders: RTCRtpSender[]) => void {
  let known: boolean | undefined;
  return (senders) => {
    for (const sender of senders) {
      if (known === false) return;
      try {
        const p = sender.getParameters();
        if (!p.encodings?.length) continue;
        let read = false;
        const encodingOptions = p.encodings.map(() => ({ get keyFrame() { read = true; return true; } }));
        const set = sender.setParameters as (p: RTCRtpSendParameters, o: object) => Promise<void> | undefined;
        set.call(sender, p, { encodingOptions })?.catch(() => undefined);
        known = read;
      } catch {
        // Refused: the receivers ask for a key frame themselves, a little later.
      }
    }
  };
}

/** Where a call's keys in force go: the P2P frame worker, and LiveKit's while on the SFU. */
export interface KeySink {
  setSendKey(index: number, raw: Uint8Array): Promise<void>;
  /** Nothing readable is sent until the next setSendKey. */
  suspendSend(): void;
  setPeerKey(peer: string, index: number, raw: Uint8Array): Promise<void>;
  dropPeer(peer: string): void;
  /** Asks the sender for a key frame now, where the platform can force one (web P2P only). */
  keyframe?(): void;
  /** The same through the page's own video senders, once per key (Chromium has only this way). */
  askSenders?(): void;
}

/**
 * Hands every key change to each sink, and keeps the keys in force (our send key, each peer's
 * newest) so a sink added later (the SFU's, at connect) gets them first. Sinks take each change
 * synchronously, so a later cut always wins over an earlier install.
 */
export class KeyFanout implements KeySink {
  private send: [number, Uint8Array] | undefined;
  private readonly peers = new Map<string, [number, Uint8Array]>();
  private readonly sinks = new Set<KeySink>();

  constructor(first: KeySink) {
    this.sinks.add(first);
  }

  attach(sink: KeySink): Promise<void> {
    this.sinks.add(sink);
    const done = [...this.peers].map(([peer, [i, raw]]) => sink.setPeerKey(peer, i, raw));
    if (this.send) done.push(sink.setSendKey(...this.send));
    return Promise.all(done).then(() => undefined);
  }

  detach(sink: KeySink): void {
    this.sinks.delete(sink);
  }

  setSendKey(index: number, raw: Uint8Array): Promise<void> {
    this.send = [index, raw];
    return Promise.all([...this.sinks].map((s) => s.setSendKey(index, raw))).then(() => undefined);
  }

  suspendSend(): void {
    this.send = undefined;
    for (const s of this.sinks) s.suspendSend();
  }

  setPeerKey(peer: string, index: number, raw: Uint8Array): Promise<void> {
    this.peers.set(peer, [index, raw]);
    return Promise.all([...this.sinks].map((s) => s.setPeerKey(peer, index, raw))).then(() => undefined);
  }

  dropPeer(peer: string): void {
    this.peers.delete(peer);
    for (const s of this.sinks) s.dropPeer(peer);
  }

  keyframe(): void {
    for (const s of this.sinks) s.keyframe?.();
  }

  askSenders(): void {
    for (const s of this.sinks) s.askSenders?.();
  }
}

/** Frame transforms for one call's peer connections, in a worker where the browser allows. */
export class CallFrames implements KeySink {
  private readonly worker: Worker | undefined;
  private readonly local: FrameCipher | undefined;
  private readonly attached = new WeakSet<object>();
  private closed = false;
  // Each attached sender or receiver by link number, until its peer connection closes (forget, or
  // found closed).
  private readonly links = new Map<number, FrameLink>();
  private lastLink = 0;
  // Broken pipes not yet decided, by link: each cancels its timers and listener.
  private readonly pending = new Map<number, () => void>();
  // Links whose pipe broke while they were not meant to carry media (pipeBroke), watched every
  // PIPE_DEAD_CHECK until their connection closes: the same sender or receiver can be used again
  // (a camera turned back on, a transceiver turned active), and its pipe never comes back.
  private readonly dead = new Set<number>();
  private deadCheck: ReturnType<typeof setInterval> | undefined;

  /**
   * onFailed hears each peer whose received frames do not open (stall recovery, §1.2); onBroken
   * hears once if the frame encryption fails (the worker itself, or a frame pipe that broke on a
   * link still meant to carry media: pipeBroke), after which media cannot flow and the call
   * must end.
   */
  constructor(private readonly onFailed?: (peer: string) => void, private readonly onBroken?: (e: Error) => void) {
    if (scriptTransform()) {
      this.worker = frameWorker();
      this.worker.onmessage = (e: MessageEvent<{ failed?: unknown; pipe?: { link?: unknown } }>) => {
        if (typeof e.data?.failed === 'string') this.onFailed?.(e.data.failed);
        if (typeof e.data?.pipe?.link === 'number') this.pipeBroke(e.data.pipe.link);
      };
      this.worker.onerror = this.worker.onmessageerror = () => this.fail('the call encryption worker failed');
    } else if (legacyStreams()) {
      this.local = new FrameCipher();
    } else {
      throw new Error(UNSUPPORTED_BROWSER);
    }
  }

  /** Chrome's encoded streams must be asked for when the connection is made. */
  rtcConfig(): Record<string, unknown> {
    return this.local ? { encodedInsertableStreams: true } : {};
  }

  private post(m: WorkerMessage): void {
    if (this.worker) this.worker.postMessage(m);
    else if (this.local) applyMessage(this.local, m);
  }

  // Every install and every cut (a suspend, or a peer dropped) advances its side's generation,
  // so a key still being derived is installed only if nothing came after it: never after a cut,
  // and never over a later key whose derivation finished first (M10). '' is the send side; peer
  // IDs are never empty.
  private readonly cuts = new Map<string, number>();

  private async install(side: string, raw: Uint8Array, m: (key: CryptoKey) => WorkerMessage): Promise<void> {
    const cut = (this.cuts.get(side) ?? 0) + 1;
    this.cuts.set(side, cut);
    const key = await frameKey(raw);
    if (this.cuts.get(side) === cut) this.post(m(key));
  }

  private cut(side: string, m: WorkerMessage): void {
    this.cuts.set(side, (this.cuts.get(side) ?? 0) + 1);
    this.post(m);
  }

  setSendKey(index: number, raw: Uint8Array): Promise<void> {
    return this.install('', raw, (key) => ({ op: 'send', index, key }));
  }

  /** Nothing is sent until the next setSendKey. */
  suspendSend(): void {
    this.cut('', { op: 'suspend' });
  }

  setPeerKey(peer: string, index: number, raw: Uint8Array): Promise<void> {
    return this.install(peer, raw, (key) => ({ op: 'peer', peer, index, key }));
  }

  dropPeer(peer: string): void {
    this.cut(peer, { op: 'drop', peer });
  }

  /** The worker asks its video senders for a key frame, where the browser has a call for it. */
  keyframe(): void {
    if (this.worker) this.worker.postMessage({ op: 'keyframe' } satisfies WorkerMessage);
  }

  /** Asks each video sender itself: Chromium's worker transformer has no generateKeyFrame, and
   * encoded streams have no worker; its senders take the request with their parameters. */
  askSenders(): void {
    this.ask([...this.links.values()].flatMap(({ video }) => video ?? []));
  }

  private readonly ask = keyFrameAsker();

  /** Once: the frames can no longer be encrypted, so the call ends (not after close()). */
  private fail(why: string): void {
    if (this.closed) return;
    this.close();
    this.onBroken?.(new Error(why));
  }

  /**
   * A frame pipe ended with an error, in the worker or on the page: the same rule for both. A
   * pipe also breaks when its link is torn down normally (a hang-up, a transceiver stopped or
   * turned inactive in a renegotiation, a track removed), so the call ends only if that same
   * sender or receiver is still meant to carry media: its frames can no longer be encrypted or
   * opened, and a pipe is never made twice for one end. It is decided PIPE_GRACE later; a link
   * neither carrying nor retired then (its connection is down, as in an ICE restart) keeps the
   * failure pending and is decided again each time that connection is connected or closes. One
   * that has neither come back nor been retired PIPE_PENDING_LIMIT after the break ends the call.
   * A retired link is not forgotten: it stays dead, and the call ends if it is used again (bury).
   */
  private pipeBroke(id: number): void {
    const link = this.links.get(id);
    if (this.closed || !link || this.pending.has(id)) return;
    // True once decided: the call ended, or the link is retired (and dead).
    const decide = (): boolean => {
      if (link.carries()) {
        this.fail('the call encryption failed');
        return true;
      }
      if (!link.retired()) return false;
      this.bury(id);
      return true;
    };
    const onState = () => {
      const st = link.pc.connectionState;
      if (st === 'connected' || st === 'closed') {
        if (decide()) cancel();
      }
    };
    const grace = setTimeout(() => {
      if (decide()) cancel();
      else link.pc.addEventListener('connectionstatechange', onState);
    }, PIPE_GRACE);
    const limit = setTimeout(() => {
      cancel();
      if (link.retired()) this.bury(id);
      else this.fail('the call encryption failed');
    }, PIPE_PENDING_LIMIT);
    const cancel = () => {
      clearTimeout(grace);
      clearTimeout(limit);
      link.pc.removeEventListener('connectionstatechange', onState);
      this.pending.delete(id);
    };
    this.pending.set(id, cancel);
  }

  /**
   * Keeps watching a link whose pipe broke while it was retired. Retired is not for ever: a
   * track put back on its sender, or its transceiver turned active again, reuses the same end,
   * whose frames then go nowhere. The call ends as soon as it carries media again, and the link
   * is forgotten once its connection closes.
   */
  private bury(id: number): void {
    this.pending.get(id)?.();
    this.dead.add(id);
    this.deadCheck ??= setInterval(() => {
      for (const d of [...this.dead]) {
        const link = this.links.get(d);
        if (!link || link.pc.connectionState === 'closed') this.unlink(d);
        else if (link.carries()) return this.fail('the call encryption failed');
      }
    }, PIPE_DEAD_CHECK);
  }

  /** Forgets a link and any failure pending on it. */
  private unlink(id: number): void {
    this.pending.get(id)?.();
    this.links.delete(id);
    this.dead.delete(id);
    if (this.dead.size === 0) this.stopDeadCheck();
  }

  private stopDeadCheck(): void {
    clearInterval(this.deadCheck);
    this.deadCheck = undefined;
  }

  /**
   * Forgets every link of a peer connection that is closed or being closed (a peer left, or a
   * link was replaced), with any broken pipe pending on it: the callbacks hold the connection.
   */
  forget(pc: RTCPeerConnection): void {
    for (const [id, link] of this.links) if (link.pc === pc) this.unlink(id);
  }

  /** How many links are registered (each peer connection's senders and receivers). */
  get linkCount(): number {
    return this.links.size;
  }

  /**
   * Puts every sender and receiver of pc behind the cipher. Throws when one cannot be, so the
   * caller never negotiates (and so never sends) media around it.
   */
  guard(pc: RTCPeerConnection, peer: string): void {
    // Links of connections closed without forget() go now, so the map never outgrows the call.
    for (const [id, link] of this.links) if (link.pc.connectionState === 'closed') this.unlink(id);
    for (const t of pc.getTransceivers()) {
      const kind = t.receiver.track.kind as MediaKind;
      if (kind === 'video' && !this.attached.has(t.sender)) onlyVP8(t);
      const track = (dir: 'send' | 'recv') => (dir === 'send' ? t.sender.track : t.receiver.track);
      // Still meant to carry media one way: the link is up, the transceiver is wanted and
      // negotiated in that direction (not inactive, stopped or unsettled), and its track is live.
      const carries = (dir: 'send' | 'recv') => () =>
        pc.connectionState === 'connected' && t.direction.includes(dir) && !!t.currentDirection?.includes(dir) &&
        track(dir)?.readyState === 'live';
      // Not meant to carry media that way now: the connection is closed, the transceiver is not
      // wanted or was negotiated without that direction (inactive, stopped), or it has no live
      // track. A connection that is down, or a negotiation not yet settled, is neither. Only a
      // closed connection or a stopped transceiver is final; the rest can carry again (bury).
      const retired = (dir: 'send' | 'recv') => () =>
        pc.connectionState === 'closed' || !t.direction.includes(dir) ||
        (t.currentDirection != null && !t.currentDirection.includes(dir)) || track(dir)?.readyState !== 'live';
      this.attach(t.sender, { side: 'send', peer, kind }, { pc, carries: carries('send'), retired: retired('send'), video: kind === 'video' ? t.sender : undefined });
      this.attach(t.receiver, { side: 'recv', peer, kind }, { pc, carries: carries('recv'), retired: retired('recv') });
    }
  }

  private attach(end: LegacySender | LegacyReceiver, opts: FrameOptions, link: FrameLink): void {
    if (this.attached.has(end)) return;
    const Ctor = scriptTransform();
    const id = ++this.lastLink;
    if (this.worker && Ctor) {
      (end as { transform: unknown }).transform = new Ctor(this.worker, { ...opts, link: id });
    } else if (this.local && end.createEncodedStreams) {
      const { readable, writable } = end.createEncodedStreams();
      const onFrame = opts.side === 'recv' ? (passed: boolean) => { if (!passed) this.onFailed?.(opts.peer); } : undefined;
      void readable.pipeThrough(this.local.stream(opts, onFrame)).pipeTo(writable).catch(() => this.pipeBroke(id));
    } else {
      throw new Error(UNSUPPORTED_BROWSER);
    }
    this.links.set(id, link);
    this.attached.add(end);
  }

  close(): void {
    // Ending the call is not a failure: nothing reported after this (a pipe that ends with its
    // links, an error the worker queued before terminate) is heard.
    this.closed = true;
    for (const cancel of [...this.pending.values()]) cancel();
    this.stopDeadCheck();
    this.dead.clear();
    this.links.clear();
    if (!this.worker) return;
    this.worker.onmessage = this.worker.onerror = this.worker.onmessageerror = null;
    this.worker.terminate();
  }
}

/**
 * How long a broken frame pipe's sender or receiver may take to stop being meant to carry
 * media before the call ends (pipeBroke): a hang-up, a renegotiation that stops a transceiver
 * or turns it inactive, or a removed track settles within one offer and answer, well inside 2 s.
 */
const PIPE_GRACE = 2000;

/**
 * How long a broken pipe's link may stay down (neither carrying media nor retired) before the
 * call ends anyway: longer than an ICE restart and the mesh's 8 s disconnect report, which closes
 * or replaces a link that does not come back.
 */
const PIPE_PENDING_LIMIT = 60_000;

/** How often a dead link (its pipe broke while retired) is checked for being used again. */
const PIPE_DEAD_CHECK = 1000;

/** One attached sender or receiver: its connection, and whether it carries or is retired. */
interface FrameLink {
  pc: RTCPeerConnection;
  carries: () => boolean;
  retired: () => boolean;
  /** A video sender, to ask for key frames. */
  video?: RTCRtpSender;
}

/** A receive key that did not reach every sink in time (installTimeout). */
class InstallTimeout extends Error {
  constructor() {
    super('a call key could not be applied in time');
  }
}

/** An install deadline ended because its install was dropped or replaced. */
class InstallStopped extends Error {}

/** How often runningDeadline counts time. */
const DEADLINE_TICK = 250;

/**
 * Rejects with InstallTimeout once ms of time the page actually ran has passed. It counts its
 * own ticks: a gap longer than two ticks (a suspended or throttled tab, a sleeping laptop) counts
 * as one tick, so a key cannot time out while the page was not running to apply it. Once used
 * up it gives the event loop one more turn, so work that was due when the page woke settles
 * first. stop() ends it at once (rejecting with InstallStopped, which nobody waits for then).
 */
function runningDeadline(ms: number): { expired: Promise<never>; stop: () => void } {
  let timer: ReturnType<typeof setTimeout> | undefined;
  let stop = () => {};
  const expired = new Promise<never>((_, reject) => {
    let ran = 0;
    let last = Date.now();
    const tick = () => {
      const now = Date.now();
      const gap = now - last;
      last = now;
      ran += gap > 2 * DEADLINE_TICK ? DEADLINE_TICK : gap;
      timer = ran >= ms ? setTimeout(() => reject(new InstallTimeout()), 0) : setTimeout(tick, DEADLINE_TICK);
    };
    timer = setTimeout(tick, DEADLINE_TICK);
    stop = () => {
      clearTimeout(timer);
      reject(new InstallStopped());
    };
  });
  expired.catch(() => undefined);
  return { expired, stop };
}

/** Departed peers named in our key, newest last (engine.ts caps `gone` at 64). */
const GONE = 64;

/** The capability a rotation v2 client names in its hello (rotation v2 §1.4). */
export const ROT2 = 'rot2';

/**
 * Rotation v2 (docs/superpowers/specs/2026-12-19-call-key-rotation-v2-design.md). Every value the
 * spec names; tests pass lowered ones (a GEN_MAX test cannot mint 65,000 keys).
 */
export interface RotationLimits {
  /** A sender's first key is generation 1; every later one adds this (= KEY_RING, one slot). */
  step: number;
  /** §1.5 rule 1, and a sender never mints above it. */
  genMax: number;
  budgetStart: number;
  budgetPerRoster: number;
  budgetPerHello: number;
  /** A `have` jump adds at most this many generations above the sender's own. */
  jumpMax: number;
  jumpEvery: number;
  /** Generations a sender adds by jumps beyond its own step, per call. */
  jumpTotal: number;
  sealDeadline: number;
  retryMs: number;
  /**
   * A receive key not handed to every sink within this is a sink that no longer works: the call
   * ends. RECOVERY_MAX (§1.2 receiver step 4, 4.5 s): an install that alone takes the whole
   * key-mismatch recovery target is a fault, not load, and by then both resends have come.
   * Counted in time the page ran (runningDeadline): a suspended tab or a sleeping laptop does
   * not use it up.
   */
  installTimeout: number;
  ackTimeout: number;
  /** Sends per device per rotation, the first included. */
  sends: number;
  kfDeadline: number;
  /** The second key frame comes only this long after the first, or not at all. */
  kfGap: number;
  /**
   * A hello from the current device is answered with a generation already answered to it at most
   * once per this. Below HELLO_EVERY (5 s), so every paced recovery hello (§1.2 receiver step 4,
   * §5.7) is still answered; duplicates in between (the join's hello exchange, a flood) are
   * coalesced. No other request can use up this device's answers.
   */
  answerEvery: number;
  /** Answers to a replacement device record, and liveness probes, per peer per answerEvery. */
  deviceBurst: number;
  /**
   * A hello naming another device than a live rot2 record (one that can ack) only makes it the
   * candidate; it replaces the record when it says hello again at least this much later. A
   * device that is really there and lacks our key stalls and asks again, no sooner than STALL_MS
   * (2 s) after its first hello; a delayed copy of an old hello arrives once.
   */
  confirmMs: number;
  /**
   * A candidate that cannot ask again (no rot2: no stall recovery) is confirmed by probing the
   * current record instead: our current key is sealed to it once more, and with no ack within
   * this the candidate replaces it.
   */
  probeMs: number;
  /** Asks answered per peer and generation, across device changes (each names up to 64 departed peers). */
  askMax: number;
  /** A peer without a usable key, or that never named its device, is reported (trouble) only after this. */
  keyGrace: number;
}

export const LIMITS: RotationLimits = {
  step: KEY_RING, genMax: 2 ** 20, budgetStart: 4, budgetPerRoster: 1, budgetPerHello: 8,
  jumpMax: 256, jumpEvery: 15_000, jumpTotal: 4096,
  sealDeadline: 1500, retryMs: 1000, installTimeout: 4500, ackTimeout: 1000, sends: 3, kfDeadline: 1000, kfGap: 250,
  answerEvery: 4000, deviceBurst: 2, confirmMs: 2000, probeMs: 2000, askMax: 8,
  keyGrace: 3000,
};

/** What rotation records for telemetry: never a key, only peer IDs and generations. */
export type KeyEvent =
  | { kind: 'call_key_unacked'; peer: string; generation: number }
  | { kind: 'call_key_acked_late'; peer: string; generation: number }
  | { kind: 'call_key_seal_failed'; peer: string; generation: number }
  | { kind: 'call_key_no_device'; peer: string; generation: number }
  | { kind: 'call_key_refused'; peer: string; rule: 'ceiling' | 'step' | 'newer' | 'budget'; generation: number; jump: number }
  | { kind: 'call_key_jump'; peer: string; from: number; to: number }
  /** A `have` jump not made: JUMP_TOTAL spent, or another rot2 member has no budget left (§1.5). */
  | { kind: 'call_key_jump_capped'; peer: string; reason: 'total' | 'budget' }
  | { kind: 'call_key_gen_max'; generation: number }
  | { kind: 'call_key_keyframe'; generation: number; n: 1 | 2 }
  | { kind: 'call_key_stalled'; peer: string }
  | { kind: 'call_media_stalled'; peer: string };

/**
 * What this device knows about the keys between it and one member peer while they do not work, for
 * the call screen only: nothing here decides which keys are sent or taken.
 * `from`, the peer's key to us: `old` (it came in an older format), `refused` (its key could not be verified
 * or used), `missing` (no usable key for keyGrace), `closed` (its frames arrive but do not open).
 * `to`, ours to the peer: `unsent` (it could not be sealed to it), `unheard` (the peer has not named
 * its device for keyGrace, so ours went nowhere), `unconfirmed` (the peer has not said it has it: it
 * may, or may not). An old client never confirms, so nothing is said of it.
 */
export interface KeyTrouble {
  peer: string;
  from?: 'old' | 'refused' | 'missing' | 'closed';
  to?: 'unsent' | 'unheard' | 'unconfirmed';
}

type Hello = { v: 1; t: 'device'; device_id: string; caps?: string[]; have?: number };
// `ask` names departed peers a receiver still needs a sender's current key to exclude.
type Wire = Hello | { v: 1; t: 'key'; sealed: string } | { v: 1; t: 'ask'; gone: string[] } | { v: 1; t: 'ack'; generation: number; device_id: string };

const DEVICE_ID = /^[A-Za-z0-9_-]{8,64}$/;
const generationOk = (g: unknown): g is number => Number.isSafeInteger(g) && (g as number) >= 0;

function parseWire(data: unknown): Wire | undefined {
  if (typeof data !== 'object' || data === null) return undefined;
  const d = data as Record<string, unknown>;
  if (d.v !== 1) return undefined;
  if (d.t === 'device' && typeof d.device_id === 'string' && DEVICE_ID.test(d.device_id)) {
    const hello: Hello = { v: 1, t: 'device', device_id: d.device_id };
    // Optional (rotation v2): old clients send neither and read neither.
    if (Array.isArray(d.caps) && d.caps.length <= 16) hello.caps = d.caps.filter((c): c is string => typeof c === 'string' && c.length <= 32);
    if (generationOk(d.have)) hello.have = d.have;
    return hello;
  }
  if (d.t === 'key' && typeof d.sealed === 'string' && d.sealed.length <= 8192) return { v: 1, t: 'key', sealed: d.sealed };
  if (d.t === 'ask' && Array.isArray(d.gone) && d.gone.length > 0 && d.gone.length <= GONE &&
    d.gone.every((g) => typeof g === 'string' && g.length > 0 && g.length <= 64)) return { v: 1, t: 'ask', gone: d.gone as string[] };
  if (d.t === 'ack' && generationOk(d.generation) && typeof d.device_id === 'string' && DEVICE_ID.test(d.device_id)) return { v: 1, t: 'ack', generation: d.generation, device_id: d.device_id };
  return undefined;
}

/** A member peer's current device: the one its latest hello named, the only one keys go to. */
interface DeviceRecord { readonly user_id: string; readonly device_id: string; rot2: boolean }

type AckState = 'SEALING' | 'SENT' | 'ACKED' | 'UNACKED' | 'FAILED';
interface Ack { device_id: string; state: AckState; sends: number; timer?: ReturnType<typeof setTimeout> }

/** One rotation of our key: generation g, its raw key, and the acks of the rot2 devices sent g. */
interface Rotation {
  generation: number;
  raw: Uint8Array;
  /** The batch closed: seals that land now are signalled at once (§1.2 step 3). */
  open: boolean;
  /** Seals finished while the batch was open, signalled together when it closes. */
  ready: (() => void)[];
  switched: boolean;
  acks: Map<string, Ack>;
  keyframes: number;
  firstKeyframe: number;
  kfTimer?: ReturnType<typeof setTimeout>;
  /** The one request to the page's senders is made (askSenders), or due at KF_DEADLINE. */
  asked: boolean;
  askTimer?: ReturnType<typeof setTimeout>;
}

const sleep = (ms: number) => new Promise<void>((r) => setTimeout(r, ms));

/**
 * This participant's call key for one call: minted at join, sealed to each member peer's device
 * when that peer names it, and replaced whenever anyone joins or leaves, so a key reaches only
 * the peers of the roster it was minted for (§1.9), and never one its `gone` or an answer names.
 * Peers' keys are accepted only through CallCrypto.open, and only within §1.5's bounds.
 *
 * Rotation v2: every key after the first adds 16 to the generation, so it overwrites the same
 * slot (generation % 16) and the sender's key index never moves (§1.1). A rotation seals to every
 * device in parallel, signals what is sealed in one batch when every first attempt has settled
 * or SEAL_DEADLINE passed, and switches then, without waiting for retries (§1.2). rot2 receivers
 * ack each key; the sender resends unacked keys twice and asks for at most two key frames (§1.4).
 *
 * A departure cuts both directions at once, before any await (the send barrier, §1.3): nothing
 * readable is sent until our replacement key is in use, and a remaining peer's frames open only
 * under a key that names the departed peers in `gone`. Its `gone` holds at most 64, so the
 * receiver asks for the rest by name; the sender answers with its current key naming them once
 * none is its member, and the receiver adds up every name its current key was sent with.
 */
export class CallKeys {
  private generation = 0;
  private rot: Rotation | undefined;
  private gone: string[] = [];
  private readonly devices = new Map<string, DeviceRecord>();
  private readonly members = new Map<string, string>();
  // A fresh marker each time a peer joins, gone when it leaves: work started before an await
  // goes on only for the same seat, never for the same peer ID back as the same user.
  private readonly seats = new Map<string, object>();
  // Each peer's newest accepted key, the names it has had, the generation installed, and the
  // rotations of budget left for its next key (§1.5). All cleared when the peer leaves.
  private readonly latest = new Map<string, CallKey>();
  private readonly named = new Map<string, Set<string>>();
  private readonly taken = new Map<string, number>();
  // A key being handed to the sinks, per peer: it is taken (and acked) only if no drop or other
  // install came meanwhile, and a failed one is not, so the same key sent again installs then.
  // again: the same key came again during the install, so a failed install is retried once.
  private readonly installing = new Map<string, { generation: number; again: boolean; stop: () => void }>();
  private readonly budget = new Map<string, number>();
  // Peers that left this call and are not back (-> user, '' once under two users). Every key
  // taken from anyone must name them all: a peer that has not seen one go may still send it keys.
  private readonly departed = new Map<string, string>();
  // A peer's device named before the roster names the peer (signals can overtake call state).
  private readonly early = new Map<string, Hello>();
  // Keys sealed on request, per peer (all cleared when the peer leaves): the last hello answer
  // (or record change), the device changes answered or probed in the last answerEvery, and asks
  // answered for one device and generation (the names answered, and when last). Requests from a
  // member never make us seal more than these allow.
  private readonly lastAnswer = new Map<string, { device_id: string; generation: number; at: number }>();
  private readonly deviceChanges = new Map<string, number[]>();
  // Peers whose record changed past deviceBurst: our hello goes with their next answer.
  private readonly helloOwed = new Set<string>();
  // Another device a peer's hello named while its record is a live rot2 device: it replaces the
  // record only once confirmed (confirmMs, probeMs), so a stale or replayed hello cannot redirect
  // our key away from the device in use. One per peer; the newest wins.
  private readonly candidates = new Map<string, { record: DeviceRecord; since: number }>();
  private readonly probes = new Map<string, { device_id: string; alive: boolean; timer?: ReturnType<typeof setTimeout> }>();
  private readonly askAnswers = new Map<string, { device_id: string; generation: number; names: Set<string>; count: number; at: number }>();
  // Each rot2 member's budget for our keys, as it counts it (§1.5), so a `have` jump never goes
  // past what another member accepts. Reset to BUDGET_START whenever its device record is made
  // or replaced (or changes rot2); + BUDGET_PER_ROSTER per member joining or leaving in each
  // roster update we apply; + BUDGET_PER_HELLO per hello from it naming `have` (only recovery
  // hellos do, which is when it adds that); − ⌈(g2 − g) / STEP⌉ for each of our mints after
  // the first. Old clients have no budget rule and are not tracked.
  private readonly credit = new Map<string, number>();
  // For trouble() only. Since when there has been no installed key from each member; since when one
  // that has not named its device has been here; the peers whose newest key signal did not open or
  // install; and what is known to be wrong with ours.
  private readonly waiting = new Map<string, number>();
  private readonly unheard = new Map<string, number>();
  private readonly badKey = new Map<string, 'old' | 'refused'>();
  private readonly undelivered = new Map<string, 'unsent' | 'unconfirmed'>();
  // Nothing we send can be heard: no key of ours is in use yet, or a departure ended the last one.
  private unsendable = true;
  // The rotation whose key last went out to each peer's current device.
  private readonly wentOut = new Map<string, Rotation>();
  // `have` jumps (§1.5): when the last one was, and the generations they added beyond the step.
  private lastJump = -Infinity;
  private jumped = 0;
  private closed = false;
  private readonly limits: RotationLimits;

  constructor(
    readonly callId: string,
    private readonly roomId: string,
    private readonly crypto: CallCrypto,
    private readonly frames: KeySink,
    private readonly signal: (peer: string, data: Wire) => void,
    private readonly onError: (e: unknown) => void,
    private readonly opts: {
      /** Our key can no longer reach media (the overwrite failed): leave the call (§1.8 rule 4). */
      onFatal?: (e: unknown) => void;
      /** Our next generation would pass GEN_MAX: leave and join again for a fresh peer ID (§1.5). */
      onRestart?: () => void;
      onEvent?: (e: KeyEvent) => void;
      limits?: Partial<RotationLimits>;
    } = {},
  ) {
    this.limits = { ...LIMITS, ...opts.limits };
  }

  /** Mints the first key; resolves once frames can be sent. */
  start(): Promise<void> {
    return this.rotate(false);
  }

  /** Our current generation (tests and telemetry). */
  get currentGeneration(): number {
    return this.generation;
  }

  /** The member peers in the call now (guests and self excluded), by peer ID -> user ID. */
  async setMembers(now: Map<string, string>): Promise<void> {
    if (this.closed) return;
    const left = new Map<string, string>();
    for (const [peer, user] of this.members) {
      if (now.get(peer) === user) continue;
      this.forget(peer);
      left.set(peer, user);
    }
    const joined = [...now].filter(([peer]) => !this.members.has(peer));
    for (const [p, u] of left) this.departed.set(p, this.departed.has(p) && this.departed.get(p) !== u ? '' : u);
    // §1.3 step 1: every remaining sender's keys go at once, before any await.
    for (const peer of left.size > 0 ? this.members.keys() : []) {
      this.frames.dropPeer(peer);
      this.taken.delete(peer);
      if (!this.waiting.has(peer)) this.waiting.set(peer, Date.now());
      this.stopInstall(peer);
    }
    // A peer back as the same user is entitled to any key again, so none need exclude it.
    for (const [peer, user] of joined) if (this.departed.get(peer) === user) this.departed.delete(peer);
    // §1.5: every member who joins or leaves earns each remaining sender one rotation of budget,
    // since each of them mints one generation per roster update it applies.
    const changes = left.size + joined.length;
    for (const [peer, b] of this.budget) this.budget.set(peer, this.earn(b, changes * this.limits.budgetPerRoster));
    for (const [peer, c] of this.credit) this.credit.set(peer, this.earn(c, changes * this.limits.budgetPerRoster));
    let rotation: Promise<void> | undefined;
    if (changes > 0) {
      // Its key may already name the departure (it saw it first), or need not any more.
      for (const peer of this.members.keys()) void this.check(peer).catch((e: unknown) => this.onError(e));
      // Our next key goes to the peers in `now`, so it never names one of them.
      this.gone = [...this.gone, ...left.keys()].filter((p) => !now.has(p)).slice(-GONE);
      rotation = this.rotate(left.size > 0);
    }
    const hellos: Promise<void>[] = [];
    for (const [peer, user] of joined) {
      this.members.set(peer, user);
      this.seats.set(peer, {});
      this.waiting.set(peer, Date.now());
      this.unheard.set(peer, Date.now());
      // Ask for the peer's key, and say where ours can go.
      this.signal(peer, this.hello());
      const early = this.early.get(peer);
      // Only the hellos used here go: one from a peer the roster names later still counts (M10).
      this.early.delete(peer);
      if (early) hellos.push(this.onSignal(peer, early));
    }
    await Promise.all([...hellos, rotation]);
  }

  /**
   * Every budget earning (a receiver's budget, and our mirror of each receiver's, for roster
   * updates and recovery hellos) saturates at GEN_MAX / STEP rotations, the most any key can
   * need, so both clients count identically however large the grants.
   */
  private earn(budget: number, grant: number): number {
    return Math.min(budget + grant, Math.floor(this.limits.genMax / this.limits.step));
  }

  /** Our hello. A recovery hello (stall recovery, §1.2 receiver step 4) also names `have`. */
  private hello(have?: number): Hello {
    const h: Hello = { v: 1, t: 'device', device_id: this.crypto.deviceId, caps: [ROT2] };
    if (have !== undefined) h.have = have;
    return h;
  }

  /**
   * Asks a member peer for its current key again, during a key-mismatch stall of its media (the
   * caller decides that and paces it, §5.7). Earns that sender BUDGET_PER_HELLO rotations, and
   * names our newest generation from it, so a sender we are ahead of can jump past it (§1.5).
   */
  recover(peer: string): boolean {
    if (this.closed || !this.members.has(peer)) return false;
    const b = this.budget.get(peer);
    if (b !== undefined) this.budget.set(peer, this.earn(b, this.limits.budgetPerHello));
    this.signal(peer, this.hello(this.latest.get(peer)?.generation));
    return true;
  }

  async onSignal(peer: string, data: unknown): Promise<void> {
    const w = parseWire(data);
    const user = this.members.get(peer);
    if (this.closed || !w) return;
    if (!user) {
      // A hello from a peer the roster does not name yet is parked, never answered (§1.9).
      if (w.t === 'device' && this.early.size < 64) this.early.set(peer, w);
      return;
    }
    if (w.t === 'device') return this.onHello(peer, user, w);
    if (w.t === 'ask') {
      // Our current key was minted after our last roster change and went only to members.
      if (w.gone.every((p) => !this.members.has(p)) && this.mayAnswerAsk(peer, w.gone)) await this.deliver(peer, 3, w.gone);
      return;
    }
    if (w.t === 'ack') return this.onAck(peer, w);
    const seat = this.seats.get(peer);
    const k = await this.crypto.open(user, w.sealed).catch((e: unknown) => {
      if (this.seats.get(peer) === seat) this.badKey.set(peer, e instanceof Error && e.message === OLD_CALL_CLIENT ? 'old' : 'refused');
      throw e;
    });
    if (k.call_id !== this.callId || k.room_id !== this.roomId || !Number.isInteger(k.generation) || unb64(k.key).byteLength !== 32) return;
    // Opened for the seat it came to: a peer that left and is back meanwhile sends its key again.
    if (this.closed || this.members.get(peer) !== user || this.seats.get(peer) !== seat) return;
    this.badKey.delete(peer);
    this.answered?.(peer);
    const newest = this.latest.get(peer);
    // The same key again (a resend, or an answer to an ask or a hello) adds to the names it has
    // had, and is acknowledged again once installed.
    if (newest && k.generation === newest.generation && k.key === newest.key) {
      for (const p of k.gone) this.named.get(peer)?.add(p);
      if (this.taken.get(peer) === k.generation) this.ack(peer, k.generation);
      await this.check(peer);
      return;
    }
    const refused = this.refuse(peer, k.generation, newest?.generation);
    if (refused) {
      // Dropped after opening: no slot, no newest, no names, no budget, no ack, no ask (§1.5).
      this.event({ kind: 'call_key_refused', peer, rule: refused, generation: k.generation, jump: newest ? k.generation - newest.generation : 0 });
      return;
    }
    const b = this.budget.get(peer);
    this.budget.set(peer, newest && b !== undefined ? b - Math.ceil((k.generation - newest.generation) / this.limits.step) : this.limits.budgetStart);
    this.latest.set(peer, k);
    this.named.set(peer, new Set(k.gone));
    await this.check(peer);
  }

  /**
   * The members whose key, or ours to them, is known not to work now, as far as this class can
   * tell: whether frames open is the stall watch's to say (`closed`, by peer).
   */
  trouble(closed: (peer: string) => boolean): KeyTrouble[] {
    const late = Date.now() - this.limits.keyGrace;
    const found: KeyTrouble[] = [];
    for (const peer of this.closed ? [] : this.members.keys()) {
      const since = this.waiting.get(peer);
      const t: KeyTrouble = { peer };
      // With a key installed, a later one that does not open matters only once frames do not either.
      if (since !== undefined) t.from = this.badKey.get(peer) ?? (since <= late ? 'missing' : undefined);
      else if (closed(peer)) t.from = this.badKey.get(peer) ?? 'closed';
      // Its key may be here although its hello never was: ours still has nowhere to go.
      t.to = this.undelivered.get(peer) ?? ((this.unheard.get(peer) ?? Infinity) <= late ? 'unheard' : undefined);
      if (t.from || t.to) found.push(t);
    }
    return found;
  }

  /** For the call screen: a key between us and a member is not in use yet, or was dropped. */
  get pending(): boolean {
    return !this.closed && this.members.size > 0 && (this.unsendable || this.waiting.size > 0);
  }

  /** The generation our frames are encrypted with, 0 while there is none. */
  get sendingGeneration(): number {
    return this.rot?.switched ? this.rot.generation : 0;
  }

  /** Hears when a key from peer that was not installed before is (the stall watch, for the screen). */
  installed: ((peer: string) => void) | undefined;

  /** Stall recovery hears here when a key from peer opened, accepted or refused (§5.7). */
  answered: ((peer: string) => void) | undefined;

  /** §1.5: the rule a key with generation g from peer fails, if any. */
  private refuse(peer: string, g: number, newest: number | undefined): 'ceiling' | 'step' | 'newer' | 'budget' | undefined {
    const { genMax, step } = this.limits;
    if (g > genMax) return 'ceiling';
    if (this.devices.get(peer)?.rot2 && g % step !== 1) return 'step';
    if (newest === undefined) return undefined;
    // Only a newer key: an older one may be held by a peer that has since left, and the same
    // generation under another key is not ours to choose between.
    if (g <= newest) return 'newer';
    if (g > newest + step * (this.budget.get(peer) ?? 0)) return 'budget';
    return undefined;
  }

  private async onHello(peer: string, user: string, w: Hello): Promise<void> {
    const prev = this.devices.get(peer);
    const record: DeviceRecord = { user_id: user, device_id: w.device_id, rot2: w.caps?.includes(ROT2) ?? false };
    let answer = false;
    if (!prev) {
      // Our own hello may have reached the peer before it listened: the first one heard from a
      // peer is answered once with ours, so either side's hello is enough.
      this.signal(peer, this.hello());
      this.devices.set(peer, record);
      this.unheard.delete(peer);
      this.resetCredit(peer);
      answer = this.markAnswer(peer, true);
    } else if (prev.device_id === w.device_id) {
      // The same device again (the join's hello exchange, a recovery hello) keeps its record, so
      // a delivery or resend under way for it stays current; only its caps are updated.
      if (prev.rot2 !== record.rot2) {
        prev.rot2 = record.rot2;
        this.resetCredit(peer);
      }
      answer = this.markAnswer(peer, false);
    } else if (prev.rot2 && this.rot) {
      // Another device under the same peer ID, while the record can prove it is live (§1.4):
      // nothing is sealed to the newcomer until it is confirmed.
      this.candidate(peer, record);
    } else {
      // An old client's record cannot ack, so the newest hello wins, as before rotation v2.
      answer = this.replace(peer, record);
    }
    // A recovery hello earned its sender BUDGET_PER_HELLO rotations for our keys (after any reset).
    const credit = this.credit.get(peer);
    if (w.have !== undefined && credit !== undefined) this.credit.set(peer, this.earn(credit, this.limits.budgetPerHello));
    // A receiver ahead of us (§1.5 "Ahead"): jump past its newest, rate-limited and capped. The
    // jump rotation sends the new key to every member, this peer included.
    if (w.have !== undefined && w.have > this.generation) {
      const target = this.jumpTarget(peer, w.have);
      if (target !== undefined) return this.rotate(false, target);
    }
    if (!answer) return;
    if (this.helloOwed.delete(peer)) this.signal(peer, this.hello());
    await this.deliver(peer);
  }

  /**
   * Notes a hello answer of our current generation to peer's current device, or a change of its
   * record (`changed`). A same-device hello is answered unless that generation went to that
   * device in the last answerEvery: only the device's own hellos (or a change of record) touch
   * this, so no other request can hold back an answer it needs (§1.2 receiver step 4).
   */
  private markAnswer(peer: string, changed: boolean): boolean {
    const to = this.devices.get(peer);
    const rot = this.rot;
    if (!to || !rot) return true;
    const now = Date.now();
    const last = this.lastAnswer.get(peer);
    if (!changed && last && last.device_id === to.device_id && last.generation === rot.generation && now - last.at < this.limits.answerEvery) return false;
    this.lastAnswer.set(peer, { device_id: to.device_id, generation: rot.generation, at: now });
    return true;
  }

  /** A new or replaced device record (or a change of rot2): its budget for our keys starts over. */
  private resetCredit(peer: string): void {
    if (this.devices.get(peer)?.rot2) this.credit.set(peer, this.limits.budgetStart);
    else this.credit.delete(peer);
  }

  /** Spends one of peer's deviceBurst seals for a device change (an answer or a probe). */
  private spendDeviceChange(peer: string): boolean {
    const now = Date.now();
    const recent = (this.deviceChanges.get(peer) ?? []).filter((t) => now - t < this.limits.answerEvery);
    this.deviceChanges.set(peer, recent);
    if (recent.length >= this.limits.deviceBurst) return false;
    recent.push(now);
    return true;
  }

  /**
   * Makes record peer's current device: the old device's ack states go, and acks naming it are
   * ignored from now on (§1.4). Says hello to the new device (it may never have had ours, so it
   * would not ack) and answers it, within deviceBurst; past that both wait for its next hello.
   */
  private replace(peer: string, record: DeviceRecord): boolean {
    this.dropCandidate(peer);
    this.dropAck(peer);
    this.devices.set(peer, record);
    this.resetCredit(peer);
    this.markAnswer(peer, true);
    if (!this.spendDeviceChange(peer)) {
      this.helloOwed.add(peer);
      return false;
    }
    this.helloOwed.delete(peer);
    this.signal(peer, this.hello());
    return true;
  }

  private candidate(peer: string, record: DeviceRecord): void {
    const now = Date.now();
    const c = this.candidates.get(peer);
    if (c && c.record.device_id === record.device_id) {
      c.record.rot2 = record.rot2;
      // Asked again, later than any copy of one hello: a device really there (confirmMs).
      if (now - c.since >= this.limits.confirmMs) void this.promote(peer);
      return;
    }
    this.candidates.set(peer, { record, since: now });
    // A candidate without rot2 never asks again: probe the current record instead.
    if (!record.rot2 && !this.probes.has(peer) && this.spendDeviceChange(peer)) void this.probe(peer);
  }

  private async promote(peer: string): Promise<void> {
    const c = this.candidates.get(peer);
    if (!c || this.closed) return;
    // Within deviceBurst like any device change; a promotion past it waits for the next hello.
    if (this.replace(peer, c.record)) await this.deliver(peer);
  }

  private dropCandidate(peer: string): void {
    this.candidates.delete(peer);
    const p = this.probes.get(peer);
    if (p) clearTimeout(p.timer);
    this.probes.delete(peer);
  }

  /**
   * Seals our current key to peer's current record once more. A live rot2 device acks it (a
   * duplicate is acknowledged again, §1.4); with no ack for our current generation from that
   * device within probeMs, or the device off its user's list, the candidate replaces it.
   */
  private async probe(peer: string): Promise<void> {
    const to = this.devices.get(peer);
    const rot = this.rot;
    if (!to || !rot) return;
    const p: { device_id: string; alive: boolean; timer?: ReturnType<typeof setTimeout> } = { device_id: to.device_id, alive: false };
    this.probes.set(peer, p);
    const key: CallKey = { room_id: this.roomId, call_id: this.callId, generation: rot.generation, key: b64(rot.raw), gone: this.gone };
    let sealed: string | undefined;
    let threw = false;
    try {
      sealed = await this.crypto.seal({ user_id: to.user_id, device_id: to.device_id }, key);
    } catch {
      threw = true;
    }
    if (this.probes.get(peer) !== p || this.closed || p.alive) return;
    if (!threw && sealed === undefined) {
      // Not on its user's signed list: it is not the device in use.
      this.probes.delete(peer);
      return this.promote(peer);
    }
    if (sealed && rot === this.rot && this.devices.get(peer) === to) {
      this.signal(peer, { v: 1, t: 'key', sealed });
      this.outgoing(peer, to, rot);
    }
    p.timer = setTimeout(() => {
      if (this.probes.get(peer) !== p) return;
      this.probes.delete(peer);
      if (!p.alive && !this.closed && this.devices.get(peer)?.device_id === p.device_id) void this.promote(peer);
    }, this.limits.probeMs);
  }

  /**
   * Whether an ask may be answered now: one naming only peers already answered for this device
   * and generation waits answerEvery, and at most askMax asks are answered per peer and
   * generation, across device changes (enough to page through 512 departed peers, 64 at a time).
   */
  private mayAnswerAsk(peer: string, gone: string[]): boolean {
    const to = this.devices.get(peer);
    const rot = this.rot;
    if (!to || !rot) return true;
    const now = Date.now();
    let a = this.askAnswers.get(peer);
    // The count is the peer's for this generation, whatever device its hellos name since; only
    // the names answered start again for another device, which has not had those answers.
    if (!a || a.generation !== rot.generation) {
      a = { device_id: to.device_id, generation: rot.generation, names: new Set(), count: 0, at: -Infinity };
      this.askAnswers.set(peer, a);
    } else if (a.device_id !== to.device_id) {
      a.device_id = to.device_id;
      a.names = new Set();
      a.at = -Infinity;
    }
    if (a.count >= this.limits.askMax) return false;
    if (gone.every((p) => a.names.has(p)) && now - a.at < this.limits.answerEvery) return false;
    for (const p of gone) a.names.add(p);
    a.count++;
    a.at = now;
    return true;
  }

  private jumpTarget(peer: string, have: number): number | undefined {
    const { step, jumpMax, jumpEvery, jumpTotal } = this.limits;
    if (this.jumped >= jumpTotal) {
      this.event({ kind: 'call_key_jump_capped', peer, reason: 'total' });
      return undefined;
    }
    const now = Date.now();
    if (now - this.lastJump < jumpEvery) return undefined;
    // The smallest generation ≡ 1 (mod 16) above `have`, at most jumpMax above our own, and
    // adding at most what is left of jumpTotal beyond our own step.
    let target = Math.floor((have - 1) / step) * step + step + 1;
    target = Math.min(target, this.generation + jumpMax);
    target = Math.min(target, this.generation + step + Math.floor((jumpTotal - this.jumped) / step) * step);
    // No further than every other rot2 member accepts: STEP × its least remaining budget. With
    // none left, no jump: this hello gets our current key, and neither the JUMP_EVERY slot nor
    // JUMP_TOTAL is used.
    const others = [...this.credit].filter(([r]) => r !== peer).map(([, c]) => c);
    if (others.length > 0) {
      target = Math.min(target, this.generation + step * Math.min(...others));
      if (target <= this.generation) {
        this.event({ kind: 'call_key_jump_capped', peer, reason: 'budget' });
        return undefined;
      }
    }
    this.lastJump = now;
    this.jumped += target - this.generation - step;
    this.event({ kind: 'call_key_jump', peer, from: this.generation, to: target });
    return target;
  }

  /** The worker outlives the call: its key, held by this call's peers, is not used again. */
  close(): void {
    // Once only: fatal() closes before its caller's dispose() closes again, and a sink whose
    // cut throws must not stop that teardown from reaching the worker (§1.8 rule 4).
    if (this.closed) return;
    this.closed = true;
    for (const p of this.probes.values()) clearTimeout(p.timer);
    this.probes.clear();
    for (const peer of [...this.installing.keys()]) this.stopInstall(peer);
    this.endRotation();
    try {
      this.frames.suspendSend();
    } finally {
      for (const peer of this.members.keys()) this.frames.dropPeer(peer);
    }
  }

  /** Ends peer's install in flight, if any: its deadline stops and its result is not used. */
  private stopInstall(peer: string): void {
    this.installing.get(peer)?.stop();
    this.installing.delete(peer);
  }

  private forget(peer: string): void {
    this.members.delete(peer);
    this.seats.delete(peer);
    this.devices.delete(peer);
    this.latest.delete(peer);
    this.named.delete(peer);
    this.taken.delete(peer);
    this.waiting.delete(peer);
    this.unheard.delete(peer);
    this.badKey.delete(peer);
    this.stopInstall(peer);
    this.budget.delete(peer);
    this.credit.delete(peer);
    this.lastAnswer.delete(peer);
    this.deviceChanges.delete(peer);
    this.helloOwed.delete(peer);
    this.dropCandidate(peer);
    this.askAnswers.delete(peer);
    this.dropAck(peer);
    this.frames.dropPeer(peer);
  }

  private event(e: KeyEvent): void {
    this.opts.onEvent?.(e);
  }

  /** Our key can no longer be written where frames are encrypted: stop everything (§1.8 rule 4). */
  private fatal(e: unknown): void {
    if (this.closed) return;
    try {
      this.close();
    } catch {
      // Already failing closed.
    }
    (this.opts.onFatal ?? this.onError)(e);
  }

  /**
   * Installs the peer's newest key once it has named every departed peer, in any order; else
   * asks for up to 64 of the rest. Acks it once every sink has taken it (§1.4).
   */
  private async check(peer: string): Promise<void> {
    const k = this.latest.get(peer);
    if (!k || this.taken.get(peer) === k.generation) return;
    const pending = this.installing.get(peer);
    if (pending?.generation === k.generation) {
      pending.again = true;
      return;
    }
    const named = this.named.get(peer)!;
    const missing = [...this.departed.keys()].filter((p) => !named.has(p));
    if (missing.length > 0) {
      this.signal(peer, { v: 1, t: 'ask', gone: missing.slice(0, GONE) });
      return;
    }
    // A newer key replaces an install still in flight: that one's deadline stops.
    this.stopInstall(peer);
    const deadline = runningDeadline(this.limits.installTimeout);
    const install = { generation: k.generation, again: false, stop: deadline.stop };
    this.installing.set(peer, install);
    // Not ours any more if a drop or another key came while the sinks took this one.
    const ours = () => this.installing.get(peer) === install;
    try {
      await Promise.race([this.frames.setPeerKey(peer, k.generation, unb64(k.key)), deadline.expired]);
    } catch (e) {
      if (!ours()) return;
      this.installing.delete(peer);
      // A sink that never answers cannot take a later key either: the call ends (§1.8 rule 4).
      if (e instanceof InstallTimeout) return this.fatal(e);
      // Once more if the key came again meanwhile; a later failure waits for the next copy.
      if (install.again && this.latest.get(peer) === k) return this.check(peer);
      this.badKey.set(peer, 'refused');
      throw e;
    } finally {
      deadline.stop();
    }
    if (!ours()) return;
    this.installing.delete(peer);
    if (this.latest.get(peer) !== k) return;
    this.taken.set(peer, k.generation);
    this.waiting.delete(peer);
    this.badKey.delete(peer);
    this.installed?.(peer);
    this.ack(peer, k.generation);
  }

  /** Acks generation to a peer whose current hello named rot2: old senders never get one. */
  private ack(peer: string, generation: number): void {
    if (this.closed || !this.devices.get(peer)?.rot2) return;
    this.signal(peer, { v: 1, t: 'ack', generation, device_id: this.crypto.deviceId });
  }

  private endRotation(): void {
    const rot = this.rot;
    if (!rot) return;
    clearTimeout(rot.kfTimer);
    clearTimeout(rot.askTimer);
    for (const a of rot.acks.values()) clearTimeout(a.timer);
    rot.acks.clear();
  }

  /** For trouble(): a copy of this key that went out before may have arrived, and an ack says it did. */
  private notSealed(peer: string, to: DeviceRecord, rot: Rotation): void {
    if (this.wentOut.get(peer) !== rot) this.undelivered.set(peer, 'unsent');
    else if (to.rot2 && rot.acks.get(peer)?.state !== 'ACKED') this.undelivered.set(peer, 'unconfirmed');
  }

  /** For trouble(): the key went out after all. A rot2 device will say it has it, an old one never does. */
  private outgoing(peer: string, to: DeviceRecord, rot: Rotation): void {
    this.wentOut.set(peer, rot);
    if (!this.undelivered.has(peer)) return;
    if (to.rot2) this.undelivered.set(peer, 'unconfirmed');
    else this.undelivered.delete(peer);
  }

  private dropAck(peer: string): void {
    this.undelivered.delete(peer);
    this.wentOut.delete(peer);
    const a = this.rot?.acks.get(peer);
    if (!a) return;
    clearTimeout(a.timer);
    this.rot!.acks.delete(peer);
  }

  private async rotate(suspend: boolean, target?: number): Promise<void> {
    const next = this.generation === 0 ? 1 : target ?? this.generation + this.limits.step;
    // §1.3: after a departure nothing more goes out under the key the departed peer holds.
    // Synchronous, before any await; a sink that cannot take it ends the call.
    if (suspend) {
      try {
        this.unsendable = true;
        this.frames.suspendSend();
      } catch (e) {
        this.fatal(e);
        return;
      }
    }
    if (next > this.limits.genMax) {
      // Never mint above the ceiling: a fresh peer ID gives a fresh key state (§1.5).
      this.event({ kind: 'call_key_gen_max', generation: this.generation });
      this.close();
      this.opts.onRestart?.();
      return;
    }
    this.endRotation();
    // Every rot2 member spends ⌈(next − generation) / STEP⌉ when it takes this key (one for an
    // ordinary rotation); the first key costs nothing.
    if (this.generation !== 0) {
      const spend = Math.ceil((next - this.generation) / this.limits.step);
      for (const [peer, c] of this.credit) this.credit.set(peer, c - spend);
    }
    this.generation = next;
    const rot: Rotation = {
      generation: next, raw: crypto.getRandomValues(new Uint8Array(32)), open: true, ready: [],
      switched: false, acks: new Map(), keyframes: 0, firstKeyframe: 0, asked: false,
    };
    this.rot = rot;
    // Seal for every device in parallel; the batch closes when every first attempt has settled
    // or at SEAL_DEADLINE, whichever comes first. Retries go on without holding the switch.
    const firsts = [...this.devices.keys()].map((p) => new Promise<void>((settled) => void this.deliver(p, 3, undefined, settled)));
    let deadline: ReturnType<typeof setTimeout> | undefined;
    await Promise.race([Promise.all(firsts), new Promise<void>((r) => { deadline = setTimeout(r, this.limits.sealDeadline); })]);
    clearTimeout(deadline);
    if (rot !== this.rot || this.closed) return;
    rot.open = false;
    // One synchronous loop: every key sealed so far goes out together.
    for (const send of rot.ready.splice(0)) send();
    try {
      await this.frames.setSendKey(rot.generation, rot.raw);
    } catch (e) {
      this.fatal(e);
      return;
    }
    if (rot !== this.rot || this.closed) return;
    rot.switched = true;
    this.unsendable = false;
    // A key frame at the first valid ack, else at KF_DEADLINE (§1.4).
    if ([...rot.acks.values()].some((a) => a.state === 'ACKED')) this.keyframe(rot);
    else rot.kfTimer = setTimeout(() => this.keyframe(rot), this.limits.kfDeadline);
    rot.askTimer = setTimeout(() => this.askSenders(rot, true), this.limits.kfDeadline);
    this.askSenders(rot);
  }

  /**
   * Seals our current key to the peer's current device and signals it. `answer`: the departed
   * peers an ask named, instead of our own `gone`. `settled` hears when the first attempt is
   * done, whatever its outcome (the batch, §1.2 step 3).
   */
  private async deliver(peer: string, tries = 3, answer?: string[], settled?: () => void): Promise<void> {
    const to = this.devices.get(peer);
    const rot = this.rot;
    if (!to || !rot) {
      settled?.();
      return;
    }
    const key: CallKey = { room_id: this.roomId, call_id: this.callId, generation: rot.generation, key: b64(rot.raw), gone: answer ?? this.gone };
    // A newer key or the peer gone meanwhile (any roster change mints one): the newer delivery
    // covers it. Keys only ever follow the roster their generation was minted for (§1.9).
    const current = () => !this.closed && this.devices.get(peer) === to && rot === this.rot;
    if (to.rot2 && !rot.acks.has(peer)) rot.acks.set(peer, { device_id: to.device_id, state: 'SEALING', sends: 0 });
    let sealed: string | undefined;
    try {
      sealed = await this.crypto.seal({ user_id: to.user_id, device_id: to.device_id }, key);
    } catch (e) {
      settled?.();
      // Nothing else resends while the roster stands still, so a failed seal is retried.
      if (tries > 1 && current()) {
        await sleep(this.limits.retryMs);
        if (current()) return this.deliver(peer, tries - 1, answer);
        return;
      }
      if (current()) {
        this.failAck(peer, rot);
        this.notSealed(peer, to, rot);
        this.event({ kind: 'call_key_seal_failed', peer, generation: rot.generation });
      }
      this.onError(e);
      return;
    }
    settled?.();
    if (!current()) return;
    if (!sealed) {
      // Not on its user's signed list: no key, no error, recorded (§5.2 test 3).
      this.failAck(peer, rot);
      this.notSealed(peer, to, rot);
      this.event({ kind: 'call_key_no_device', peer, generation: rot.generation });
      return;
    }
    const send = () => {
      if (!current()) return;
      this.signal(peer, { v: 1, t: 'key', sealed: sealed! });
      this.outgoing(peer, to, rot);
      this.sent(peer, to, rot);
    };
    if (rot.open) rot.ready.push(send);
    else send();
  }

  private failAck(peer: string, rot: Rotation): void {
    const a = rot.acks.get(peer);
    if (a && a.state === 'SEALING') {
      a.state = 'FAILED';
      this.maybeSecondKeyframe(rot);
    }
  }

  /** A key went to a rot2 device: SENT(1), and a resend if no ack comes in time (§1.4). */
  private sent(peer: string, to: DeviceRecord, rot: Rotation): void {
    const a = rot.acks.get(peer);
    if (!to.rot2 || !a || a.device_id !== to.device_id || a.state !== 'SEALING') return;
    a.state = 'SENT';
    a.sends = 1;
    this.awaitAck(peer, to, rot, a);
  }

  private awaitAck(peer: string, to: DeviceRecord, rot: Rotation, a: Ack): void {
    a.timer = setTimeout(() => {
      a.timer = undefined;
      if (rot !== this.rot || this.closed || a.state !== 'SENT' || this.devices.get(peer) !== to) return;
      if (a.sends >= this.limits.sends) {
        a.state = 'UNACKED';
        this.undelivered.set(peer, 'unconfirmed');
        this.event({ kind: 'call_key_unacked', peer, generation: rot.generation });
        this.maybeSecondKeyframe(rot);
        return;
      }
      // A resend re-seals (a new Olm message for the same key), never replays the ciphertext.
      void this.reseal(peer, to, rot, a);
    }, this.limits.ackTimeout * 2 ** (a.sends - 1));
  }

  private async reseal(peer: string, to: DeviceRecord, rot: Rotation, a: Ack): Promise<void> {
    const key: CallKey = { room_id: this.roomId, call_id: this.callId, generation: rot.generation, key: b64(rot.raw), gone: this.gone };
    let sealed: string | undefined;
    try {
      sealed = await this.crypto.seal({ user_id: to.user_id, device_id: to.device_id }, key);
    } catch {
      sealed = undefined;
    }
    if (rot !== this.rot || this.closed || a.state !== 'SENT' || this.devices.get(peer) !== to) return;
    if (!sealed) {
      a.state = 'FAILED';
      // An earlier copy went out, so the peer may have it.
      this.undelivered.set(peer, 'unconfirmed');
      this.event({ kind: 'call_key_seal_failed', peer, generation: rot.generation });
      this.maybeSecondKeyframe(rot);
      return;
    }
    this.signal(peer, { v: 1, t: 'key', sealed });
    a.sends++;
    this.awaitAck(peer, to, rot, a);
  }

  /**
   * An ack never mints, sends or switches a key (§1.4). A valid one names our current
   * generation and the peer's current rot2 device record, which must be waiting in SENT; it
   * stops that record's resends and may ask for a key frame. Anything else is ignored.
   */
  private onAck(peer: string, w: { generation: number; device_id: string }): void {
    const rot = this.rot;
    const to = this.devices.get(peer);
    // Any ack of our current generation from the current record answers a probe: it is the
    // device in use, and the candidate that caused the probe is dropped.
    const p = this.probes.get(peer);
    if (p && rot && to && w.generation === rot.generation && w.device_id === p.device_id && to.device_id === p.device_id) {
      p.alive = true;
      this.dropCandidate(peer);
    }
    const a = rot?.acks.get(peer);
    if (!rot || !to?.rot2 || !a || w.generation !== rot.generation || w.device_id !== to.device_id || a.device_id !== to.device_id) return;
    // For trouble(): nobody can have a key that never went out, whatever they say.
    if (this.wentOut.get(peer) === rot) this.undelivered.delete(peer);
    if (a.state === 'UNACKED') {
      a.state = 'ACKED';
      this.event({ kind: 'call_key_acked_late', peer, generation: rot.generation });
      return;
    }
    if (a.state !== 'SENT') return;
    a.state = 'ACKED';
    clearTimeout(a.timer);
    a.timer = undefined;
    if (rot.switched) this.keyframe(rot);
    this.maybeSecondKeyframe(rot);
  }

  /** The first key frame of a rotation: at the first valid ack, or at KF_DEADLINE. */
  private keyframe(rot: Rotation): void {
    if (rot !== this.rot || this.closed || !rot.switched || rot.keyframes > 0) return;
    clearTimeout(rot.kfTimer);
    rot.keyframes = 1;
    rot.firstKeyframe = Date.now();
    this.frames.keyframe?.();
    this.event({ kind: 'call_key_keyframe', generation: rot.generation, n: 1 });
    this.maybeSecondKeyframe(rot);
  }

  /**
   * One request per key to the page's senders, however many people come and go: when every member
   * in the call has the key or is given up on, at the latest KF_DEADLINE after the switch. A key
   * frame before that is lost on whoever cannot open it yet, also a peer that has not named its
   * device, and Chromium's encoded streams then stand still for 3 s.
   */
  private askSenders(rot: Rotation, due = false): void {
    if (rot !== this.rot || this.closed || !rot.switched || rot.asked) return;
    const done = (s?: AckState) => s === 'ACKED' || s === 'UNACKED' || s === 'FAILED';
    if (!due && ![...this.members.keys()].every((p) => done(rot.acks.get(p)?.state))) return;
    clearTimeout(rot.askTimer);
    rot.asked = true;
    this.frames.askSenders?.();
  }

  /**
   * The second and last: once every ack-capable device is final (ACKED, UNACKED or FAILED) and
   * at least one acked, if that is more than kfGap after the first. With no ack at all there is
   * exactly one, at the deadline.
   */
  private maybeSecondKeyframe(rot: Rotation): void {
    this.askSenders(rot);
    if (rot !== this.rot || this.closed || rot.keyframes !== 1) return;
    const acks = [...rot.acks.values()];
    if (!acks.some((a) => a.state === 'ACKED') || acks.some((a) => a.state === 'SEALING' || a.state === 'SENT')) return;
    rot.keyframes = 2;
    if (Date.now() - rot.firstKeyframe <= this.limits.kfGap) return;
    this.frames.keyframe?.();
    this.event({ kind: 'call_key_keyframe', generation: rot.generation, n: 2 });
  }
}
