import { afterEach, describe, expect, it, vi } from 'vitest';
import { StorageUnavailable, Transient } from '../crypto/records';
import type { UnsentMessage } from '../crypto/unsent';
import { ChatRequestError } from './client';
import { isFresh, limitSend, RESEND_MS, refused, SEAL_WAIT_MS, sealInOrder, SEND_LIMIT_MS } from './unsentSends';

afterEach(() => vi.useRealTimers());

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
  const msg = (key: string): UnsentMessage => ({ key, room_id: 'r', room_name: '', body: key, files: [], sent_at: 0 });
  const busy = () => new Transient('Too many');
  const caught = (p: Promise<unknown>) => p.catch((e: unknown) => e);

  it('tries again by the kept copy, and holds later messages of the room, not of others', async () => {
    vi.useFakeTimers();
    const sealed: string[] = [];
    const seen: unknown[] = [];
    let fails = 2;
    const kept = async (key: string) => ({ ...msg(key), members: ['u_a'] });
    const seal = async (m?: UnsentMessage) => {
      if (m!.key === 'first') { seen.push(m!.members); if (fails-- > 0) throw busy(); }
      sealed.push(m!.key);
      return m!.key;
    };
    const send = (room: string, key: string) => sealInOrder(room, msg(key), seal, kept, () => 1);
    const all = [send('r', 'first'), send('r', 'second'), send('r2', 'elsewhere')];
    await vi.advanceTimersByTimeAsync(500);
    expect(sealed).toEqual(['elsewhere']);
    await vi.advanceTimersByTimeAsync(3000);
    expect(sealed).toEqual(['elsewhere', 'first', 'second']);
    expect(await Promise.all(all)).toEqual(['first', 'second', 'elsewhere']);
    expect(seen).toEqual([undefined, ['u_a'], ['u_a']]); // only who it was first encrypted for
  });

  it('gives up with the last reason, before the send itself runs out of time', async () => {
    vi.useFakeTimers();
    const seal = vi.fn(async () => { throw busy(); });
    const e = caught(limitSend((s) => sealInOrder('r', msg('k'), seal, async (k) => msg(k), () => 1, s)));
    await vi.advanceTimersByTimeAsync(SEAL_WAIT_MS);
    expect(((await e) as Error).message).toBe('Too many');
    const tries = seal.mock.calls.length;
    expect(tries).toBeGreaterThan(5);
    await vi.advanceTimersByTimeAsync(SEND_LIMIT_MS);
    expect(seal).toHaveBeenCalledTimes(tries);
  });

  it('does not repeat a refusal, nor a message that is not kept', async () => {
    const no = vi.fn(async () => { throw new Error('no'); });
    expect(((await caught(sealInOrder('r', msg('k'), no, async (k) => msg(k), () => 1))) as Error).message).toBe('no');
    expect(no).toHaveBeenCalledOnce();
    vi.useFakeTimers();
    const later = vi.fn(async () => { throw busy(); });
    const both = [sealInOrder('a', undefined, later, async (k) => msg(k), () => 1), sealInOrder('b', msg('k'), later, async () => undefined, () => 1)].map(caught);
    await vi.advanceTimersByTimeAsync(5000);
    for (const e of await Promise.all(both)) expect((e as Error).message).toBe('Too many');
    expect(later).toHaveBeenCalledTimes(2);
  });

  it('sends nothing once its user signed out, however long it waited in line', async () => {
    vi.useFakeTimers();
    let session = 1;
    let fails = 1;
    const seal = vi.fn(async (m?: UnsentMessage) => { if (fails-- > 0) throw busy(); return m!.key; });
    const sends = ['first', 'second'].map((k) => caught(sealInOrder('r', msg(k), seal, async (x) => msg(x), () => session)));
    await vi.advanceTimersByTimeAsync(500);
    session = 2;
    await vi.advanceTimersByTimeAsync(5000);
    for (const e of await Promise.all(sends)) expect((e as Error).message).toMatch(/signed out/);
    expect(seal).toHaveBeenCalledOnce();
  });
});
