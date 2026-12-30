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

/**
 * Moves fake time on by ms, then until cond holds. Whatever cond needs a timer for must come within
 * ms of fake time; only real crypto, which a loaded host may not have finished, gets longer.
 */
const within = async (ms: number, cond: () => boolean | Promise<boolean>, what: string) => {
  await at(ms);
  await until(cond, what);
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

  /**
   * a rotates to `peers` with c's ack held back. Fake time stands still, with only real crypto
   * running, until a has switched, sent its first key frame (at b's ack) and c has acked; the
   * caller then delivers c's ack, the last, at an exact fake time.
   */
  async function holdLastAck(net: Net, peers: string[]) {
    const a = net.parts.get('a')!;
    const g0 = a.keys.currentGeneration;
    let held: Record<string, unknown> | undefined;
    net.rule = (m) => (m.data.t === 'ack' && m.from === 'c' && m.to === 'a' ? ((held = m.data), 'drop') : 'pass');
    void net.roster(peers, ['a']);
    const g = () => a.keys.currentGeneration;
    const acked = (p: string) => net.sent('ack', p, 'a').some((m) => m.data.generation === g());
    // b's ack, at once, brings the first key frame; c's is the last (d, with no hello, gets no key).
    await until(() => g() !== g0 && keyframes(a, g()) > 0 && acked('b') && held?.generation === g(),
      'a switched and sent its first key frame at b\'s ack, and c acked');
    await flush();
    const t0 = Date.now();
    return {
      g: g(),
      /** Delivers c's ack exactly `ms` of fake time after the first key frame. */
      land: async (ms: number) => {
        await at(t0 + ms - Date.now());
        expect(Date.now() - t0).toBe(ms);
        await a.keys.onSignal('c', held!);
        await flush();
      },
    };
  }

  it('a key frame at the first ack, and a second once all are final if more than 250 ms later', async () => {
    const net = await call(['a', 'b', 'c']);
    const a = net.parts.get('a')!;
    net.add('d', 'u_d', 'DEV_D_000');
    const frames0 = a.sink.keyframes;
    const { g, land } = await holdLastAck(net, ['a', 'b', 'c', 'd']);
    expect(keyframes(a, g)).toBe(1);
    expect(a.sink.keyframes - frames0).toBe(1);
    // Not every ack is final yet: no second.
    await at(599);
    expect(keyframes(a, g)).toBe(1);
    await land(600);
    expect(keyframes(a, g)).toBe(2);
    expect(a.sink.keyframes - frames0).toBe(2);
  });

  it.each([
    [0, 1],
    [LIMITS.kfGap, 1],
    [LIMITS.kfGap + 1, 2],
  ])('c\'s ack, the last, %i ms after the first key frame: %i key frame(s) in all', async (ms, n) => {
    const net = await call(['a', 'b', 'c']);
    const a = net.parts.get('a')!;
    net.add('d', 'u_d', 'DEV_D_000');
    const frames0 = a.sink.keyframes;
    const { g, land } = await holdLastAck(net, ['a', 'b', 'c', 'd']);
    await land(ms);
    expect(keyframes(a, g)).toBe(n);
    expect(a.sink.keyframes - frames0).toBe(n);
    // c's ack was final: no resend to c, and nothing more later.
    await at(LIMITS.ackTimeout + LIMITS.kfDeadline);
    expect(net.keysSent('a', 'c').filter((x) => x === g)).toHaveLength(1);
    expect(keyframes(a, g)).toBe(n);
  });

  it('asks the page\'s senders once per key: when all have it, not at the first ack', async () => {
    const net = await call(['a', 'b', 'c', 'd']);
    const a = net.parts.get('a')!;
    const { land } = await holdLastAck(net, ['a', 'b', 'c']); // d left
    const before = a.sink.asked;
    await at(500);
    expect(a.sink.asked).toBe(before);
    await land(600);
    expect(a.sink.asked).toBe(before + 1);
    await at(5000);
    expect(a.sink.asked).toBe(before + 1);
  });

  it('asks them after a second when someone has not named a device or does not answer', async () => {
    const net = await call(['a', 'b', 'c']);
    const a = net.parts.get('a')!;
    net.add('d', 'u_d', 'DEV_D_000');
    const { land } = await holdLastAck(net, ['a', 'b', 'c', 'd']);
    const before = a.sink.asked;
    await land(600); // all acks are in; d never said hello
    expect(a.sink.asked).toBe(before);
    await at(LIMITS.kfDeadline);
    expect(a.sink.asked).toBe(before + 1);
    await at(5000);
    expect(a.sink.asked).toBe(before + 1);
  });

  it('asks them once when several people leave at the same moment', async () => {
    const net = await call(['a', 'b', 'c', 'd']);
    const a = net.parts.get('a')!;
    await at(LIMITS.kfDeadline);
    const before = a.sink.asked;
    void net.roster(['a', 'b', 'c'], ['a', 'b', 'c']);
    void net.roster(['a', 'b'], ['a', 'b']);
    await at(5000);
    expect(a.sink.asked).toBe(before + 1);
  });

  it('a lost first ack leads to ACKED after one resend; a late ack after UNACKED changes telemetry only (§5.3 test 5)', async () => {
    const net = await call(['a', 'b']);
    const a = net.parts.get('a')!;
    let acks = 0;
    net.rule = (m) => (m.data.t === 'ack' && acks++ === 0 ? 'drop' : 'pass');
    net.add('c', 'u_c', 'DEV_C_000');
    void net.roster(['a', 'b', 'c'], ['a']);
    await until(() => acks > 0, 'b installed the key, and its ack was lost');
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
    // b's user switches device under the same peer ID; the new device lacks our key and asks
    // again (its stall recovery), which confirms it. The old device's ack is ignored from then on.
    await a.keys.onSignal('b', { v: 1, t: 'device', device_id: 'DEV_B_NEW1', caps: ['rot2'] });
    await at(LIMITS.confirmMs);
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
    await until(async () => await b.sink.opens('a', await a.sink.encrypt()), 'b recovered by asking');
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
      const opens = async () => await r.sink.opens('a', await a.sink.encrypt());
      if (await opens()) continue;
      r.keys.recover('a');
      await until(opens, `${p} opens a's newest frame after asking`);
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

  it('a flood cycling through device IDs seals at most deviceBurst times per answerEvery, and the live device keeps its record', async () => {
    const net = await call(['a', 'b', 'c']);
    const [a, b] = [net.parts.get('a')!, net.parts.get('b')!];
    const attempts = countSeals(net, a);
    const fake = (i: number) => ({ v: 1, t: 'device', device_id: `DEV_B_${String(i % 30).padStart(3, '0')}X`, ...(i % 2 ? { caps: ['rot2'] } : {}) });
    for (let i = 0; i < 300; i++) net.send('b', 'a', fake(i));
    await flush();
    expect(attempts.length).toBeLessThanOrEqual(LIMITS.deviceBurst);
    // One every 100 ms for 20 s.
    for (let t = 0; t < 20_000; t += 100) {
      net.send('b', 'a', fake(t / 100));
      await at(100);
    }
    await at(LIMITS.probeMs);
    expect(attempts.length).toBeLessThanOrEqual(LIMITS.deviceBurst * (1 + Math.ceil((20_000 + LIMITS.probeMs) / LIMITS.answerEvery)));
    // Every seal was a probe of the live device (it acked each), never a key to a fake one.
    expect(attempts.every((x) => x.device === 'DEV_B_000')).toBe(true);
    expect(await b.sink.opens('a', await a.sink.encrypt())).toBe(true);
  });

  it('with an old client\'s record (no acks), a flood cycling device IDs answers at most deviceBurst replacements per answerEvery', async () => {
    const net = await call(['a', 'b', 'c']);
    const a = net.parts.get('a')!;
    // b's device says hello without rot2: an old client, whose newest hello wins as before.
    net.send('b', 'a', { v: 1, t: 'device', device_id: 'DEV_B_000' });
    await at(LIMITS.answerEvery);
    const attempts = countSeals(net, a);
    for (let t = 0; t < 20_000; t += 100) {
      for (const d of ['P', 'Q', 'R']) net.send('b', 'a', { v: 1, t: 'device', device_id: `DEV_B_${d}${t}` });
      await at(100);
    }
    // Replacement answers within deviceBurst per window, and nothing else.
    expect(attempts.length).toBeLessThanOrEqual(LIMITS.deviceBurst * Math.ceil(20_000 / LIMITS.answerEvery));
  });

  it('a recovery hello from the current device is answered even after its ack retries ran out and a flood spent the device budget', async () => {
    expect(LIMITS.answerEvery).toBeLessThan(STALL_LIMITS.helloEvery);
    const net = await call(['a', 'b', 'c']);
    const [a, b] = [net.parts.get('a')!, net.parts.get('b')!];
    // Every key to b is lost through a rotation: its resends run out (UNACKED).
    net.rule = (m) => (m.data.t === 'key' && m.to === 'b' ? 'drop' : 'pass');
    net.add('d', 'u_d', 'DEV_D_000');
    void net.roster(['a', 'b', 'c', 'd'], ['a']);
    await at(10_000);
    const g = a.keys.currentGeneration;
    expect(a.events).toContainEqual({ kind: 'call_key_unacked', peer: 'b', generation: g });
    expect(await b.sink.opens('a', await a.sink.encrypt())).toBe(false);
    net.rule = () => 'pass';
    // A flood under b's peer ID names other devices (rot2 or not) and spends every device-change
    // seal of this window: each probe it causes is answered, so the next can start.
    const attempts = countSeals(net, a);
    let n = 0;
    const flood = async () => {
      for (let j = 0; j < 3; j++) net.send('b', 'a', { v: 1, t: 'device', device_id: `DEV_B_${n}_${j}X`, ...(j > 0 ? { caps: ['rot2'] } : {}) });
      n++;
      await flush();
    };
    await until(async () => { await flood(); return attempts.length >= LIMITS.deviceBurst; }, 'the device budget is spent');
    for (let i = 0; i < 20; i++) await flood();
    const spent = attempts.length;
    expect(spent).toBe(LIMITS.deviceBurst);
    // b's own recovery hello: answered at once with the current key, and b's frames open.
    b.keys.recover('a');
    await until(async () => await b.sink.opens('a', await a.sink.encrypt()), 'b recovered');
    expect(attempts.slice(spent).filter((x) => x.device === 'DEV_B_000' && x.generation === g)).toHaveLength(1);
    expect(attempts.every((x) => x.device === 'DEV_B_000')).toBe(true);
  });

  it('a stale hello naming an old device after a genuine re-registration does not redirect keys away from the new device', async () => {
    const net = await call(['a', 'b', 'c']);
    const a = net.parts.get('a')!;
    // b's user moves to a new device under the same peer ID; the old one is gone.
    const nb = net.add('b', 'u_b', 'DEV_B_NEW');
    await nb.keys.start();
    void net.roster(['a', 'b', 'c'], ['b']);
    await flush();
    await at(LIMITS.confirmMs);
    nb.keys.recover('a'); // the new device lacks a's key and asks again
    await until(async () => await nb.sink.opens('a', await a.sink.encrypt()), 'the new device has a\'s key');
    await at(10_000);
    // Delayed hellos from old devices arrive now, one each: an old client's (no rot2, so the
    // record is probed) and a rot2 one's.
    net.trusted.add('u_b/DEV_B_OLD');
    const attempts = countSeals(net, a);
    net.send('b', 'a', { v: 1, t: 'device', device_id: 'DEV_B_000' });
    await at(LIMITS.probeMs + 100);
    net.send('b', 'a', { v: 1, t: 'device', device_id: 'DEV_B_OLD', caps: ['rot2'] });
    await at(LIMITS.probeMs + 100);
    // At most a probe of the new device (which acks it); nothing sealed to the old one.
    expect(attempts.filter((x) => x.device !== 'DEV_B_NEW')).toEqual([]);
    // The next rotation still goes to the new device, which installs it.
    net.add('e', 'u_e', 'DEV_E_000');
    void net.roster(['a', 'b', 'c', 'e'], ['a']);
    await at(LIMITS.sealDeadline + 10);
    const g = a.keys.currentGeneration;
    expect(new Set(attempts.filter((x) => x.generation === g).map((x) => x.device))).toEqual(new Set(['DEV_B_NEW']));
    await until(async () => await nb.sink.opens('a', await a.sink.encrypt()), 'the new device installed the rotation');
  });

  it('a genuine device change still works: a rot2 device by asking again, an old client by an unanswered probe', async () => {
    for (const rot2 of [true, false]) {
      const net = await call(['a', 'b', 'c']);
      const a = net.parts.get('a')!;
      net.trusted.add('u_b/DEV_B_NEW');
      // The old device is gone: nothing it would have acked arrives.
      net.rule = (m) => (m.to === 'b' ? 'drop' : 'pass');
      const attempts = countSeals(net, a);
      const hellos = net.sent('device', 'a', 'b').length;
      net.send('b', 'a', { v: 1, t: 'device', device_id: 'DEV_B_NEW', ...(rot2 ? { caps: ['rot2'] } : {}) });
      await flush();
      if (rot2) {
        // One hello is not enough; asking again after confirmMs is.
        await at(LIMITS.probeMs + 100);
        expect(attempts.filter((x) => x.device === 'DEV_B_NEW')).toEqual([]);
        net.send('b', 'a', { v: 1, t: 'device', device_id: 'DEV_B_NEW', caps: ['rot2'] });
        await flush();
      } else {
        // The old record was probed; with no ack in probeMs, the new device takes over.
        expect(attempts.map((x) => x.device)).toEqual(['DEV_B_000']);
        await at(LIMITS.probeMs + 10);
      }
      const g = a.keys.currentGeneration;
      expect(attempts.filter((x) => x.device === 'DEV_B_NEW' && x.generation === g)).toHaveLength(1);
      // The new device gets our hello, so it knows to ack.
      expect(net.sent('device', 'a', 'b').length).toBe(hellos + 1);
      // Later rotations go to the new device only.
      net.add('e', 'u_e', 'DEV_E_000');
      void net.roster(['a', 'b', 'c', 'e'], ['a']);
      await at(LIMITS.sealDeadline + 10);
      expect(new Set(attempts.filter((x) => x.generation === a.keys.currentGeneration).map((x) => x.device))).toEqual(new Set(['DEV_B_NEW']));
    }
  });

  it('paced recovery hellos are each answered, and a new generation is answered at once', async () => {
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
  });

  it('changing device records never resets the ask cap: ask-triggered seals per peer and generation stay within askMax', async () => {
    const net = await call(['a', 'b', 'c']);
    const a = net.parts.get('a')!;
    const g = a.keys.currentGeneration;
    // b's record is an old client's, so each hello naming another device replaces it at once.
    net.send('b', 'a', { v: 1, t: 'device', device_id: 'DEV_B_000' });
    await flush();
    let askSeals = 0;
    a.sealWith = (_to, key, real) => {
      if (key.generation === g && key.gone.some((p) => p.startsWith('peer_ask_'))) askSeals++;
      return real();
    };
    for (let i = 0; i < 40; i++) {
      net.send('b', 'a', { v: 1, t: 'device', device_id: `DEV_B_${String(i).padStart(3, '0')}Y` });
      net.send('b', 'a', { v: 1, t: 'ask', gone: [`peer_ask_${i}`] });
      await flush();
    }
    await until(() => askSeals >= LIMITS.askMax, 'askMax asks answered');
    await flush();
    expect(a.keys.currentGeneration).toBe(g);
    expect(askSeals).toBe(LIMITS.askMax);
  });

  it('an ask flood is answered once per name set per answerEvery, and at most askMax times per generation', async () => {
    const net = await call(['a', 'b', 'c']);
    const a = net.parts.get('a')!;
    const g = a.keys.currentGeneration;
    const attempts = countSeals(net, a);
    for (let i = 0; i < 100; i++) net.send('b', 'a', { v: 1, t: 'ask', gone: ['peer_gone_1'] });
    await until(() => counts(net, a, attempts, g).keys === 1, 'the first ask answered');
    await flush();
    expect(counts(net, a, attempts, g)).toEqual({ seals: 1, keys: 1 });
    // New names each time (an honest receiver pages past 64 departed peers this way).
    for (let i = 0; i < 100; i++) net.send('b', 'a', { v: 1, t: 'ask', gone: [`peer_new_${i}`] });
    await until(() => counts(net, a, attempts, g).keys === LIMITS.askMax, 'askMax asks answered');
    await flush();
    expect(counts(net, a, attempts, g).seals).toBe(LIMITS.askMax);
    await at(60_000);
    for (let i = 0; i < 100; i++) net.send('b', 'a', { v: 1, t: 'ask', gone: [`peer_more_${i}`] });
    await flush();
    expect(counts(net, a, attempts, g).seals).toBe(LIMITS.askMax);
  });
});

describe('trouble(): what the call screen hears about keys that do not work', () => {
  const none = () => false;
  const of = (net: Net, p: string, closed: (peer: string) => boolean = none) => net.parts.get(p)!.keys.trouble(closed);

  const quiet = (net: Net, ...peers: string[]) => () => peers.every((p) => of(net, p).length === 0);

  it('is empty in a working call, through a join and a departure', async () => {
    const net = await call(['a', 'b']);
    net.add('c', 'u_c', 'DEV_C_000');
    void net.parts.get('c')!.keys.start();
    for (const roster of [['a', 'b', 'c'], ['a', 'b']]) {
      void net.roster(roster);
      await until(() => roster.every((p) => !net.parts.get(p)!.keys.pending), 'every key is in');
      for (let i = 0; i < 20; i++) {
        await at(500);
        for (const p of roster) expect(of(net, p)).toEqual([]);
      }
    }
  });

  it('a device its peer does not accept: each side says only what it knows, until the keys work', async () => {
    const net = new Net();
    for (const p of ['a', 'b']) net.add(p, `u_${p}`, `DEV_${p.toUpperCase()}_000`);
    for (const p of ['a', 'b']) void net.parts.get(p)!.keys.start();
    // b does not find a's device on its user's list; a accepts b's. The kit has one list for all.
    const b = net.parts.get('b')!;
    let listed = false;
    b.sealWith = async (_to, _k, real) => (listed ? real() : undefined);
    const crypto = (b.keys as unknown as { crypto: { open: (u: string, s: string) => Promise<unknown> } }).crypto;
    const open = crypto.open;
    crypto.open = (u, s) => (listed ? open(u, s) : Promise.reject(new Error('Call key from an unverified device')));
    await flush();
    void net.roster(['a', 'b']);
    await at(500);
    expect(of(net, 'b')).toEqual([{ peer: 'a', from: 'refused', to: 'unsent' }]);
    await at(10_000);
    expect(of(net, 'b')).toEqual([{ peer: 'a', from: 'refused', to: 'unsent' }]);
    // a has no key and no confirmation, and does not know why.
    expect(of(net, 'a')).toEqual([{ peer: 'b', from: 'missing', to: 'unconfirmed' }]);
    listed = true;
    for (const p of ['a', 'b']) net.parts.get(p)!.keys.recover(p === 'a' ? 'b' : 'a');
    await within(1000, quiet(net, 'a', 'b'), 'both keys work');
    expect(of(net, 'a')).toEqual([]);
    expect(of(net, 'b')).toEqual([]);
  });

  it('a late acknowledgement ends "unconfirmed", a rotation alone does not, and a peer that left is forgotten', async () => {
    const net = await call(['a', 'b', 'c']);
    net.rule = (m) => (m.data.t === 'ack' && m.from === 'b' ? 'drop' : 'pass');
    net.add('d', 'u_d', 'DEV_D_000');
    void net.parts.get('d')!.keys.start();
    void net.roster(['a', 'b', 'c', 'd']);
    await at(8000);
    expect(of(net, 'a')).toEqual([{ peer: 'b', to: 'unconfirmed' }]);
    void net.roster(['a', 'b', 'c']);
    await at(300);
    expect(of(net, 'a')).toEqual([{ peer: 'b', to: 'unconfirmed' }]);
    net.rule = () => 'pass';
    await within(8000, quiet(net, 'a'), 'b acknowledged the key');
    expect(of(net, 'a')).toEqual([]);
    net.rule = (m) => (m.data.t === 'ack' && m.from === 'b' ? 'drop' : 'pass');
    void net.roster(['a', 'b']);
    await at(8000);
    expect(of(net, 'a')).toEqual([{ peer: 'b', to: 'unconfirmed' }]);
    void net.roster(['a']);
    await at(100);
    expect(of(net, 'a')).toEqual([]);
  });

  it('a later key that does not open counts only once frames do not open either, and a new key ends it', async () => {
    const net = await call(['a', 'b']);
    const a = net.parts.get('a')!;
    await a.keys.onSignal('b', { v: 1, t: 'key', sealed: 'not a key' }).catch(() => undefined);
    expect(of(net, 'a')).toEqual([]);
    expect(of(net, 'a', () => true)).toEqual([{ peer: 'b', from: 'refused' }]);
    a.keys.recover('b');
    await at(100);
    expect(of(net, 'a', () => true)).toEqual([{ peer: 'b', from: 'closed' }]);
  });

  it('a key that no sink takes is "refused", not "missing"', async () => {
    const net = new Net();
    for (const p of ['a', 'b']) net.add(p, `u_${p}`, `DEV_${p.toUpperCase()}_000`);
    const a = net.parts.get('a')!;
    const real = a.sink.setPeerKey.bind(a.sink);
    a.sink.setPeerKey = () => Promise.reject(new Error('worker says no'));
    for (const p of ['a', 'b']) void net.parts.get(p)!.keys.start();
    await flush();
    void net.roster(['a', 'b']);
    await at(500);
    expect(of(net, 'a')).toEqual([{ peer: 'b', from: 'refused' }]);
    a.sink.setPeerKey = real;
    await within(8000, quiet(net, 'a'), 'a installed the key');
    expect(of(net, 'a')).toEqual([]);
  });

  it('a peer whose key came but whose hello did not cannot have ours, until it names its device', async () => {
    const net = new Net();
    for (const p of ['a', 'b']) net.add(p, `u_${p}`, `DEV_${p.toUpperCase()}_000`);
    net.rule = (m) => (m.data.t === 'device' && m.from === 'b' ? 'drop' : 'pass');
    for (const p of ['a', 'b']) void net.parts.get(p)!.keys.start();
    await flush();
    void net.roster(['a', 'b']);
    await at(500);
    expect(of(net, 'a')).toEqual([]);
    await at(5000);
    expect(of(net, 'a')).toEqual([{ peer: 'b', to: 'unheard' }]);
    net.rule = () => 'pass';
    net.parts.get('b')!.keys.recover('a');
    await within(1000, quiet(net, 'a', 'b'), 'both keys work');
    expect(of(net, 'a')).toEqual([]);
    expect(of(net, 'b')).toEqual([]);
  });

  it('is pending from the drop at a departure until the new keys are in, and while there is no first key', async () => {
    const net = await call(['a', 'b', 'c']);
    const a = net.parts.get('a')!.keys;
    expect(a.pending).toBe(false);
    net.rule = (m) => (m.data.t === 'key' && m.from === 'b' ? 'drop' : 'pass');
    void net.roster(['a', 'b']);
    expect(a.pending).toBe(true); // at once, not after keyGrace
    expect(of(net, 'a')).toEqual([]);
    await at(1000);
    expect(a.pending).toBe(true);
    net.rule = () => 'pass';
    await within(8000, () => !a.pending && quiet(net, 'a')(), 'b\'s new key is in');
    expect([a.pending, of(net, 'a')]).toEqual([false, []]);
    // A join keeps the old keys in use, but the newcomer's is not here yet.
    net.add('d', 'u_d', 'DEV_D_000');
    void net.roster(['a', 'b', 'd']);
    expect(a.pending).toBe(true);
    void net.parts.get('d')!.keys.start();
    await within(1000, () => !a.pending, 'd\'s key is in');
    expect(a.pending).toBe(false);
    void net.roster(['a']);
    await at(100);
    expect(a.pending).toBe(false); // nobody to have keys with
  });

  it('an acknowledgement of a key that never went out changes nothing', async () => {
    const net = await call(['a', 'b', 'c']);
    const a = net.parts.get('a')!;
    a.sealWith = async (_to, _k, real) => (_to.user_id === 'u_b' ? undefined : real());
    void net.roster(['a', 'b']);
    await at(300);
    expect(of(net, 'a')).toEqual([{ peer: 'b', to: 'unsent' }]);
    await a.keys.onSignal('b', { v: 1, t: 'ack', generation: a.keys.currentGeneration, device_id: 'DEV_B_000' });
    expect(of(net, 'a')).toEqual([{ peer: 'b', to: 'unsent' }]);
  });

  it('says nothing about whether an old client has our key: it never confirms one', async () => {
    const net = new Net();
    net.add('a', 'u_a', 'DEV_A_000');
    net.add('b', 'u_b', 'DEV_B_000', undefined, true);
    for (const p of ['a', 'b']) void net.parts.get(p)!.keys.start();
    await flush();
    void net.roster(['a', 'b']);
    await within(10_000, quiet(net, 'a'), 'the old client\'s key is in');
    expect(of(net, 'a')).toEqual([]);
  });
});
