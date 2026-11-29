import { describe, expect, it } from 'vitest';
import { safetyNumber } from './safetyNumber';

const alice = { userId: 'usr_alice', fingerprint: 'a'.repeat(64) };
const bob = { userId: 'usr_bob', fingerprint: 'b'.repeat(64) };

describe('safetyNumber (KM-2 H3)', () => {
  it('is the same 60 digits on both sides', async () => {
    const n = await safetyNumber(alice, bob);
    expect(n).toMatch(/^(\d{5} ){11}\d{5}$/);
    expect(await safetyNumber(bob, alice)).toBe(n);
  });

  it('changes when either key is substituted', async () => {
    const n = await safetyNumber(alice, bob);
    expect(await safetyNumber(alice, { ...bob, fingerprint: 'c'.repeat(64) })).not.toBe(n);
    expect(await safetyNumber({ ...alice, fingerprint: 'c'.repeat(64) }, bob)).not.toBe(n);
  });
});
