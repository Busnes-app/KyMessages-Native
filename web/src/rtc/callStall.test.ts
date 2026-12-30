// Receiver stall recovery (rotation v2 §1.2 receiver step 4, §5.7, §5.3 test 3).
import { afterEach, beforeAll, describe, expect, it, vi } from 'vitest';
import { RECOVERY_MAX, STALL_LIMITS, StallWatch } from './callStall';
import { legacyStreamsBrowser, Net } from './rotation.testkit';

beforeAll(legacyStreamsBrowser);
afterEach(() => vi.useRealTimers());

const POLL = STALL_LIMITS.pollMs;

/** A fake receiver's inbound counters per sender: packets always grow; decoding is up to the test. */
function feed() {
  const hellos: { peer: string; t: number }[] = [];
  const events: { kind: string; peer: string; t: number }[] = [];
  let now = 0;
  const watch = new StallWatch({
    hello: (peer) => { hellos.push({ peer, t: now }); return true; },
    event: (e) => events.push({ ...e, t: now }),
  });
  const state = new Map<string, { packets: number; decoded: number; failing: boolean; decoding: boolean; gone: boolean }>();
  const sender = (peer: string, s: { failing?: boolean; decoding?: boolean; gone?: boolean } = {}) => {
    const cur = state.get(peer) ?? { packets: 0, decoded: 0, failing: false, decoding: true, gone: false };
    state.set(peer, { ...cur, ...s });
  };
  /** `prune`: hand each poll's tracks to keepOnly, as hybridCall.pollStalls does. */
  const run = (ms: number, prune = false) => {
    const end = now + ms;
    while (now < end) {
      now += POLL;
      const seen = new Map<string, Set<string>>();
      for (const [peer, s] of state) {
        // A gone sender's tracks are no longer in the stats: no sample, no frame.
        if (s.gone) continue;
        s.packets += 25;
        if (s.decoding) s.decoded += 25;
        if (s.failing) watch.failed(peer, now);
        watch.sample(peer, 'audio', { packets: s.packets, decoded: s.decoded }, now);
        seen.set(peer, new Set(['audio']));
      }
      if (prune) watch.keepOnly(seen);
      watch.tick(now);
    }
  };
  return { watch, hellos, events, sender, run, at: () => now };
}

describe('StallWatch (§5.7)', () => {
  for (const prune of [true, false]) {
    it(`a failing track that leaves the stats records nothing further (${prune ? 'pruned by the poll' : 'its frozen history ignored'})`, () => {
      const f = feed();
      f.sender('p', { decoding: false, failing: true });
      f.sender('q');
      f.run(3000, prune);
      expect(f.hellos.filter((h) => h.peer === 'p')).toHaveLength(1);
      // p's tracks go (unsubscribed, or the transport changed) while they were stalled.
      f.sender('p', { gone: true });
      const [hellos, events] = [f.hellos.length, f.events.length];
      f.run(60_000, prune);
      // Its failed frames age out: no call_media_stalled from the frozen samples.
      expect(f.events.slice(events)).toEqual([]);
      // A later failed frame from p starts nothing against the frozen track.
      f.watch.failed('p', f.at());
      f.run(60_000, prune);
      expect(f.hellos.slice(hellos)).toEqual([]);
      expect(f.events.slice(events)).toEqual([]);
    });
  }

  it('asks a key-mismatch stall\'s sender for its key: 5, 10, 20, 40 and 40 s apart, then stops after the sixth', () => {
    const f = feed();
    f.sender('p', { decoding: false, failing: true });
    f.run(200_000);
    const t = f.hellos.map((h) => h.t);
    expect(t).toHaveLength(6);
    expect(t.slice(1).map((x, i) => x - t[i])).toEqual([5000, 10_000, 20_000, 40_000, 40_000]);
    expect(t[0]).toBeLessThanOrEqual(STALL_LIMITS.stallMs + POLL);
    expect(f.events.filter((e) => e.kind === 'call_key_stalled')).toHaveLength(1);
    // A roster update starts it again, with the interval reset.
    f.watch.roster();
    const n = f.hellos.length;
    f.run(6000);
    expect(f.hellos.length - n).toBe(2);
  });

  it('a decode stall (frames open, nothing decodes) sends no hello and is recorded as call_media_stalled', () => {
    const f = feed();
    f.sender('p', { decoding: false, failing: false });
    f.run(60_000);
    expect(f.hellos).toEqual([]);
    expect(f.events.map((e) => e.kind)).toEqual(['call_media_stalled']);
  });

  it('several stalls at once stay within the call-wide limit, and every sender gets a hello within 10 s', () => {
    const f = feed();
    const peers = ['p1', 'p2', 'p3', 'p4', 'p5'];
    for (const p of peers) f.sender(p, { decoding: false, failing: true });
    f.run(30_000);
    for (const h of f.hellos) {
      const inWindow = f.hellos.filter((x) => x.t > h.t - STALL_LIMITS.helloWindow && x.t <= h.t);
      expect(inWindow.length).toBeLessThanOrEqual(STALL_LIMITS.helloCallMax);
    }
    for (const p of peers) expect(f.hellos.find((h) => h.peer === p)!.t).toBeLessThanOrEqual(10_000);
  });

  it('an answered hello resets the backoff; frames that flow again end the stall', () => {
    const f = feed();
    f.sender('p', { decoding: false, failing: true });
    f.run(3000);
    expect(f.hellos).toHaveLength(1);
    f.watch.answered('p');
    f.run(5500);
    expect(f.hellos).toHaveLength(2);
    f.sender('p', { decoding: true, failing: false });
    f.run(10_000);
    expect(f.hellos).toHaveLength(2);
  });
});

describe('closed(): frames that do not open, for the call screen', () => {
  it('starts with the stall, outlasts a mute, and ends when something decodes', () => {
    const f = feed();
    f.sender('p', { decoding: false, failing: true });
    f.run(1500);
    expect(f.watch.closed('p')).toBe(false);
    f.run(1500);
    expect(f.watch.closed('p')).toBe(true);
    // Muted: no packets, so no stall, but nothing shows that its frames open now.
    f.sender('p', { gone: true });
    f.run(10_000, true);
    expect(f.watch.closed('p')).toBe(true);
    f.sender('p', { gone: false, failing: false, decoding: true });
    f.run(4000, true);
    expect(f.watch.closed('p')).toBe(false);
  });

  it('a new key makes it untried until something decodes, and a decoder problem does not set it', () => {
    const f = feed();
    f.sender('p', { decoding: false, failing: true });
    f.sender('q', { decoding: false });
    f.run(3000);
    expect([f.watch.closed('p'), f.watch.closed('q'), f.watch.closed('unknown')]).toEqual([true, false, false]);
    const state = () => [f.watch.closed('p'), f.watch.untried('p')];
    f.watch.installed('p');
    expect(state()).toEqual([false, true]);
    // Not by a mute, and the new key failing too says so again.
    f.sender('p', { gone: true });
    f.run(10_000, true);
    expect(state()).toEqual([false, true]);
    f.sender('p', { gone: false });
    f.run(3000, true);
    expect(state()).toEqual([true, false]);
    f.watch.installed('p');
    f.sender('p', { failing: false, decoding: true });
    f.run(3000, true);
    expect(state()).toEqual([false, false]);
    // A key that comes while frames open leaves nothing to try.
    f.watch.installed('p');
    expect(state()).toEqual([false, false]);
  });
});

describe('recovery end to end (§5.3 test 3)', () => {
  // b's inbound counters come from whether a's frames open at b; the watch drives b.keys.recover.
  async function recoveryTime(drop: (m: { from: string; to: string; data: Record<string, unknown> }, net: Net) => boolean, delay = 0, oldReceiver = false) {
    vi.useFakeTimers({ toFake: ['setTimeout', 'clearTimeout', 'setInterval', 'clearInterval', 'Date'] });
    const yieldReal = async () => { for (let i = 0; i < 8; i++) { await new Promise((r) => setImmediate(r)); await vi.advanceTimersByTimeAsync(0); } };
    const net = new Net();
    for (const p of ['a', 'b', 'c']) net.add(p, `u_${p}`, `DEV_${p.toUpperCase()}_000`);
    // An old receiver's hellos carry no caps, so a expects no ack from it and never resends.
    const strip = (m: { from: string; data: Record<string, unknown> }) => { if (oldReceiver && m.from === 'b' && m.data.t === 'device') delete m.data.caps; };
    net.rule = (m) => { strip(m); return 'pass'; };
    for (const p of net.parts.values()) void p.keys.start();
    void net.roster(['a', 'b', 'c']);
    for (let i = 0; i < 300; i++) { await vi.advanceTimersByTimeAsync(10); await yieldReal(); }
    const [a, b] = [net.parts.get('a')!, net.parts.get('b')!];
    const watch = new StallWatch({ hello: (p) => b.keys.recover(p), event: () => undefined });
    b.keys.answered = (p) => watch.answered(p);
    net.rule = (m) => (strip(m), drop(m, net) ? 'drop' : delay && (m.from === 'b' || m.to === 'b') && m.data.t !== 'ack' ? delay : 'pass');
    // c leaves: a rotates; its key to b is lost.
    void net.roster(['a', 'b']);
    let packets = 0;
    let decoded = 0;
    let firstFail = -1;
    let recovered = -1;
    for (let t = 0; t < 60_000 && recovered < 0; t += 50) {
      await vi.advanceTimersByTimeAsync(50);
      await yieldReal();
      const ok = await b.sink.opens('a', await a.sink.encrypt());
      packets += 3;
      if (ok) decoded += 3;
      else {
        watch.failed('a', Date.now());
        if (firstFail < 0) firstFail = Date.now();
      }
      if (ok && firstFail >= 0) recovered = Date.now();
      if (t % POLL === 0) {
        watch.sample('a', 'audio', { packets, decoded }, Date.now());
        watch.tick(Date.now());
      }
    }
    return { firstFail, recovered, took: recovered - firstFail, net };
  }

  // Keys from a to b are lost until b's first recovery hello (one naming `have`) has gone out.
  const untilRecoveryHello = (m: { from: string; to: string; data: Record<string, unknown> }, net: Net) =>
    m.from === 'a' && m.to === 'b' && m.data.t === 'key' && !net.log.some((x) => x.from === 'b' && x.to === 'a' && x.data.t === 'device' && x.data.have !== undefined);

  it('a lost key for an old-style receiver (no acks, no resends) recovers within RECOVERY_MAX of the first failed frame', async () => {
    const r = await recoveryTime(untilRecoveryHello, 0, true);
    expect(r.firstFail).toBeGreaterThan(0);
    expect(r.net.sent('key', 'a', 'b').length).toBeGreaterThan(0);
    expect(r.recovered).toBeGreaterThan(0);
    expect(r.took).toBeLessThanOrEqual(RECOVERY_MAX);
  });

  it('every resend dropped: stall recovery alone gets the key within RECOVERY_MAX', async () => {
    const r = await recoveryTime(untilRecoveryHello);
    expect(r.net.sent('device', 'b', 'a').some((m) => m.data.have !== undefined)).toBe(true);
    expect(r.recovered).toBeGreaterThan(0);
    expect(r.took).toBeLessThanOrEqual(RECOVERY_MAX);
  });

  it('with a relay delay d each way, within RECOVERY_MAX + 2d', async () => {
    const d = 400;
    const r = await recoveryTime(untilRecoveryHello, d);
    expect(r.recovered).toBeGreaterThan(0);
    expect(r.took).toBeLessThanOrEqual(RECOVERY_MAX + 2 * d);
  });
});
