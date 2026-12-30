import 'fake-indexeddb/auto';
import { afterEach, beforeEach, expect, it, vi } from 'vitest';
import { act, cleanup, fireEvent, render, screen, waitFor } from '@testing-library/react';
import { App } from './App';
import { SearchIndex } from './chat/searchIndex';
import { deleteCryptoStores, openCryptoStore } from './crypto/store';
import { openKeyringStore } from './ky-ui/keyring';
import { KEEP_MS } from './localData';
import { stubLocks, unstubLocks } from './locksFake';

// No device starts here; what deletes and closes its store is the real thing.
vi.mock('./chat/e2ee', async (importOriginal) => {
  const { forgetCryptoStore, forgetOtherCryptoStores, abandonDevice, closeDevice } = await importOriginal<typeof import('./chat/e2ee')>();
  return { ...await import('./chat/e2eeFake'), forgetCryptoStore, forgetOtherCryptoStores, abandonDevice, closeDevice };
});

class FakeWebSocket {
  static instances: FakeWebSocket[] = [];
  readyState = 0;
  onopen: (() => void) | null = null;
  onmessage: ((ev: { data: string }) => void) | null = null;
  onclose: ((ev: { code: number; reason: string }) => void) | null = null;
  constructor() { FakeWebSocket.instances.push(this); }
  open() { this.readyState = 1; this.onopen?.(); }
  send() {}
  close(code = 1000, reason = '') { this.readyState = 3; this.onclose?.({ code, reason }); }
}

const NOW = Date.UTC(2031, 5, 1, 12); // the server's clock
const MARK = 'ky-chat-data';
const json = (v: unknown, status = 200) => new Response(JSON.stringify(v), { status, headers: { 'Content-Type': 'application/json', Date: new Date(NOW).toUTCString() } });
const person = (id: string) => ({ id, username: id.slice(2), display_name: id.slice(2), role: 'user', must_change_password: false });
const STORES = ['kymessages-crypto-u_alice', 'kymessages-search-u_alice'];
const OTHERS = ['kymessages-crypto-u_bob', 'kymessages-search-u_bob'];
const stores = async () => (await indexedDB.databases()).map((d) => d.name).filter((n) => n?.startsWith('kymessages-')).sort();
const retiring = () => Object.keys(localStorage).filter((k) => k.startsWith('kymessages-e2ee-retire:')).map((k) => (JSON.parse(localStorage.getItem(k) ?? '{}') as { user_id: string }).user_id).sort();
/** What a signed-in browser holds of that person. */
async function leaveData(id: string) {
  const s = await openCryptoStore(id);
  await s.write([['device', { device_id: `D_${id}` }]]);
  s.close();
  (await SearchIndex.open(id)).close();
}

const signedIn = (more: object = {}) => json({ authenticated: true, user: person('u_alice'), sign_in: 's1', ...more });
/** The key one account's keyring sign-in left in this browser; every tab shares it. */
const keyringStore = openKeyringStore('messages');
const keyringKey = {
  put: async () => { await keyringStore.putKek({} as never); },
  has: async () => (await keyringStore.getKek()) !== undefined,
};

let me: () => Response;
let settings: object;
beforeEach(async () => {
  stubLocks();
  settings = { app_name: 'KyMessages', chat_url: '' };
  FakeWebSocket.instances = [];
  vi.spyOn(Math, 'random').mockReturnValue(0); // the shortest delays
  vi.stubGlobal('WebSocket', FakeWebSocket);
  vi.stubGlobal('fetch', vi.fn(async (input: RequestInfo | URL) => {
    const url = String(input);
    if (url === '/api/auth/me') return me();
    if (url === '/api/auth/login') return signedIn();
    if (url === '/api/auth/data-deleted') return new Response(null, { status: 204 });
    if (url === '/api/settings') return json(settings);
    if (url === '/api/v1/bootstrap') return json({ user: person('u_alice'), tenant: { id: 'default', slug: 'default', display_name: 'KyMessages', plan: 'self_hosted' }, rooms: [] });
    if (url === '/api/v1/users') return json({ users: [] });
    if (url === '/api/v1/suite/apps') return json({ apps: [] });
    return json({ error: 'not stubbed' }, 404);
  }));
  await leaveData('u_alice');
});
afterEach(async () => {
  cleanup();
  vi.unstubAllGlobals();
  vi.restoreAllMocks();
  unstubLocks();
  await deleteCryptoStores();
  for (const d of await indexedDB.databases()) if (d.name?.startsWith('kymessages-')) indexedDB.deleteDatabase(d.name); // the keyring's stays open
  await keyringStore.deleteKek();
  localStorage.clear();
});

const HOSTED = { app_name: 'KyMessages', chat_url: '', sign_in_mode: 'hosted' };
// The browser was closed while the session ended.
it.each<[string, string | undefined, string | undefined, boolean, object?]>([
  ['something ended it', 'ended', `${NOW - 1000}.s1`, false],
  ['it ran out', 'expired', `${NOW - KEEP_MS - 1000}.s1`, true],
  ['it ran out, hosted', 'expired', `${NOW - KEEP_MS + 1000}.s1`, true, HOSTED],
  ['it ran out more than 30 days ago, hosted', 'expired', `${NOW - KEEP_MS - 1000}.s1`, false, HOSTED],
  ['nobody knows', undefined, `${NOW - KEEP_MS - 1000}.s1`, true],
  ['nobody knows, hosted, after more than 30 days', undefined, `${NOW - KEEP_MS - 1000}.s1`, false, HOSTED],
  ['an earlier deletion did not finish', undefined, 'delete', false],
  ['nothing is recorded yet', undefined, undefined, true],
  ['nothing is recorded yet, hosted', undefined, undefined, true, HOSTED],
])('opens signed out, and keeps the local data or not: %s', async (_, reason, mark, kept, server) => {
  if (mark !== undefined) localStorage.setItem(MARK, mark);
  if (server) settings = server;
  const replace = vi.fn();
  vi.stubGlobal('location', Object.assign(new URL(window.location.href), { assign: vi.fn(), replace }));
  me = () => json({ authenticated: false, reason });
  render(<App />);
  if (server) await waitFor(() => expect(replace).toHaveBeenCalledOnce());
  else expect(await screen.findByLabelText('Username')).toBeTruthy();
  expect(await stores()).toEqual(kept ? STORES : []);
  expect(retiring()).toEqual(kept ? [] : ['u_alice']);
});

async function signInByForm() {
  fireEvent.change(await screen.findByLabelText('Username'), { target: { value: 'alice' } });
  fireEvent.change(screen.getByLabelText('Password'), { target: { value: 'x' } });
  fireEvent.click(screen.getByRole('button', { name: 'Sign In' }));
}

const NOT_DELETED = 'This browser could not delete all of its local message data. Close all KyMessages tabs and open KyMessages again.';

it('waits for the person on a hosted server when the data could not be deleted', async () => {
  settings = HOSTED;
  const replace = vi.fn();
  vi.stubGlobal('location', Object.assign(new URL(window.location.href), { assign: vi.fn(), replace }));
  me = () => json({ authenticated: false, reason: 'ended' });
  vi.spyOn(indexedDB, 'deleteDatabase').mockImplementation(() => { throw new Error('refused'); });
  render(<App />);
  expect(await screen.findByText(NOT_DELETED)).toBeTruthy();
  expect(await screen.findByRole('link', { name: 'Sign in again' })).toBeTruthy();
  expect(replace).not.toHaveBeenCalled();
});

it('deletes although nothing can be recorded, and says so when it cannot', async () => {
  me = () => json({ authenticated: false, reason: 'ended' });
  vi.spyOn(Storage.prototype, 'setItem').mockImplementation(() => { throw new DOMException('full', 'QuotaExceededError'); });
  render(<App />);
  expect(await screen.findByLabelText('Username')).toBeTruthy();
  expect(await stores()).toEqual([]);
  expect(screen.queryByText(NOT_DELETED)).toBeNull();
  cleanup();
  await leaveData('u_alice');
  vi.spyOn(indexedDB, 'deleteDatabase').mockImplementation(() => { throw new Error('refused'); });
  render(<App />);
  expect(await screen.findByText(NOT_DELETED)).toBeTruthy();
});

// A deletion that is due comes before the chat, for whoever signs in, however long it takes to work.
it.each([['a page load', false], ['the sign-in form', true]])('opens nothing before a deletion that was due worked: %s', async (_, form) => {
  localStorage.setItem(MARK, 'delete');
  const asked = () => vi.mocked(fetch).mock.calls.map(([u]) => String(u));
  me = () => (form ? json({ authenticated: false }) : signedIn());
  const refused = vi.spyOn(indexedDB, 'deleteDatabase').mockImplementation(() => { throw new Error('refused'); });
  render(<App />);
  if (form) await signInByForm();
  expect((await screen.findByRole('alert')).textContent).toBe(NOT_DELETED);
  expect(screen.queryByLabelText('Username')).toBeNull();
  expect(localStorage.getItem(MARK)).toBe('delete');
  expect(asked()).not.toContain('/api/v1/bootstrap');
  cleanup();
  refused.mockRestore();
  me = () => signedIn();
  render(<App />);
  await waitFor(() => expect(asked()).toContain('/api/v1/bootstrap'));
  expect(await stores()).toEqual([]);
  expect(localStorage.getItem(MARK)).toBe(`${NOW}.s1.u_alice`);
});

// The way in from the suite's overview replaces the ended cookie before this page can ask about it.
it.each([['a page load', false], ['the sign-in form', true]])('deletes before it opens when an ended session came before this sign-in, once: %s', async (_, form) => {
  localStorage.setItem(MARK, `${NOW - 1000}.s0`);
  await keyringKey.put();
  let left: unknown;
  const said = { prior_ended: true };
  me = () => (form ? json({ authenticated: false }) : signedIn(said));
  const served = vi.mocked(fetch).getMockImplementation()!;
  vi.mocked(fetch).mockImplementation(async (input, init) => {
    if (String(input) === '/api/auth/login') {
      me = () => signedIn(said);
      return signedIn(said);
    }
    if (String(input) === '/api/v1/bootstrap') left ??= [await stores(), await keyringKey.has(), localStorage.getItem(MARK)];
    return served(input, init);
  });
  render(<App />);
  if (form) await signInByForm();
  await waitFor(() => expect(left).toEqual([[], false, `${NOW}.s1.u_alice`]));
  cleanup();
  await leaveData('u_alice');
  me = () => signedIn(said);
  render(<App />); // another page load of the same sign-in
  await waitFor(() => expect(FakeWebSocket.instances.length).toBeGreaterThan(1));
  expect(await stores()).toEqual(STORES);
});

it('says so when the data of an ended session cannot be deleted, and deletes it at the next load', async () => {
  me = () => json({ authenticated: false, reason: 'ended' });
  const refused = vi.spyOn(indexedDB, 'deleteDatabase').mockImplementation(() => { throw new Error('refused'); });
  render(<App />);
  expect(await screen.findByText(NOT_DELETED)).toBeTruthy();
  expect(await stores()).toEqual(STORES);
  cleanup();
  refused.mockRestore();
  me = () => json({ authenticated: false }); // the cookies are gone too
  render(<App />);
  expect(await screen.findByLabelText('Username')).toBeTruthy();
  expect(await stores()).toEqual([]);
});

it.each([['a page load', false], ['the sign-in form', true]])('deletes what another person left here before anything of the new one opens: %s', async (_, form) => {
  await leaveData('u_bob');
  let sawOthers = false;
  let markAtStart: string | null = null;
  me = () => (form ? json({ authenticated: false }) : signedIn());
  const served = vi.mocked(fetch).getMockImplementation()!;
  vi.mocked(fetch).mockImplementation(async (input, init) => {
    if (String(input) === '/api/v1/bootstrap') {
      markAtStart = localStorage.getItem(MARK);
      sawOthers = (await stores()).some((n) => OTHERS.includes(n!));
    }
    return served(input, init);
  });
  render(<App />);
  if (form) {
    await screen.findByLabelText('Username');
    expect(await stores()).toEqual([...STORES, ...OTHERS].sort());
    await signInByForm();
  }
  await waitFor(() => expect(FakeWebSocket.instances).toHaveLength(1));
  await waitFor(() => expect(vi.mocked(fetch).mock.calls.map(([u]) => String(u))).toContain('/api/v1/bootstrap'));
  expect(await stores()).toEqual(STORES);
  expect(sawOthers).toBe(false);
  expect(markAtStart).toBe(`${NOW}.s1.u_alice`);
  expect(retiring()).toEqual(['u_bob']); // its device leaves the server at Bob's next sign-in here
});

// The answer is about the cookie before; the sign-in in the other tab has its key and device by now.
it.each(['ended', 'expired', undefined])('touches nothing of a sign-in in another tab while it asked, and asks again: %s', async (reason) => {
  localStorage.setItem(MARK, `${NOW - 1000}.s0`);
  await keyringKey.put();
  let asked = 0;
  me = () => {
    if (++asked > 1) return signedIn();
    localStorage.setItem(MARK, `${NOW}.s1`);
    return json({ authenticated: false, reason });
  };
  render(<App />);
  await waitFor(() => expect(FakeWebSocket.instances).toHaveLength(1), { timeout: 3000 });
  expect(asked).toBe(2);
  expect(await stores()).toEqual(STORES);
  expect(await keyringKey.has()).toBe(true);
});

it('asks again while the new cookie of this browser is on its way', async () => {
  localStorage.setItem(MARK, `${NOW - 1000}.s1`);
  let asked = 0;
  me = () => (++asked > 1 ? signedIn() : json({ authenticated: false, reason: 'renewed' }));
  render(<App />);
  await waitFor(() => expect(FakeWebSocket.instances).toHaveLength(1), { timeout: 3000 });
  expect(await stores()).toEqual(STORES);
});

// This tab hears late that its session is over; somebody has signed in again in another one.
it('leaves what a later sign-in in another tab has, when this tab hears that its session was revoked', async () => {
  me = () => signedIn();
  render(<App />);
  await waitFor(() => expect(FakeWebSocket.instances).toHaveLength(1));
  localStorage.setItem(MARK, `${NOW}.s2`);
  await keyringKey.put();
  act(() => { FakeWebSocket.instances[0].open(); FakeWebSocket.instances[0].onmessage?.({ data: JSON.stringify({ t: 'auth.revoked' }) }); });
  expect(await screen.findByText('Your session ended. Sign in again to continue.')).toBeTruthy();
  expect(await stores()).toEqual(STORES);
  expect(await keyringKey.has()).toBe(true);
  expect(localStorage.getItem(MARK)).toBe(`${NOW}.s2`);
});

// Another person signed in in another tab. What is stored is theirs by now: this tab only lets go of it.
it.each([
  ['heard', 'storage', `${NOW}.s2.u_bob`, true],
  ['found out when the page comes back', 'pageshow', `${NOW}.s2.u_bob`, true],
  ['the same person again', 'storage', `${NOW}.s2.u_alice`, false],
  ['a sign-in without a name', 'storage', `${NOW}.s2`, false],
  ['a deletion', 'storage', 'delete', false],
])('starts again when another person has signed in in another tab: %s', async (_, event, mark, over) => {
  const reload = vi.fn();
  vi.stubGlobal('location', Object.assign(new URL(window.location.href), { reload }));
  me = () => signedIn();
  render(<App />);
  await waitFor(() => expect(FakeWebSocket.instances).toHaveLength(1));
  await leaveData('u_bob');
  await keyringKey.put();
  const kept = { ...localStorage, [MARK]: mark };
  localStorage.setItem(MARK, mark);
  act(() => { window.dispatchEvent(new Event(event)); window.dispatchEvent(new Event(event)); });
  expect(reload).toHaveBeenCalledTimes(over ? 1 : 0);
  expect(screen.queryByRole('region', { name: 'Conversation' }) === null).toBe(over);
  expect(FakeWebSocket.instances[0].readyState === 3).toBe(over);
  expect(await stores()).toEqual([...STORES, ...OTHERS].sort());
  expect(await keyringKey.has()).toBe(true);
  expect({ ...localStorage }).toEqual(kept);
});

it('deletes the local data after a password change, as after any other sign-out', async () => {
  me = () => json({ authenticated: true, user: { ...person('u_alice'), must_change_password: true }, sign_in: 's1' });
  const served = vi.mocked(fetch).getMockImplementation()!;
  vi.mocked(fetch).mockImplementation(async (input, init) => (String(input) === '/api/auth/change-password' ? json({ changed: true }) : served(input, init)));
  render(<App />);
  fireEvent.change(await screen.findByLabelText('Current password'), { target: { value: 'old password' } });
  fireEvent.change(screen.getByLabelText('New password'), { target: { value: 'a new password' } });
  fireEvent.change(screen.getByLabelText('Confirm new password'), { target: { value: 'a new password' } });
  fireEvent.click(screen.getByRole('button', { name: 'Change password' }));
  expect((await screen.findByRole('status')).textContent).toBe('Password changed. Sign in with your new password.');
  expect(await stores()).toEqual([]);
  expect(localStorage.getItem(MARK)).toBe('delete');
});

// Every way out that deletes also takes what belongs to notifications, and tells the other tabs. So does
// a sign-in where another person was before, whatever is left of them, and it waits for no push service.
it.each([['another person', 'u_bob', 1], ['the same one', 'u_alice', 0]])('cleans up the notifications of whoever was here before: %s', async (_, before, times) => {
  const forget = vi.fn(async () => true);
  Object.defineProperty(navigator, 'serviceWorker', { configurable: true, value: Object.assign(new EventTarget(), { getRegistration: () => new Promise(() => undefined) }) });
  vi.stubGlobal('caches', { delete: forget });
  localStorage.setItem(MARK, `${NOW - 1000}.s0.${before}`);
  me = () => signedIn();
  try {
    render(<App />);
    await waitFor(() => expect(FakeWebSocket.instances).toHaveLength(1), { timeout: 5000 });
    expect(forget).toHaveBeenCalledTimes(times);
  } finally {
    cleanup();
    Reflect.deleteProperty(navigator, 'serviceWorker');
  }
});

it.each<[string, boolean]>([['revoked', true], ['ended at a page load', true], ['ran out', false]])('cleans up notifications too: %s', async (how, all) => {
  const unsubscribe = vi.fn(async () => true);
  const close = vi.fn();
  const forget = vi.fn(async () => true);
  Object.defineProperty(navigator, 'serviceWorker', { configurable: true, value: Object.assign(new EventTarget(), {
    getRegistration: async () => ({ getNotifications: async () => [{ close }], pushManager: { getSubscription: async () => ({ endpoint: 'x', unsubscribe }) } }),
  }) });
  vi.stubGlobal('PushManager', class {});
  vi.stubGlobal('Notification', { permission: 'granted' });
  vi.stubGlobal('isSecureContext', true);
  vi.stubGlobal('caches', { delete: forget });
  const heard: unknown[] = [];
  const other = new BroadcastChannel('kymessages-session');
  other.onmessage = (ev) => heard.push(ev.data);
  try {
    if (how === 'ended at a page load') localStorage.setItem(MARK, `${NOW - 1000}.s1.u_alice`);
    me = () => (how === 'ended at a page load' ? json({ authenticated: false, reason: 'ended' }) : signedIn());
    render(<App />);
    if (how !== 'ended at a page load') {
      await waitFor(() => expect(FakeWebSocket.instances).toHaveLength(1));
      act(() => FakeWebSocket.instances[0].open());
      if (how === 'revoked') act(() => FakeWebSocket.instances[0].onmessage?.({ data: JSON.stringify({ t: 'auth.revoked' }) }));
      else {
        me = () => json({ authenticated: false, reason: 'expired' });
        act(() => FakeWebSocket.instances[0].close(1008, 'session expired'));
        await waitFor(() => expect(FakeWebSocket.instances).toHaveLength(2), { timeout: 3000 });
        act(() => FakeWebSocket.instances[1].close(1006));
      }
    }
    expect(await screen.findByLabelText('Username')).toBeTruthy();
    await waitFor(() => expect(close).toHaveBeenCalled());
    await waitFor(() => expect([unsubscribe.mock.calls.length, forget.mock.calls]).toEqual(all ? [1, [['kym-prefs']]] : [0, []]));
    // The bare word is for tabs of an older version.
    await waitFor(() => expect(heard).toEqual(all ? [{ how: 'ended', signIn: 's1' }, 'ended'] : []));
  } finally {
    other.close();
    cleanup();
    Reflect.deleteProperty(navigator, 'serviceWorker');
  }
});

// The word can come late: after somebody signed in here again, it is about the sign-in before.
it('leaves when another tab says that this session ended, and not for an earlier one', async () => {
  me = () => signedIn();
  render(<App />);
  await waitFor(() => expect(FakeWebSocket.instances).toHaveLength(1));
  const other = new BroadcastChannel('kymessages-session');
  try {
    for (const late of [{ how: 'ended', signIn: 's0' }, 'ended', 'signed-out', { how: 'ended' }, null]) other.postMessage(late);
    await new Promise((r) => setTimeout(r, 50));
    expect(screen.queryByLabelText('Username')).toBeNull();
    expect(await stores()).toEqual(STORES);
    other.postMessage({ how: 'ended', signIn: 's1' });
    expect(await screen.findByText('Your session ended. Sign in again to continue.')).toBeTruthy();
    await waitFor(async () => expect(await stores()).toEqual([]));
  } finally { other.close(); }
});

/** A server that remembers, as the real one, that something ended the session before this sign-in. */
function rememberingServer() {
  const s = { prior: true, told: 0 };
  const served = vi.mocked(fetch).getMockImplementation()!;
  me = () => signedIn(s.prior ? { prior_ended: true } : {});
  vi.mocked(fetch).mockImplementation(async (input, init) => {
    if (String(input) === '/api/auth/data-deleted') { s.prior = false; s.told++; }
    return served(input, init);
  });
  return s;
}

it('deletes once before a sign-in although this browser can record nothing, however often the page loads', async () => {
  vi.spyOn(Storage.prototype, 'setItem').mockImplementation(() => { throw new DOMException('full', 'QuotaExceededError'); });
  const server = rememberingServer();
  for (const [load, kept] of [[1, []], [2, STORES], [3, STORES]] as const) {
    render(<App />);
    await waitFor(() => expect(FakeWebSocket.instances).toHaveLength(load));
    expect(await stores()).toEqual(kept);
    cleanup();
    if (load === 1) await leaveData('u_alice'); // what this sign-in stores from now on
  }
  expect(server.told).toBe(1);
});

it.each([['the encryption store', 'kymessages-crypto-u_bob'], ['the search index', 'kymessages-search-u_bob']])('opens nothing while what another person left cannot be deleted: %s', async (_, stuck) => {
  await leaveData('u_bob');
  localStorage.setItem(MARK, `${NOW - 1000}.s0.u_bob`);
  me = () => signedIn();
  const real = indexedDB.deleteDatabase.bind(indexedDB);
  const refused = vi.spyOn(indexedDB, 'deleteDatabase').mockImplementation((name) => { if (name === stuck) throw new Error('refused'); return real(name); });
  render(<App />);
  expect((await screen.findByRole('alert')).textContent).toBe(NOT_DELETED);
  expect(FakeWebSocket.instances).toHaveLength(0);
  expect(localStorage.getItem(MARK)).toBe(`${NOW - 1000}.s0.u_bob`);
  cleanup();
  refused.mockRestore();
  render(<App />);
  await waitFor(() => expect(FakeWebSocket.instances).toHaveLength(1));
  expect(await stores()).toEqual(STORES);
});

it('asks again when somebody signed in in another tab after the server had answered', async () => {
  let loads = 0;
  me = () => {
    if (++loads === 1) {
      queueMicrotask(() => localStorage.setItem(MARK, `${NOW}.s2.u_alice`));
      return signedIn();
    }
    return signedIn({ sign_in: 's2' });
  };
  render(<App />);
  await waitFor(() => expect(FakeWebSocket.instances).toHaveLength(1), { timeout: 3000 });
  expect(loads).toBe(2);
  expect(localStorage.getItem(MARK)).toBe(`${NOW}.s2.u_alice`);
  expect(await stores()).toEqual(STORES);
});

it('leaves, and touches nothing, when the reconnect finds another person signed in here', async () => {
  me = () => signedIn();
  render(<App />);
  await waitFor(() => expect(FakeWebSocket.instances).toHaveLength(1));
  act(() => FakeWebSocket.instances[0].open());
  localStorage.setItem(MARK, `${NOW}.s2.u_bob`); // in another tab, which deleted what was here
  await leaveData('u_bob');
  await keyringKey.put();
  const served = vi.mocked(fetch).getMockImplementation()!;
  vi.mocked(fetch).mockImplementation(async (input, init) => (String(input) === '/api/v1/bootstrap'
    ? json({ user: person('u_bob'), tenant: { id: 'default', slug: 'default', display_name: 'KyMessages', plan: 'self_hosted' }, rooms: [] }) : served(input, init)));
  act(() => FakeWebSocket.instances[0].close(1006));
  await waitFor(() => expect(FakeWebSocket.instances).toHaveLength(2), { timeout: 3000 });
  act(() => FakeWebSocket.instances[1].open());
  expect(await screen.findByText('Your session ended. Sign in again to continue.')).toBeTruthy();
  expect(await stores()).toEqual(expect.arrayContaining(OTHERS));
  expect(await keyringKey.has()).toBe(true);
  expect(localStorage.getItem(MARK)).toBe(`${NOW}.s2.u_bob`);
});

it.each<[string, string | undefined, boolean]>([
  ['something ended it', 'ended', false], ['it ran out', 'expired', true], ['nobody knows', undefined, true],
])('an open tab whose session is over asks for a new sign-in: %s', async (_, reason, kept) => {
  me = () => signedIn();
  render(<App />);
  await waitFor(() => expect(FakeWebSocket.instances).toHaveLength(1));
  act(() => FakeWebSocket.instances[0].open());
  me = () => json({ authenticated: false, reason });
  act(() => FakeWebSocket.instances[0].close(1008, 'session expired'));
  await waitFor(() => expect(FakeWebSocket.instances).toHaveLength(2), { timeout: 3000 });
  act(() => FakeWebSocket.instances[1].close(1006)); // refused
  expect(await screen.findByLabelText('Username')).toBeTruthy();
  expect((await screen.findByRole('status')).textContent).toBe('Your session ended. Sign in again to continue.');
  expect(await stores()).toEqual(kept ? STORES : []);
  expect(localStorage.getItem(MARK)).toBe(kept ? `${NOW}.s1.u_alice` : 'delete');
});

it('deletes the local data when the server says the session was revoked', async () => {
  me = () => signedIn();
  render(<App />);
  await waitFor(() => expect(FakeWebSocket.instances).toHaveLength(1));
  act(() => { FakeWebSocket.instances[0].open(); FakeWebSocket.instances[0].onmessage?.({ data: JSON.stringify({ t: 'auth.revoked' }) }); });
  expect(await screen.findByLabelText('Username')).toBeTruthy();
  await waitFor(async () => expect(await stores()).toEqual([]));
});
