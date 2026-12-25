import { afterEach, expect, it, vi } from 'vitest';
import { dataMark, deleteData, KEEP_MS, mustDelete, noteSession, startData } from './localData';

const KEY = 'ky-chat-data';
// The server's clock decides; this computer's is years behind it.
const NOW = Date.UTC(2031, 5, 1, 12);
const at = (ms?: number) => new Response('{}', { headers: ms === undefined ? {} : { Date: new Date(ms).toUTCString() } });
const mark = (v: string | number | undefined) => (v === undefined ? localStorage.removeItem(KEY) : localStorage.setItem(KEY, String(v)));

afterEach(() => { localStorage.clear(); vi.unstubAllGlobals(); });

it.each<[string, unknown, string | number | undefined, number | undefined, boolean, string | null]>([
  ['something ended it', 'ended', NOW, NOW, true, String(NOW)],
  ['something ended it, and the server says no time', 'ended', undefined, undefined, true, null],
  ['it ran out', 'expired', NOW - KEEP_MS, NOW, false, String(NOW - KEEP_MS)],
  ['it ran out long ago', 'expired', NOW - KEEP_MS - 1000, NOW, true, String(NOW - KEEP_MS - 1000)],
  ['nobody knows', undefined, NOW - 1000, NOW, false, String(NOW - 1000)],
  ['nobody knows, long ago', undefined, NOW - KEEP_MS - 1000, NOW, true, String(NOW - KEEP_MS - 1000)],
  ['nobody knows, but a deletion was due', undefined, 'delete', NOW, true, 'delete'],
  ['it ran out, but a deletion was due', 'expired', 'delete', undefined, true, 'delete'],
  ['nothing is recorded: the time starts now', 'expired', undefined, NOW, false, String(NOW)],
  ['it is recorded in the future: the time starts now', 'expired', NOW + 1000, NOW, false, String(NOW)],
  ['the record is damaged: the time starts now', 'expired', 'x', NOW, false, String(NOW)],
  ['the server says no time', 'expired', 1000, undefined, false, '1000'],
])('whether the data goes when %s', (_, reason, before, now, want, after) => {
  mark(before);
  expect(mustDelete(reason, at(now))).toBe(want);
  expect(dataMark()).toBe(after);
});

it('notes the server\'s time of a signed-in answer, at most hourly, and never takes back a deletion', () => {
  noteSession(at());
  expect(dataMark()).toBeNull();
  noteSession(at(NOW));
  noteSession(at(NOW + 3_599_000));
  expect(dataMark()).toBe(String(NOW));
  noteSession(at(NOW + 3_600_000));
  expect(dataMark()).toBe(String(NOW + 3_600_000));
  noteSession(at(NOW - 7_200_000)); // the server's clock was put right
  expect(dataMark()).toBe(String(NOW - 7_200_000));
  mark('delete');
  noteSession(at(NOW));
  expect(dataMark()).toBe('delete');
});

/** Web Locks, one name only: a waiting request can be given up. */
function stubLocks() {
  let last: Promise<unknown> = Promise.resolve();
  const request = (_: string, { signal }: { signal: AbortSignal }, fn: () => Promise<unknown>) => {
    const free = last.catch(() => undefined);
    const turn = Promise.race([free, new Promise((_r, reject) => { signal.addEventListener('abort', () => reject(signal.reason as Error)); })]).then(fn);
    last = Promise.allSettled([free, turn]);
    return turn;
  };
  vi.stubGlobal('navigator', { ...navigator, locks: { request } });
}

it('deletes nothing that a sign-in in another tab made while it waited', async () => {
  stubLocks();
  const steps: string[] = [];
  let deleted!: () => void;
  const signIn = startData(at(NOW), () => { steps.push('all'); return new Promise<void>((r) => { deleted = r; }); }, async () => { steps.push('others'); });
  mark('delete'); // set before the sign-in reads it: this tab was signed out
  const wiped = deleteData(async () => { steps.push('wipe'); });
  await vi.waitFor(() => expect(steps).toEqual(['all']));
  deleted();
  await Promise.all([signIn, wiped]);
  expect(steps).toEqual(['all']);
  expect(dataMark()).toBe(String(NOW));
});

it('signs in although another tab never finishes deleting, or something cannot be deleted', async () => {
  vi.spyOn(AbortSignal, 'timeout').mockImplementation(() => { const c = new AbortController(); setTimeout(() => c.abort(new Error('timeout')), 10); return c.signal; });
  stubLocks();
  void deleteData(() => new Promise(() => undefined));
  await startData(at(NOW), async () => { throw new Error('still open'); }, async () => undefined);
  expect(dataMark()).toBe(String(NOW));
  vi.restoreAllMocks();
});

it('forgets a due deletion at a sign-in without the server\'s time, until the next answer', async () => {
  mark('delete');
  await startData(undefined, async () => undefined, async () => undefined);
  expect(dataMark()).toBeNull();
});

it('keeps the mark of a deletion that failed, so the next load repeats it', async () => {
  await expect(deleteData(async () => { throw new Error('still open'); })).rejects.toThrow('still open');
  expect(mustDelete(undefined, at(NOW))).toBe(true);
});
