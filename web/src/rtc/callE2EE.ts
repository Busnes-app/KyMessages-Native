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

/** Frame transforms for one call's peer connections, in a worker where the browser allows. */
export class CallFrames {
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

  async setSendKey(index: number, raw: Uint8Array): Promise<void> {
    this.post({ op: 'send', index, key: await frameKey(raw) });
  }

  async setPeerKey(peer: string, index: number, raw: Uint8Array): Promise<void> {
    this.post({ op: 'peer', peer, index, key: await frameKey(raw) });
  }

  dropPeer(peer: string): void {
    this.post({ op: 'drop', peer });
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

type Wire = { v: 1; t: 'device'; device_id: string } | { v: 1; t: 'key'; sealed: string };

function parseWire(data: unknown): Wire | undefined {
  if (typeof data !== 'object' || data === null) return undefined;
  const d = data as Record<string, unknown>;
  if (d.v !== 1) return undefined;
  if (d.t === 'device' && typeof d.device_id === 'string' && /^[A-Za-z0-9_-]{8,64}$/.test(d.device_id)) return { v: 1, t: 'device', device_id: d.device_id };
  if (d.t === 'key' && typeof d.sealed === 'string' && d.sealed.length <= 8192) return { v: 1, t: 'key', sealed: d.sealed };
  return undefined;
}

/**
 * This participant's call key for one call: minted at join, sealed to each member peer's device
 * when that peer names it, and replaced when anyone leaves, so a departed participant cannot read
 * what is sent after. Peers' keys are accepted only through CallCrypto.open.
 */
export class CallKeys {
  private generation = 0;
  private raw = new Uint8Array(32);
  private readonly devices = new Map<string, { user_id: string; device_id: string }>();
  private readonly members = new Map<string, string>();
  // A peer's device named before the roster names the peer (signals can overtake call state).
  private readonly early = new Map<string, string>();
  private closed = false;

  constructor(
    readonly callId: string,
    private readonly roomId: string,
    private readonly crypto: CallCrypto,
    private readonly frames: Pick<CallFrames, 'setSendKey' | 'setPeerKey' | 'dropPeer'>,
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
    let left = false;
    for (const [peer, user] of this.members) {
      if (now.get(peer) === user) continue;
      this.members.delete(peer);
      this.devices.delete(peer);
      this.frames.dropPeer(peer);
      left = true;
    }
    const named: Promise<void>[] = [];
    for (const [peer, user] of now) {
      if (this.members.has(peer)) continue;
      this.members.set(peer, user);
      // Ask for the peer's key, and say where ours can go.
      this.signal(peer, { v: 1, t: 'device', device_id: this.crypto.deviceId });
      const device = this.early.get(peer);
      if (device) named.push(this.onSignal(peer, { v: 1, t: 'device', device_id: device }));
    }
    this.early.clear();
    await Promise.all(named);
    if (left) await this.rotate(true);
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
    const k = await this.crypto.open(user, w.sealed);
    const raw = k.call_id === this.callId && k.room_id === this.roomId && Number.isInteger(k.generation) ? unb64(k.key) : undefined;
    if (!raw || raw.byteLength !== 32 || this.closed || this.members.get(peer) !== user) return;
    await this.frames.setPeerKey(peer, k.generation, raw);
  }

  close(): void {
    this.closed = true;
    for (const peer of this.members.keys()) this.frames.dropPeer(peer);
  }

  private async rotate(share: boolean): Promise<void> {
    this.generation++;
    this.raw = crypto.getRandomValues(new Uint8Array(32));
    const generation = this.generation;
    const raw = this.raw;
    // The peers get the new key first, so its frames open on arrival; then it is used.
    if (share) await Promise.all([...this.devices.keys()].map((p) => this.deliver(p)));
    if (generation === this.generation) await this.frames.setSendKey(generation, raw);
  }

  private async deliver(peer: string): Promise<void> {
    const to = this.devices.get(peer);
    if (!to) return;
    const key: CallKey = { room_id: this.roomId, call_id: this.callId, generation: this.generation, key: b64(this.raw) };
    try {
      const sealed = await this.crypto.seal(to, key);
      // A newer key, or the peer gone, while sealing: the newer delivery covers it.
      if (sealed && !this.closed && this.devices.get(peer) === to && key.generation === this.generation) this.signal(peer, { v: 1, t: 'key', sealed });
    } catch (e) {
      this.onError(e);
    }
  }
}
