import { afterEach, beforeEach, expect, it, vi } from 'vitest';
import { adoptSignIn, dataMark, endData, KEEP_MS, mustDelete, noteSession, ownMark, sameSignIn, setTimeLimit, startData } from './localData';
import { stubLocks, unstubLocks } from './locksFake';

const KEY = 'ky-chat-data';
// The server's clock decides; this computer's is years behind it.
const NOW = Date.UTC(2031, 5, 1, 12);
const at = (ms?: number) => new Response('{}', { headers: ms === undefined ? {} : { Date: new Date(ms).toUTCString() } });
const mark = (v: string | number | undefined) => (v === undefined ? localStorage.removeItem(KEY) : localStorage.setItem(KEY, String(v)));
const nothing = async () => undefined;
const ME = 'u.alice';
/** The server's side of a deletion before this sign-in: what /api/auth/me says until it is told. */
let server: { sign_in: string; prior_ended?: boolean };
let refuses: string | undefined;
const asked = () => vi.mocked(fetch).mock.calls.map(([u]) => String(u));

beforeEach(() => {
  stubLocks();
  setTimeLimit(true);
  server = { sign_in: 'b', prior_ended: true };
  refuses = undefined;
  vi.stubGlobal('fetch', vi.fn(async (url: string) => {
    if (url === refuses) return new Response('{}', { status: 503 });
    if (url !== '/api/auth/data-deleted') return new Response(JSON.stringify({ authenticated: true, ...server }));
    delete server.prior_ended;
    return new Response(null, { status: 204 });
  }));
});
afterEach(() => { localStorage.clear(); unstubLocks(); vi.restoreAllMocks(); vi.unstubAllGlobals(); });

it.each<[string, unknown, string | number | undefined, number | undefined, boolean, string | null]>([
  ['something ended it', 'ended', `${NOW}.a`, NOW, true, `${NOW}.a`],
  ['something ended it, and the server says no time', 'ended', undefined, undefined, true, null],
  ['it ran out', 'expired', `${NOW - KEEP_MS}.a`, NOW, false, `${NOW - KEEP_MS}.a`],
  ['it ran out long ago', 'expired', `${NOW - KEEP_MS - 1000}.a`, NOW, true, `${NOW - KEEP_MS - 1000}.a`],
  ['nobody knows', undefined, `${NOW - 1000}.a`, NOW, false, `${NOW - 1000}.a`],
  ['nobody knows, long ago', undefined, `${NOW - KEEP_MS - 1000}.a`, NOW, true, `${NOW - KEEP_MS - 1000}.a`],
  ['nobody knows, but a deletion was due', undefined, 'delete', NOW, true, 'delete'],
  ['it ran out, but a deletion was due', 'expired', 'delete', undefined, true, 'delete'],
  ['nothing is recorded: the time starts now', 'expired', undefined, NOW, false, String(NOW)],
  ['it is recorded in the future', 'expired', `${NOW + 1000}.a`, NOW, false, `${NOW + 1000}.a`],
  ['the server says no time', 'expired', '1000.a', undefined, false, '1000.a'],
])('whether the data goes when %s', async (_, reason, before, now, want, after) => {
  mark(before);
  expect(await mustDelete(reason, at(now))).toBe(want);
  expect(dataMark()).toBe(after);
  // A self-hosted server deletes nothing by time: there is no keyring to bring the key back.
  setTimeLimit(false);
  expect(await mustDelete(reason, at(now))).toBe(want && (reason === 'ended' || before === 'delete'));
});

it('notes the server\'s time of a signed-in answer, at most hourly and never backwards, and never takes back a deletion', async () => {
  await noteSession(at(NOW));
  expect(dataMark()).toBeNull(); // nobody signed in here
  mark(`${NOW}.a.${ME}`);
  await noteSession(at(NOW + 3_599_000));
  expect(dataMark()).toBe(`${NOW}.a.${ME}`);
  await noteSession(at(NOW + 3_600_000));
  expect(dataMark()).toBe(`${NOW + 3_600_000}.a.${ME}`);
  await noteSession(at(NOW - 7_200_000));
  await startData(ME, { res: at(NOW - 7_200_000), signIn: 'b' }, nothing, nothing);
  expect(dataMark()).toBe(`${NOW + 3_600_000}.b.${ME}`);
  mark('delete');
  await noteSession(at(NOW + 7_200_000));
  expect(dataMark()).toBe('delete');
});

it('knows a later sign-in from another page load of the same one', () => {
  mark(`${NOW + 5}.a`);
  expect(sameSignIn(`${NOW}.a`)).toBe(true);
  for (const seen of [`${NOW}.b`, `${NOW}.`, String(NOW), 'delete', null]) expect(sameSignIn(seen)).toBe(false);
  for (const now of ['delete', String(NOW), undefined]) { // nobody signed in since
    mark(now);
    for (const seen of [`${NOW}.a`, 'delete', null]) expect(sameSignIn(seen)).toBe(true);
  }
});

it.each(['a', null])('deletes nothing that a sign-in in another tab made while it waited: seen %s', async (seen) => {
  const steps: string[] = [];
  let deleted!: () => void;
  mark(seen === null ? undefined : `${NOW}.a`);
  const before = dataMark();
  const signIn = startData(ME, { res: at(NOW), signIn: 'b', priorEnded: true }, () => { steps.push('all'); return new Promise<void>((r) => { deleted = r; }); }, async () => { steps.push('others'); });
  const wiped = endData(before, true, async () => { steps.push('wipe'); });
  await vi.waitFor(() => expect(steps).toEqual(['all']));
  expect(dataMark()).toBe('delete');
  deleted();
  await signIn;
  expect(await wiped).toBe(false);
  expect(steps).toEqual(['all']);
  expect(dataMark()).toBe(`${NOW}.b.${ME}`);
  expect(ownMark()).toBe(`${NOW}.b.${ME}`);
});

// Without storage only the server remembers it: tabs that open together each have its older answer.
it.each([['', true], [' although nothing can be recorded', false]])('deletes everything when an ended session came before, once per sign-in%s', async (_, records) => {
  const all = vi.fn(nothing);
  const others = vi.fn(nothing);
  if (records) mark(`${NOW - 1000}.a`);
  else vi.spyOn(Storage.prototype, 'setItem').mockImplementation(() => { throw new DOMException('full', 'QuotaExceededError'); });
  const answer = { res: at(NOW), signIn: 'b', priorEnded: true };
  expect(await Promise.all([startData(ME, answer, all, others), startData(ME, answer, all, others)])).toEqual([true, true]);
  for (let load = 0; load < 2; load++) await startData(ME, { ...answer, priorEnded: server.prior_ended === true }, all, others);
  expect([all.mock.calls.length, others.mock.calls.length]).toEqual([1, 3]);
  expect(asked().filter((u) => u === '/api/auth/data-deleted')).toHaveLength(1);
});

it.each(['/api/auth/me', '/api/auth/data-deleted'])('opens nothing while the server does not answer: %s', async (url) => {
  refuses = url;
  const all = vi.fn(nothing);
  await expect(startData(ME, { res: at(NOW), signIn: 'b', priorEnded: true }, all, nothing)).rejects.toThrow('The server did not');
  expect(all).toHaveBeenCalledTimes(url === '/api/auth/me' ? 0 : 1);
  refuses = undefined;
  await startData(ME, { res: at(NOW), signIn: 'b', priorEnded: true }, all, nothing);
  expect(dataMark()).toBe(`${NOW}.b.${ME}`);
});

it('touches nothing when somebody signed in in another tab after the server had answered', async () => {
  const touched = vi.fn(nothing);
  mark(`${NOW}.c.u_bob`);
  expect(await startData(ME, { res: at(NOW), signIn: 'b', seen: `${NOW - 1000}.a.${ME}` }, touched, touched)).toBe(false);
  server = { sign_in: 'c' }; // another sign-in, by what the server says
  expect(await startData(ME, { res: at(NOW), signIn: 'b', priorEnded: true }, touched, touched)).toBe(false);
  expect(touched).not.toHaveBeenCalled();
  expect(dataMark()).toBe(`${NOW}.c.u_bob`);
});

it('says whether another person was here before, and blocks while what they left cannot be deleted', async () => {
  const others = vi.fn(async (_: boolean) => undefined);
  for (const before of [`${NOW}.a.${ME}`, `${NOW}.a`, undefined, `${NOW}.a.u_bob`]) {
    mark(before);
    await startData(ME, { res: at(NOW), signIn: 'b' }, nothing, others);
  }
  expect(others.mock.calls).toEqual([[false], [false], [false], [true]]);
  mark(`${NOW}.a.u_bob`);
  await expect(startData(ME, { res: at(NOW), signIn: 'b' }, nothing, async () => { throw new Error('still open'); })).rejects.toThrow('still open');
  expect(dataMark()).toBe(`${NOW}.a.u_bob`); // so the next load knows it too
});

it('stops while another tab never finishes deleting', async () => {
  vi.spyOn(AbortSignal, 'timeout').mockImplementation(() => { const c = new AbortController(); setTimeout(() => c.abort(new Error('timeout')), 10); return c.signal; });
  mark(`${NOW}.a.${ME}`);
  void endData(dataMark(), false, () => new Promise(() => undefined));
  const touched = vi.fn(nothing);
  await expect(startData(ME, { res: at(NOW), signIn: 'b' }, touched, touched)).rejects.toThrow('timeout');
  await expect(endData(`${NOW}.a.${ME}`, true, touched)).rejects.toThrow('timeout');
  await noteSession(at(NOW + 7_200_000)); // an answer to an ordinary request: nothing to say
  expect(touched).not.toHaveBeenCalled();
  expect(dataMark()).toBe(`${NOW}.a.${ME}`);
});

it('keeps the mark of a deletion that failed until one works, also at a sign-in', async () => {
  const fails = async () => { throw new Error('still open'); };
  mark(`${NOW}.a`);
  await expect(endData(`${NOW}.a`, true, fails)).rejects.toThrow('still open');
  expect(await mustDelete(undefined, at(NOW))).toBe(true);
  await expect(startData(ME, { res: at(NOW), signIn: 'b' }, fails, nothing)).rejects.toThrow('still open');
  expect(dataMark()).toBe('delete');
  await startData(ME, { res: at(NOW), signIn: 'b' }, nothing, fails);
  expect(dataMark()).toBe(`${NOW}.b.${ME}`);
  server = { sign_in: 'c', prior_ended: true };
  // An ended session before the sign-in makes a deletion due, which a failure keeps.
  await expect(startData(ME, { res: at(NOW), signIn: 'c', priorEnded: true }, fails, nothing)).rejects.toThrow('still open');
  expect(dataMark()).toBe('delete');
});

it('deletes although the mark cannot be written', async () => {
  vi.spyOn(Storage.prototype, 'setItem').mockImplementation(() => { throw new DOMException('full', 'QuotaExceededError'); });
  const wipe = vi.fn(nothing);
  expect(await endData(null, true, wipe)).toBe(true);
  expect(wipe).toHaveBeenCalledOnce();
  await expect(endData(null, true, async () => { throw new Error('still open'); })).rejects.toThrow('still open');
});

it('follows this browser to a later sign-in of the same person once the server took its cookie', async () => {
  await startData(ME, { res: at(NOW), signIn: 'a' }, nothing, nothing);
  mark(`${NOW}.b.${ME}`);
  expect(sameSignIn(ownMark())).toBe(false);
  adoptSignIn(ME);
  expect(sameSignIn(ownMark())).toBe(true);
  for (const other of ['delete', `${NOW}.c.u_bob`]) {
    mark(other);
    adoptSignIn(ME);
    expect(ownMark()).toBe(`${NOW}.b.${ME}`);
  }
});
