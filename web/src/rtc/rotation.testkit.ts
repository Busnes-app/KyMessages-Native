// Test kit for call key rotation v2 (docs/superpowers/specs/2026-12-19-call-key-rotation-v2-design.md):
// real CallKeys over a scriptable relay, each with the real CallFrames on the encoded-streams path
// (its FrameCipher runs on the page, so the send barrier B is the cut itself). Test-only.
import { vi } from 'vitest';
import type { CallKey } from '../crypto/engine';
import { CallFrames, CallKeys, type CallCrypto, type KeyEvent, type KeySink, type RotationLimits } from './callE2EE';
import { FrameCipher, openFrame, frameKey } from './frameCrypto';
import { CallFrames as LegacyFrames, CallKeys as LegacyKeys } from '../rtc-legacy/callE2EE';

export const unb64 = (s: string) => Uint8Array.from(atob(s), (c) => c.charCodeAt(0));

/** Makes CallFrames take the encoded-streams path (no worker) for the rest of the test file. */
export function legacyStreamsBrowser(): void {
  vi.stubGlobal('RTCRtpScriptTransform', undefined);
  vi.stubGlobal('RTCRtpSender', class { createEncodedStreams() { return undefined; } });
}

export interface Msg { from: string; to: string; data: Record<string, unknown> }
export type Rule = (m: Msg) => 'pass' | 'drop' | number;

/** A sealed key as the fake Olm side makes it: JSON naming its sender and recipient device. */
interface Sealed { from: string; to: string; key: CallKey }

/** Wraps the real CallFrames, recording every call CallKeys makes, and can be made to fail. */
export class Sink implements KeySink {
  /** The real CallFrames, or the pinned legacy one (rtc-legacy, 47a4f16) for an old client. */
  constructor(readonly frames: CallFrames | LegacyFrames = new CallFrames()) {}
  readonly log: string[] = [];
  readonly sends: { generation: number; raw: Uint8Array }[] = [];
  readonly peers = new Map<string, number[]>();
  keyframes = 0;
  failSend: Error | undefined;
  failSuspend: Error | undefined;

  get cipher(): FrameCipher {
    return (this.frames as unknown as { local: FrameCipher }).local;
  }

  setSendKey(index: number, raw: Uint8Array): Promise<void> {
    if (this.failSend) return Promise.reject(this.failSend);
    this.log.push(`send ${index}`);
    this.sends.push({ generation: index, raw });
    return this.frames.setSendKey(index, raw);
  }

  suspendSend(): void {
    if (this.failSuspend) throw this.failSuspend;
    this.log.push('suspend');
    this.frames.suspendSend();
  }

  setPeerKey(peer: string, index: number, raw: Uint8Array): Promise<void> {
    this.log.push(`peer ${peer} ${index}`);
    this.peers.set(peer, [...(this.peers.get(peer) ?? []), index]);
    return this.frames.setPeerKey(peer, index, raw);
  }

  dropPeer(peer: string): void {
    this.log.push(`drop ${peer}`);
    this.peers.delete(peer);
    this.frames.dropPeer(peer);
  }

  keyframe(): void {
    this.keyframes++;
  }

  /** Requests to the page's own senders. */
  asked = 0;
  askSenders(): void {
    this.asked++;
  }

  /** One audio frame from our sender: its bytes, or undefined when nothing readable went out. */
  async encrypt(n = 0): Promise<ArrayBuffer | undefined> {
    const out = await this.cipher.transform({ side: 'send', peer: 'x', kind: 'audio' }, { data: new Uint8Array([0xf8, n & 0xff, (n >> 8) & 0xff, 1, 2, 3]).buffer });
    return out?.data;
  }

  /** Whether a frame from peer opens here. */
  async opens(peer: string, data: ArrayBuffer | undefined): Promise<boolean> {
    if (!data) return false;
    return (await this.cipher.transform({ side: 'recv', peer, kind: 'audio' }, { data: data.slice(0) })) !== undefined;
  }
}

/** The generation whose key opens a frame, from the keys a sender installed, or 'none'. */
export async function keyOf(sink: Sink, data: ArrayBuffer | undefined): Promise<number | 'dropped' | 'none'> {
  if (!data) return 'dropped';
  for (const { generation, raw } of [...sink.sends].reverse()) {
    const key = await frameKey(raw);
    if (await openFrame(() => key, data, 1)) return generation;
  }
  return 'none';
}

export interface Part {
  peer: string;
  user: string;
  device: string;
  keys: CallKeys;
  sink: Sink;
  events: KeyEvent[];
  errors: unknown[];
  fatal: unknown[];
  restarts: number;
  /** Each seal this participant made: recipient device and generation, in order. */
  sealed: { device: string; generation: number }[];
  /** Replaces the fake seal (hang, fail, refuse); called with the default. */
  sealWith?: (to: { user_id: string; device_id: string }, key: CallKey, real: () => Promise<string>) => Promise<string | undefined>;
}

export class Net {
  readonly parts = new Map<string, Part>();
  readonly log: Msg[] = [];
  readonly trusted = new Set<string>();
  rule: Rule = () => 'pass';
  private inflight: Promise<unknown>[] = [];

  constructor(private readonly callId = 'call_1', private readonly roomId = 'r1') {}

  /** `legacy`: an old client, running the pinned 47a4f16 CallKeys and frame cipher. */
  add(peer: string, user: string, device: string, limits?: Partial<RotationLimits>, legacy = false): Part {
    this.trusted.add(`${user}/${device}`);
    const part = { peer, user, device, events: [], errors: [], fatal: [], restarts: 0, sealed: [], sink: new Sink(legacy ? new LegacyFrames() : new CallFrames()) } as unknown as Part;
    const crypto: CallCrypto = {
      deviceId: device,
      seal: async (to, key) => {
        const real = async () => {
          part.sealed.push({ device: to.device_id, generation: key.generation });
          return JSON.stringify({ from: device, to: to.device_id, key } satisfies Sealed);
        };
        if (part.sealWith) return part.sealWith(to, key, real);
        if (!this.trusted.has(`${to.user_id}/${to.device_id}`)) return undefined;
        return real();
      },
      open: async (fromUser, sealed) => {
        const s = JSON.parse(sealed) as Sealed;
        if (!this.trusted.has(`${fromUser}/${s.from}`)) throw new Error('Call key from an unverified device');
        if (s.to !== device) throw new Error('Sealed to another device');
        return s.key;
      },
    };
    const signal = (to: string, data: unknown) => this.send(peer, to, data as Record<string, unknown>);
    if (legacy) {
      part.keys = new LegacyKeys(this.callId, this.roomId, crypto, part.sink, signal, (e) => part.errors.push(e)) as unknown as CallKeys;
      this.parts.set(peer, part);
      return part;
    }
    part.keys = new CallKeys(this.callId, this.roomId, crypto, part.sink, signal,
      (e) => part.errors.push(e), {
        onEvent: (e) => part.events.push(e),
        onFatal: (e) => part.fatal.push(e),
        onRestart: () => { part.restarts++; },
        limits,
      });
    this.parts.set(peer, part);
    return part;
  }

  send(from: string, to: string, data: Record<string, unknown>): void {
    const m: Msg = { from, to, data: JSON.parse(JSON.stringify(data)) };
    this.log.push(m);
    const r = this.rule(m);
    if (r === 'drop') return;
    const go = () => {
      const p = this.parts.get(to);
      if (p) this.track(p.keys.onSignal(from, m.data).catch((e: unknown) => p.errors.push(e)));
    };
    if (typeof r === 'number') setTimeout(go, r);
    else this.track(Promise.resolve().then(go));
  }

  track(p: Promise<unknown>): void {
    this.inflight.push(p);
  }

  /** Every listed participant applies a roster of the others. Not awaited: see settle(). */
  roster(peers: string[], only?: string[]): Promise<unknown> {
    const done: Promise<unknown>[] = [];
    for (const peer of only ?? peers) {
      const p = this.parts.get(peer)!;
      const members = new Map(peers.filter((q) => q !== peer).map((q) => [q, this.parts.get(q)!.user] as [string, string]));
      const r = p.keys.setMembers(members);
      this.track(r);
      done.push(r);
    }
    return Promise.all(done);
  }

  /** Runs every pending delivery (real timers only: anything waiting on a timer stays pending). */
  async settle(): Promise<void> {
    for (let i = 0; i < 1000; i++) {
      await new Promise((r) => setTimeout(r, 0));
      const all = this.inflight.splice(0);
      if (all.length === 0) return;
      await Promise.all(all);
    }
    throw new Error('the relay never settled');
  }

  /** Messages of one type, optionally between two peers. */
  sent(t: string, from?: string, to?: string): Msg[] {
    return this.log.filter((m) => m.data.t === t && (!from || m.from === from) && (!to || m.to === to));
  }

  /** The generations of every key `from` signalled to `to`, opened by the test. */
  keysSent(from: string, to: string): number[] {
    return this.sent('key', from, to).map((m) => (JSON.parse(m.data.sealed as string) as Sealed).key.generation);
  }
}

/** Seals a key as if `from`'s device had (for scripted senders). */
export function sealedKey(from: string, to: string, key: Partial<CallKey> & { generation: number }, raw = new Uint8Array(32).fill(key.generation & 0xff)): Record<string, unknown> {
  const k: CallKey = { room_id: 'r1', call_id: 'call_1', key: btoa(String.fromCharCode(...raw)), gone: [], ...key };
  return { v: 1, t: 'key', sealed: JSON.stringify({ from, to, key: k } satisfies Sealed) };
}
