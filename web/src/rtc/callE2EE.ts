// Call end-to-end encryption (E6, spec §7): each participant's own call key, sealed over Olm to
// each other member's device on the `e2ee_key` signal, and the frame transforms that use it.
import { applyMessage, FrameCipher, frameKey, type FrameOptions, type MediaKind, type WorkerMessage } from './frameCrypto';

import type { CallKey } from '../crypto/engine';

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

/** Where a call's keys in force go: the P2P frame worker, and LiveKit's while on the SFU. */
export interface KeySink {
  setSendKey(index: number, raw: Uint8Array): Promise<void>;
  /** Nothing readable is sent until the next setSendKey. */
  suspendSend(): void;
  setPeerKey(peer: string, index: number, raw: Uint8Array): Promise<void>;
  dropPeer(peer: string): void;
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
}

/** Frame transforms for one call's peer connections, in a worker where the browser allows. */
export class CallFrames implements KeySink {
  private readonly worker: Worker | undefined;
  private readonly local: FrameCipher | undefined;
  private readonly attached = new WeakSet<object>();

  constructor() {
    if (scriptTransform()) {
      this.worker = new Worker(new URL('./frameWorker.ts', import.meta.url), { type: 'module' });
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

  /**
   * Puts every sender and receiver of pc behind the cipher. Throws when one cannot be, so the
   * caller never negotiates (and so never sends) media around it.
   */
  guard(pc: RTCPeerConnection, peer: string): void {
    for (const t of pc.getTransceivers()) {
      const kind = t.receiver.track.kind as MediaKind;
      if (kind === 'video' && !this.attached.has(t.sender)) onlyVP8(t);
      this.attach(t.sender, { side: 'send', peer, kind });
      this.attach(t.receiver, { side: 'recv', peer, kind });
    }
  }

  private attach(end: LegacySender | LegacyReceiver, opts: FrameOptions): void {
    if (this.attached.has(end)) return;
    const Ctor = scriptTransform();
    if (this.worker && Ctor) {
      (end as { transform: unknown }).transform = new Ctor(this.worker, opts);
    } else if (this.local && end.createEncodedStreams) {
      const { readable, writable } = end.createEncodedStreams();
      void readable.pipeThrough(this.local.stream(opts)).pipeTo(writable).catch(() => undefined);
    } else {
      throw new Error(UNSUPPORTED_BROWSER);
    }
    this.attached.add(end);
  }

  close(): void {
    this.worker?.terminate();
  }
}

/** Departed peers named in our key, newest last (engine.ts caps `gone` at 64). */
const GONE = 64;

// `ask` names departed peers a receiver still needs a sender's current key to exclude.
type Wire = { v: 1; t: 'device'; device_id: string } | { v: 1; t: 'key'; sealed: string } | { v: 1; t: 'ask'; gone: string[] };

function parseWire(data: unknown): Wire | undefined {
  if (typeof data !== 'object' || data === null) return undefined;
  const d = data as Record<string, unknown>;
  if (d.v !== 1) return undefined;
  if (d.t === 'device' && typeof d.device_id === 'string' && /^[A-Za-z0-9_-]{8,64}$/.test(d.device_id)) return { v: 1, t: 'device', device_id: d.device_id };
  if (d.t === 'key' && typeof d.sealed === 'string' && d.sealed.length <= 8192) return { v: 1, t: 'key', sealed: d.sealed };
  if (d.t === 'ask' && Array.isArray(d.gone) && d.gone.length > 0 && d.gone.length <= GONE &&
    d.gone.every((g) => typeof g === 'string' && g.length > 0 && g.length <= 64)) return { v: 1, t: 'ask', gone: d.gone as string[] };
  return undefined;
}

/**
 * This participant's call key for one call: minted at join, sealed to each member peer's device
 * when that peer names it, and replaced whenever anyone joins or leaves, before any await, so a
 * key reaches only peers that were members all the time it was current, and never one its `gone`
 * or an answer names. Peers' keys are accepted only through CallCrypto.open.
 *
 * A departure suspends both directions at once, before any await: nothing is sent until our
 * replacement key is in use, and a remaining peer's frames open only under a key that names
 * the departed peers in `gone`, so never under a key they hold. Its `gone` holds at most 64, so
 * the receiver asks for the rest by name; the sender answers with its current key naming them
 * once none is its member, and the receiver adds up every name its current key was sent with.
 */
const RETRY_MS = 1000;

export class CallKeys {
  private generation = 0;
  private raw = new Uint8Array(32);
  private gone: string[] = [];
  private readonly devices = new Map<string, { user_id: string; device_id: string }>();
  private readonly members = new Map<string, string>();
  // Each peer's newest key, the names it has had, and the generation installed.
  private readonly latest = new Map<string, CallKey>();
  private readonly named = new Map<string, Set<string>>();
  private readonly taken = new Map<string, number>();
  // Peers that left this call and are not back (-> user, '' once under two users). Every key
  // taken from anyone must name them all: a peer that has not seen one go may still send it keys.
  private readonly departed = new Map<string, string>();
  // A peer's device named before the roster names the peer (signals can overtake call state).
  private readonly early = new Map<string, string>();
  private closed = false;

  constructor(
    readonly callId: string,
    private readonly roomId: string,
    private readonly crypto: CallCrypto,
    private readonly frames: KeySink,
    private readonly signal: (peer: string, data: Wire) => void,
    private readonly onError: (e: unknown) => void,
  ) {}

  /** Mints the first key; resolves once frames can be sent. */
  start(): Promise<void> {
    return this.rotate(false);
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
    for (const peer of left.size > 0 ? this.members.keys() : []) {
      this.frames.dropPeer(peer);
      this.taken.delete(peer);
    }
    // A peer back as the same user is entitled to any key again, so none need exclude it.
    for (const [peer, user] of joined) if (this.departed.get(peer) === user) this.departed.delete(peer);
    let rotation: Promise<void> | undefined;
    if (left.size > 0 || joined.length > 0) {
      // Its key may already name the departure (it saw it first), or need not any more.
      for (const peer of this.members.keys()) void this.check(peer);
      // Our next key goes to the peers in `now`, so it never names one of them.
      this.gone = [...this.gone, ...left.keys()].filter((p) => !now.has(p)).slice(-GONE);
      rotation = this.rotate(left.size > 0);
    }
    const hellos: Promise<void>[] = [];
    for (const [peer, user] of joined) {
      this.members.set(peer, user);
      // Ask for the peer's key, and say where ours can go.
      this.signal(peer, { v: 1, t: 'device', device_id: this.crypto.deviceId });
      const device = this.early.get(peer);
      // Only the hellos used here go: one from a peer the roster names later still counts (M10).
      this.early.delete(peer);
      if (device) hellos.push(this.onSignal(peer, { v: 1, t: 'device', device_id: device }));
    }
    await Promise.all([...hellos, rotation]);
  }

  async onSignal(peer: string, data: unknown): Promise<void> {
    const w = parseWire(data);
    const user = this.members.get(peer);
    if (this.closed || !w) return;
    if (!user) {
      if (w.t === 'device' && this.early.size < 64) this.early.set(peer, w.device_id);
      return;
    }
    if (w.t === 'device') {
      // Our own hello may have reached the peer before it listened: the first one heard from a
      // peer is answered once with ours, so either side's hello is enough.
      if (!this.devices.has(peer)) this.signal(peer, { v: 1, t: 'device', device_id: this.crypto.deviceId });
      this.devices.set(peer, { user_id: user, device_id: w.device_id });
      await this.deliver(peer);
      return;
    }
    if (w.t === 'ask') {
      // Our current key was minted after our last roster change and went only to members.
      if (w.gone.every((p) => !this.members.has(p))) await this.deliver(peer, 3, w.gone);
      return;
    }
    const k = await this.crypto.open(user, w.sealed);
    if (k.call_id !== this.callId || k.room_id !== this.roomId || !Number.isInteger(k.generation) || unb64(k.key).byteLength !== 32) return;
    if (this.closed || this.members.get(peer) !== user) return;
    // Only a newer key: an older one may be held by a peer that has since left. The same key
    // again (an answer to an ask) adds to the names it has had.
    const newest = this.latest.get(peer);
    if (newest && (k.generation < newest.generation || (k.generation === newest.generation && k.key !== newest.key))) return;
    if (newest?.generation === k.generation) {
      for (const p of k.gone) this.named.get(peer)?.add(p);
    } else {
      this.latest.set(peer, k);
      this.named.set(peer, new Set(k.gone));
    }
    await this.check(peer);
  }

  /** The worker outlives the call: its key, held by this call's peers, is not used again. */
  close(): void {
    this.closed = true;
    this.frames.suspendSend();
    for (const peer of this.members.keys()) this.frames.dropPeer(peer);
  }

  private forget(peer: string): void {
    this.members.delete(peer);
    this.devices.delete(peer);
    this.latest.delete(peer);
    this.named.delete(peer);
    this.taken.delete(peer);
    this.frames.dropPeer(peer);
  }

  /**
   * Installs the peer's newest key once it has named every departed peer, in any order; else
   * asks for up to 64 of the rest.
   */
  private async check(peer: string): Promise<void> {
    const k = this.latest.get(peer);
    if (!k || this.taken.get(peer) === k.generation) return;
    const named = this.named.get(peer)!;
    const missing = [...this.departed.keys()].filter((p) => !named.has(p));
    if (missing.length > 0) {
      this.signal(peer, { v: 1, t: 'ask', gone: missing.slice(0, GONE) });
      return;
    }
    this.taken.set(peer, k.generation);
    await this.frames.setPeerKey(peer, k.generation, unb64(k.key));
  }

  private async rotate(suspend: boolean): Promise<void> {
    this.generation++;
    this.raw = crypto.getRandomValues(new Uint8Array(32));
    const generation = this.generation;
    const raw = this.raw;
    // After a departure nothing more goes out under the key the departed peer holds. The peers
    // get the new key first, so its frames open on arrival; then it is used.
    if (suspend) this.frames.suspendSend();
    await Promise.all([...this.devices.keys()].map((p) => this.deliver(p)));
    if (generation === this.generation && !this.closed) await this.frames.setSendKey(generation, raw);
  }

  /** `answer`: the departed peers an ask named, instead of our own `gone`. */
  private async deliver(peer: string, tries = 3, answer?: string[]): Promise<void> {
    const to = this.devices.get(peer);
    if (!to) return;
    const key: CallKey = { room_id: this.roomId, call_id: this.callId, generation: this.generation, key: b64(this.raw), gone: answer ?? this.gone };
    // A newer key or the peer gone meanwhile (any roster change mints one): the newer delivery covers it.
    const current = () => !this.closed && this.devices.get(peer) === to && key.generation === this.generation;
    try {
      const sealed = await this.crypto.seal(to, key);
      if (sealed && current()) this.signal(peer, { v: 1, t: 'key', sealed });
    } catch (e) {
      // Nothing else resends while the roster stands still, so a failed seal is retried.
      if (tries > 1 && current()) {
        await new Promise((r) => setTimeout(r, RETRY_MS));
        if (current()) return this.deliver(peer, tries - 1, answer);
        return;
      }
      this.onError(e);
    }
  }
}
