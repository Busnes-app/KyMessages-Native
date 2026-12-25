import { abortable } from '../crypto/identity';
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

/** How long one message may take to be sealed, its wait behind the room's earlier ones included:
 * longer than the key server's one-minute limit with its spread, shorter than SEND_LIMIT_MS, so
 * the last reason is what shows. */
export const SEAL_WAIT_MS = 90_000;
const lines = new Map<string, Promise<unknown>>();
const lastMembers = new Map<string, { asked: number; ids: string[] }>();
let questions = 0;

export interface Sealing {
  seal(unsent: UnsentMessage | undefined, signal: AbortSignal): Promise<string>;
  /** The room's members now. */
  members(): Promise<string[]>;
  /** Writes them to the kept copy. */
  record(m: UnsentMessage, members: string[]): Promise<void>;
  /** Another value once the user signed out. */
  session(): unknown;
}

/**
 * Seals one message once the room's earlier ones are sealed or failed: messages are encrypted in
 * the order they were written. The requests that then post them may still overtake each other.
 *
 * Who is in the room is asked at once, before anything is asked of the key server and before the
 * message waits its turn, so nobody added meanwhile gets it (AddedSince). When that can't be
 * asked, those last seen in the room before this message count. While the key server or this device is unavailable
 * (a 429 or 503) sealing is tried again: nothing has left this browser yet. After SEAL_WAIT_MS
 * the message fails and its requests end, so the next one has its turn.
 */
export function sealInOrder(roomId: string, unsent: UnsentMessage | undefined, how: Sealing, signal?: AbortSignal): Promise<string> {
  const until = Date.now() + SEAL_WAIT_MS;
  const limit = new AbortController();
  const timer = setTimeout(() => limit.abort(new Transient('The key server did not answer in time. Try again later.')), SEAL_WAIT_MS);
  const stop = signal ? AbortSignal.any([signal, limit.signal]) : limit.signal;
  const mine = how.session();
  const meantFor = async (m: UnsentMessage): Promise<UnsentMessage> => {
    const last = lastMembers.get(roomId); // taken now: a later message's answer is not for this one
    const asked = ++questions;
    const members = await how.members().then((ids) => {
      if (asked > (lastMembers.get(roomId)?.asked ?? 0)) lastMembers.set(roomId, { asked, ids });
      return ids;
    }, (e: unknown) => {
      if (!last || refused(e)) throw e;
      return last.ids;
    });
    await how.record(m, members).catch(() => undefined); // then it waits for the person after a reload
    return { ...m, members };
  };
  const asked = unsent && !unsent.members ? meantFor(unsent) : Promise.resolve(unsent);
  const before = lines.get(roomId);
  const run = (async () => {
    try {
      const m = await abortable(asked, stop);
      if (before) await abortable(before, stop);
      for (let wait = 1000; ; wait = Math.min(2 * wait, 15_000)) {
        if (how.session() !== mine) throw new Transient('You signed out before this was sent.');
        try {
          return await abortable(how.seal(m, stop), stop);
        } catch (e) {
          // Spread, so the browsers a busy server turned away don't all come back at once.
          const pause = Math.max(wait, (e instanceof Transient && e.retryAfterMs) || 0) * (1 + Math.random() / 4);
          if (!m || !isTransient(e) || Date.now() + pause > until) throw e;
          await sleep(pause, stop);
        }
      }
    } finally {
      clearTimeout(timer);
    }
  })();
  asked.catch(() => undefined); // run reports it, unless it was stopped first
  // One that failed early does not let later ones past those it was behind.
  const line = Promise.allSettled([before, run]).then(() => { if (lines.get(roomId) === line) lines.delete(roomId); });
  lines.set(roomId, line);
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
