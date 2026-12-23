import { isTransient, sleep, Transient } from '../crypto/records';
import type { UnsentMessage } from '../crypto/unsent';

// When a message kept from before a reload is sent again by itself, and by which tab.

/** How long after Send was pressed. Later, nothing goes out unless the person says so. */
export const RESEND_MS = 5 * 60_000;

/** A clock that went back says nothing about the age, so such a message counts as old. */
export const isFresh = (sentAt: number, now = Date.now()): boolean => now >= sentAt && now - sentAt <= RESEND_MS;

const lockName = (userId: string, key: string) => `kymessages-send-${userId}-${key}`;
const locks = () => (typeof navigator === 'undefined' ? undefined : navigator.locks);

/** Runs one send, after any other tab's attempt at the same one. */
export async function lockSend(userId: string, key: string, fn: () => Promise<void>): Promise<void> {
  if (!locks()) return fn();
  await locks()!.request(lockName(userId, key), fn);
}

/** One attempt at a send, which holds its lock. Two minutes let even a slow line finish. */
export const SEND_LIMIT_MS = 2 * 60_000;

/** Runs one attempt and gives up at the limit, so the lock goes to whoever tries next. */
export async function limitSend<T>(attempt: (signal: AbortSignal) => Promise<T>): Promise<T> {
  const ctrl = new AbortController();
  let timer: ReturnType<typeof setTimeout> | undefined;
  const late = new Promise<never>((_, reject) => {
    timer = setTimeout(() => {
      const e = new Transient('The server did not answer in time. The message may have arrived all the same.');
      ctrl.abort(e);
      reject(e);
    }, SEND_LIMIT_MS);
  });
  try {
    return await Promise.race([attempt(ctrl.signal), late]);
  } finally {
    clearTimeout(timer);
  }
}

/** How long a send waits for the key server or this device to be available again: longer than the
 * key server's one-minute limit, shorter than SEND_LIMIT_MS, so the last reason is what shows. */
export const SEAL_WAIT_MS = 90_000;
const sealing = new Map<string, Promise<unknown>>();

/**
 * Seals one message once the room's earlier ones are sealed or failed, which keeps their order.
 * While the key server or this device is unavailable (a 429 or 503) it tries again: nothing has
 * left this browser yet. A repeat goes by the kept copy (kept), which says who the message was
 * for; a message that is not kept is not repeated. After a wait nothing goes out for a user who
 * signed out meanwhile (session answers another value then).
 */
export function sealInOrder(
  roomId: string,
  unsent: UnsentMessage | undefined,
  seal: (unsent: UnsentMessage | undefined) => Promise<string>,
  kept: (key: string) => Promise<UnsentMessage | undefined>,
  session: () => unknown,
  signal?: AbortSignal,
): Promise<string> {
  const until = Date.now() + SEAL_WAIT_MS;
  const mine = session();
  const before = sealing.get(roomId);
  const run = (async () => {
    await before?.catch(() => undefined);
    let m = unsent;
    for (let wait = 1000; ; wait = Math.min(2 * wait, 15_000)) {
      signal?.throwIfAborted();
      if (session() !== mine) throw new Transient('You signed out before this was sent.');
      try {
        return await seal(m);
      } catch (e) {
        if (!m || !isTransient(e) || Date.now() + wait > until) throw e;
        await sleep(wait, signal);
        m = await kept(m.key).catch(() => undefined);
        if (!m) throw e;
      }
    }
  })();
  sealing.set(roomId, run);
  const done = () => { if (sealing.get(roomId) === run) sealing.delete(roomId); };
  run.then(done, done);
  return run;
}

/** Without browser locks two tabs could both resend, so none does. */
export const canResend = (): boolean => Boolean(locks()?.request);

/** Whether the server or this device refused the message, rather than being out of reach. */
export function refused(e: unknown): boolean {
  const status = (e as { status?: unknown } | null)?.status;
  if (typeof status === 'number') return status >= 400 && status < 500 && status !== 429;
  return !(e instanceof TypeError) && !(e instanceof DOMException) && !isTransient(e);
}
