import { describe, expect, it } from 'vitest';
import { StorageUnavailable } from '../crypto/records';
import { ChatRequestError } from './client';
import { isFresh, RESEND_MS, refused } from './unsentSends';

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
});
