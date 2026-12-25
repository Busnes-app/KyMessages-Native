import 'fake-indexeddb/auto';
import { afterEach, beforeEach, expect, it, vi } from 'vitest';
import { act, cleanup, fireEvent, render, screen, waitFor } from '@testing-library/react';
import { App } from './App';
import { SearchIndex } from './chat/searchIndex';
import { deleteCryptoStores, openCryptoStore } from './crypto/store';
import { KEEP_MS } from './localData';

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

let me: () => Response;
beforeEach(async () => {
  FakeWebSocket.instances = [];
  vi.spyOn(Math, 'random').mockReturnValue(0); // the shortest delays
  vi.stubGlobal('WebSocket', FakeWebSocket);
  vi.stubGlobal('fetch', vi.fn(async (input: RequestInfo | URL) => {
    const url = String(input);
    if (url === '/api/auth/me') return me();
    if (url === '/api/auth/login') return json({ authenticated: true, user: person('u_alice') });
    if (url === '/api/settings') return json({ app_name: 'KyMessages', chat_url: '' });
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
  await deleteCryptoStores();
  for (const d of await indexedDB.databases()) indexedDB.deleteDatabase(d.name!);
  localStorage.clear();
});

// The browser was closed while the session ended.
it.each<[string, string | undefined, number | string | undefined, boolean]>([
  ['something ended it', 'ended', NOW - 1000, false],
  ['it ran out', 'expired', NOW - KEEP_MS + 1000, true],
  ['it ran out more than 30 days ago', 'expired', NOW - KEEP_MS - 1000, false],
  ['nobody knows', undefined, NOW - 1000, true],
  ['nobody knows, after more than 30 days', undefined, NOW - KEEP_MS - 1000, false],
  ['an earlier deletion did not finish', undefined, 'delete', false],
  ['nothing is recorded yet', undefined, undefined, true],
])('opens signed out, and keeps the local data or not: %s', async (_, reason, mark, kept) => {
  if (mark !== undefined) localStorage.setItem(MARK, String(mark));
  me = () => json({ authenticated: false, reason });
  render(<App />);
  expect(await screen.findByLabelText('Username')).toBeTruthy();
  expect(await stores()).toEqual(kept ? STORES : []);
  expect(retiring()).toEqual(kept ? [] : ['u_alice']);
});

it('says so when the data of an ended session cannot be deleted, and deletes it at the next load', async () => {
  me = () => json({ authenticated: false, reason: 'ended' });
  const refused = vi.spyOn(indexedDB, 'deleteDatabase').mockImplementation(() => { throw new Error('refused'); });
  render(<App />);
  expect(await screen.findByText(/could not delete all of its local message data/)).toBeTruthy();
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
  me = () => json(form ? { authenticated: false } : { authenticated: true, user: person('u_alice') });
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
    fireEvent.change(await screen.findByLabelText('Username'), { target: { value: 'alice' } });
    fireEvent.change(screen.getByLabelText('Password'), { target: { value: 'x' } });
    expect(await stores()).toEqual([...STORES, ...OTHERS].sort());
    fireEvent.click(screen.getByRole('button', { name: 'Sign In' }));
  }
  await waitFor(() => expect(FakeWebSocket.instances).toHaveLength(1));
  await waitFor(() => expect(vi.mocked(fetch).mock.calls.map(([u]) => String(u))).toContain('/api/v1/bootstrap'));
  expect(await stores()).toEqual(STORES);
  expect(sawOthers).toBe(false);
  expect(markAtStart).toBe(form ? null : String(NOW)); // the form's answer goes without its time
  expect(retiring()).toEqual(['u_bob']); // its device leaves the server at Bob's next sign-in here
  await waitFor(() => expect(localStorage.getItem(MARK)).toBe(String(NOW)));
});

it('asks again when another tab signed in while it asked', async () => {
  let asked = 0;
  me = () => {
    if (++asked > 1) return json({ authenticated: true, user: person('u_alice') });
    localStorage.setItem(MARK, String(NOW));
    return json({ authenticated: false, reason: 'ended' });
  };
  render(<App />);
  await waitFor(() => expect(FakeWebSocket.instances).toHaveLength(1), { timeout: 3000 });
  expect(asked).toBe(2);
  expect(await stores()).toEqual(STORES);
});

it.each<[string, string | undefined, boolean]>([
  ['something ended it', 'ended', false], ['it ran out', 'expired', true], ['nobody knows', undefined, true],
])('an open tab whose session is over asks for a new sign-in: %s', async (_, reason, kept) => {
  me = () => json({ authenticated: true, user: person('u_alice') });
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
  expect(localStorage.getItem(MARK)).toBe(kept ? String(NOW) : 'delete');
});

it('deletes the local data when the server says the session was revoked', async () => {
  me = () => json({ authenticated: true, user: person('u_alice') });
  render(<App />);
  await waitFor(() => expect(FakeWebSocket.instances).toHaveLength(1));
  act(() => { FakeWebSocket.instances[0].open(); FakeWebSocket.instances[0].onmessage?.({ data: JSON.stringify({ t: 'auth.revoked' }) }); });
  expect(await screen.findByLabelText('Username')).toBeTruthy();
  await waitFor(async () => expect(await stores()).toEqual([]));
});
