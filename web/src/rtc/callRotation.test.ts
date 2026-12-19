// Call key rotation v2 (docs/superpowers/specs/2026-12-19-call-key-rotation-v2-design.md):
// same-slot overwrite (§1.1), the send barrier (§1.3), generation acceptance (§1.5), fail-closed
// rules (§1.8) and keys following the roster (§1.9). Spec section numbers name each test.
import { afterEach, beforeAll, describe, expect, it, vi } from 'vitest';
import { LIMITS } from './callE2EE';
import { STALL_LIMITS } from './callStall';
import { keyOf, legacyStreamsBrowser, Net, sealedKey } from './rotation.testkit';

beforeAll(legacyStreamsBrowser);
afterEach(() => vi.useRealTimers());

/** a, b, c in one call, each with the others' keys installed. */
async function call(peers = ['a', 'b', 'c'], limits?: Parameters<Net['add']>[3]) {
  const net = new Net();
  for (const p of peers) net.add(p, `u_${p}`, `DEV_${p.toUpperCase()}_000`, limits);
  await Promise.all(peers.map((p) => net.parts.get(p)!.keys.start()));
  net.roster(peers);
  await net.settle();
  return net;
}

describe('§1.1 same slot', () => {
  it('steps every key after the first by 16, so the slot and frame index never move', async () => {
    const net = await call(['a', 'b', 'c', 'd']);
    const a = net.parts.get('a')!;
    net.roster(['a', 'b', 'c']);
    await net.settle();
    net.add('e', 'u_e', 'DEV_E_000');
    await net.parts.get('e')!.keys.start();
    net.roster(['a', 'b', 'c', 'e']);
    await net.settle();
    expect(a.sink.sends.map((s) => s.generation)).toEqual([1, 17, 33, 49]);
    for (const s of a.sink.sends) expect(s.generation % 16).toBe(1);
    expect(new Uint8Array((await a.sink.encrypt())!).at(-1)).toBe(1);
    // Every receiver holds a's newest key in slot 1 and opens a's frames.
    for (const p of ['b', 'c', 'e']) {
      expect(net.parts.get(p)!.sink.peers.get('a')!.at(-1)).toBe(49);
      expect(await net.parts.get(p)!.sink.opens('a', await a.sink.encrypt())).toBe(true);
    }
  });

  it('never leaves slot 1 for any generation up to GEN_MAX', () => {
    for (let g = 1; g <= LIMITS.genMax; g += LIMITS.step) expect(g % 16).toBe(1);
  });
});

describe('§1.3 the send barrier (§5.1 test 1, §5.0 statements)', () => {
  // The departure is applied at each point of a rotation in flight. On the encoded-streams path
  // the cut is synchronous, so B = A: every frame encrypted after A is dropped (junk) or under a
  // key minted after A, sealed only to the remaining members.
  const points = ['before the seal', 'between seals', 'after the batch closes', 'before the switch', 'during the import'] as const;
  for (const at of points) {
    for (const n of [3, 5]) {
      it(`no frame after A is under a departed peer's key: departure ${at}, ${n} peers`, async () => {
        const peers = ['a', 'b', 'c', 'd', 'e'].slice(0, n);
        const net = await call(peers);
        const a = net.parts.get('a')!;
        const frames: { afterA: boolean; key: number | 'dropped' | 'none' }[] = [];
        let afterA = false;
        const capture = async () => { const d = await a.sink.encrypt(frames.length); frames.push({ afterA, key: await keyOf(a.sink, d) }); };
        await capture();
        const old = a.sink.sends.at(-1)!.generation;
        // A join rotation in flight, with seals we release by hand.
        const releases: (() => void)[] = [];
        a.sealWith = (_to, _key, real) => new Promise((r) => releases.push(() => void real().then(r)));
        net.add('z', 'u_z', 'DEV_Z_0000');
        void net.parts.get('z')!.keys.start();
        const joined = [...peers, 'z'];
        void net.roster(joined, ['a']);
        await new Promise((r) => setTimeout(r, 0));
        if (at === 'between seals') releases.shift()?.();
        if (at === 'after the batch closes' || at === 'before the switch' || at === 'during the import') releases.splice(0).forEach((r) => r());
        if (at === 'during the import') await Promise.resolve();
        await capture();
        // The departure: the last peer leaves, applied by a (A).
        const left = joined.filter((p) => p !== peers[n - 1]);
        void net.roster(left, ['a']);
        afterA = true;
        await capture();
        releases.splice(0).forEach((r) => r());
        a.sealWith = undefined;
        await net.settle();
        await capture();
        for (const f of frames.filter((x) => x.afterA)) {
          expect(f.key === 'dropped' || (typeof f.key === 'number' && f.key > old)).toBe(true);
        }
        // Per cryptor, K is monotonic: no old-key frame after a junk or new-key one.
        const firstCut = frames.findIndex((f) => f.key === 'dropped' || (typeof f.key === 'number' && f.key > old));
        expect(frames.slice(firstCut).some((f) => f.key === old)).toBe(false);
        // The key in use at the end went only to the remaining members.
        const final = a.sink.sends.at(-1)!.generation;
        const allowed = new Set(left.filter((p) => p !== 'a').map((p) => net.parts.get(p)!.device));
        const to = a.sealed.filter((s) => s.generation === final).map((s) => s.device);
        expect(to.length).toBeGreaterThan(0);
        for (const d of to) expect(allowed.has(d)).toBe(true);
      });
    }
  }

  it('a frame looked up before the cut and still being encrypted at it is dropped, never sent under the old key (§5.2 test 1)', async () => {
    const net = await call(['a', 'b', 'c']);
    const a = net.parts.get('a')!;
    const old = a.sink.sends.at(-1)!.generation;
    // The hook: hold one frame between its key lookup and the end of its encryption.
    const real = crypto.subtle.encrypt.bind(crypto.subtle);
    let release: () => void = () => undefined;
    let hold = false;
    const spy = vi.spyOn(crypto.subtle, 'encrypt').mockImplementation(async (...args: Parameters<SubtleCrypto['encrypt']>) => {
      if (hold) {
        hold = false;
        await new Promise<void>((r) => (release = r));
      }
      return real(...args);
    });
    try {
      // Control: a held frame with no cut while it waits goes out under the current key.
      hold = true;
      const control = a.sink.encrypt(0);
      await Promise.resolve();
      release();
      expect(await keyOf(a.sink, await control)).toBe(old);
      // Encrypted before A, then queued for transport past B.
      const queued = await a.sink.encrypt(1);
      const queuedCopy = queued!.slice(0);
      hold = true;
      const inFlight = a.sink.encrypt(2);
      await Promise.resolve();
      const atA = performance.now();
      net.roster(['a', 'b'], ['a']); // the cut is synchronous on this path: B = A
      const bMinusA = performance.now() - atA;
      const after = await a.sink.encrypt(3);
      release();
      // Looked up before B, finished after it: dropped, as is everything until the new key.
      expect(await keyOf(a.sink, await inFlight)).toBe('dropped');
      expect(await keyOf(a.sink, after)).toBe('dropped');
      expect(bMinusA).toBeLessThanOrEqual(50);
      // Transport: a frame encrypted before B is sent later as it is, never re-encrypted.
      await net.settle();
      expect(new Uint8Array(queued!)).toEqual(new Uint8Array(queuedCopy));
      expect(await keyOf(a.sink, queued)).toBe(old);
      expect(await keyOf(a.sink, await a.sink.encrypt(4))).toBeGreaterThan(old);
    } finally {
      spy.mockRestore();
    }
  });
});

describe('§1.5 generation acceptance (§5.1 test 6)', () => {
  // b receives from a scripted sender p (user u_p, device DEV_P_0000), whose hello says rot2.
  async function receiver(opts: { rot2?: boolean; limits?: Parameters<Net['add']>[3] } = {}) {
    const net = new Net();
    const b = net.add('b', 'u_b', 'DEV_B_0000', opts.limits);
    net.trusted.add('u_p/DEV_P_0000');
    await b.keys.start();
    await b.keys.setMembers(new Map([['p', 'u_p']]));
    await b.keys.onSignal('p', { v: 1, t: 'device', device_id: 'DEV_P_0000', ...(opts.rot2 === false ? {} : { caps: ['rot2'] }) });
    const key = async (generation: number) => {
      await b.keys.onSignal('p', sealedKey('DEV_P_0000', 'DEV_B_0000', { generation }));
      return b.sink.peers.get('p')?.at(-1);
    };
    const refused = () => b.events.filter((e) => e.kind === 'call_key_refused');
    return { net, b, key, refused };
  }

  it('refuses a first key above GEN_MAX and takes one at GEN_MAX', async () => {
    const r = await receiver();
    expect(await r.key(LIMITS.genMax + 1 + 15)).toBeUndefined();
    expect(r.refused().at(-1)).toMatchObject({ rule: 'ceiling' });
    const genMax1 = LIMITS.genMax - 15; // the highest ≡ 1 (mod 16) at or below GEN_MAX
    expect(await r.key(genMax1)).toBe(genMax1);
    const old = await receiver({ rot2: false });
    expect(await old.key(LIMITS.genMax)).toBe(LIMITS.genMax);
    expect(await old.key(LIMITS.genMax + 1)).toBe(LIMITS.genMax);
    expect(old.refused().at(-1)).toMatchObject({ rule: 'ceiling' });
  });

  it('refuses a rot2 sender\'s generation that is not 1 mod 16, but not an old sender\'s', async () => {
    const r = await receiver();
    expect(await r.key(2)).toBeUndefined();
    expect(r.refused()).toEqual([expect.objectContaining({ rule: 'step', generation: 2 })]);
    expect(await r.key(17)).toBe(17);
    const old = await receiver({ rot2: false });
    expect(await old.key(2)).toBe(2);
  });

  it('takes only newer keys within budget, and spends one rotation per +16', async () => {
    const r = await receiver();
    expect(await r.key(17)).toBe(17);
    expect(await r.key(17 - 16)).toBe(17);
    expect(r.refused().at(-1)).toMatchObject({ rule: 'newer' });
    // Budget 4: 17 + 16 × 4 is the edge; one rotation beyond is refused.
    expect(await r.key(17 + 16 * 5)).toBe(17);
    expect(r.refused().at(-1)).toMatchObject({ rule: 'budget', jump: 80 });
    expect(await r.key(17 + 16 * 4)).toBe(81);
    // Budget spent: nothing newer without earning more.
    expect(await r.key(97)).toBe(81);
    // Each member joining or leaving earns one rotation.
    await r.b.keys.setMembers(new Map([['p', 'u_p'], ['q', 'u_q']]));
    expect(await r.key(97)).toBe(97);
    // A recovery hello earns 8.
    r.b.keys.recover('p');
    expect(await r.key(97 + 16 * 8)).toBe(225);
    expect(await r.key(241)).toBe(225);
  });

  it('a refused key writes no slot, moves no newest or budget, and sends no ack or ask', async () => {
    const r = await receiver();
    await r.key(17);
    const log = [...r.b.sink.log];
    const wire = r.net.log.length;
    for (const g of [LIMITS.genMax + 17, 18, 17 - 16, 17 + 16 * 5]) await r.key(g);
    expect(r.b.sink.log).toEqual(log);
    expect(r.net.log.slice(wire).filter((m) => m.data.t === 'ack' || m.data.t === 'ask')).toEqual([]);
    expect(r.refused().map((e) => e.rule)).toEqual(['ceiling', 'step', 'newer', 'budget']);
    // Budget is untouched: the edge is still exactly 4 rotations away.
    expect(await r.key(17 + 16 * 4)).toBe(81);
  });

  it('a poisoner sealing as the sender\'s user moves newest by at most 16 × (4 + J + 8H)', async () => {
    const r = await receiver();
    let seed = 7;
    const rnd = (n: number) => { seed = (seed * 1103515245 + 12345) % 2 ** 31; return seed % n; };
    await r.key(1);
    let J = 0;
    let H = 0;
    let roster = new Map([['p', 'u_p']]);
    for (let i = 0; i < 400; i++) {
      const what = rnd(10);
      if (what === 0) {
        const q = `q${i}`;
        roster = roster.has(q) ? roster : new Map([...roster, [q, 'u_q']]);
        J++;
        await r.b.keys.setMembers(new Map(roster));
      } else if (what === 1) {
        r.b.keys.recover('p');
        H++;
      } else {
        await r.key(1 + 16 * rnd(4000));
      }
      const newest = r.b.sink.peers.get('p')!.at(-1)!;
      expect(newest - 1).toBeLessThanOrEqual(16 * (4 + J + 8 * H));
    }
  });

  it('Behind: a receiver that missed 20 rotations takes the current key after ⌈(20 − 4) / 8⌉ recovery hellos, and its frames open', async () => {
    vi.useFakeTimers({ toFake: ['Date'] });
    const net = await call(['a', 'b']);
    const [a, b] = [net.parts.get('a')!, net.parts.get('b')!];
    // b's signalling is out while a rotates 20 times (a sees 20 roster updates that b misses).
    net.rule = (m) => (m.to === 'b' ? 'drop' : 'pass');
    for (let i = 0; i < 10; i++) {
      net.add(`x${i}`, `u_x${i}`, `DEV_X${i}_000`);
      net.roster(['a', 'b', `x${i}`], ['a']);
      await net.settle();
      net.roster(['a', 'b'], ['a']);
      await net.settle();
    }
    net.rule = () => 'pass';
    const stale = b.sink.peers.get('a')!.at(-1)!;
    expect(a.sink.sends.at(-1)!.generation - stale).toBeGreaterThanOrEqual(16 * 20);
    expect(await b.sink.opens('a', await a.sink.encrypt())).toBe(false);
    let hellos = 0;
    while (!(await b.sink.opens('a', await a.sink.encrypt())) && hellos < 10) {
      b.keys.recover('a');
      hellos++;
      await net.settle();
      // StallWatch paces recovery hellos at least HELLO_EVERY apart (§5.7).
      vi.setSystemTime(Date.now() + STALL_LIMITS.helloEvery);
    }
    expect(hellos).toBe(Math.ceil((20 - 4) / 8));
    expect(await b.sink.opens('a', await a.sink.encrypt())).toBe(true);
  });

  it('Ahead: a sender jumps past a receiver\'s `have` once, by at most 256, and the receiver\'s frames open', async () => {
    vi.useFakeTimers({ toFake: ['Date'] });
    const net = await call(['a', 'b']);
    const [a, b] = [net.parts.get('a')!, net.parts.get('b')!];
    const before = a.keys.currentGeneration;
    // b holds a key from a's user (a bug, or a compromised device) far above a's own.
    net.trusted.add('u_a/DEV_A_OTHER');
    await b.keys.onSignal('a', sealedKey('DEV_A_OTHER', 'DEV_B_000', { generation: before + 16 * 3 }));
    expect(await b.sink.opens('a', await a.sink.encrypt())).toBe(false);
    b.keys.recover('a');
    await net.settle();
    expect(a.keys.currentGeneration).toBe(before + 16 * 4);
    expect(a.events).toContainEqual({ kind: 'call_key_jump', peer: 'b', from: before, to: before + 64 });
    expect(await b.sink.opens('a', await a.sink.encrypt())).toBe(true);

    // A forged `have` far above: at most 256 more, and at most one jump per 15 s.
    const forge = (have: number) => net.send('b', 'a', { v: 1, t: 'device', device_id: 'DEV_B_000', caps: ['rot2'], have });
    vi.setSystemTime(Date.now() + LIMITS.jumpEvery);
    const g0 = a.keys.currentGeneration;
    forge(100_000);
    await net.settle();
    expect(a.keys.currentGeneration).toBe(g0 + 256);
    forge(100_000);
    await net.settle();
    expect(a.keys.currentGeneration).toBe(g0 + 256);
  });

  it('Jump bound: a member\'s far-ahead `have` moves the sender only as far as every other rot2 member accepts, and repeated claims never make one refuse', async () => {
    vi.useFakeTimers({ toFake: ['Date'] });
    const net = await call(['a', 'r', 'c']);
    const [a, r, c] = ['a', 'r', 'c'].map((p) => net.parts.get(p)!);
    const claim = () => net.send('c', 'a', { v: 1, t: 'device', device_id: 'DEV_C_000', caps: ['rot2'], have: a.keys.currentGeneration + 16 * 200 });
    const rOpens = async () => r.sink.opens('a', await a.sink.encrypt());
    // r's budget for a is BUDGET_START: the first jump is capped at 4 steps, not JUMP_MAX.
    const g0 = a.keys.currentGeneration;
    claim();
    await net.settle();
    expect(a.keys.currentGeneration).toBe(g0 + 16 * LIMITS.budgetStart);
    expect(a.events).toContainEqual({ kind: 'call_key_jump', peer: 'c', from: g0, to: g0 + 16 * LIMITS.budgetStart });
    expect(await rOpens()).toBe(true);
    // r has nothing left: the next claims, one per JUMP_EVERY, jump nowhere and use no slot.
    for (let i = 0; i < 4; i++) {
      vi.setSystemTime(Date.now() + LIMITS.jumpEvery);
      const g = a.keys.currentGeneration;
      claim();
      await net.settle();
      expect(a.keys.currentGeneration).toBe(g);
      expect(await rOpens()).toBe(true);
    }
    expect(a.events.filter((e) => e.kind === 'call_key_jump_capped')).toHaveLength(4);
    expect(a.events).toContainEqual({ kind: 'call_key_jump_capped', peer: 'c', reason: 'budget' });
    // A roster update earns r one rotation and a's mint spends it: still no room to jump.
    net.add('d', 'u_d', 'DEV_D_000');
    await net.parts.get('d')!.keys.start();
    net.roster(['a', 'r', 'c', 'd']);
    await net.settle();
    expect(await rOpens()).toBe(true);
    let g = a.keys.currentGeneration;
    vi.setSystemTime(Date.now() + LIMITS.jumpEvery);
    claim();
    await net.settle();
    expect(a.keys.currentGeneration).toBe(g);
    // r's own recovery hello earns it BUDGET_PER_HELLO, which a counts too; d, new, has
    // BUDGET_START left. The jump goes as far as the least of them.
    r.keys.recover('a');
    await net.settle();
    g = a.keys.currentGeneration;
    vi.setSystemTime(Date.now() + LIMITS.jumpEvery);
    claim();
    await net.settle();
    expect(a.keys.currentGeneration).toBe(g + 16 * Math.min(LIMITS.budgetPerHello, LIMITS.budgetStart));
    expect(await net.parts.get('d')!.sink.opens('a', await a.sink.encrypt())).toBe(true);
    expect(await rOpens()).toBe(true);
    for (const p of [r, net.parts.get('d')!]) expect(p.events.filter((e) => e.kind === 'call_key_refused' && e.peer === 'a')).toEqual([]);
    expect(c.events.filter((e) => e.kind === 'call_key_refused' && e.peer === 'a' && e.rule !== 'budget')).toEqual([]);
  });

  it('Budget saturation: huge grants cap every budget at GEN_MAX / STEP; the newest key installs, a far-ahead claim gets the full JUMP_MAX jump, and nothing is refused', async () => {
    vi.useFakeTimers({ toFake: ['Date'] });
    const huge = { budgetPerRoster: Number.MAX_SAFE_INTEGER, budgetPerHello: Number.MAX_SAFE_INTEGER };
    const net = await call(['a', 'r', 'c'], huge);
    const [a, r] = [net.parts.get('a')!, net.parts.get('r')!];
    const cap = LIMITS.genMax / LIMITS.step;
    type Budgets = { budget: Map<string, number>; credit: Map<string, number> };
    const budgets = () => [...net.parts.values()].flatMap((p) => {
      const k = p.keys as unknown as Budgets;
      return [...k.budget.values(), ...k.credit.values()];
    });
    // Roster grants and recovery-hello grants, many times over.
    net.add('d', 'u_d', 'DEV_D_000', huge);
    await net.parts.get('d')!.keys.start();
    net.roster(['a', 'r', 'c', 'd']);
    await net.settle();
    for (const p of ['r', 'c', 'd']) net.parts.get(p)!.keys.recover('a');
    r.keys.recover('c');
    await net.settle();
    expect(budgets().length).toBeGreaterThan(0);
    for (const b of budgets()) expect(b).toBeLessThanOrEqual(cap);
    expect(budgets()).toContain(cap);
    // Every receiver holds a's newest key.
    for (const p of ['r', 'c', 'd']) expect(await net.parts.get(p)!.sink.opens('a', await a.sink.encrypt())).toBe(true);
    // A far-ahead claim: the full JUMP_MAX jump, which every other member takes.
    vi.setSystemTime(Date.now() + LIMITS.jumpEvery);
    const g = a.keys.currentGeneration;
    net.send('c', 'a', { v: 1, t: 'device', device_id: 'DEV_C_000', caps: ['rot2'], have: g + 16 * 200 });
    await net.settle();
    expect(a.keys.currentGeneration).toBe(g + LIMITS.jumpMax);
    for (const p of ['r', 'd']) expect(await net.parts.get(p)!.sink.opens('a', await a.sink.encrypt())).toBe(true);
    for (const p of net.parts.values()) expect(p.events.filter((e) => e.kind === 'call_key_refused')).toEqual([]);
    for (const b of budgets()) expect(b).toBeLessThanOrEqual(cap);
  });

  it('Jump cap: forged `have` every 15 s for 24 h adds at most JUMP_TOTAL, then mints nothing and records the cap', async () => {
    vi.useFakeTimers({ toFake: ['Date'] });
    const net = await call(['a', 'b']);
    const a = net.parts.get('a')!;
    const g0 = a.keys.currentGeneration;
    let hellos = 0;
    for (let t = 0; t < 24 * 3600 * 1000; t += LIMITS.jumpEvery) {
      vi.setSystemTime(1_000_000 + t);
      net.send('b', 'a', { v: 1, t: 'device', device_id: 'DEV_B_000', caps: ['rot2'], have: a.keys.currentGeneration + 10_000 });
      hellos++;
      if (hellos % 50 === 0) await net.settle();
    }
    await net.settle();
    const jumps = a.events.filter((e) => e.kind === 'call_key_jump').length;
    expect(a.keys.currentGeneration - g0 - 16 * jumps).toBeLessThanOrEqual(LIMITS.jumpTotal);
    expect(a.keys.currentGeneration - g0 - 16 * jumps).toBe(LIMITS.jumpTotal);
    expect(a.events.some((e) => e.kind === 'call_key_jump_capped')).toBe(true);
    const capped = a.keys.currentGeneration;
    net.send('b', 'a', { v: 1, t: 'device', device_id: 'DEV_B_000', caps: ['rot2'], have: capped + 10_000 });
    await net.settle();
    expect(a.keys.currentGeneration).toBe(capped);
  });

  it('Reset: after any number of hellos an older key from the same peer ID is still refused', async () => {
    const r = await receiver();
    await r.key(33);
    for (let i = 0; i < 20; i++) r.b.keys.recover('p');
    await r.b.keys.onSignal('p', { v: 1, t: 'device', device_id: 'DEV_P_0000', caps: ['rot2'] });
    expect(await r.key(17)).toBe(33);
    expect(r.refused().at(-1)).toMatchObject({ rule: 'newer' });
    // Only a new peer ID starts afresh: p leaves and its user joins as p2.
    await r.b.keys.setMembers(new Map());
    await r.b.keys.setMembers(new Map([['p2', 'u_p']]));
    await r.b.keys.onSignal('p2', sealedKey('DEV_P_0000', 'DEV_B_0000', { generation: 1, gone: ['p'] }));
    expect(r.b.sink.peers.get('p2')).toEqual([1]);
  });

  it('a sender at GEN_MAX leaves and rejoins instead of minting above it', async () => {
    const limits = { genMax: 1 + 16 * 2 };
    const net = new Net();
    const a = net.add('a', 'u_a', 'DEV_A_000', limits);
    for (const p of ['b', 'c']) net.add(p, `u_${p}`, `DEV_${p.toUpperCase()}_000`);
    for (const p of net.parts.values()) await p.keys.start();
    net.roster(['a', 'b']);
    await net.settle();
    net.roster(['a', 'b', 'c']);
    await net.settle();
    expect(a.keys.currentGeneration).toBe(33);
    net.roster(['a', 'b'], ['a']);
    await net.settle();
    expect(a.restarts).toBe(1);
    expect(a.events).toContainEqual({ kind: 'call_key_gen_max', generation: 33 });
    expect(a.sealed.every((s) => s.generation <= limits.genMax)).toBe(true);
    // Its send key is cut, never readable after the departure. Rejoining under a new peer ID,
    // every receiver opens its frames.
    expect(await a.sink.encrypt()).toBeUndefined();
    const a2 = net.add('a2', 'u_a', 'DEV_A_000', limits);
    await a2.keys.start();
    net.roster(['a2', 'b', 'c']);
    await net.settle();
    for (const p of ['b', 'c']) expect(await net.parts.get(p)!.sink.opens('a2', await a2.sink.encrypt())).toBe(true);
  });
});

describe('§1.8 fail closed (§5.1 tests 5 and 8)', () => {
  it('an overwrite that throws stops media and ends the call', async () => {
    const net = await call(['a', 'b', 'c']);
    const a = net.parts.get('a')!;
    a.sink.failSend = new Error('provider disposed');
    net.roster(['a', 'b'], ['a']);
    await net.settle();
    expect(a.fatal).toEqual([a.sink.failSend]);
    expect(await a.sink.encrypt()).toBeUndefined();
    // Closed: nothing more is minted or sent.
    const wire = net.log.length;
    await a.keys.setMembers(new Map([['b', 'u_b'], ['c', 'u_c']]));
    expect(net.log.length).toBe(wire);
  });

  it('a cut that throws ends the call before any key moves', async () => {
    const net = await call(['a', 'b', 'c']);
    const a = net.parts.get('a')!;
    a.sink.failSuspend = new Error('provider disposed');
    const sealed = a.sealed.length;
    net.roster(['a', 'b'], ['a']);
    await net.settle();
    expect(a.fatal).toEqual([a.sink.failSuspend]);
    expect(a.sealed.length).toBe(sealed);
  });

  it('never installs an older generation after a newer one, in any delivery order', async () => {
    const net = await call(['a', 'b']);
    const b = net.parts.get('b')!;
    for (const order of [[49, 33], [33, 49]]) {
      for (const g of order) await b.keys.onSignal('a', sealedKey('DEV_A_000', 'DEV_B_000', { generation: g }));
    }
    const installed = b.sink.peers.get('a')!;
    expect(installed).toEqual([...installed].sort((x, y) => x - y));
  });
});

describe('§1.9 keys follow the roster (§5.1 test 11)', () => {
  it('a hello from a removed peer gets no reply, before or after the departure is applied', async () => {
    const net = await call(['a', 'b', 'c']);
    const a = net.parts.get('a')!;
    // After: c is gone at a; its hello is parked and never answered.
    net.roster(['a', 'b'], ['a']);
    await net.settle();
    const sealed = a.sealed.length;
    await a.keys.onSignal('c', { v: 1, t: 'device', device_id: 'DEV_C_000', caps: ['rot2'] });
    await net.settle();
    expect(a.sealed.length).toBe(sealed);
    expect(net.keysSent('a', 'c').every((g) => g < a.keys.currentGeneration)).toBe(true);
  });

  it('a member\'s hello delayed past a departure gets only the newest generation, sealed to its current device', async () => {
    const net = await call(['a', 'b', 'c']);
    const a = net.parts.get('a')!;
    net.roster(['a', 'b'], ['a']);
    await net.settle();
    const before = a.sealed.length;
    await a.keys.onSignal('b', { v: 1, t: 'device', device_id: 'DEV_B_000', caps: ['rot2'] });
    await a.keys.onSignal('b', { v: 1, t: 'ask', gone: ['c'] });
    await a.keys.onSignal('b', { v: 1, t: 'ack', generation: 1, device_id: 'DEV_B_000' });
    await net.settle();
    for (const s of a.sealed.slice(before)) expect(s).toEqual({ device: 'DEV_B_000', generation: a.keys.currentGeneration });
  });
});
