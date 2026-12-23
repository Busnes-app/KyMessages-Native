import { afterEach, describe, expect, it, vi } from 'vitest';
import { StorageUnavailable } from '../crypto/records';
import { ChatRequestError } from './client';
import { isFresh, limitSend, RESEND_MS, refused, SEND_LIMIT_MS } from './unsentSends';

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
