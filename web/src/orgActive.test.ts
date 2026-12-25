import { afterEach, expect, it, vi } from 'vitest';
import { sessionState, type SessionState } from './orgActive';

afterEach(() => { vi.unstubAllGlobals(); localStorage.clear(); });

const json = (v: unknown, status = 200) => new Response(JSON.stringify(v), { status, headers: { Date: new Date(Date.UTC(2031, 0, 1)).toUTCString() } });

// Only the server's own word counts: no answer, or a 403 from a proxy, says nothing about the session.
it.each<[string, SessionState, () => Response]>([
  ['the organization is not active', 'org_not_active', () => json({ code: 'org_not_active' }, 403)],
  ['a 403 that is not JSON', '', () => new Response('<html>', { status: 403 })],
  ['no answer', '', () => { throw new TypeError('Failed to fetch'); }],
  ['unavailable', '', () => json({ code: 'unavailable' }, 503)],
  ['another body', '', () => json({ ok: true })],
  ['signed in', '', () => json({ authenticated: true })],
  ['something ended it', 'ended', () => json({ authenticated: false, reason: 'ended' })],
  ['it ran out', 'expired', () => json({ authenticated: false, reason: 'expired' })],
  ["this browser's new cookie is on its way", '', () => json({ authenticated: false, reason: 'renewed' })],
  ['nobody knows', 'expired', () => json({ authenticated: false })],
  ['a sign-in in another tab meanwhile', '', () => { localStorage.setItem('ky-chat-data', '1.b'); return json({ authenticated: false, reason: 'ended' }); }],
])('why the server refuses the session: %s', async (_, want, answer) => {
  vi.stubGlobal('fetch', vi.fn(async () => answer()));
  expect(await sessionState()).toEqual({ state: want, mark: null });
});
