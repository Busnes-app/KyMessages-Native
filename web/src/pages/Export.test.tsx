import { afterEach, beforeEach, expect, it, vi } from 'vitest';
import { act, cleanup, fireEvent, render, screen, waitFor, within } from '@testing-library/react';
import { App } from '../App';
import { ExportPanel } from './Export';
import { parseRoomSummary } from '../chat/types';
import { RoomsJoined, type ExportRequest } from '../export/run';
import { ownMark, startData } from '../localData';

const started = vi.hoisted(() => ({ device: vi.fn(), retire: vi.fn(), abandon: vi.fn(async () => undefined) }));
vi.mock('../chat/e2ee', async () => ({
  ...await import('../chat/e2eeFake'),
  startE2EE: started.device,
  retireDevice: started.retire,
  abandonDevice: started.abandon,
}));
const runExport = vi.hoisted(() => vi.fn());
vi.mock('../export/run', async (importOriginal) => ({ ...await importOriginal<typeof import('../export/run')>(), runExport }));

const json = (v: unknown, status = 200) => new Response(JSON.stringify(v), { status, headers: { 'Content-Type': 'application/json' } });
const room = (id: string, name: string) => ({ id, tenant_id: 't', kind: 'channel', name, topic: '', is_private: true, last_seq: 1, created_by: 'u', created_at: 1, role: 'member', last_read_seq: 0, unread_count: 0, notify_mode: 'all' });
const user = { id: 'u_alice', username: 'alice', display_name: 'Alice', role: 'user', must_change_password: false };

const another = vi.fn();
let calls: string[];
let me: { authenticated: boolean; reason?: string; user?: { id: string } };
let request: ExportRequest;
let finish: (r: { upTo: Date; problems: number; incomplete: boolean; stopped?: string }) => void;
beforeEach(() => {
  calls = [];
  another.mockReset();
  me = { authenticated: true, user };
  vi.stubGlobal('fetch', vi.fn(async (input: RequestInfo | URL, init?: RequestInit) => {
    const call = `${init?.method ?? 'GET'} ${String(input)}`;
    calls.push(call);
    if (call === 'GET /api/auth/me') return json({ ...me, export_only: true });
    if (call === 'GET /api/settings') return json({ app_name: 'KyMessages', chat_url: '' });
    if (call === 'GET /api/v1/rooms') return json({ rooms: [room('r1', 'General'), room('r2', 'Sales')] });
    if (call === 'POST /api/auth/logout') return json({ status: 'ok' });
    return json({ error: 'This sign-in can only export your data', code: 'export_only' }, 403);
  }));
  runExport.mockImplementation((r: ExportRequest) => {
    request = r;
    return new Promise((resolve, reject) => {
      finish = resolve;
      r.signal.addEventListener('abort', () => reject(r.signal.reason));
    });
  });
});
afterEach(() => { cleanup(); vi.unstubAllGlobals(); vi.restoreAllMocks(); runExport.mockReset(); localStorage.clear(); });

it('exports the chosen rooms, saves each part and says what is missing', async () => {
  const saved = vi.spyOn(HTMLAnchorElement.prototype, 'click').mockImplementation(function click(this: HTMLAnchorElement) { names.push(this.download); });
  const names: string[] = [];
  vi.spyOn(URL, 'createObjectURL').mockReturnValue('blob:test');
  render(<ExportPanel user={user} appName="KyMessages" onAnotherAccount={another} />);
  fireEvent.click(await screen.findByLabelText('Sales'));
  fireEvent.click(screen.getByRole('button', { name: 'Export' }));
  await waitFor(() => expect(runExport).toHaveBeenCalledOnce());
  expect(request.rooms.map((r) => r.id)).toEqual(['r1']);
  expect(request.shown.map((r) => r.id).sort()).toEqual(['r1', 'r2']);
  expect(request.user).toEqual({ id: 'u_alice', name: 'Alice' });
  // The first part stays until the person says that it was saved, and the export waits for that.
  let goesOn = false;
  void Promise.resolve(request.onPart(new Blob(['a']), 'x-part-1.zip', false)).then(() => { goesOn = true; });
  const first = await screen.findByText(/x-part-1.zip/);
  fireEvent.click(within(first).getByRole('button', { name: 'Save again' }));
  expect(names).toEqual(['x-part-1.zip', 'x-part-1.zip']);
  expect(goesOn).toBe(false);
  fireEvent.click(screen.getByRole('button', { name: 'It is saved, go on' }));
  await waitFor(() => expect(goesOn).toBe(true));
  expect(within(first).queryByRole('button')).toBeNull();
  expect(screen.queryByRole('button', { name: 'It is saved, go on' })).toBeNull();
  // The last one waits for nothing and stays.
  expect(request.onPart(new Blob(['b']), 'x-part-2.zip', true)).toBeUndefined();
  request.onProgress({ room: 'General', done: 0, rooms: 1, messages: 3, files: 1 });
  expect(await screen.findByText(/0 of 1 room done: 3 messages, 1 file. Reading General/)).toBeTruthy();
  const upTo = new Date(2026, 0, 2, 3, 4);
  finish({ upTo, problems: 2, incomplete: true });
  expect(await screen.findByText((t) => t.includes(`It goes up to ${upTo.toLocaleString()}: messages sent after that are not included.`))).toBeTruthy();
  expect(screen.getByText(/^The export is not complete\./)).toBeTruthy();
  expect(screen.getByText(/2 items could not be exported: index.html in the last part lists what and why. It has 2 parts/)).toBeTruthy();
  expect(names).toEqual(['x-part-1.zip', 'x-part-1.zip', 'x-part-2.zip']);
  fireEvent.click(within(screen.getByText(/x-part-2.zip/)).getByRole('button', { name: 'Save again' }));
  expect(saved).toHaveBeenCalledTimes(4);
});

it('starts nothing when a room was joined since the list was shown, and shows it first', async () => {
  render(<ExportPanel user={user} appName="KyMessages" onAnotherAccount={another} />);
  fireEvent.click(await screen.findByLabelText('Sales'));
  const now = [room('r1', 'General'), room('r2', 'Sales'), room('r3', 'Brand new')].map(parseRoomSummary);
  runExport.mockRejectedValueOnce(new RoomsJoined(now, now.slice(2)));
  fireEvent.click(screen.getByRole('button', { name: 'Export' }));
  expect((await screen.findByRole('alert')).textContent).toContain('you joined Brand new');
  // It can be chosen or not; what was chosen before stays.
  expect((screen.getByLabelText('Brand new') as HTMLInputElement).checked).toBe(true);
  expect((screen.getByLabelText('Sales') as HTMLInputElement).checked).toBe(false);
  fireEvent.click(screen.getByRole('button', { name: 'Export' }));
  await waitFor(() => expect(runExport).toHaveBeenCalledTimes(2));
  expect(request.rooms.map((r) => r.id).sort()).toEqual(['r1', 'r3']);
  expect(request.shown).toHaveLength(3);
  expect(screen.queryByText(/you joined/)).toBeNull();
});

it('stays idle whatever a cancelled export still says', async () => {
  render(<ExportPanel user={user} appName="KyMessages" onAnotherAccount={another} />);
  fireEvent.click(await screen.findByRole('button', { name: 'Export' }));
  await waitFor(() => expect(runExport).toHaveBeenCalledOnce());
  fireEvent.click(screen.getByRole('button', { name: 'Cancel' }));
  await act(async () => {
    request.onProgress({ room: 'General', done: 0, rooms: 1, messages: 3, files: 1 });
    finish({ upTo: new Date(), problems: 0, incomplete: false });
  });
  expect(screen.getByRole('button', { name: 'Export' })).toBeTruthy();
  expect(screen.queryByRole('button', { name: 'Cancel' })).toBeNull();
  expect(screen.getByRole('status').textContent).toBe('');
  // Leaving the page asks nothing.
  const leave = new Event('beforeunload', { cancelable: true });
  window.dispatchEvent(leave);
  expect(leave.defaultPrevented).toBe(false);
});

it('stops when it is cancelled or left', async () => {
  const view = render(<ExportPanel user={user} appName="KyMessages" onAnotherAccount={another} />);
  fireEvent.click(await screen.findByRole('button', { name: 'Export' }));
  await waitFor(() => expect(runExport).toHaveBeenCalledOnce());
  fireEvent.click(screen.getByRole('button', { name: 'Cancel' }));
  expect(request.signal.aborted).toBe(true);
  fireEvent.click(await screen.findByRole('button', { name: 'Export' }));
  await waitFor(() => expect(runExport).toHaveBeenCalledTimes(2));
  // Also while a finished part waits.
  vi.spyOn(HTMLAnchorElement.prototype, 'click').mockImplementation(() => undefined);
  vi.stubGlobal('URL', Object.assign(URL, { createObjectURL: () => 'blob:test' }));
  const waiting = request.onPart(new Blob(['a']), 'x-part-1.zip', false);
  await screen.findByRole('button', { name: 'It is saved, go on' });
  view.unmount();
  await waiting;
  expect(request.signal.aborted).toBe(true);
});

it('waits for a new sign-in by the same person, made in another tab, and then goes on', async () => {
  render(<ExportPanel user={user} appName="KyMessages" onAnotherAccount={another} />);
  fireEvent.click(await screen.findByRole('button', { name: 'Export' }));
  await waitFor(() => expect(runExport).toHaveBeenCalledOnce());
  let answer: boolean | undefined;
  void request.onSignedOut().then((a) => { answer = a; });
  expect((await screen.findByRole('link', { name: 'Sign in again' })).getAttribute('target')).toBe('_blank');
  const goOn = screen.getByRole('button', { name: 'Go on' });
  me = { authenticated: false };
  fireEvent.click(goOn);
  expect(await screen.findByText(/You are not signed in yet/)).toBeTruthy();
  expect(answer).toBeUndefined();
  me = { authenticated: true, user };
  fireEvent.click(goOn);
  await waitFor(() => expect(answer).toBe(true));
  expect(screen.queryByRole('link', { name: 'Sign in again' })).toBeNull();
  // The next time the person stops instead, and then cancels while it waits.
  void request.onSignedOut().then((a) => { answer = a; });
  fireEvent.click(await screen.findByRole('button', { name: /Stop here/ }));
  await waitFor(() => expect(answer).toBe(false));
  answer = undefined;
  void request.onSignedOut().then((a) => { answer = a; });
  await screen.findByRole('link', { name: 'Sign in again' });
  fireEvent.click(screen.getByRole('button', { name: 'Cancel' }));
  await waitFor(() => expect(answer).toBe(false));
});

it.each([[false, /^The export is complete\./], [true, /^The export is not complete\..* index\.html in the zip says why\./]])('says whether the export is complete when no item is missing: %s', async (incomplete, said) => {
  render(<ExportPanel user={user} appName="KyMessages" onAnotherAccount={another} />);
  fireEvent.click(await screen.findByRole('button', { name: 'Export' }));
  await waitFor(() => expect(runExport).toHaveBeenCalledOnce());
  finish({ upTo: new Date(), problems: 0, incomplete });
  expect(await screen.findByText(said)).toBeTruthy();
});

const MARK = 'ky-chat-data';
/** The page of Alice's sign-in with a running export; `saved` lists what was handed to the browser. */
async function exporting() {
  const saved: string[] = [];
  vi.spyOn(HTMLAnchorElement.prototype, 'click').mockImplementation(function click(this: HTMLAnchorElement) { saved.push(this.download); });
  vi.stubGlobal('URL', Object.assign(URL, { createObjectURL: () => 'blob:test' }));
  await startData(user.id, { signIn: 's1' }, async () => undefined, async () => undefined);
  render(<ExportPanel user={user} appName="KyMessages" onAnotherAccount={another} />);
  fireEvent.click(await screen.findByRole('button', { name: 'Export' }));
  await waitFor(() => expect(runExport).toHaveBeenCalledOnce());
  return saved;
}

it.each([['another person', { id: 'u_bob' }], ['the same ID in another organization', { ...user, org_id: 'org-2' }]])('ends the export when %s is signed in at "Go on" or before a part', async (_, other) => {
  await exporting();
  let answer: boolean | undefined;
  void request.onSignedOut().then((a) => { answer = a; });
  me = { authenticated: true, user: other };
  fireEvent.click(await screen.findByRole('button', { name: 'Go on' }));
  await waitFor(() => expect(another).toHaveBeenCalledOnce());
  expect(request.signal.aborted).toBe(true);
  expect(answer).toBe(false);
  cleanup();
  runExport.mockClear();
  another.mockReset();
  me = { authenticated: true, user };
  await exporting();
  await request.checkPerson();
  expect(another).not.toHaveBeenCalled();
  me = { authenticated: true, user: other };
  await expect(request.checkPerson()).rejects.toThrow();
  expect(another).toHaveBeenCalledOnce();
  expect(request.signal.aborted).toBe(true);
});

it('hands nothing over once the browser names another person', async () => {
  const saved = await exporting();
  void request.onPart(new Blob(['a']), 'x-part-1.zip', false);
  fireEvent.click(await screen.findByRole('button', { name: 'It is saved, go on' }));
  void request.onPart(new Blob(['b']), 'x-part-2.zip', true);
  let answer: boolean | undefined;
  void request.onSignedOut().then((a) => { answer = a; });
  const stop = await screen.findByRole('button', { name: /Stop here/ });
  expect(saved).toHaveLength(2);
  localStorage.setItem(MARK, '2.s2.u_bob');
  me = { authenticated: false };
  fireEvent.click(screen.getByRole('button', { name: 'Save again' }));
  expect(another).toHaveBeenCalledTimes(1);
  fireEvent.click(stop);
  expect(another).toHaveBeenCalledTimes(2);
  void request.onPart(new Blob(['c']), 'x-part-3.zip', true);
  expect(another).toHaveBeenCalledTimes(3);
  expect(saved).toHaveLength(2);
  await waitFor(() => expect(answer).toBe(false)); // the cancelled run's, which hands over nothing
  expect(request.signal.aborted).toBe(true);
});

it.each([['nobody', () => '2.s1.u_alice'], ['nobody, after a deletion', () => 'delete']])('still saves what was read when %s is signed in', async (_, mark) => {
  const saved = await exporting();
  let answer: boolean | undefined;
  void request.onSignedOut().then((a) => { answer = a; });
  localStorage.setItem(MARK, mark());
  me = { authenticated: false };
  fireEvent.click(await screen.findByRole('button', { name: /Stop here/ }));
  await waitFor(() => expect(answer).toBe(false));
  await expect(request.checkPerson()).rejects.toMatchObject({ status: 401 });
  void request.onPart(new Blob(['a']), 'x-incomplete.zip', true);
  expect(saved).toEqual(['x-incomplete.zip']);
  expect(another).not.toHaveBeenCalled();
});

it('goes on under the new sign-in of the same person, whose end it then hears of', async () => {
  await exporting();
  void request.onSignedOut();
  localStorage.setItem(MARK, '2.s2.u_alice');
  fireEvent.click(await screen.findByRole('button', { name: 'Go on' }));
  await waitFor(() => expect(screen.queryByRole('button', { name: 'Go on' })).toBeNull());
  expect(ownMark()).toBe('2.s2.u_alice');
});

it('asks one question at a time, and takes an error for no answer', async () => {
  await exporting();
  let answer: boolean | undefined;
  void request.onSignedOut().then((a) => { answer = a; });
  let reply!: (r: Response) => void;
  vi.mocked(fetch).mockImplementationOnce(() => new Promise((r) => { reply = r; }));
  const goOn = await screen.findByRole('button', { name: 'Go on' }) as HTMLButtonElement;
  fireEvent.click(goOn);
  expect(goOn.disabled).toBe(true);
  reply(json({ authenticated: true, user }, 502));
  expect(await screen.findByText(/The server could not be reached/)).toBeTruthy();
  expect(goOn.disabled).toBe(false);
  expect(answer).toBeUndefined();
  // The run waits these out by itself.
  vi.mocked(fetch).mockRejectedValueOnce(new TypeError('failed'));
  await expect(request.checkPerson()).rejects.toMatchObject({ status: 0 });
  me = { authenticated: false, reason: 'renewed' };
  await expect(request.checkPerson()).rejects.toMatchObject({ status: 503 });
  expect(another).not.toHaveBeenCalled();
});

it('leaves nothing of an export on the page once another person has signed in in another tab', async () => {
  const reload = vi.fn();
  vi.stubGlobal('location', Object.assign(new URL(window.location.href), { reload }));
  let asks = true;
  reload.mockImplementation(() => { asks = !window.dispatchEvent(new Event('beforeunload', { cancelable: true })); });
  render(<App />);
  fireEvent.click(await screen.findByRole('button', { name: 'Export' }));
  await waitFor(() => expect(runExport).toHaveBeenCalledOnce());
  expect(screen.getByLabelText('General')).toBeTruthy();
  localStorage.setItem(MARK, '2.s2.u_bob');
  act(() => { window.dispatchEvent(new Event('storage')); });
  expect(reload).toHaveBeenCalledOnce();
  expect(asks).toBe(false);
  expect(request.signal.aborted).toBe(true);
  expect(screen.queryByLabelText('General')).toBeNull();
});

it('is the whole app for an export-only sign-in: no device, and only what that sign-in may ask', async () => {
  render(<App />);
  expect(await screen.findByLabelText('General')).toBeTruthy();
  expect(screen.queryByRole('region', { name: 'Conversation' })).toBeNull();
  fireEvent.click(screen.getByRole('button', { name: 'Sign out' }));
  await waitFor(() => expect(started.abandon).toHaveBeenCalledOnce());
  expect(started.device).not.toHaveBeenCalled();
  expect(started.retire).not.toHaveBeenCalled();
  // What the sign-in page asks afterwards is not this sign-in's.
  expect(new Set(calls.slice(0, calls.indexOf('POST /api/auth/logout') + 1))).toEqual(new Set(['GET /api/auth/me', 'GET /api/settings', 'GET /api/v1/rooms', 'POST /api/auth/logout']));
});
