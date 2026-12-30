import 'fake-indexeddb/auto';
import { readFileSync } from 'node:fs';
import { afterEach, beforeAll, expect, it, vi } from 'vitest';
import { cleanup, render, screen, waitFor } from '@testing-library/react';
import { App } from './App';
import { loadPQCFrom } from './pqc/index';
import { closeKeyring, forgetKey } from './chat/keyring';

vi.mock('./chat/e2ee', async () => ({
  ...await import('./chat/e2eeFake'),
  retireDevice: vi.fn(() => ({ wait: Promise.resolve(true), unsaved: () => false, replaceIfRetired: async () => undefined })),
}));

beforeAll(async () => {
  await loadPQCFrom(readFileSync('src/pqc/pqc.wasm'));
});
afterEach(async () => { cleanup(); vi.unstubAllGlobals(); sessionStorage.clear(); closeKeyring(); await forgetKey(); });

const json = (v: unknown, status = 200) => new Response(JSON.stringify(v), { status, headers: { 'Content-Type': 'application/json' } });
const keyring = { issuer: 'https://id.example.test', client_id: 'chat-client', redirect_uri: 'https://chat.example.test/api/sso/kyidentity/callback' };
const settings = { app_name: 'KyMessages', chat_url: '', sign_in_mode: 'hosted', keyring };

it('starts hosted sign-in by POST with a fresh keyring_pk, never by a GET that would carry it', async () => {
  const calls: { url: string; init?: RequestInit }[] = [];
  const assign = vi.fn();
  vi.stubGlobal('location', Object.assign(new URL(window.location.href), { assign, replace: vi.fn() }));
  vi.stubGlobal('fetch', vi.fn(async (input: RequestInfo | URL, init?: RequestInit) => {
    const url = String(input);
    calls.push({ url, init });
    if (url === '/api/auth/me') return json({ authenticated: false });
    if (url === '/api/settings') return json(settings);
    if (url === '/api/sso/kyidentity/login') {
      const pk = (JSON.parse(String(init?.body)) as { keyring_pk: string }).keyring_pk;
      return json({ authorization_url: `${keyring.issuer}/oauth/authorize?client_id=chat-client&keyring_pk=${pk}` });
    }
    return json({ error: 'not stubbed' }, 404);
  }));
  render(<App />);
  await waitFor(() => expect(assign).toHaveBeenCalledOnce());
  const start = calls.filter((c) => c.url.startsWith('/api/sso/kyidentity/login'));
  expect(start).toHaveLength(1);
  expect(start[0].init?.method).toBe('POST');
  expect(start[0].url).not.toContain('keyring_pk');
  const body = JSON.parse(String(start[0].init?.body)) as { keyring_pk: string; return_to: string };
  expect(body.keyring_pk).toHaveLength(1622);
  expect(new URL(String(assign.mock.calls[0][0])).origin).toBe(keyring.issuer);
});

it('stays on a retry screen, not a passphrase or another origin, when sign-in cannot start', async () => {
  const assign = vi.fn();
  vi.stubGlobal('location', Object.assign(new URL(window.location.href), { assign, replace: vi.fn() }));
  vi.stubGlobal('fetch', vi.fn(async (input: RequestInfo | URL) => {
    const url = String(input);
    if (url === '/api/auth/me') return json({ authenticated: false });
    if (url === '/api/settings') return json(settings);
    if (url === '/api/sso/kyidentity/login') return json({ error: 'Suite sign-in is unavailable' }, 502);
    return json({ error: 'not stubbed' }, 404);
  }));
  render(<App />);
  expect(await screen.findByRole('button', { name: 'Try again' })).toBeTruthy();
  expect(assign).not.toHaveBeenCalled();
  expect(screen.queryByLabelText(/password|passphrase/i)).toBeNull();
});
