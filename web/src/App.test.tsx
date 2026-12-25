import { StrictMode } from 'react';
import { afterEach, expect, it, vi } from 'vitest';
import { act, cleanup, fireEvent, render, screen, waitFor } from '@testing-library/react';
import { App } from './App';
import { ErrorBoundary } from './components/ErrorBoundary';
import { retireDevice, signOutLosesKeys } from './chat/e2ee';
import { browserPushEndpoint, forgetNotifications } from './chat/push';

vi.mock('./chat/e2ee', async () => ({
  ...await import('./chat/e2eeFake'),
  retireDevice: vi.fn(() => ({ wait: Promise.resolve(true), replaceIfRetired: async () => undefined })),
  signOutLosesKeys: vi.fn(async () => 'no' as const),
}));
vi.mock('./chat/push', async (importOriginal) => ({
  ...(await importOriginal<typeof import('./chat/push')>()),
  browserPushEndpoint: vi.fn(async () => 'https://push.example/ep'),
  forgetNotifications: vi.fn(async () => {}),
}));

const json = (v: unknown, status = 200) => new Response(JSON.stringify(v), { status, headers: { 'Content-Type': 'application/json' } });
const member = { username: 'bob', display_name: 'Bob', role: 'user', must_change_password: false };

function stubServer(logout: () => Promise<Response>, me: unknown = { authenticated: true, user: member }, mode?: 'hosted' | 'email') {
  vi.stubGlobal('WebSocket', class { close() {} send() {} });
  vi.stubGlobal('fetch', vi.fn(async (input: RequestInfo | URL) => {
    const url = String(input);
    if (url === '/api/auth/me') return json(me);
    if (url === '/api/settings') return json({ app_name: 'KyMessages', chat_url: '', sign_in_mode: mode });
    if (url === '/api/v1/bootstrap') {
      return json({
        user: { id: 'u_bob', username: 'bob', display_name: 'Bob', role: 'user' },
        tenant: { id: 'default', slug: 'default', display_name: 'KyMessages', plan: 'self_hosted' },
        rooms: [],
      });
    }
    if (url === '/api/v1/users') return json({ users: [{ id: 'u_bob', username: 'bob', display_name: 'Bob' }] });
    if (url === '/api/v1/suite/apps') return json({ apps: [] });
    if (url === '/api/auth/logout') return logout();
    return json({ error: 'not stubbed' }, 404);
  }));
}

afterEach(() => { cleanup(); vi.unstubAllGlobals(); vi.mocked(forgetNotifications).mockClear(); });

it('stays signed in and says so when the server refuses sign-out', async () => {
  stubServer(async () => json({ error: 'Invalid CSRF token' }, 403));
  render(<App />);
  fireEvent.click((await screen.findAllByRole('button', { name: 'Sign out' }))[0]);
  expect((await screen.findByRole('alert')).textContent).toContain('You are still signed in: Invalid CSRF token');
  expect(screen.getByText('Bob')).toBeTruthy();
});

it('follows a timed-out retirement when the server refuses sign-out', async () => {
  const replaceIfRetired = vi.fn(async () => undefined);
  vi.mocked(retireDevice).mockReturnValueOnce({ wait: Promise.resolve(false), replaceIfRetired });
  stubServer(async () => json({ error: 'Invalid CSRF token' }, 403));
  render(<App />);
  fireEvent.click((await screen.findAllByRole('button', { name: 'Sign out' }))[0]);
  expect((await screen.findByRole('alert')).textContent).toContain('You are still signed in');
  expect(replaceIfRetired).toHaveBeenCalledOnce();
});

it('stays signed in when sign-out cannot reach the server', async () => {
  stubServer(async () => { throw new TypeError('Failed to fetch'); });
  render(<App />);
  fireEvent.click((await screen.findAllByRole('button', { name: 'Sign out' }))[0]);
  expect((await screen.findByRole('alert')).textContent).toContain('You are still signed in');
  expect(screen.getByText('Bob')).toBeTruthy();
});

it('retries a sign-out refused for a lost CSRF cookie once /api/auth/me has issued a new one', async () => {
  const logout = vi.fn().mockResolvedValueOnce(json({ error: 'Invalid CSRF token' }, 403)).mockResolvedValueOnce(json({ logged_out: true }));
  stubServer(logout);
  render(<App />);
  fireEvent.click((await screen.findAllByRole('button', { name: 'Sign out' }))[0]);
  expect(await screen.findByLabelText('Username')).toBeTruthy();
  expect(logout).toHaveBeenCalledTimes(2);
});

it('shows sign-in when a refused sign-out finds the session already gone', async () => {
  let signedIn = true;
  vi.stubGlobal('WebSocket', class { close() {} send() {} });
  stubServer(async () => { signedIn = false; return json({ error: 'Invalid CSRF token' }, 403); });
  const served = vi.mocked(fetch).getMockImplementation()!;
  vi.stubGlobal('fetch', vi.fn(async (input: RequestInfo | URL, init?: RequestInit) =>
    String(input) === '/api/auth/me' && !signedIn ? json({ authenticated: false }) : served(input, init)));
  render(<App />);
  fireEvent.click((await screen.findAllByRole('button', { name: 'Sign out' }))[0]);
  expect(await screen.findByLabelText('Username')).toBeTruthy();
});

it('returns to sign-in only after the server confirms sign-out', async () => {
  stubServer(async () => json({ logged_out: true }));
  render(<App />);
  fireEvent.click((await screen.findAllByRole('button', { name: 'Sign out' }))[0]);
  expect(await screen.findByLabelText('Username')).toBeTruthy();
  expect(screen.queryByRole('alert')).toBeNull();
});


it.each([
  ['/login', '/'],
  ['/login?return_to=%2Fconsole%23dm%3Dperson', '/console#dm=person'],
  ['/console?view=chat#room=welcome', '/console?view=chat#room=welcome'],
])('starts hosted SSO directly from %s without rendering a login form', async (path, returnTo) => {
  stubServer(async () => json({}), { authenticated: false }, 'hosted');
  window.history.replaceState(null, '', path);
  const replace = vi.fn();
  vi.stubGlobal('location', Object.assign(new URL(window.location.href), { replace }));
  try {
    const { container } = render(<StrictMode><App /></StrictMode>);
    const prompts: Element[] = [];
    const observer = new MutationObserver((records) => {
      for (const record of records) {
        for (const node of record.addedNodes) {
          if (node instanceof Element && (node.matches('form') || node.querySelector('form'))) prompts.push(node);
        }
      }
    });
    observer.observe(container, { childList: true, subtree: true });
    try {
      await waitFor(() => expect(replace).toHaveBeenCalledOnce());
      expect(replace).toHaveBeenCalledWith(`/api/sso/kyidentity/login?${new URLSearchParams({ web: '1', return_to: returnTo })}`);
      expect(prompts).toEqual([]);
      expect(container.querySelector('form')).toBeNull();
    } finally { observer.disconnect(); }
  } finally { window.history.replaceState(null, '', '/'); }
});

it.each([
  ['yes', /key backup is full, so some messages/],
  ['unknown', /can't check whether some messages/],
] as const)('asks before a sign-out that may delete keys the full backup did not take: %s', async (lost, text) => {
  vi.mocked(retireDevice).mockClear();
  vi.mocked(signOutLosesKeys).mockResolvedValue(lost);
  const logout = vi.fn(async () => json({}));
  stubServer(logout);
  const ask = vi.spyOn(window, 'confirm').mockReturnValue(false);
  try {
    render(<App />);
    fireEvent.click((await screen.findAllByRole('button', { name: 'Sign out' }))[0]);
    await waitFor(() => expect(ask).toHaveBeenCalledWith(expect.stringMatching(text)));
    await new Promise((r) => setTimeout(r, 20));
    expect(retireDevice).not.toHaveBeenCalled();
    expect(logout).not.toHaveBeenCalled();
    ask.mockReturnValue(true);
    fireEvent.click(screen.getAllByRole('button', { name: 'Sign out' })[0]);
    await waitFor(() => expect(logout).toHaveBeenCalledOnce());
  } finally {
    vi.mocked(signOutLosesKeys).mockResolvedValue('no');
    ask.mockRestore();
  }
});

it('neither asks nor waits when the account was signed out elsewhere or removed', async () => {
  vi.mocked(signOutLosesKeys).mockClear().mockReturnValue(new Promise(() => undefined));
  const ask = vi.spyOn(window, 'confirm').mockReturnValue(false);
  stubServer(async () => json({}));
  const sockets: { onmessage?: (e: { data: string }) => void }[] = [];
  vi.stubGlobal('WebSocket', class { constructor() { sockets.push(this as never); } close() {} send() {} });
  try {
    render(<App />);
    await waitFor(() => expect(sockets.length).toBeGreaterThan(0));
    act(() => sockets[0].onmessage?.({ data: JSON.stringify({ t: 'auth.revoked' }) }));
    expect(await screen.findByLabelText('Username')).toBeTruthy();
    expect(signOutLosesKeys).not.toHaveBeenCalled();
    expect(ask).not.toHaveBeenCalled();
  } finally {
    vi.mocked(signOutLosesKeys).mockResolvedValue('no');
    ask.mockRestore();
  }
});

it('does not automatically start hosted SSO after deliberate sign-out', async () => {
  stubServer(async () => json({ logged_out: true }), { authenticated: true, user: member }, 'hosted');
  const replace = vi.fn();
  vi.stubGlobal('location', Object.assign(new URL(window.location.href), { replace }));
  render(<App />);
  fireEvent.click((await screen.findAllByRole('button', { name: 'Sign out' }))[0]);
  const next = await screen.findByRole('link', { name: 'Sign in again' });
  expect(next.getAttribute('href')).toContain('&retry=1&fresh=1');
  expect(replace).not.toHaveBeenCalled();
});

it('shows an error for a malformed session instead of a blank page', async () => {
  stubServer(async () => json({}), { authenticated: true, user: { username: 42 } });
  render(<App />);
  expect((await screen.findByRole('alert')).textContent).toContain('Could not load the console: Invalid response from the server');
  await waitFor(() => expect(screen.getByLabelText('Username')).toBeTruthy());
});

it('catches a render failure in a page and keeps a message on screen', () => {
  const Broken = () => { throw new Error('boom'); };
  vi.spyOn(console, 'error').mockImplementation(() => {});
  render(<ErrorBoundary><Broken /></ErrorBoundary>);
  expect(screen.getByRole('alert').textContent).toContain('This page failed to load: boom');
  vi.restoreAllMocks();
});

it('opens preferences via the bottom settings gear and omits Pair Device', async () => {
  stubServer(async () => json({ logged_out: true }));
  render(<App />);
  const gear = (await screen.findAllByRole('button', { name: 'Settings' }))[0];
  expect(screen.queryByRole('button', { name: /pair device/i })).toBeNull();
  fireEvent.click(gear);
  expect(await screen.findByRole('heading', { name: 'Preferences' })).toBeTruthy();
  fireEvent.click(screen.getByRole('button', { name: /back to chat/i }));
  expect((await screen.findAllByRole('button', { name: 'Settings' }))[0]).toBeTruthy();
});

it('drops the push subscription with the session when signing out from Settings', async () => {
  let sent: unknown;
  stubServer(async () => json({ logged_out: true }));
  const stubbed = vi.mocked(fetch).getMockImplementation()!;
  vi.mocked(fetch).mockImplementation(async (input, init) => {
    if (String(input) === '/api/auth/logout') sent = JSON.parse(String(init?.body));
    return stubbed(input, init);
  });
  render(<App />);
  fireEvent.click((await screen.findAllByRole('button', { name: 'Settings' }))[0]);
  await screen.findByRole('heading', { name: 'Preferences' });
  fireEvent.click(screen.getAllByRole('button', { name: 'Sign out' })[0]);
  expect(await screen.findByLabelText('Username')).toBeTruthy();
  expect(sent).toEqual({ push_endpoint: 'https://push.example/ep' });
  expect(browserPushEndpoint).toHaveBeenCalled();
  await waitFor(() => expect(forgetNotifications).toHaveBeenCalledTimes(1));
});

it('keeps push on when the server refuses sign-out', async () => {
  stubServer(async () => json({ error: 'Invalid CSRF token' }, 403));
  render(<App />);
  fireEvent.click((await screen.findAllByRole('button', { name: 'Sign out' }))[0]);
  await screen.findByRole('alert');
  expect(forgetNotifications).not.toHaveBeenCalled();
});

it('opens Chat on the room a notification click names, from another page', async () => {
  const listeners: Array<(ev: MessageEvent) => void> = [];
  vi.stubGlobal('navigator', Object.assign(Object.create(navigator), {
    serviceWorker: {
      addEventListener: (_: string, fn: (ev: MessageEvent) => void) => listeners.push(fn),
      removeEventListener: () => {},
    },
  }));
  stubServer(async () => json({ logged_out: true }));
  render(<App />);
  fireEvent.click((await screen.findAllByRole('button', { name: 'Settings' }))[0]);
  await screen.findByRole('heading', { name: 'Preferences' });
  for (const fn of listeners) fn(new MessageEvent('message', { data: { type: 'kymessages.navigate', roomId: 'rm 1' } }));
  expect((await screen.findAllByRole('button', { name: 'Settings' }))[0]).toBeTruthy();
  expect(screen.queryByRole('heading', { name: 'Preferences' })).toBeNull();
  expect(window.location.hash).toBe('#room=rm%201');
});

it('clears the room hash when Chat gives way to Settings', async () => {
  stubServer(async () => json({ logged_out: true }));
  render(<App />);
  const gear = (await screen.findAllByRole('button', { name: 'Settings' }))[0];
  window.history.replaceState(null, '', '/#room=rm_seen');
  fireEvent.click(gear);
  await screen.findByRole('heading', { name: 'Preferences' });
  expect(window.location.hash).toBe('');
});
