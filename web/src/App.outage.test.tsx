import 'fake-indexeddb/auto';
import { readFileSync } from 'node:fs';
import { afterEach, beforeAll, expect, it, vi } from 'vitest';
import { cleanup, render, screen, waitFor } from '@testing-library/react';
import { App } from './App';
import { loadPQCFrom } from './pqc/index';
import { clearKeyring } from './chat/keyring';

vi.mock('./chat/e2ee', async () => ({
  ...await import('./chat/e2eeFake'),
  retireDevice: vi.fn(() => ({ wait: Promise.resolve(true), replaceIfRetired: async () => undefined })),
}));
vi.mock('./chat/keyring', async (original) => {
  const real = await original<typeof import('./chat/keyring')>();
  return { ...real, clearKeyring: vi.fn(real.clearKeyring) };
});

beforeAll(async () => {
  await loadPQCFrom(readFileSync('src/pqc/pqc.wasm'));
});
afterEach(() => { cleanup(); vi.unstubAllGlobals(); vi.useRealTimers(); sessionStorage.clear(); });

const json = (v: unknown, status = 200, headers: Record<string, string> = {}) =>
  new Response(JSON.stringify(v), { status, headers: { 'Content-Type': 'application/json', ...headers } });
const keyring = { issuer: 'https://id.example.test', client_id: 'chat-client', redirect_uri: 'https://chat.example.test/api/sso/kyidentity/callback' };

// A server that cannot check the session (503 while its database is unreachable) has not signed
// anyone out: the browser keeps its cached keyring key, starts no sign-in, says why it waits,
// and asks again until the server answers.
it('waits out a 503 from /api/auth/me without signing out or dropping the keyring key', async () => {
  let down = true;
  const calls: string[] = [];
  vi.stubGlobal('location', Object.assign(new URL(window.location.href), { assign: vi.fn(), replace: vi.fn() }));
  vi.stubGlobal('fetch', vi.fn(async (input: RequestInfo | URL) => {
    const url = String(input);
    calls.push(url);
    if (url === '/api/auth/me') return down ? json({ error: 'unavailable', code: 'unavailable' }, 503, { 'Retry-After': '1' }) : json({ authenticated: false });
    if (url === '/api/settings') return json({ app_name: 'KyMessages', chat_url: '', sign_in_mode: 'hosted', keyring });
    if (url === '/api/sso/kyidentity/login') return json({ error: 'Suite sign-in is unavailable' }, 502);
    return json({ error: 'not stubbed' }, 404);
  }));
  vi.mocked(clearKeyring).mockClear();
  render(<App />);
  expect(await screen.findByText(/temporarily unavailable/)).toBeTruthy();
  await waitFor(() => expect(calls.filter((u) => u === '/api/auth/me').length).toBeGreaterThanOrEqual(2), { timeout: 3000 });
  expect(clearKeyring).not.toHaveBeenCalled();
  expect(calls).not.toContain('/api/sso/kyidentity/login');

  // Once the server answers (here: really signed out), it goes on as before.
  down = false;
  await waitFor(() => expect(clearKeyring).toHaveBeenCalled(), { timeout: 3000 });
  await waitFor(() => expect(screen.queryByText(/temporarily unavailable/)).toBeNull());
});
