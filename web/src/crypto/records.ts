import { PQCUnavailable } from '../pqc/index';

// Stored records the device engine (engine.ts) and its identity (identity.ts) share.

/** A room session this device can read, bound to the device that sent its key. */
export interface InboundRecord {
  pickle: string;
  room_id: string;
  sender_user: string;
  sender_device: string;
  sender_key: string;
  first_index: number;
  /** Set when the key came from the key backup rather than over Olm from its sender. */
  from_backup?: boolean;
  /** Set when the sending device was vouched for by its member's master key on arrival. */
  verified?: boolean;
  /** Set when the sending device was off its member's list as the key arrived, but the mail carried
   * their identity's signature over it: they signed out after sending. Also when that identity was
   * accepted only after the key arrived (engine.ts recheckHeld). That proves whose device it
   * was, not when it sent. So the key goes to the key backup (marked there too), but it never
   * authenticates a message and never decides which edit is the newest. */
  vouched?: boolean;
  /** Set while a change of its sender's identity waits for the user: which kept signature came with
   * this key (engine.ts HELD, heldHash). Only that one can make it `vouched` later. */
  held?: string;
  /** Set when its sender was not a member of the room as the key arrived: usable here, but not
   * put in the key backup (worthBackup). A copy from a member lifts it, and so does a message in
   * the room that opens with it (engine.ts sentByMember). */
  outside?: boolean;
}

/** Whether a key belongs in the key backup. Everything that queues or sends one asks this. */
export const worthBackup = (r: InboundRecord | undefined): r is InboundRecord => (r?.verified === true || r?.vouched === true) && !r.outside;

/** How far a copy of a room key is to be believed: 3 from a device its member's identity vouches for,
 * 2 from the key backup, 1 from a device that had signed out (InboundRecord.vouched, also restored),
 * 0 none of these. A copy never gives way to one that stands lower. From 2 on it counts for which
 * version of a message is the newest. */
export function standing(r: InboundRecord): number {
  if (r.vouched) return 1;
  if (r.from_backup) return 2;
  return r.verified ? 3 : 0;
}

/** Where a copy of a room key goes that arrives, by mail or from the key backup, beside the ones held
 * (all of one sender, room and session); {} when it adds nothing. The one that stands higher is the
 * primary, at an equal index too: a lower one would read later messages as less than they are, let an
 * unvouched device speak for the sender, or keep the key out of the backup. What only the lower one
 * reaches, it reads as the cover, for older messages only. There is one cover: another takes its
 * place only if it reaches as far back and stands no lower. */
export function placeKey(known: InboundRecord | undefined, cover: InboundRecord | undefined, r: InboundRecord): { primary?: InboundRecord; cover?: InboundRecord } {
  if (!known) return { primary: r };
  const [had, has] = [standing(known), standing(r)];
  const earlier = r.first_index < known.first_index;
  const asCover = (c: InboundRecord): { cover?: InboundRecord } => {
    if (!cover) return { cover: c };
    const better = c.first_index < cover.first_index || standing(c) > standing(cover);
    return better && c.first_index <= cover.first_index && standing(c) >= standing(cover) ? { cover: c } : {};
  };
  if (has > had) return { primary: r, ...(known.first_index < r.first_index ? asCover(known) : {}) };
  if (!earlier) return {};
  return has < had ? asCover(r) : { primary: r };
}

// Room sessions and their replay log are keyed by the sender's verified curve25519 key as well
// as the session ID: a member who re-shares someone else's session as their own gets a separate
// entry, and can neither displace the real sender's key nor claim its message indexes.
export const inboundKey = (senderKey: string, sessionId: string) => `in:${senderKey}:${sessionId}`;
export const seenKey = (senderKey: string, sessionId: string, index: number) => `seen:${senderKey}:${sessionId}:${index}`;
/** Its message index was already another message's (spec §4). */
export const REPLAY = 'This message is a replay of another message.';
/** A version older than one this device has shown (spec §4). */
export const OLDER = 'This is an older version of this message.';
/** The newest version of an edited message this device has shown (spec §4): per room and sender,
 * so an edit someone else sealed for the same message ID counts for nothing here. */
export const revisionKey = (m: { room_id: string; sender_id: string; id: string }) => `rev:${m.room_id}:${m.sender_id}:${m.id}`;
/** revision, and the SHA-256 (hex) of that version's Megolm ciphertext: two versions with one
 * revision are ordered by it, the same way on every client. */
export interface RevisionRecord { n: number; h: string }
/** A version's place among a message's: its number, and the SHA-256 (hex) of its ciphertext ("" for number 0). */
export async function versionOf(n: number, ciphertext: string): Promise<RevisionRecord> {
  if (n === 0) return { n, h: '' };
  const bytes = Uint8Array.from(atob(ciphertext), (c) => c.charCodeAt(0));
  return { n, h: [...new Uint8Array(await crypto.subtle.digest('SHA-256', bytes))].map((b) => b.toString(16).padStart(2, '0')).join('') };
}
/**
 * Whether version v of a message may be shown after kept, and what is kept then. v.n is 0 for the
 * original and for an edit without a number. One this device could not prove (proven false) may
 * be shown, but never counts as the newest seen. agent-skill/tests/edit_versions.json fixes it.
 */
export function versionAfter(kept: RevisionRecord | undefined, v: RevisionRecord, proven: boolean): { show: boolean; kept: RevisionRecord | undefined } {
  if (kept && (v.n < kept.n || (v.n === kept.n && v.h < kept.h))) return { show: false, kept };
  if (v.n === 0 || !proven || (kept?.n === v.n && kept.h === v.h)) return { show: true, kept };
  return { show: true, kept: { n: v.n, h: v.h } };
}
/** A copy of a session that reaches earlier than the primary one but stands lower (placeKey): used
 * only for messages before that one's first index, and never as authenticated. */
export const backupCoverKey = (senderKey: string, sessionId: string) => `inb:${senderKey}:${sessionId}`;
/** A room session waiting to be sealed to the key backup; the value is its inbound key. */
export const backupQueueKey = (inbound: string) => `bq:${inbound}`;
/** A queued room session the backup refused for its caps: retried less often, shown as full. */
export const backupRefusedKey = (inbound: string) => `bqf:${inbound}`;

/** A failure worth retrying later (the network, the server), as opposed to bad data. */
export class Transient extends Error {
  /** When the server said to ask again, if it did. */
  retryAfterMs?: number;
}

/** The identity this device holds is no longer the one the server publishes (a reset or
 * restore elsewhere): a verdict, not unavailability; the device must be verified again. */
export class IdentityMoved extends Error {}

/** Another of the user's devices took this one off the signed device list: it acts for the identity
 * again only once its user verified it. */
export class TakenOff extends IdentityMoved {
  constructor() {
    super('Another of your devices took this one off your list of verified devices. Verify it again.');
  }
}

/** Local storage (IndexedDB) failed or aborted the request: availability, not bad data. */
export class StorageUnavailable extends Transient {}

/** Waits ms, or until signal aborts (then rejects with its reason); leaves no listener behind. */
export function sleep(ms: number, signal?: AbortSignal): Promise<void> {
  return new Promise((resolve, reject) => {
    if (signal?.aborted) return reject(signal.reason);
    const stop = () => {
      clearTimeout(timer);
      reject(signal!.reason);
    };
    const timer = setTimeout(() => {
      signal?.removeEventListener('abort', stop);
      resolve();
    }, ms);
    signal?.addEventListener('abort', stop, { once: true });
  });
}

/**
 * Whether e is about availability (the network or server, the post-quantum module, local
 * storage) rather than a verdict on data: such failures keep their work for a retry. An abort
 * (a closed screen, a stopped device) is neither: nothing asked for that work any more.
 */
export function isTransient(e: unknown): boolean {
  return e instanceof Transient || e instanceof PQCUnavailable ||
    (e instanceof DOMException && e.name !== 'AbortError' && e.name !== 'TimeoutError');
}

/** The key server refused a write because the identity, pin set or backup version moved on.
 * retryInMs: when a device list reservation in the way lapses. */
export class Conflict extends Error {
  constructor(message?: string, readonly retryInMs?: number) {
    super(message);
  }
}

export function isObj(v: unknown): v is Record<string, unknown> {
  return typeof v === 'object' && v !== null && !Array.isArray(v);
}

export function isStr(v: unknown, max = 65536): v is string {
  return typeof v === 'string' && v.length > 0 && v.length <= max;
}

export function parseJSON(s: string): unknown {
  try {
    return JSON.parse(s);
  } catch {
    return undefined;
  }
}
