// How long this browser keeps what it stores of the person signed in here (the encryption device and
// the search index) once their session is over. Something ended it (a sign-out, a new password…): it
// goes. It only ran out, or nobody knows: it stays, on a hosted server for KEEP_MS from the last time
// the server confirmed the session here, by the server's clock, so signing in again finds everything.

/** `<server's time (ms) of that last confirmation>.<sign-in>`; DELETE once the data has to go. The
 * sign-in is the server's name for it (`sign_in`), so it is new at every sign-in and the same for
 * every tab and page load of one: what was heard about an earlier one never touches a later one's
 * data. The mark is compared and written under one Web Lock, and what it stands for goes under it. */
const KEY = 'ky-chat-data';
/** Stays until the next sign-in, so every page load repeats a deletion that did not finish. */
const DELETE = 'delete';
export const KEEP_MS = 30 * 24 * 3_600_000;
const NOTE_MS = 3_600_000;
/** How long a sign-in waits for another tab that is still deleting; stores give up after 5 s. */
const LOCK_MS = 15_000;

export type Mark = string | null;

/** What is recorded now. */
export function dataMark(): Mark {
  try { return localStorage.getItem(KEY); } catch { return null; }
}

function setMark(v: string): void {
  try { localStorage.setItem(KEY, v); } catch { /* no storage: whoever deletes does so all the same */ }
}

const timeOf = (m: Mark) => Number(m?.split('.')[0]) || 0;
const signInOf = (m: Mark) => m?.split('.')[1]; // undefined: nobody has signed in under this mark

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
/** The server took this tab's cookie again: it may be a later sign-in's by now. */
export function adoptSignIn(): void {
  if (signInOf(dataMark()) !== undefined) own = dataMark();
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
  if (due()) await locked(async () => { if (due()) setMark(`${now}.${signInOf(dataMark())}`); });
}

/** Whether the data goes, now that /api/auth/me (`res`, `reason`) says nobody is signed in. */
export async function mustDelete(reason: unknown, res: Response): Promise<boolean> {
  if (reason === 'ended' || dataMark() === DELETE) return true;
  const now = serverTime(res);
  if (!limited || now === undefined) return false;
  if (!timeOf(dataMark())) await locked(async () => { if (dataMark() === null) setMark(String(now)); }); // stored before there was a mark
  const last = timeOf(dataMark());
  return last > 0 && now - last > KEEP_MS;
}

/** Waits for all of them, then throws the first failure. */
export async function allDone(work: (Promise<unknown> | undefined)[]): Promise<void> {
  const failed = (await Promise.allSettled(work)).find((r): r is PromiseRejectedResult => r.status === 'rejected');
  if (failed) throw failed.reason;
}

async function locked(fn: () => Promise<void>): Promise<void> {
  const locks = typeof navigator === 'undefined' ? undefined : navigator.locks;
  if (!locks?.request) return fn();
  let started = false;
  const run = () => { started = true; return fn(); };
  await locks.request(KEY, { signal: AbortSignal.timeout(LOCK_MS) }, run).catch((err: unknown) => {
    if (started) throw err;
    return run();
  });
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

/** What the server says about a sign-in: its answer, the name, and that something had ended the session before it. */
export interface SignedIn { res?: Response; signIn?: string; priorEnded?: boolean }

/** Somebody is signed in. Before anything of theirs opens, what others left here goes (`others`), or
 * everything (`all`) when a deletion was due or an ended session came before this sign-in. While that
 * deletion fails it rejects, and stays due: nothing may open. */
export async function startData({ res, signIn = '', priorEnded }: SignedIn, all: () => Promise<unknown>, others: () => Promise<unknown>): Promise<void> {
  await locked(async () => {
    const mark = dataMark();
    if (mark === DELETE || (priorEnded && signInOf(mark) !== signIn)) {
      setMark(DELETE);
      await all();
    } else await others().catch(() => undefined); // tried again at the next load
    own = `${Math.max(serverTime(res) ?? 0, timeOf(mark))}.${signIn}`;
    setMark(own);
  });
}
