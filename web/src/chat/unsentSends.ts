import { isTransient, Transient } from '../crypto/records';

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

/** Without browser locks two tabs could both resend, so none does. */
export const canResend = (): boolean => Boolean(locks()?.request);

/** Whether the server or this device refused the message, rather than being out of reach. */
export function refused(e: unknown): boolean {
  const status = (e as { status?: unknown } | null)?.status;
  if (typeof status === 'number') return status >= 400 && status < 500 && status !== 429;
  return !(e instanceof TypeError) && !(e instanceof DOMException) && !isTransient(e);
}
