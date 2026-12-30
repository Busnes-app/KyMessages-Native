import 'fake-indexeddb/auto';
import { readFileSync } from 'node:fs';
import { afterEach, beforeAll, expect, it, vi } from 'vitest';
import { act, cleanup, render, screen, waitFor } from '@testing-library/react';
import { App } from './App';
import { loadPQCFrom } from './pqc/index';
import { closeKeyring, forgetKey } from './chat/keyring';

vi.mock('./chat/e2ee', async () => ({
  ...await import('./chat/e2eeFake'),
  retireDevice: vi.fn(() => ({ wait: Promise.resolve(true), unsaved: () => false, replaceIfRetired: async () => undefined })),
}));
vi.mock('./chat/keyring', async (original) => {
  const real = await original<typeof import('./chat/keyring')>();
  return { ...real, closeKeyring: vi.fn(real.closeKeyring), forgetKey: vi.fn(real.forgetKey) };
});

beforeAll(async () => {
  await loadPQCFrom(readFileSync('src/pqc/pqc.wasm'));
});
afterEach(() => { cleanup(); vi.unstubAllGlobals(); vi.restoreAllMocks(); sessionStorage.clear(); });

const json = (v: unknown, status = 200, headers: Record<string, string> = {}) =>
  new Response(JSON.stringify(v), { status, headers: { 'Content-Type': 'application/json', ...headers } });
const keyring = { issuer: 'https://id.example.test', client_id: 'chat-client', redirect_uri: 'https://chat.example.test/api/sso/kyidentity/callback' };

// A server that cannot check the session (503 while its database is unreachable) has not signed
// anyone out: the browser keeps its cached keyring key, starts no sign-in, says why it waits,
// and asks again until the server answers.
it('waits out a 503 from /api/auth/me without signing out or dropping the keyring key', async () => {
  vi.spyOn(Math, 'random').mockReturnValue(0); // the shortest jittered delay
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
  vi.mocked(closeKeyring).mockClear();
  vi.mocked(forgetKey).mockClear();
  render(<App />);
  expect(await screen.findByText(/temporarily unavailable/)).toBeTruthy();
  await waitFor(() => expect(calls.filter((u) => u === '/api/auth/me').length).toBeGreaterThanOrEqual(2), { timeout: 5000 });
  expect(closeKeyring).not.toHaveBeenCalled();
  expect(forgetKey).not.toHaveBeenCalled();
  expect(calls).not.toContain('/api/sso/kyidentity/login');

  // Once the server answers (here: really signed out), it goes on as before.
  down = false;
  await waitFor(() => expect(forgetKey).toHaveBeenCalled(), { timeout: 10000 });
  await waitFor(() => expect(screen.queryByText(/temporarily unavailable/)).toBeNull());
  await waitFor(() => expect(calls).toContain('/api/sso/kyidentity/login')); // sign-in starts as before
});

// Only an explicit authenticated:false is a sign-out. A 200 of another shape, or no answer at all
// (the network failed) is treated like a 503: the key stays and the app asks again.
it.each([
  ['a 200 without authenticated', () => json({ ok: true })],
  ['a network failure', () => { throw new TypeError('Failed to fetch'); }],
  ['a 403 for another reason', () => json({ error: 'Forbidden', code: 'forbidden' }, 403)],
])('treats %s from /api/auth/me as unavailable', async (_, me) => {
  vi.spyOn(Math, 'random').mockReturnValue(0);
  const calls: string[] = [];
  vi.stubGlobal('location', Object.assign(new URL(window.location.href), { assign: vi.fn(), replace: vi.fn() }));
  vi.stubGlobal('fetch', vi.fn(async (input: RequestInfo | URL) => {
    const url = String(input);
    calls.push(url);
    if (url === '/api/auth/me') return me();
    if (url === '/api/settings') return json({ app_name: 'KyMessages', chat_url: '', sign_in_mode: 'hosted', keyring });
    return json({ error: 'not stubbed' }, 404);
  }));
  vi.mocked(closeKeyring).mockClear();
  vi.mocked(forgetKey).mockClear();
  render(<App />);
  expect(await screen.findByText(/temporarily unavailable/)).toBeTruthy();
  await waitFor(() => expect(calls.filter((u) => u === '/api/auth/me').length).toBeGreaterThanOrEqual(2), { timeout: 5000 });
  expect(closeKeyring).not.toHaveBeenCalled();
  expect(forgetKey).not.toHaveBeenCalled();
  expect(calls).not.toContain('/api/sso/kyidentity/login');
});

// An explicit authenticated:false clears the cached key even when /api/settings could not be
// read; the page then asks again until the settings load, and the sign-in goes on.
it('clears the keyring key on authenticated:false while /api/settings is unavailable, then retries', async () => {
  vi.spyOn(Math, 'random').mockReturnValue(0);
  let settingsDown = true;
  const calls: string[] = [];
  vi.stubGlobal('location', Object.assign(new URL(window.location.href), { assign: vi.fn(), replace: vi.fn() }));
  vi.stubGlobal('fetch', vi.fn(async (input: RequestInfo | URL) => {
    const url = String(input);
    calls.push(url);
    if (url === '/api/auth/me') return json({ authenticated: false });
    if (url === '/api/settings') return settingsDown ? json({ error: 'unavailable', code: 'unavailable' }, 503, { 'Retry-After': '1' }) : json({ app_name: 'KyMessages', chat_url: '', sign_in_mode: 'hosted', keyring });
    if (url === '/api/sso/kyidentity/login') return json({ error: 'Suite sign-in is unavailable' }, 502);
    return json({ error: 'not stubbed' }, 404);
  }));
  vi.mocked(closeKeyring).mockClear();
  vi.mocked(forgetKey).mockClear();
  render(<App />);
  await waitFor(() => expect(forgetKey).toHaveBeenCalled());
  expect(await screen.findByText(/temporarily unavailable/)).toBeTruthy();
  await waitFor(() => expect(calls.filter((u) => u === '/api/settings').length).toBeGreaterThanOrEqual(2), { timeout: 5000 });
  expect(calls).not.toContain('/api/sso/kyidentity/login');
  settingsDown = false;
  await waitFor(() => expect(screen.queryByText(/temporarily unavailable/)).toBeNull(), { timeout: 10000 });
  await waitFor(() => expect(calls).toContain('/api/sso/kyidentity/login'));
});

// A signed-in session whose settings cannot be read waits: the keyring needs them, and nothing
// is cleared.
it('waits with authenticated:true while /api/settings is unavailable', async () => {
  vi.spyOn(Math, 'random').mockReturnValue(0);
  const calls: string[] = [];
  vi.stubGlobal('location', Object.assign(new URL(window.location.href), { assign: vi.fn(), replace: vi.fn() }));
  vi.stubGlobal('fetch', vi.fn(async (input: RequestInfo | URL) => {
    const url = String(input);
    calls.push(url);
    if (url === '/api/auth/me') return json({ authenticated: true, user: { id: 'usr_a', username: 'a', role: 'user' } });
    if (url === '/api/settings') return json({ error: 'unavailable', code: 'unavailable' }, 503, { 'Retry-After': '1' });
    return json({ error: 'not stubbed' }, 404);
  }));
  vi.mocked(closeKeyring).mockClear();
  vi.mocked(forgetKey).mockClear();
  render(<App />);
  expect(await screen.findByText(/temporarily unavailable/)).toBeTruthy();
  await waitFor(() => expect(calls.filter((u) => u === '/api/settings').length).toBeGreaterThanOrEqual(2), { timeout: 5000 });
  expect(closeKeyring).not.toHaveBeenCalled();
  expect(forgetKey).not.toHaveBeenCalled();
});

// A 403 org_not_active is no sign-out either: the page says what is wrong and whom to ask, keeps
// the key, shows no sign-in, asks again only every 30 to 60 seconds, and goes on by itself.
it('says that the organization is not active, asks again slowly, and goes on once it is', async () => {
  vi.useFakeTimers({ shouldAdvanceTime: true });
  vi.spyOn(Math, 'random').mockReturnValue(0); // the shortest delay
  let active = false;
  let down = false;
  const calls: string[] = [];
  vi.stubGlobal('location', Object.assign(new URL(window.location.href), { assign: vi.fn(), replace: vi.fn() }));
  vi.stubGlobal('fetch', vi.fn(async (input: RequestInfo | URL) => {
    const url = String(input);
    calls.push(url);
    if (url === '/api/auth/me') {
      if (down) return json({ error: 'unavailable', code: 'unavailable' }, 503);
      return active
        ? json({ authenticated: true, user: { id: 'usr_a', username: 'a', role: 'user', must_change_password: true } })
        : json({ error: 'Organization is suspended or inactive', code: 'org_not_active' }, 403);
    }
    if (url === '/api/settings') return json({ app_name: 'KyMessages', chat_url: '', sign_in_mode: 'hosted', keyring });
    return json({ error: 'not stubbed' }, 404);
  }));
  const asked = () => calls.filter((u) => u === '/api/auth/me').length;
  vi.mocked(closeKeyring).mockClear();
  vi.mocked(forgetKey).mockClear();
  try {
    render(<App />);
    expect(await screen.findByText('Your organization isn’t active in KyMessages')).toBeTruthy();
    expect(screen.getByText(/Ask your organization’s administrator/)).toBeTruthy();
    expect(screen.queryByText(/temporarily unavailable|Checking your session|Loading/)).toBeNull();
    await act(() => vi.advanceTimersByTimeAsync(25_000));
    expect(asked()).toBe(1);
    await act(() => vi.advanceTimersByTimeAsync(6_000));
    expect(asked()).toBe(2);
    expect(screen.getByText('Your organization isn’t active in KyMessages')).toBeTruthy();
    expect(closeKeyring).not.toHaveBeenCalled();
    expect(forgetKey).not.toHaveBeenCalled();
    expect(calls).not.toContain('/api/sso/kyidentity/login');
    // Another answer replaces the notice, and it comes back with the next one.
    down = true;
    await act(() => vi.advanceTimersByTimeAsync(31_000));
    expect(screen.queryByText(/isn’t active/)).toBeNull();
    expect(screen.getByText(/temporarily unavailable/)).toBeTruthy();
    down = false;
    await act(() => vi.advanceTimersByTimeAsync(31_000));
    expect(screen.getByText('Your organization isn’t active in KyMessages')).toBeTruthy();
    expect(screen.queryByText(/temporarily unavailable/)).toBeNull();
    expect(closeKeyring).not.toHaveBeenCalled();
    expect(forgetKey).not.toHaveBeenCalled();
    active = true;
    await act(() => vi.advanceTimersByTimeAsync(31_000));
    await waitFor(() => expect(screen.queryByText(/isn’t active/)).toBeNull());
    expect(await screen.findByRole('button', { name: 'Sign out' })).toBeTruthy();
    expect(closeKeyring).not.toHaveBeenCalled();
    expect(forgetKey).not.toHaveBeenCalled();
  } finally {
    vi.useRealTimers();
  }
});
