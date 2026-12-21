// Call key rotation v2 §5.4: old and new clients, exact interop proofs. "Old" is the pinned
// KyMessages-Native 47a4f16 code in src/rtc-legacy; "new" is this tree.
import { createHash } from 'node:crypto';
import { readFileSync } from 'node:fs';
import { KeyProviderEvent } from 'livekit-client';
import { afterEach, beforeAll, describe, expect, it, vi } from 'vitest';
import type { CallKey } from '../crypto/engine';
import { CallKeys as LegacyKeys, KeyFanout as LegacyFanout, type CallCrypto } from '../rtc-legacy/callE2EE';
import { SfuKeys as LegacySfuKeys } from '../rtc-legacy/sfuE2EE';
import { CallKeys, KeyFanout } from './callE2EE';
import vectors from './call-key-rotation-vectors.json';
import { frameKey, openFrame } from './frameCrypto';
import { SfuKeys } from './sfuE2EE';
import { legacyStreamsBrowser, Net, Sink, unb64 } from './rotation.testkit';
import { CallFrames } from './callE2EE';
import { CallFrames as LegacyFrames } from '../rtc-legacy/callE2EE';

beforeAll(legacyStreamsBrowser);
afterEach(() => vi.useRealTimers());

describe('§5.4 legacy fixtures', () => {
  // git rev-parse 47a4f16:web/src/rtc/<file>
  const pinned: Record<string, string> = {
    'callE2EE.ts': '65107d43eb869f453de2048e173e405c6253a223',
    'frameCrypto.ts': '3777dea0ff6800eec9c3fbf692dcd7e5b0ea8911',
    'sfuE2EE.ts': '9d980e92f67d9668a3000dfbff7e61cc8d94ddc3',
  };
  for (const [file, blob] of Object.entries(pinned)) {
    it(`rtc-legacy/${file} is the 47a4f16 blob`, () => {
      // Vitest runs from web/.
      const bytes = readFileSync(`src/rtc-legacy/${file}`);
      const sha = createHash('sha1').update(`blob ${bytes.byteLength}\0`).update(bytes).digest('hex');
      expect(sha).toBe(blob);
    });
  }
});

type Step = { deliver?: { peer: string; generation: number; key: string }; installed?: boolean; frame?: { peer: string; generation: number; data: string }; opens?: boolean };

/**
 * One receiver (new or old CallKeys) behind a frame cipher and an SFU key provider, fed the
 * transcript's keys as a sender's sealed messages. Each delivery follows a member joining, as a
 * real rotation does, so the new receiver has earned the budget an honest sender needs (§1.5).
 */
async function replay(version: 'new' | 'old', steps: Step[], receiver: 'p2p' | 'sfu') {
  const crypto: CallCrypto = {
    deviceId: 'DEV_RECEIVER',
    seal: async () => undefined,
    open: async (_user, sealed) => JSON.parse(sealed) as CallKey,
  };
  const sink = new Sink(version === 'new' ? new CallFrames() : new LegacyFrames());
  const sfu = version === 'new' ? await SfuKeys.create('self') : await LegacySfuKeys.create('self');
  // What LiveKit's key handler would hold: per participant, the raw key in each slot.
  const slots = new Map<string, Map<number, Uint8Array>>();
  let lastRaw: Uint8Array | undefined;
  sfu.on(KeyProviderEvent.SetKey, (info: { key: CryptoKey; participantIdentity?: string; keyIndex?: number }) => {
    if (!info.participantIdentity || info.participantIdentity === 'self' || !lastRaw) return;
    const ring = slots.get(info.participantIdentity) ?? new Map<number, Uint8Array>();
    slots.set(info.participantIdentity, ring);
    ring.set(info.keyIndex!, lastRaw);
  });
  const fan = version === 'new' ? new KeyFanout(sink) : new LegacyFanout(sink);
  await fan.attach(sfu);
  const setPeerKey = fan.setPeerKey.bind(fan);
  fan.setPeerKey = (peer: string, index: number, raw: Uint8Array) => { lastRaw = raw; return setPeerKey(peer, index, raw); };
  const Keys = version === 'new' ? CallKeys : LegacyKeys;
  const keys = new Keys('call_v', 'room_v', crypto, fan, () => undefined, () => undefined) as CallKeys;
  await keys.start();
  const members = new Map([['old', 'u_old'], ['new', 'u_new']]);
  await keys.setMembers(new Map(members));
  // A rotation v2 sender says so in its hello; an old one does not.
  await keys.onSignal('new', { v: 1, t: 'device', device_id: 'DEV_NEW_SENDER', caps: ['rot2'] });
  await keys.onSignal('old', { v: 1, t: 'device', device_id: 'DEV_OLD_SENDER' });
  let joins = 0;
  const results: { installed?: boolean; opens?: boolean }[] = [];
  for (const s of steps) {
    if (s.deliver) {
      members.set(`joiner${joins++}`, 'u_joiner');
      await keys.setMembers(new Map(members));
      const before = sink.peers.get(s.deliver.peer)?.at(-1);
      const key: CallKey = { room_id: 'room_v', call_id: 'call_v', generation: s.deliver.generation, key: s.deliver.key, gone: [] };
      await keys.onSignal(s.deliver.peer, { v: 1, t: 'key', sealed: JSON.stringify(key) });
      await new Promise((r) => setTimeout(r, 0));
      const after = sink.peers.get(s.deliver.peer)?.at(-1);
      results.push({ installed: after === s.deliver.generation && after !== before });
    } else if (s.frame) {
      const data = unb64(s.frame.data).buffer;
      if (receiver === 'p2p') {
        results.push({ opens: await sink.opens(s.frame.peer, data) });
      } else {
        const raw = slots.get(s.frame.peer)?.get(s.frame.generation % 16);
        const key = raw && (await frameKey(raw));
        results.push({ opens: (await openFrame((i) => (i === s.frame!.generation % 16 ? key : undefined), data, 1)) !== undefined });
      }
    }
  }
  return results;
}

describe('§5.4 shared transcripts (call-key-rotation-vectors.json)', () => {
  for (const t of vectors.transcripts as { name: string; receiver: 'p2p' | 'sfu'; steps: Step[] }[]) {
    for (const version of ['new', 'old'] as const) {
      it(`${t.name}: ${version} receiver`, async () => {
        const got = await replay(version, t.steps, t.receiver);
        const want = t.steps.map((s) => (s.deliver ? { installed: s.installed } : { opens: s.opens }));
        expect(got).toEqual(want);
      });
    }
  }
});

/** A P2P call of new and old clients, each with the others' keys. */
async function mixed(spec: Record<string, 'new' | 'old'>) {
  const net = new Net();
  for (const [p, v] of Object.entries(spec)) net.add(p, `u_${p}`, `DEV_${p.toUpperCase()}_000`, undefined, v === 'old');
  await Promise.all([...net.parts.values()].map((p) => p.keys.start()));
  net.roster(Object.keys(spec));
  await net.settle();
  return net;
}

async function everyPairOpens(net: Net, peers: string[]) {
  for (const s of peers) {
    for (const r of peers) {
      if (s === r) continue;
      const frame = await net.parts.get(s)!.sink.encrypt();
      expect({ s, r, opens: await net.parts.get(r)!.sink.opens(s, frame) }).toEqual({ s, r, opens: true });
    }
  }
}

describe('§5.4 mixed calls', () => {
  it('6. old and new clients in one call: after a join and a departure every pair opens the other\'s frames', async () => {
    const net = await mixed({ a: 'new', b: 'old', c: 'new', d: 'old' });
    await everyPairOpens(net, ['a', 'b', 'c', 'd']);
    net.add('e', 'u_e', 'DEV_E_000');
    await net.parts.get('e')!.keys.start();
    net.roster(['a', 'b', 'c', 'd', 'e']);
    await net.settle();
    await everyPairOpens(net, ['a', 'b', 'c', 'd', 'e']);
    net.roster(['a', 'b', 'c', 'e']);
    await net.settle();
    await everyPairOpens(net, ['a', 'b', 'c', 'e']);
    // New senders stayed in slot 1; the old one moved.
    for (const p of ['a', 'c']) for (const s of net.parts.get(p)!.sink.sends) expect(s.generation % 16).toBe(1);
    expect(net.parts.get('b')!.sink.sends.map((s) => s.generation)).toEqual([1, 2, 3, 4]);
  });

  it('7. a new receiver never refuses an honest old sender\'s +1 sequence through 40 roster updates, some superseded', async () => {
    const net = await mixed({ old: 'old', r: 'new', s: 'new' });
    for (let i = 0; i < 40; i++) {
      net.add(`j${i}`, `u_j${i}`, `DEV_J${i}_0000`);
      const peers = ['old', 'r', 's', `j${i}`];
      // Every other update lands before the previous one's rotation finished (superseded).
      net.roster(peers, ['old', 'r', 's']);
      if (i % 2 === 1) await net.settle();
    }
    await net.settle();
    const r = net.parts.get('r')!;
    expect(r.events.filter((e) => e.kind === 'call_key_refused')).toEqual([]);
    expect(await r.sink.opens('old', await net.parts.get('old')!.sink.encrypt())).toBe(true);
  });

  it('8. old receivers given ack, caps and have behave exactly as without them; an old sender never jumps', async () => {
    const withExtras = await mixed({ a: 'old', b: 'old' });
    const plain = await mixed({ a: 'old', b: 'old' });
    for (const [net, extras] of [[withExtras, true], [plain, false]] as const) {
      const a = net.parts.get('a')!;
      await a.keys.onSignal('b', { v: 1, t: 'device', device_id: 'DEV_B_000', ...(extras ? { caps: ['rot2'], have: 9999 } : {}) });
      if (extras) await a.keys.onSignal('b', { v: 1, t: 'ack', generation: 2, device_id: 'DEV_B_000' });
      await net.settle();
    }
    const view = (net: Net) => ({ sends: net.parts.get('a')!.sink.log, sealed: net.parts.get('a')!.sealed });
    expect(view(withExtras)).toEqual(view(plain));
  });

  it('8. a new sender with only old receivers never waits on or resends for acks', async () => {
    vi.useFakeTimers({ toFake: ['setTimeout', 'clearTimeout', 'setInterval', 'clearInterval', 'Date'] });
    const step = async (ms: number) => { for (let t = 0; t < ms; t += 50) { await vi.advanceTimersByTimeAsync(50); for (let i = 0; i < 5; i++) await new Promise((r) => setImmediate(r)); } };
    const net = new Net();
    net.add('a', 'u_a', 'DEV_A_000');
    for (const p of ['b', 'c']) net.add(p, `u_${p}`, `DEV_${p.toUpperCase()}_000`, undefined, true);
    for (const p of net.parts.values()) void p.keys.start();
    void net.roster(['a', 'b', 'c']);
    await step(10_000);
    const a = net.parts.get('a')!;
    const g = a.keys.currentGeneration;
    expect(a.sink.sends.at(-1)!.generation).toBe(g);
    expect(net.keysSent('a', 'b').filter((x) => x === g)).toHaveLength(1);
    expect(a.events.filter((e) => e.kind === 'call_key_unacked')).toEqual([]);
    expect(net.sent('ack')).toEqual([]);
  });
});
