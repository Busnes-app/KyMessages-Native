import { afterEach, expect, it, vi } from 'vitest';
import { orgNotActive } from './orgActive';

afterEach(() => vi.unstubAllGlobals());

// Only the server's own word counts: no answer, or a 403 from a proxy, says nothing about the organization.
it.each<[string, boolean, () => Response]>([
  ['the server says so', true, () => new Response('{"code":"org_not_active"}', { status: 403 })],
  ['a 403 that is not JSON', false, () => new Response('<html>', { status: 403 })],
  ['no answer', false, () => { throw new TypeError('Failed to fetch'); }],
])('is the organization not active: %s', async (_, want, answer) => {
  vi.stubGlobal('fetch', vi.fn(async () => answer()));
  expect(await orgNotActive()).toBe(want);
});
