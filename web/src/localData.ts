import { secureFetch } from './api';

// How long this browser keeps what it stores of the person signed in here (the encryption device and
// the search index) once their session is over. Something ended it (a sign-out, a new password…): it
// goes. It only ran out, or nobody knows: it stays, on a hosted server for KEEP_MS from the last time
// the server confirmed the session here, by the server's clock, so signing in again finds everything.

/** `<server's time (ms) of that last confirmation>.<sign-in>.<user>`; DELETE once the data has to go.
 * The sign-in is the server's name for it (`sign_in`), so it is new at every sign-in and the same for
 * every tab and page load of one: what was heard about an earlier one never touches a later one's
 * data. (Signing in again beside a live session goes on with that one's name.) The mark is compared
 * and written under one Web Lock, and what it stands for goes under it. */
const KEY = 'ky-chat-data';
/** Stays until the next sign-in, so every page load repeats a deletion that did not finish. */
const DELETE = 'delete';
export const KEEP_MS = 30 * 24 * 3_600_000;
const NOTE_MS = 3_600_000;
/** How long a tab waits for another one that is still deleting, before it gives up and says so. */
const LOCK_MS = 15_000;
/** The same for one question to the server under the lock; stores give up after 5 s. */
const ASK_MS = 3_000;

export type Mark = string | null;

/** What is recorded now. */
export function dataMark(): Mark {
  try { return localStorage.getItem(KEY); } catch { return null; }
}

function setMark(v: string): void {
  try { localStorage.setItem(KEY, v); } catch { /* no storage: whoever deletes does so all the same */ }
}

const timeOf = (m: Mark) => Number(m?.split('.')[0]) || 0;
export const signInOf = (m: Mark) => m?.split('.')[1]; // undefined: nobody has signed in under this mark
const userOf = (m: Mark) => m?.split('.').slice(2).join('.') || undefined; // unknown in older marks

/** Whether nobody has signed in here since `seen` was read. */
export function sameSignIn(seen: Mark): boolean {
  const now = signInOf(dataMark());
  return now === undefined || now === signInOf(seen);
}

let limited = false;
/** On a hosted server data is deleted by time too: there the keyring brings the key back. */
export function setTimeLimit(on: boolean): void { limited = on; }

/** The sign-in this tab runs under. */
let own: Mark = null;
export const ownMark = (): Mark => own;
/** The server took this tab's cookie again, for the same person: it may be a later sign-in's by now. */
export function adoptSignIn(userId: string): void {
  const now = dataMark();
  if (signInOf(now) !== undefined && (userOf(now) ?? userId) === userId) own = now;
}

/** Whether another person has signed in here since this tab's sign-in. What is stored is theirs by now. */
export function someoneElse(): boolean {
  const mine = userOf(own);
  const now = userOf(dataMark());
  return mine !== undefined && now !== undefined && now !== mine;
}

function serverTime(res: Response | undefined): number | undefined {
  const t = Date.parse(res?.headers.get('Date') ?? '');
  return Number.isNaN(t) ? undefined : t;
}

/** `res` answered a signed-in request: the session is confirmed. Never takes back a deletion, and the
 * time never goes backwards. */
export async function noteSession(res: Response): Promise<void> {
  const now = serverTime(res);
  const due = () => now !== undefined && signInOf(dataMark()) !== undefined && now - timeOf(dataMark()) >= NOTE_MS;
  if (!due()) return;
  // Without the lock it is noted at the next answer.
  await locked(async () => { if (due()) setMark([now, ...dataMark()!.split('.').slice(1)].join('.')); }).catch(() => undefined);
}

/** Whether the data goes, now that /api/auth/me (`res`, `reason`) says nobody is signed in. */
export async function mustDelete(reason: unknown, res: Response): Promise<boolean> {
  if (reason === 'ended' || dataMark() === DELETE) return true;
  const now = serverTime(res);
  if (!limited || now === undefined) return false;
  if (!timeOf(dataMark())) await locked(async () => { if (dataMark() === null) setMark(String(now)); }).catch(() => undefined); // stored before there was a mark
  const last = timeOf(dataMark());
  return last > 0 && now - last > KEEP_MS;
}

/** Waits for all of them, then throws the first failure. */
export async function allDone(work: (Promise<unknown> | undefined)[]): Promise<void> {
  const failed = (await Promise.allSettled(work)).find((r): r is PromiseRejectedResult => r.status === 'rejected');
  if (failed) throw failed.reason;
}

/** Rejects, and does nothing, while another tab holds the lock for longer than LOCK_MS. */
async function locked(fn: () => Promise<void>): Promise<void> {
  const locks = typeof navigator === 'undefined' ? undefined : navigator.locks;
  if (!locks?.request) return fn(); // plain http, where encryption does not run either
  await locks.request(KEY, { signal: AbortSignal.timeout(LOCK_MS) }, fn);
}

/** The session behind `seen` is over: does `work`, and records first that everything goes when it is
 * a deletion. False, and nothing is touched, when somebody has signed in here since. */
export async function endData(seen: Mark, deletes: boolean, work: () => Promise<unknown>): Promise<boolean> {
  let same = false;
  await locked(async () => {
    same = sameSignIn(seen);
    if (!same) return;
    if (deletes) setMark(DELETE);
    await work();
  });
  return same;
}

/** What the server says about a sign-in: its answer, the name, and that something had ended the session
 * before it. `seen` is what was recorded here before it was asked. */
export interface SignedIn { res?: Response; signIn?: string; priorEnded?: boolean; seen?: Mark }

/** Whether the deletion before this sign-in is still due. Another tab may have done it, and this
 * browser may be unable to record that. Undefined: somebody else has signed in since. */
async function stillDue(signIn: string): Promise<boolean | undefined> {
  const res = await fetch('/api/auth/me', { signal: AbortSignal.timeout(ASK_MS) });
  if (!res.ok) throw new Error('The server did not say what to delete');
  const me = await res.json() as { sign_in?: unknown; prior_ended?: unknown };
  return me.sign_in === signIn ? me.prior_ended === true : undefined;
}

/** Somebody is signed in. Before anything of theirs opens, what others left here goes (`others`, told
 * whether another person was here before), or everything (`all`) when a deletion was due or an ended
 * session came before this sign-in; the server is told once that worked. While a deletion fails it
 * rejects, and it stays due: nothing may open. False, and nothing is touched, when somebody has signed
 * in here since: ask the server again. */
export async function startData(userId: string, { res, signIn = '', priorEnded, seen }: SignedIn, all: () => Promise<unknown>, others: (another: boolean) => Promise<unknown>): Promise<boolean> {
  let current = false;
  await locked(async () => {
    const mark = dataMark();
    const known = signInOf(mark) === signIn;
    if (!known && seen !== undefined && !sameSignIn(seen)) return;
    const prior = priorEnded && !known ? await stillDue(signIn) : false;
    if (prior === undefined) return;
    if (mark === DELETE || prior) {
      setMark(DELETE);
      await all();
      if (prior) {
        const told = await secureFetch('/api/auth/data-deleted', { method: 'POST', signal: AbortSignal.timeout(ASK_MS) });
        if (!told.ok) throw new Error('The server did not hear of the deletion');
      }
    } else await others((userOf(mark) ?? userId) !== userId);
    own = `${Math.max(serverTime(res) ?? 0, timeOf(mark))}.${signIn}.${userId}`;
    setMark(own);
    current = true;
  });
  return current;
}
