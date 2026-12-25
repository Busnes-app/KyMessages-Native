import { afterEach, describe, expect, it, vi } from 'vitest';
import { StorageUnavailable, Transient } from '../crypto/records';
import type { UnsentMessage } from '../crypto/unsent';
import { ChatRequestError } from './client';
import { isFresh, limitSend, RESEND_MS, refused, SEAL_WAIT_MS, sealInOrder, SEND_LIMIT_MS, type Sealing } from './unsentSends';

afterEach(() => {
  vi.useRealTimers();
  vi.restoreAllMocks();
});

describe('sending again after a reload', () => {
  it('counts five minutes from Send, and a clock that went back as old', () => {
    expect(isFresh(1000, 1000)).toBe(true);
    expect(isFresh(1000, 1000 + RESEND_MS)).toBe(true);
    expect(isFresh(1000, 1001 + RESEND_MS)).toBe(false);
    expect(isFresh(1000, 999)).toBe(false);
  });

  it('tells a refusal from a server or store out of reach', () => {
    for (const s of [400, 403, 404, 413]) expect(refused(new ChatRequestError(s, 'x'))).toBe(true);
    expect(refused(new Error('Set up encryption'))).toBe(true);
    for (const e of [new ChatRequestError(429, 'x'), new ChatRequestError(503, 'x'), new TypeError('Failed to fetch'), new DOMException('', 'AbortError'), new StorageUnavailable('x')]) {
      expect(refused(e)).toBe(false);
    }
  });

  it('gives an attempt two minutes, then stops it and calls it uncertain', async () => {
    vi.useFakeTimers();
    expect(await limitSend(async () => 'sent')).toBe('sent');
    expect(vi.getTimerCount()).toBe(0);
    let signal: AbortSignal | undefined;
    const attempt = limitSend((s) => new Promise<never>(() => { signal = s; })).catch((e: unknown) => e);
    await vi.advanceTimersByTimeAsync(SEND_LIMIT_MS - 1);
    expect(signal!.aborted).toBe(false);
    await vi.advanceTimersByTimeAsync(1);
    expect(signal!.aborted).toBe(true);
    expect(refused(await attempt)).toBe(false);
  });
});

describe('sealing while the key server is busy', () => {
  const msg = (key: string, members?: string[]): UnsentMessage => ({ key, room_id: 'r', room_name: '', body: key, files: [], sent_at: 0, ...(members ? { members } : {}) });
  const busy = (retryAfterMs?: number) => Object.assign(new Transient('Too many'), { retryAfterMs });
  const caught = (p: Promise<unknown>) => p.catch((e: unknown) => e as Error);
  const how = (over: Partial<Sealing> & Pick<Sealing, 'seal'>): Sealing =>
    ({ members: async () => ['u_a'], record: async () => undefined, session: () => 1, ...over });
  let n = 0;
  const room = () => `room_${++n}`; // what was last seen in one test's room is no other's

  it('tries again for those there when Send was pressed, and holds later messages of the room, not of others', async () => {
    vi.useFakeTimers();
    const [r, other] = [room(), room()];
    const sealed: string[] = [];
    const seen: unknown[] = [];
    const recorded: unknown[] = [];
    let there = ['u_a'];
    let fails = 2;
    const h = how({
      seal: async (m) => {
        seen.push([m!.key, m!.members]);
        if (m!.key === 'first' && fails-- > 0) throw busy();
        sealed.push(m!.key);
        return m!.key;
      },
      members: async () => there,
      record: async (m, members) => { recorded.push([m.key, members]); },
    });
    const all = [sealInOrder(r, msg('first'), h), sealInOrder(r, msg('second'), h), sealInOrder(other, msg('elsewhere'), h)];
    there = ['u_a', 'u_new']; // joined while both wait
    await vi.advanceTimersByTimeAsync(500);
    expect(sealed).toEqual(['elsewhere']);
    await vi.advanceTimersByTimeAsync(4000);
    expect(sealed).toEqual(['elsewhere', 'first', 'second']);
    expect(await Promise.all(all)).toEqual(['first', 'second', 'elsewhere']);
    expect(recorded).toEqual([['first', ['u_a']], ['second', ['u_a']], ['elsewhere', ['u_a']]]);
    for (const [, members] of seen as [string, unknown][]) expect(members).toEqual(['u_a']);
  });

  it('counts those last seen when the room cannot be asked, and fails without any', async () => {
    const r = room();
    const seal = vi.fn(async (m?: UnsentMessage) => m!.members!.join());
    const down = async () => { throw new ChatRequestError(503, 'down'); };
    expect((await caught(sealInOrder(r, msg('a'), how({ seal, members: down }))) as Error).message).toBe('down');
    expect(seal).not.toHaveBeenCalled();
    expect(await sealInOrder(r, msg('b'), how({ seal, members: async () => ['u_a', 'u_b'] }))).toBe('u_a,u_b');
    expect(await sealInOrder(r, msg('c'), how({ seal, members: down }))).toBe('u_a,u_b');
    const gone = async () => { throw new ChatRequestError(404, 'no such room'); };
    expect((await caught(sealInOrder(r, msg('d'), how({ seal, members: gone }))) as Error).message).toBe('no such room');
    // One that names its members (from before a reload) goes by those.
    expect(await sealInOrder(r, msg('e', ['u_z']), how({ seal }))).toBe('u_z');
  });

  it.each([
    ['joined', 'u_a,u_b', 'u_a,u_b,u_d'],
    ['left', 'u_a,u_b', 'u_a'],
  ])('falls back to those seen before the message, not to a later one\'s answer (somebody %s)', async (_, then, now) => {
    const seal = async (m?: UnsentMessage) => m!.members!.join();
    const asks = () => {
      const settle = {} as { answer: (ids: string) => void; fail: () => void };
      const members = () => new Promise<string[]>((resolve, reject) => {
        settle.answer = (ids) => resolve(ids.split(','));
        settle.fail = () => reject(new ChatRequestError(503, 'down'));
      });
      return { settle, how: how({ seal, members }) };
    };
    for (const known of [true, false]) {
      const r = room();
      if (known) await sealInOrder(r, msg('before'), how({ seal, members: async () => then.split(',') }));
      const [one, two, three, four] = [asks(), asks(), asks(), asks()];
      const first = caught(sealInOrder(r, msg('first'), one.how));
      const second = sealInOrder(r, msg('second'), two.how);
      two.settle.answer(now);
      await new Promise((done) => setTimeout(done));
      one.settle.fail();
      if (known) expect(await first).toBe(then);
      else expect((await first as Error).message).toBe('down');
      expect(await second).toBe(now);
      // An answer that comes after a later question's does not replace it.
      const third = sealInOrder(r, msg('third'), three.how);
      const fourth = sealInOrder(r, msg('fourth'), four.how);
      four.settle.answer(now);
      await new Promise((done) => setTimeout(done));
      three.settle.answer(then);
      expect([await third, await fourth]).toEqual([then, now]);
      const down = async () => { throw new ChatRequestError(503, 'down'); };
      expect(await sealInOrder(r, msg('fifth'), how({ seal, members: down }))).toBe(now);
    }
  });

  it('gives up with the last reason, before the send itself runs out of time', async () => {
    vi.useFakeTimers();
    const seal = vi.fn(async () => { throw busy(); });
    const e = caught(limitSend((s) => sealInOrder(room(), msg('k'), how({ seal }), s)));
    await vi.advanceTimersByTimeAsync(SEAL_WAIT_MS);
    expect(((await e) as Error).message).toBe('Too many');
    const tries = seal.mock.calls.length;
    expect(tries).toBeGreaterThan(5);
    await vi.advanceTimersByTimeAsync(SEND_LIMIT_MS);
    expect(seal).toHaveBeenCalledTimes(tries);
  });

  it('comes back when the server says, at most a quarter later, and never after the limit', async () => {
    vi.useFakeTimers();
    for (const [random, at] of [[0, 60_000], [0.999, 74_985]]) {
      vi.spyOn(Math, 'random').mockReturnValue(random);
      let fails = 1;
      const seal = vi.fn(async () => { if (fails-- > 0) throw busy(60_000); return 'sealed'; });
      const sent = sealInOrder(room(), msg('k'), how({ seal }));
      await vi.advanceTimersByTimeAsync(at - 1);
      expect(seal).toHaveBeenCalledOnce();
      await vi.advanceTimersByTimeAsync(1);
      expect(await sent).toBe('sealed');
    }
    // Later than it may wait: it fails at once.
    expect((await caught(sealInOrder(room(), msg('k'), how({ seal: async () => { throw busy(SEAL_WAIT_MS); } }))) as Error).message).toBe('Too many');
    expect(vi.getTimerCount()).toBe(0);
  });

  it('ends one the server never answers, and the next has its turn', async () => {
    vi.useFakeTimers();
    const r = room();
    let stopped: AbortSignal | undefined;
    const seal = vi.fn(async (m: UnsentMessage | undefined, signal: AbortSignal) => {
      if (m!.key === 'hangs') { stopped = signal; await new Promise(() => undefined); }
      return m!.key;
    });
    const first = caught(sealInOrder(r, msg('hangs'), how({ seal })));
    await vi.advanceTimersByTimeAsync(SEAL_WAIT_MS / 2);
    const second = sealInOrder(r, msg('next'), how({ seal }));
    // Stopped while in line, it leaves, and one after it still waits for the first.
    const leave = new AbortController();
    const left = caught(sealInOrder(r, msg('left'), how({ seal }), leave.signal));
    const third = sealInOrder(r, msg('third'), how({ seal }));
    await vi.advanceTimersByTimeAsync(10);
    leave.abort(new Transient('stopped'));
    expect(((await left) as Error).message).toBe('stopped');
    await vi.advanceTimersByTimeAsync(SEAL_WAIT_MS / 2 - 11);
    expect(seal).toHaveBeenCalledOnce();
    expect(stopped!.aborted).toBe(false);
    await vi.advanceTimersByTimeAsync(1);
    expect(stopped!.aborted).toBe(true);
    const e = await first;
    expect((e as Error).message).toMatch(/did not answer in time/);
    expect(refused(e)).toBe(false); // it is sent again after a reload
    expect(await Promise.all([second, third])).toEqual(['next', 'third']);
  });

  it('waits no longer than its limit for a member list that never comes', async () => {
    vi.useFakeTimers();
    const e = caught(sealInOrder(room(), msg('k'), how({ seal: async () => 'x', members: () => new Promise(() => undefined) })));
    await vi.advanceTimersByTimeAsync(SEAL_WAIT_MS);
    expect(((await e) as Error).message).toMatch(/did not answer in time/);
  });

  it('does not repeat a refusal, nor a message that is for nobody known', async () => {
    const no = vi.fn(async () => { throw new Error('no'); });
    expect(((await caught(sealInOrder(room(), msg('k'), how({ seal: no })))) as Error).message).toBe('no');
    expect(no).toHaveBeenCalledOnce();
    const later = vi.fn(async () => { throw busy(); });
    expect(((await caught(sealInOrder(room(), undefined, how({ seal: later })))) as Error).message).toBe('Too many');
    expect(later).toHaveBeenCalledOnce();
  });

  it('sends nothing once its user signed out, however long it waited in line', async () => {
    vi.useFakeTimers();
    const r = room();
    let session = 1;
    let fails = 1;
    const seal = vi.fn(async (m?: UnsentMessage) => { if (fails-- > 0) throw busy(); return m!.key; });
    const sends = ['first', 'second'].map((k) => caught(sealInOrder(r, msg(k), how({ seal, session: () => session }))));
    await vi.advanceTimersByTimeAsync(500);
    session = 2;
    await vi.advanceTimersByTimeAsync(5000);
    for (const e of await Promise.all(sends)) expect((e as Error).message).toMatch(/signed out/);
    expect(seal).toHaveBeenCalledOnce();
  });
});
