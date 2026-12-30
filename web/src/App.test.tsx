import { StrictMode } from 'react';
import { afterEach, describe, expect, it, vi } from 'vitest';
import { act, cleanup, fireEvent, render, screen, waitFor } from '@testing-library/react';
import { App } from './App';
import { ErrorBoundary } from './components/ErrorBoundary';
import { sendsHeld } from './chat/leaveGuard';
import { finishKeyBackup, lostAtSignOut, retireDevice, type LostAtSignOut } from './chat/e2ee';
import { browserPushEndpoint, forgetNotifications } from './chat/push';

vi.mock('./chat/e2ee', async () => ({
  ...await import('./chat/e2eeFake'),
  finishKeyBackup: vi.fn(async () => ({ keys: false, unsent: [] })),
  lostAtSignOut: vi.fn(async () => ({ keys: false, unsent: [] })),
  retireDevice: vi.fn(() => ({ wait: Promise.resolve(true), unsaved: () => false, replaceIfRetired: async () => undefined })),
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

const withId = { authenticated: true, user: { ...member, id: 'u_bob' } };
const keysLeft: LostAtSignOut = { keys: true, unsent: [] };
const clickSignOut = async () => fireEvent.click((await screen.findAllByRole('button', { name: 'Sign out' }))[0]);

it('asks before a sign-out that would lose keys, and staying keeps the session and the device', async () => {
  vi.mocked(retireDevice).mockClear();
  vi.mocked(finishKeyBackup).mockClear().mockResolvedValueOnce(keysLeft);
  const logout = vi.fn(async () => json({ logged_out: true }));
  stubServer(logout, withId);
  render(<App />);
  await clickSignOut();
  await clickSignOut(); // a second click while it saves asks nothing more
  await screen.findByRole('dialog', { name: 'Some messages may become unreadable' });
  expect(finishKeyBackup).toHaveBeenCalledOnce();
  fireEvent.click(screen.getByRole('button', { name: 'Stay signed in' }));
  await waitFor(() => expect(screen.queryByRole('dialog')).toBeNull());
  expect(retireDevice).not.toHaveBeenCalled();
  expect(logout).not.toHaveBeenCalled();
  expect(screen.getByText('Bob')).toBeTruthy();

  // The next try saves them, and asks nothing.
  await clickSignOut();
  expect(await screen.findByLabelText('Username')).toBeTruthy();
  expect(finishKeyBackup).toHaveBeenCalledTimes(2);
});

it.each([
  [{ keys: false, unsent: ['a'] }, 'A message has not been sent', /1 message has not been sent.*press Retry/, false],
  [{ keys: false, unsent: ['a', 'b', 'c'] }, 'Some messages have not been sent', /3 messages have not been sent.*press Retry/, false],
  [{ keys: true, unsent: ['a', 'b'] }, 'Some messages may be lost', /2 messages have not been sent/, true],
  [{ keys: true, onlyHere: 'unknown' as const, unsent: [], unread: true as const }, 'Some messages may be lost', /could not check this browser for messages.*could not check for messages that may only be readable in this browser/, true],
  [{ keys: false, unsent: [], onlyHere: 'some' as const }, 'Some messages may become unreadable', /^Some messages may become unreadable.*Some messages may only be readable in this browser\. If you sign out, you may not be able to read them again\. To keep reading them, stay signed in here\./, false],
  [{ keys: false, unsent: [], onlyHere: 'unknown' as const }, 'Some messages may become unreadable', /could not check for messages that may only be readable in this browser/, false],
  [{ keys: true, unsent: [], onlyHere: 'some' as const }, 'Some messages may become unreadable', /key backup.*sign out later.*may only be readable in this browser/, true],
])('counts messages that were not sent: %o', async (lost, name, text, keys) => {
  vi.mocked(retireDevice).mockClear();
  vi.mocked(finishKeyBackup).mockResolvedValueOnce(lost);
  stubServer(async () => json({ logged_out: true }), withId);
  render(<App />);
  await clickSignOut();
  const asked = await screen.findByRole('dialog', { name });
  expect(asked.textContent).toMatch(text);
  expect(asked.textContent?.includes('key backup')).toBe(keys);
  fireEvent.click(screen.getByRole('button', { name: 'Stay signed in' }));
  await waitFor(() => expect(screen.queryByRole('dialog')).toBeNull());
  expect(retireDevice).not.toHaveBeenCalled();
});

it('giving up messages that can only be read here gives up nothing that waits for the backup', async () => {
  vi.mocked(retireDevice).mockClear();
  vi.mocked(finishKeyBackup).mockResolvedValueOnce({ keys: false, unsent: [], onlyHere: 'some' });
  stubServer(async () => json({ logged_out: true }), withId);
  render(<App />);
  await clickSignOut();
  fireEvent.click(await screen.findByRole('button', { name: 'Sign out anyway' }));
  expect(await screen.findByLabelText('Username')).toBeTruthy();
  expect(vi.mocked(retireDevice).mock.calls).toEqual([[false]]);
});

it('signs out anyway when the person says so', async () => {
  vi.mocked(retireDevice).mockClear();
  vi.mocked(finishKeyBackup).mockResolvedValueOnce(keysLeft);
  stubServer(async () => json({ logged_out: true }), withId);
  render(<App />);
  await clickSignOut();
  fireEvent.click(await screen.findByRole('button', { name: 'Sign out anyway' }));
  expect(await screen.findByLabelText('Username')).toBeTruthy();
  expect(screen.queryByRole('dialog')).toBeNull();
  expect(retireDevice).toHaveBeenCalledOnce();
});

describe('what turns up while the device is being retired', () => {
  const run = async (first: LostAtSignOut, then: LostAtSignOut) => {
    const replaceIfRetired = vi.fn(async () => undefined);
    vi.mocked(retireDevice).mockReturnValueOnce({ wait: Promise.resolve(true), unsaved: () => false, replaceIfRetired });
    vi.mocked(finishKeyBackup).mockResolvedValueOnce(first);
    vi.mocked(lostAtSignOut).mockResolvedValueOnce(then);
    const logout = vi.fn(async () => json({ logged_out: true }));
    stubServer(logout, withId);
    render(<App />);
    await clickSignOut();
    return { logout, replaceIfRetired };
  };

  it('is asked about, and staying gives this browser a new device', async () => {
    const t = await run({ keys: false, unsent: [] }, { keys: false, unsent: ['late'] });
    fireEvent.click(await screen.findByRole('button', { name: 'Stay signed in' }));
    await waitFor(() => expect(t.replaceIfRetired).toHaveBeenCalledOnce());
    expect(t.logout).not.toHaveBeenCalled();
    expect(screen.getByText('Bob')).toBeTruthy();
    await clickSignOut(); // possible again
    expect(await screen.findByLabelText('Username')).toBeTruthy();
  });

  it.each<[LostAtSignOut, LostAtSignOut, RegExp]>([
    [{ keys: false, unsent: [] }, { keys: false, unsent: [], onlyHere: 'some' as const }, /may only be readable/],
    [{ keys: false, unsent: [], onlyHere: 'some' as const }, { keys: true, unsent: [], onlyHere: 'some' as const }, /key backup/],
  ])('is asked about: %o, then %o', async (first, then, text) => {
    const t = await run(first, then);
    if (first.onlyHere) fireEvent.click(await screen.findByRole('button', { name: 'Sign out anyway' }));
    await waitFor(() => expect(screen.getByRole('dialog').textContent).toMatch(text));
    expect(t.logout).not.toHaveBeenCalled();
    fireEvent.click(screen.getByRole('button', { name: 'Stay signed in' }));
    await waitFor(() => expect(t.replaceIfRetired).toHaveBeenCalledOnce());
  });

  it.each([
    { keys: false, unsent: [], onlyHere: 'some' as const },
    { keys: true, onlyHere: 'unknown' as const, unsent: [], unread: true as const },
  ])('is not asked about again after %o', async (first) => {
    const t = await run(first, { keys: false, unsent: [], onlyHere: 'some' });
    fireEvent.click(await screen.findByRole('button', { name: 'Sign out anyway' }));
    expect(await screen.findByLabelText('Username')).toBeTruthy();
    expect(t.logout).toHaveBeenCalledOnce();
  });

  it('is not asked about twice', async () => {
    const t = await run({ keys: true, unsent: ['a'] }, { keys: true, unsent: ['a'] });
    fireEvent.click(await screen.findByRole('button', { name: 'Sign out anyway' }));
    expect(await screen.findByLabelText('Username')).toBeTruthy();
    expect(t.logout).toHaveBeenCalledOnce();
  });
});

it('leaves the device in place until the person decides about keys that may still wait for it', async () => {
  const replaceIfRetired = vi.fn(async () => undefined);
  const logout = vi.fn(async () => json({ logged_out: true }));
  stubServer(logout, withId);
  render(<App />);
  const attempt = () => {
    vi.mocked(retireDevice).mockClear();
    vi.mocked(retireDevice).mockReturnValueOnce({ wait: Promise.resolve(false), unsaved: () => true, replaceIfRetired });
    vi.mocked(lostAtSignOut).mockResolvedValueOnce(keysLeft);
  };
  attempt();
  await clickSignOut();
  fireEvent.click(await screen.findByRole('button', { name: 'Stay signed in' }));
  await waitFor(() => expect(replaceIfRetired).toHaveBeenCalledOnce());
  expect(lostAtSignOut).toHaveBeenLastCalledWith(withId.user.id, false);
  expect(vi.mocked(retireDevice).mock.calls).toEqual([[false]]);
  expect(logout).not.toHaveBeenCalled();

  attempt();
  await clickSignOut();
  fireEvent.click(await screen.findByRole('button', { name: 'Sign out anyway' }));
  expect(await screen.findByLabelText('Username')).toBeTruthy();
  expect(vi.mocked(retireDevice).mock.calls).toEqual([[false], [true]]);
});

it('stops new sends in every tab before the last look, until the sign-out is over', async () => {
  const held: boolean[] = [];
  vi.mocked(lostAtSignOut).mockImplementationOnce(async () => {
    held.push(sendsHeld());
    return { keys: false, unsent: ['late'] };
  }).mockImplementationOnce(async () => {
    held.push(sendsHeld());
    return { keys: false, unsent: ['late'] };
  });
  stubServer(async () => {
    held.push(sendsHeld());
    return json({ logged_out: true });
  }, withId);
  render(<App />);
  await clickSignOut();
  fireEvent.click(await screen.findByRole('button', { name: 'Sign out anyway' }));
  expect(await screen.findByLabelText('Username')).toBeTruthy();
  expect(held).toEqual([true, true, true]); // looked again after the answer
  await waitFor(() => expect(sendsHeld()).toBe(false));
});

it('keeps sends stopped in every tab while the server takes long to answer the sign-out', async () => {
  let answer = () => {};
  const asked = vi.fn();
  stubServer(() => new Promise((r) => { asked(); answer = () => r(json({ logged_out: true })); }), withId);
  render(<App />);
  vi.useFakeTimers({ toFake: ['Date', 'setInterval', 'clearInterval'] });
  try {
    await clickSignOut();
    await vi.waitFor(() => expect(asked).toHaveBeenCalled());
    await vi.advanceTimersByTimeAsync(5 * 60_000);
    expect(sendsHeld()).toBe(true);
    answer();
    await vi.waitFor(() => expect(sendsHeld()).toBe(false));
  } finally {
    vi.useRealTimers();
  }
});

it('asks on the screen for a new password too', async () => {
  vi.mocked(finishKeyBackup).mockResolvedValueOnce(keysLeft);
  stubServer(async () => json({ logged_out: true }), { authenticated: true, user: { ...withId.user, must_change_password: true } });
  render(<App />);
  await clickSignOut();
  fireEvent.click(await screen.findByRole('button', { name: 'Sign out anyway' }));
  expect(await screen.findByLabelText('Username')).toBeTruthy();
});

it.each(['while it saves', 'while it asks'])('a session that ends %s ends at once', async (when) => {
  vi.mocked(retireDevice).mockClear();
  let saved = (_: typeof keysLeft) => {};
  vi.mocked(finishKeyBackup).mockReturnValueOnce(new Promise((r) => { saved = r; }));
  const logout = vi.fn(async () => json({ logged_out: true }));
  stubServer(logout, withId);
  const sockets: FakeSocket[] = [];
  class FakeSocket {
    onopen?: () => void;
    onmessage?: (ev: { data: string }) => void;
    constructor() { sockets.push(this); }
    close() {}
    send() {}
  }
  vi.stubGlobal('WebSocket', FakeSocket);
  render(<App />);
  await clickSignOut();
  if (when === 'while it asks') {
    saved(keysLeft);
    await screen.findByRole('dialog');
  }
  await waitFor(() => expect(sockets.length).toBeGreaterThan(0));
  act(() => { for (const s of sockets) { s.onopen?.(); s.onmessage?.({ data: JSON.stringify({ t: 'auth.revoked' }) }); } });
  expect(await screen.findByLabelText('Username')).toBeTruthy();
  await act(async () => { saved(keysLeft); });
  expect(screen.queryByRole('dialog')).toBeNull();
  expect(retireDevice).not.toHaveBeenCalled();
  expect(logout).not.toHaveBeenCalled();
});

it('follows a timed-out retirement when the server refuses sign-out', async () => {
  const replaceIfRetired = vi.fn(async () => undefined);
  vi.mocked(retireDevice).mockReturnValueOnce({ wait: Promise.resolve(false), unsaved: () => false, replaceIfRetired });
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
