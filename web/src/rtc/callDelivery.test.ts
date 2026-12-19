// Call key rotation v2: the batch and switch (§1.2), acknowledgements, resends and key frames
// (§1.4), and the race and delivery tests of §5.1 test 7, §5.2 tests 2–3 and §5.3.
import { afterEach, beforeAll, beforeEach, describe, expect, it, vi } from 'vitest';
import { LIMITS } from './callE2EE';
import { STALL_LIMITS } from './callStall';
import { legacyStreamsBrowser, Net, type Part } from './rotation.testkit';

beforeAll(legacyStreamsBrowser);
// Timers and Date are fake; setImmediate stays real so WebCrypto (which settles on the real event
// loop) finishes between steps.
beforeEach(() => vi.useFakeTimers({ toFake: ['setTimeout', 'clearTimeout', 'setInterval', 'clearInterval', 'Date'] }));
afterEach(() => vi.useRealTimers());

const flush = async () => {
  for (let i = 0; i < 12; i++) {
    await new Promise((r) => setImmediate(r));
    await vi.advanceTimersByTimeAsync(0);
  }
};
/** Moves fake time on by ms in 10 ms steps, letting real crypto settle at each. */
const at = async (ms: number) => {
  for (let t = 0; t < ms; t += 10) {
    await vi.advanceTimersByTimeAsync(Math.min(10, ms - t));
    await flush();
  }
};

/**
 * Lets real crypto settle, without moving fake time, until cond holds: a wait on the event, not a
 * guess at how long a loaded host takes (fails after 5,000 turns).
 */
const until = async (cond: () => boolean | Promise<boolean>, what: string) => {
  for (let i = 0; i < 5000; i++) {
    if (await cond()) return;
    await new Promise((r) => setImmediate(r));
    await vi.advanceTimersByTimeAsync(0);
  }
  throw new Error(`never happened: ${what}`);
};

async function call(peers = ['a', 'b', 'c']) {
  const net = new Net();
  for (const p of peers) net.add(p, `u_${p}`, `DEV_${p.toUpperCase()}_000`);
  for (const p of peers) void net.parts.get(p)!.keys.start();
  await flush();
  void net.roster(peers);
  await flush();
  // Let every first rotation's acks and key frames finish.
  await at(10_000);
  return net;
}

const keyframes = (p: Part, g: number) => p.events.filter((e) => e.kind === 'call_key_keyframe' && e.generation === g).length;

describe('§1.2 the batch and the switch (§5.3 test 6)', () => {
  it('signals every key sealed by the batch together, and switches when it closes', async () => {
    const net = await call(['a', 'b', 'c']);
    const a = net.parts.get('a')!;
    const delays: Record<string, number> = { DEV_B_000: 10, DEV_C_000: 300 };
    a.sealWith = (to, _k, real) => new Promise((r) => setTimeout(() => void real().then(r), delays[to.device_id] ?? 0));
    const mark = net.log.length;
    void net.roster(['a', 'b', 'c', 'd'].filter((p) => p !== 'd'), ['a']);
    net.add('d', 'u_d', 'DEV_D_000');
    void net.roster(['a', 'b', 'c', 'd'], ['a']);
    await at(100);
    // b's seal finished at 10 ms but is held for the batch.
    expect(net.log.slice(mark).filter((m) => m.data.t === 'key')).toEqual([]);
    expect(a.sink.sends.at(-1)!.generation).toBe(17);
    await at(250);
    const keys = net.log.slice(mark).filter((m) => m.data.t === 'key').map((m) => m.to);
    expect(keys.sort()).toEqual(['b', 'c']);
    expect(a.sink.sends.at(-1)!.generation).toBe(a.keys.currentGeneration);
  });

  it('closes the batch at SEAL_DEADLINE when one seal hangs, and signals the late key only if still current', async () => {
    const net = await call(['a', 'b', 'c']);
    const a = net.parts.get('a')!;
    let finish: () => void = () => undefined;
    a.sealWith = (to, _k, real) => (to.device_id === 'DEV_C_000' ? new Promise((r) => { finish = () => void real().then(r); }) : real());
    net.add('d', 'u_d', 'DEV_D_000');
    const g0 = a.keys.currentGeneration;
    void net.roster(['a', 'b', 'c', 'd'], ['a']);
    await at(LIMITS.sealDeadline - 10);
    expect(a.sink.sends.at(-1)!.generation).toBe(g0);
    await at(20);
    const g1 = a.keys.currentGeneration;
    expect(a.sink.sends.at(-1)!.generation).toBe(g1);
    expect(net.keysSent('a', 'b').at(-1)).toBe(g1);
    expect(net.keysSent('a', 'c')).not.toContain(g1);
    finish();
    await flush();
    expect(net.keysSent('a', 'c').at(-1)).toBe(g1);
    // A late seal for a superseded generation is never signalled.
    a.sealWith = (to, _k, real) => (to.device_id === 'DEV_C_000' ? new Promise((r) => { finish = () => void real().then(r); }) : real());
    void net.roster(['a', 'b', 'c'], ['a']);
    await at(LIMITS.sealDeadline + 10);
    const g2 = a.keys.currentGeneration;
    a.sealWith = undefined;
    void net.roster(['a', 'b', 'c', 'd'], ['a']);
    await at(100);
    finish();
    await flush();
    expect(net.keysSent('a', 'c')).not.toContain(g2);
  });

  it('retries a failed seal without holding the switch, then records it (§5.2 test 3)', async () => {
    const net = await call(['a', 'b', 'c']);
    const a = net.parts.get('a')!;
    a.sealWith = (to, _k, real) => (to.device_id === 'DEV_C_000' ? Promise.reject(new Error('one-time key claim failed')) : real());
    net.add('d', 'u_d', 'DEV_D_000');
    void net.roster(['a', 'b', 'c', 'd'], ['a']);
    await flush();
    const g = a.keys.currentGeneration;
    expect(a.sink.sends.at(-1)!.generation).toBe(g);
    expect(net.keysSent('a', 'b').at(-1)).toBe(g);
    await at(LIMITS.retryMs * 2 + 10);
    expect(a.events).toContainEqual({ kind: 'call_key_seal_failed', peer: 'c', generation: g });
    expect(a.errors).toHaveLength(1);
    // A retry that lands is signalled at once.
    a.sealWith = undefined;
    void net.roster(['a', 'b', 'c'], ['a']);
    await flush();
    expect(net.keysSent('a', 'c').at(-1)).toBe(a.keys.currentGeneration);
  });

  it('a device not on its user\'s list gets no key and no error, and is recorded (§5.2 test 3)', async () => {
    const net = await call(['a', 'b']);
    const a = net.parts.get('a')!;
    net.add('c', 'u_c', 'DEV_C_000');
    net.trusted.delete('u_c/DEV_C_000');
    // c's own keys are not the point here (a refuses them, as it should).
    net.rule = (m) => (m.from === 'c' && m.data.t === 'key' ? 'drop' : 'pass');
    void net.parts.get('c')!.keys.start();
    void net.roster(['a', 'b', 'c']);
    await at(100);
    expect(net.keysSent('a', 'c')).toEqual([]);
    expect(a.errors).toEqual([]);
    expect(a.events).toContainEqual({ kind: 'call_key_no_device', peer: 'c', generation: a.keys.currentGeneration });
  });

  it('a member with no hello yet gets no key until it names its device, then the current one (§5.2 test 3)', async () => {
    const net = await call(['a', 'b']);
    const a = net.parts.get('a')!;
    net.add('c', 'u_c', 'DEV_C_000');
    net.rule = (m) => (m.from === 'c' || m.to === 'c' ? 'drop' : 'pass');
    void net.roster(['a', 'b', 'c'], ['a', 'b']);
    await at(100);
    expect(net.keysSent('a', 'c')).toEqual([]);
    net.rule = () => 'pass';
    await a.keys.onSignal('c', { v: 1, t: 'device', device_id: 'DEV_C_000', caps: ['rot2'] });
    await flush();
    expect(net.keysSent('a', 'c')).toEqual([a.keys.currentGeneration]);
  });
});

describe('§1.4 acknowledgements (§5.3)', () => {
  it('No ack ever: switches at the batch, resends exactly twice at 1 s and 3 s, one key frame at KF_DEADLINE, then UNACKED (§5.3 test 4)', async () => {
    const net = await call(['a', 'b', 'c']);
    const a = net.parts.get('a')!;
    net.rule = (m) => (m.data.t === 'ack' ? 'drop' : 'pass');
    net.add('d', 'u_d', 'DEV_D_000');
    const t0 = Date.now();
    void net.roster(['a', 'b', 'c', 'd'], ['a']);
    await flush();
    const g = a.keys.currentGeneration;
    expect(a.sink.sends.at(-1)!.generation).toBe(g);
    const times: number[] = [];
    const sent = () => net.keysSent('a', 'b').filter((x) => x === g).length;
    for (let ms = 0; ms <= 8000; ms += 50) {
      const before = sent();
      await at(50);
      if (sent() > before) times.push(Date.now() - t0);
    }
    expect(sent()).toBe(3);
    expect(times[0]).toBeGreaterThanOrEqual(1000);
    expect(times[0]).toBeLessThanOrEqual(1050);
    expect(times[1]).toBeGreaterThanOrEqual(3000);
    expect(times[1]).toBeLessThanOrEqual(3100);
    expect(keyframes(a, g)).toBe(1);
    expect(a.sink.keyframes).toBeGreaterThan(0);
    expect(a.events.filter((e) => e.kind === 'call_key_unacked' && e.generation === g).map((e) => (e as { peer: string }).peer).sort()).toEqual(['b', 'c']);
    // Media keeps flowing to every receiver that installed the key.
    for (const p of ['b', 'c']) expect(await net.parts.get(p)!.sink.opens('a', await a.sink.encrypt())).toBe(true);
  });

  it('a key frame at the first ack, and a second once all are final if more than 250 ms later', async () => {
    const net = await call(['a', 'b', 'c']);
    const a = net.parts.get('a')!;
    net.rule = (m) => (m.data.t === 'ack' && m.from === 'c' ? 600 : 'pass');
    net.add('d', 'u_d', 'DEV_D_000');
    const frames0 = a.sink.keyframes;
    void net.roster(['a', 'b', 'c', 'd'], ['a']);
    await flush();
    const g = a.keys.currentGeneration;
    expect(keyframes(a, g)).toBe(1);
    await at(700);
    expect(keyframes(a, g)).toBe(2);
    expect(a.sink.keyframes - frames0).toBe(2);
    // Both acks at once: one only.
    net.rule = () => 'pass';
    void net.roster(['a', 'b', 'c'], ['a']);
    await at(5000);
    expect(keyframes(a, a.keys.currentGeneration)).toBe(1);
  });

  it('a lost first ack leads to ACKED after one resend; a late ack after UNACKED changes telemetry only (§5.3 test 5)', async () => {
    const net = await call(['a', 'b']);
    const a = net.parts.get('a')!;
    let acks = 0;
    net.rule = (m) => (m.data.t === 'ack' && acks++ === 0 ? 'drop' : 'pass');
    net.add('c', 'u_c', 'DEV_C_000');
    void net.roster(['a', 'b', 'c'], ['a']);
    await at(10_000);
    const g = a.keys.currentGeneration;
    expect(net.keysSent('a', 'b').filter((x) => x === g)).toHaveLength(2);
    expect(a.events.some((e) => e.kind === 'call_key_unacked' && e.peer === 'b')).toBe(false);

    net.rule = (m) => (m.data.t === 'ack' && m.from === 'b' ? 8000 : 'pass');
    void net.roster(['a', 'b'], ['a']);
    await at(7500);
    const g2 = a.keys.currentGeneration;
    expect(a.events).toContainEqual({ kind: 'call_key_unacked', peer: 'b', generation: g2 });
    const kf = a.sink.keyframes;
    await at(10_000);
    expect(a.events).toContainEqual({ kind: 'call_key_acked_late', peer: 'b', generation: g2 });
    expect(a.sink.keyframes).toBe(kf);
  });

  it('a delayed key grows only that receiver\'s drop; it installs and acks on arrival, and the resend changes nothing (§5.3 test 1)', async () => {
    const net = await call(['a', 'b', 'c']);
    const [a, b, c] = ['a', 'b', 'c'].map((p) => net.parts.get(p)!);
    let first = true;
    net.rule = (m) => (m.data.t === 'key' && m.from === 'a' && m.to === 'c' && first ? ((first = false), 2000) : 'pass');
    net.add('d', 'u_d', 'DEV_D_000');
    void net.roster(['a', 'b', 'c', 'd'], ['a']);
    const g = a.keys.currentGeneration;
    const acks = (from: string) => net.sent('ack', from, 'a').filter((m) => m.data.generation === g).length;
    // Fake time stands still: a switches and b installs (its ack) on crypto alone.
    await until(async () => acks('b') > 0 && await b.sink.opens('a', await a.sink.encrypt()), 'a switched and b installed');
    expect(await c.sink.opens('a', await a.sink.encrypt())).toBe(false);
    expect(acks('c')).toBe(0);
    await at(LIMITS.ackTimeout + 10);
    // The resend at ACK_TIMEOUT reached c first; the delayed original is a duplicate.
    await until(async () => acks('c') > 0 && await c.sink.opens('a', await a.sink.encrypt()), 'c installed the resend');
    const installs = c.sink.log.filter((l) => l === `peer a ${g}`).length;
    await at(1500);
    await until(() => acks('c') >= 2, 'c acked the delayed original');
    expect(c.sink.log.filter((l) => l === `peer a ${g}`).length).toBe(installs);
    expect(net.keysSent('a', 'c').filter((x) => x === g)).toHaveLength(2);
  });

  it('reordered keys: the newer is kept and no slot ever holds the older after it (§5.3 test 2)', async () => {
    const net = await call(['a', 'b']);
    const [a, b] = [net.parts.get('a')!, net.parts.get('b')!];
    const order: string[] = [];
    net.rule = (m) => {
      if (m.data.t !== 'key' || m.from !== 'a') return 'pass';
      order.push(m.data.sealed as string);
      return order.length === 1 ? 500 : 'pass';
    };
    net.add('c', 'u_c', 'DEV_C_000');
    void net.roster(['a', 'b', 'c'], ['a']);
    await flush();
    void net.roster(['a', 'b'], ['a']);
    await at(1000);
    const installed = b.sink.peers.get('a')!;
    expect(installed.at(-1)).toBe(a.keys.currentGeneration);
    expect(installed).toEqual([...installed].sort((x, y) => x - y));
  });
});

describe('§1.4 acks are harmless (§5.1 test 7)', () => {
  it('forged, duplicate, stale, future, unknown and non-rot2 acks never mint, switch or send a key to a non-member', async () => {
    const net = await call(['a', 'b', 'c']);
    const a = net.parts.get('a')!;
    net.rule = (m) => (m.data.t === 'ack' ? 'drop' : 'pass');
    void net.add('d', 'u_d', 'DEV_D_000').keys.start();
    await flush();
    void net.roster(['a', 'b', 'c', 'd'], ['a', 'd']);
    await flush();
    const g = a.keys.currentGeneration;
    const sends = a.sink.sends.length;
    const members = new Set(['DEV_B_000', 'DEV_C_000', 'DEV_D_000']);
    const acks = [
      { generation: g, device_id: 'DEV_B_000' }, { generation: g, device_id: 'DEV_B_000' },
      { generation: g - 16, device_id: 'DEV_D_000' }, { generation: g + 16, device_id: 'DEV_D_000' },
      { generation: g, device_id: 'DEV_UNKNOWN1' }, { generation: 1, device_id: 'DEV_D_000' },
    ];
    const from = (d: string) => (d === 'DEV_D_000' ? 'd' : 'b');
    for (const ack of acks) await a.keys.onSignal(from(ack.device_id), { v: 1, t: 'ack', ...ack });
    // From someone not in the call, and from a member who sent no rot2 hello.
    await a.keys.onSignal('mallory', { v: 1, t: 'ack', generation: g, device_id: 'DEV_MALLORY' });
    await a.keys.onSignal('c', { v: 1, t: 'device', device_id: 'DEV_C_000' });
    await a.keys.onSignal('c', { v: 1, t: 'ack', generation: g, device_id: 'DEV_C_000' });
    await at(10_000);
    expect(a.keys.currentGeneration).toBe(g);
    expect(a.sink.sends.length).toBe(sends);
    for (const s of a.sealed) expect(members.has(s.device) || s.generation < g).toBe(true);
    expect(keyframes(a, g)).toBeLessThanOrEqual(2);
    // The only effect: b's resends stopped at its first (real or forged) ack.
    expect(net.keysSent('a', 'b').filter((x) => x === g)).toHaveLength(1);
    expect(net.keysSent('a', 'c').filter((x) => x === g).length).toBeGreaterThan(1);
    // Stale, future and old-generation acks for d stop nothing: all three sends, then UNACKED.
    expect(net.keysSent('a', 'd').filter((x) => x === g)).toHaveLength(3);
    expect(a.events).toContainEqual({ kind: 'call_key_unacked', peer: 'd', generation: g });
  });

  it('a hello naming another device supersedes the record: acks naming the old one are ignored; the same device keeps its state', async () => {
    const net = await call(['a', 'b', 'c']);
    const a = net.parts.get('a')!;
    net.trusted.add('u_b/DEV_B_NEW1');
    net.rule = (m) => (m.data.t === 'ack' ? 'drop' : 'pass');
    net.add('d', 'u_d', 'DEV_D_000');
    void net.roster(['a', 'b', 'c', 'd'], ['a']);
    await flush();
    const g = a.keys.currentGeneration;
    // Same device again (a recovery hello): its SENT state is kept, so an ack still counts.
    await a.keys.onSignal('c', { v: 1, t: 'device', device_id: 'DEV_C_000', caps: ['rot2'], have: 1 });
    await a.keys.onSignal('c', { v: 1, t: 'ack', generation: g, device_id: 'DEV_C_000' });
    // b's user switches device under the same peer ID: the old device's ack is ignored.
    await a.keys.onSignal('b', { v: 1, t: 'device', device_id: 'DEV_B_NEW1', caps: ['rot2'] });
    await flush();
    await a.keys.onSignal('b', { v: 1, t: 'ack', generation: g, device_id: 'DEV_B_000' });
    await at(10_000);
    expect(a.sealed.filter((s) => s.device === 'DEV_B_NEW1' && s.generation === g)).toHaveLength(3);
    expect(a.events).toContainEqual({ kind: 'call_key_unacked', peer: 'b', generation: g });
    expect(net.keysSent('a', 'c').filter((x) => x === g).length).toBeLessThanOrEqual(2);
    expect(a.events.some((e) => e.kind === 'call_key_unacked' && e.peer === 'c')).toBe(false);
  });

  it('a forged ack for a device that has not installed the key stops its resends; it recovers by asking (§5.3 test 5)', async () => {
    const net = await call(['a', 'b']);
    const [a, b] = [net.parts.get('a')!, net.parts.get('b')!];
    net.rule = (m) => (m.data.t === 'key' && m.to === 'b' ? 'drop' : 'pass');
    net.add('c', 'u_c', 'DEV_C_000');
    void net.roster(['a', 'b', 'c'], ['a']);
    await flush();
    const g = a.keys.currentGeneration;
    // The relay (or b's user's other device) acks for b.
    await a.keys.onSignal('b', { v: 1, t: 'ack', generation: g, device_id: 'DEV_B_000' });
    await at(10_000);
    expect(net.keysSent('a', 'b').filter((x) => x === g)).toHaveLength(1);
    net.rule = () => 'pass';
    expect(await b.sink.opens('a', await a.sink.encrypt())).toBe(false);
    b.keys.recover('a');
    await flush();
    expect(await b.sink.opens('a', await a.sink.encrypt())).toBe(true);
  });

  it('a new sender with only old receivers (no rot2) never waits on or resends for acks', async () => {
    const net = await call(['a', 'b']);
    const a = net.parts.get('a')!;
    // b's hellos without caps: an old client.
    net.rule = (m) => {
      if (m.data.t === 'device' && m.from === 'b') delete m.data.caps;
      return m.data.t === 'ack' ? 'drop' : 'pass';
    };
    await a.keys.onSignal('b', { v: 1, t: 'device', device_id: 'DEV_B_000' });
    net.add('c', 'u_c', 'DEV_C_000');
    net.trusted.delete('u_c/DEV_C_000');
    void net.roster(['a', 'b', 'c'], ['a']);
    await at(10_000);
    const g = a.keys.currentGeneration;
    expect(net.keysSent('a', 'b').filter((x) => x === g)).toHaveLength(1);
    expect(a.events.some((e) => e.kind === 'call_key_unacked')).toBe(false);
    expect(keyframes(a, g)).toBe(1);
  });
});

describe('§5.2 test 2: rapid roster changes', () => {
  it('ten changes within 100 ms, seals finishing in random order', async () => {
    const net = await call(['a', 'b', 'c', 'd']);
    const a = net.parts.get('a')!;
    let seed = 11;
    const rnd = () => { seed = (seed * 48271) % 2147483647; return seed % 200; };
    // Every seal takes 20–200 ms, longer than the gap between changes.
    a.sealWith = (_to, _k, real) => new Promise((r) => setTimeout(() => void real().then(r), 20 + (rnd() % 180)));
    for (const p of ['e', 'f']) net.add(p, `u_${p}`, `DEV_${p.toUpperCase()}_000`);
    const rosters = [['a', 'b', 'c', 'd', 'e'], ['a', 'b', 'c', 'e'], ['a', 'b', 'c', 'd', 'e'], ['a', 'b', 'e'], ['a', 'b', 'c', 'e', 'f'],
      ['a', 'b', 'c', 'f'], ['a', 'c', 'f'], ['a', 'b', 'c', 'f'], ['a', 'b', 'c', 'd', 'f'], ['a', 'b', 'c', 'd']];
    const minted = new Map<number, Set<string>>();
    // A switch only ever goes to the generation that is current at that moment.
    const stale: number[] = [];
    const install = a.sink.setSendKey.bind(a.sink);
    a.sink.setSendKey = (g, raw) => { if (g !== a.keys.currentGeneration) stale.push(g); return install(g, raw); };
    const first = a.keys.currentGeneration;
    for (const r of rosters) {
      // Everyone still in the call applies the same update (a removed peer does not see its own).
      void net.roster(r, r.filter((p) => net.parts.get(p)!.keys.currentGeneration > 0));
      minted.set(a.keys.currentGeneration, new Set(r.filter((p) => p !== 'a').map((p) => net.parts.get(p)!.device)));
      await at(10);
    }
    await at(10_000);
    expect(stale).toEqual([]);
    expect(a.keys.currentGeneration).toBe(first + 16 * rosters.length);
    expect(a.sink.sends.at(-1)!.generation).toBe(a.keys.currentGeneration);
    // No key was signalled to a peer that had left when it was minted: every seal went to a
    // member of its own roster.
    for (const s of a.sealed) if (minted.has(s.generation)) expect(minted.get(s.generation)!.has(s.device)).toBe(true);
    // Every receiver ends on the newest key, at once or through its own recovery (a peer that
    // left and came back under the same ID names its device again in its recovery hello).
    a.sealWith = undefined;
    for (const p of ['b', 'c', 'd']) {
      const r = net.parts.get(p)!;
      if (!(await r.sink.opens('a', await a.sink.encrypt()))) {
        r.keys.recover('a');
        await at(100);
      }
      expect(await r.sink.opens('a', await a.sink.encrypt())).toBe(true);
    }
  });
});

describe('§1.9 requests from a member are bounded', () => {
  const hello = (device = 'DEV_B_000') => ({ v: 1, t: 'device', device_id: device, caps: ['rot2'] });
  type Attempts = { device: string; generation: number }[] & { mark: number };
  /** Seals a made for b (real or refused) and keys it signalled to b at generation g, since countSeals. */
  const counts = (net: Net, _a: Part, attempts: Attempts, g: number) => ({
    seals: attempts.filter((s) => s.generation === g).length,
    keys: net.log.slice(attempts.mark).filter((m) => m.data.t === 'key' && m.from === 'a' && m.to === 'b' &&
      (JSON.parse(m.data.sealed as string) as { key: { generation: number } }).key.generation === g).length,
  });
  function countSeals(net: Net, a: Part): Attempts {
    const attempts = Object.assign([] as { device: string; generation: number }[], { mark: net.log.length });
    a.sealWith = (to, key, real) => {
      if (to.user_id === 'u_b') attempts.push({ device: to.device_id, generation: key.generation });
      return net.trusted.has(`${to.user_id}/${to.device_id}`) ? real() : Promise.resolve(undefined);
    };
    return attempts;
  }

  it('a hello flood re-seals and re-sends the same generation to the same device at most once per answerEvery', async () => {
    const net = await call(['a', 'b', 'c']);
    const a = net.parts.get('a')!;
    const g = a.keys.currentGeneration;
    const attempts = countSeals(net, a);
    net.rule = (m) => (m.data.t === 'ack' ? 'drop' : 'pass'); // no ack ends anything early
    // 100 hellos at once: one answer.
    for (let i = 0; i < 100; i++) net.send('b', 'a', hello());
    await flush();
    expect(counts(net, a, attempts, g)).toEqual({ seals: 1, keys: 1 });
    // A hello every 100 ms for 20 s: at most one more per answerEvery.
    for (let t = 0; t < 20_000; t += 100) {
      net.send('b', 'a', hello());
      await at(100);
    }
    const bound = 1 + Math.ceil(20_000 / LIMITS.answerEvery);
    const after = counts(net, a, attempts, g);
    expect(after.seals).toBeLessThanOrEqual(bound);
    expect(after.keys).toBeLessThanOrEqual(bound);
    expect(after.seals).toBeGreaterThan(1);
    // Nothing else moved: no rotation, no key to c.
    expect(a.keys.currentGeneration).toBe(g);
  });

  it('a flood cycling through device IDs seals at most answerBurst times per answerEvery', async () => {
    const net = await call(['a', 'b', 'c']);
    const a = net.parts.get('a')!;
    const attempts = countSeals(net, a);
    for (let i = 0; i < 300; i++) net.send('b', 'a', hello(`DEV_B_${String(i % 30).padStart(3, '0')}`));
    await flush();
    expect(attempts.length).toBeLessThanOrEqual(LIMITS.answerBurst);
    await at(LIMITS.answerEvery);
    for (let i = 0; i < 300; i++) net.send('b', 'a', hello(`DEV_B_${String(i % 30).padStart(3, '0')}`));
    await flush();
    expect(attempts.length).toBeLessThanOrEqual(2 * LIMITS.answerBurst);
  });

  it('paced recovery hellos are each answered, and a new generation or device is answered at once', async () => {
    expect(LIMITS.answerEvery).toBeLessThan(STALL_LIMITS.helloEvery);
    const net = await call(['a', 'b', 'c']);
    const a = net.parts.get('a')!;
    const attempts = countSeals(net, a);
    let g = a.keys.currentGeneration;
    for (let i = 1; i <= 4; i++) {
      net.send('b', 'a', hello());
      await flush();
      expect(counts(net, a, attempts, g).keys).toBe(i);
      await at(STALL_LIMITS.helloEvery);
    }
    // Answered just now, then a roster change: the next hello gets the new generation at once.
    net.send('b', 'a', hello());
    await flush();
    net.add('d', 'u_d', 'DEV_D_000');
    void net.roster(['a', 'b', 'c', 'd'], ['a']);
    await at(LIMITS.sealDeadline + 10);
    g = a.keys.currentGeneration;
    const before = counts(net, a, attempts, g);
    net.send('b', 'a', hello());
    await flush();
    expect(counts(net, a, attempts, g).seals).toBe(before.seals + 1);
    // b's other device, under the same peer ID: answered at once too.
    net.trusted.add('u_b/DEV_B_OTHER');
    net.send('b', 'a', hello('DEV_B_OTHER'));
    await flush();
    expect(attempts.filter((s) => s.device === 'DEV_B_OTHER' && s.generation === g)).toHaveLength(1);
  });

  it('an ask flood is answered once per name set per answerEvery, and at most askMax times per generation', async () => {
    const net = await call(['a', 'b', 'c']);
    const a = net.parts.get('a')!;
    const g = a.keys.currentGeneration;
    const attempts = countSeals(net, a);
    for (let i = 0; i < 100; i++) net.send('b', 'a', { v: 1, t: 'ask', gone: ['peer_gone_1'] });
    await flush();
    expect(counts(net, a, attempts, g)).toEqual({ seals: 1, keys: 1 });
    // New names each time (an honest receiver pages past 64 departed peers this way).
    for (let i = 0; i < 100; i++) net.send('b', 'a', { v: 1, t: 'ask', gone: [`peer_new_${i}`] });
    await flush();
    expect(counts(net, a, attempts, g).seals).toBe(LIMITS.askMax);
    await at(60_000);
    for (let i = 0; i < 100; i++) net.send('b', 'a', { v: 1, t: 'ask', gone: [`peer_more_${i}`] });
    await flush();
    expect(counts(net, a, attempts, g).seals).toBe(LIMITS.askMax);
  });
});
