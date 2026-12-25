// How long this browser keeps what it stores of the person signed in here (the encryption device and
// the search index) once their session is over. Something ended it (a sign-out, a new password…): it
// goes. It only ran out, or nobody knows: it stays KEEP_MS from the last time the server confirmed
// the session here, by the server's clock, so signing in again finds everything.

/** The server's time (ms) of that last confirmation; DELETE once the data has to go. */
const KEY = 'ky-chat-data';
/** Stays until the next sign-in, so every page load repeats a deletion that did not finish. */
const DELETE = 'delete';
export const KEEP_MS = 30 * 24 * 3_600_000;
const NOTE_MS = 3_600_000;
/** How long a sign-in waits for another tab that is still deleting; stores give up after 5 s. */
const LOCK_MS = 15_000;

/** What is recorded now. It changes when another tab signs in or out. */
export function dataMark(): string | null {
  try { return localStorage.getItem(KEY); } catch { return null; }
}

function setMark(v: string | undefined): void {
  try {
    if (v === undefined) localStorage.removeItem(KEY);
    else localStorage.setItem(KEY, v);
  } catch { /* no storage: nothing is kept for long either */ }
}

function serverTime(res: Response | undefined): number | undefined {
  const t = Date.parse(res?.headers.get('Date') ?? '');
  return Number.isNaN(t) ? undefined : t;
}

/** `res` answered a signed-in request: the session is confirmed. Never takes back a deletion. */
export function noteSession(res: Response): void {
  const now = serverTime(res);
  const mark = dataMark();
  if (now === undefined || mark === DELETE || Math.abs(now - Number(mark)) < NOTE_MS) return;
  setMark(String(now));
}

/** Whether the data goes, now that /api/auth/me (`res`, `reason`) says nobody is signed in. */
export function mustDelete(reason: unknown, res: Response): boolean {
  const mark = dataMark();
  if (reason === 'ended' || mark === DELETE) return true;
  const now = serverTime(res);
  if (now === undefined) return false;
  const last = Number(mark);
  if (!(last > 0 && last <= now)) {
    setMark(String(now)); // stored before there was a mark, or while the server's clock was wrong
    return false;
  }
  return now - last > KEEP_MS;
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

/** Deletes everything with `wipe`, unless somebody signed in in another tab meanwhile. */
export async function deleteData(wipe: () => Promise<unknown>): Promise<void> {
  setMark(DELETE);
  await locked(async () => { if (dataMark() === DELETE) await wipe(); });
}

/** Somebody signed in (`res` is the server's answer, if there is one). Before anything of theirs opens,
 * what others left here goes (`others`), or everything when a deletion was due (`all`). What cannot
 * be deleted is tried again at the next load and does not hold up the sign-in. */
export async function startData(res: Response | undefined, all: () => Promise<unknown>, others: () => Promise<unknown>): Promise<void> {
  await locked(async () => {
    await (dataMark() === DELETE ? all() : others()).catch(() => undefined);
    const now = serverTime(res);
    setMark(now === undefined ? undefined : String(now));
  });
}
