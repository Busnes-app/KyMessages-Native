// One device's end-to-end encryption for rooms (docs/superpowers/specs/2026-11-22-e2ee-design.md
// §3, §4, §9): a vodozemac Account with self-signed keys on the key server, pairwise Olm
// sessions that carry each room's Megolm key, one outbound Megolm session per room, and the
// inbound sessions that read everyone else's messages.
//
// Nothing the server says is trusted: device and one-time-key signatures are checked here, a
// device's keys are pinned once its member's signed identity vouches for them, a room key is accepted only from the
// device whose Olm identity sent it, and a decrypted message must name the room it arrived in
// and may not reuse another message's ratchet index. Room keys go only to devices that the
// member's pinned post-quantum master key signed (E3, identity.ts): an unverified device can
// send, but receives no keys until it is verified, and a changed identity stops keys to that
// member until the viewer accepts it.
//
// State lives in a CryptoStore and is re-read inside a lock for every operation, so several tabs
// of one user can share a device without overwriting each other's ratchets.
import { Account, GroupSession, InboundGroupSession, Session, verifyEd25519 } from './index';
import { appended, BOT_COUNT_MAX, COUNT_STEP_MAX, FORMER, Identity, Rollback, signableCount, validBotList, type BotDeviceList, type SignedDevice, type TrustedMaster, type IdentityChange, type IdentityServer, type IdentityStatus, type KeyringWrapSecrets, type MasterKeyRecord, type PairingJoin, type PairingOffer } from './identity';
import { names } from '../brand';
import { pqc, type BotDevice, type CallKeyRef, type Hybrid, type RoomKeyRef } from '../pqc/index';
import { backupCoverKey, backupQueueKey, IdentityMoved, inboundKey, isObj, isStr, isTransient, OLDER, parseJSON, placeKey, REPLAY, revisionKey, seenKey, standing, Transient, versionAfter, worthBackup, versionOf, type InboundRecord, type RevisionRecord } from './records';
import type { CryptoStore } from './store';
import { UnsentMessages, type UnsentMessage } from './unsent';

export { Conflict } from './records';

export const ROOM_KEY_TYPE = 'kymessages.room_key.v1';
/**
 * A participant's call key over Olm (§7); never mailed, never a room key. Sealed to the recipient
 * device's X-Wing key inside Olm (KM-1), and nothing else is sent or taken. v3 names the frame
 * format too (LiveKit's, E6 PR 2): a v2 key is for PR 1's format, which this client cannot read.
 */
export const CALL_KEY_TYPE = 'kymessages.call_key.v3';
export const OLD_CALL_CLIENT = 'Someone in this call has an older version of the app, so you cannot hear or see each other. They need to update or reload it.';
const CALL_KEY = /^[A-Za-z0-9+/]{42}[AEIMQUYcgkosw048]$/;
/** The Olm payload for a device with an X-Wing key (E7): the session key sealed to that key. */
export const ROOM_KEY_TYPE_V2 = 'kymessages.room_key.v2';
export const ROTATE_AFTER_MESSAGES = 100;
export const ROTATE_AFTER_MS = 7 * 24 * 60 * 60 * 1000;
const BATCH = 100;
const MAILBOX_PAGE = 100;
/** How long a message waits for its new key to be in the key backup before it shows, or is sent. */
export const KEY_SAVE_MS = 2000;
const DEVICE_ID = /^[A-Za-z0-9_-]{8,64}$/;

export const deviceSigned = (userId: string, deviceId: string, curve: string, ed: string) =>
  `kymessages.device.v1\n${userId}\n${deviceId}\n${curve}\n${ed}`;
export const oneTimeKeySigned = (userId: string, deviceId: string, keyId: string, key: string) =>
  `kymessages.otk.v1\n${userId}\n${deviceId}\n${keyId}\n${key}`;

// --- The key server, as the engine needs it (chat/e2ee.ts implements it over HTTP) ---

export interface SignedKey {
  key_id: string;
  key: string;
  signature: string;
}

export interface UploadRequest {
  device_id: string;
  device_keys?: { curve25519: string; ed25519: string; signature: string };
  one_time_keys: SignedKey[];
  fallback_key?: SignedKey;
}

export interface DeviceKeys {
  device_id: string;
  curve25519: string;
  ed25519: string;
  signature: string;
  /** The user's master key's cross-signature; absent until the device is verified. */
  master_signature?: Hybrid;
  /** The device's X-Wing key, which master_signature then covers (kymessages.device.v3, E7). */
  xwing_key?: string;
}

/** A key query: the org the keys belong to, each user's devices and master key, and each bot's
 * owner-signed device list (with the owner's master key in master_keys). */
export interface QueryResult {
  tenant_id: string;
  devices: Record<string, DeviceKeys[]>;
  master_keys: Record<string, MasterKeyRecord>;
  bot_devices?: Record<string, BotDeviceList>;
  /** Epoch floor of an owner's bot whose vouched list was invalidated on hosted token renewal. */
  bot_epochs?: Record<string, number>;
}

/**
 * The code a bot shows for one of its devices (agent-skill/kymessages/scripts/kybot.py prints the
 * same): 80 bits of SHA-256 over Fields(label, bot, device, curve25519, ed25519), in five groups
 * of four hex digits. Its owner vouches for a device only once the codes match, so a device the
 * server made up is never signed.
 */
export function botDeviceCode(d: { user_id?: string; device_id: string; curve25519: string; ed25519: string; xwing_key?: string }, botId = d.user_id ?? ''): string {
  // v2 covers the device's X-Wing key too (E7), so the server cannot swap it in before the owner signs.
  const h = d.xwing_key
    ? pqc.hash('kymessages.bot-device-code.v2', botId, d.device_id, d.curve25519, d.ed25519, d.xwing_key)
    : pqc.hash('kymessages.bot-device-code.v1', botId, d.device_id, d.curve25519, d.ed25519);
  return h.slice(0, 20).match(/.{4}/g)!.join('-');
}

/** Native bot accounts have bot_ user IDs (internal/api agent_handlers.go). */
export const isBotUser = (userId: string) => userId.startsWith('bot_');

export interface ClaimedKey extends SignedKey {
  user_id: string;
  device_id: string;
  fallback: boolean;
}

export interface ToDeviceMessage {
  user_id: string;
  device_id: string;
  type: string;
  content: string;
}

export interface Mail {
  id: number;
  sender_user_id: string;
  sender_device_id: string;
  /** The sender device's self-signed keys when it sent the mail (it may be signed out since). */
  sender_keys: DeviceKeys;
  type: string;
  content: string;
}

export interface KeyServer extends IdentityServer {
  /** The same server, whose requests also end with signal. */
  within(signal: AbortSignal): KeyServer;
  /** POST /api/v1/keys/upload; answers the stored one-time key count and whether a fallback key is live. */
  upload(req: UploadRequest): Promise<{ count: number; fallback: boolean }>;
  query(userIds: string[], signal?: AbortSignal): Promise<QueryResult>;
  claim(devices: { user_id: string; device_id: string }[]): Promise<ClaimedKey[]>;
  sendToDevice(deviceId: string, messages: ToDeviceMessage[]): Promise<void>;
  mailbox(deviceId: string): Promise<Mail[]>;
  ack(deviceId: string, ids: number[]): Promise<void>;
  /** The user IDs of a room's current members. */
  roomMembers(roomId: string): Promise<string[]>;
  /** PUT /api/v1/keys/bots/{id}/devices: the owner's signed list of their bot's devices (E4). */
  putBotDevices(botId: string, body: { version: number; expected_epoch: number; epoch: number; devices: BotDevice[]; signature: string }): Promise<void>;
}

// --- Messages ---

export type RoomMessageType = 'text' | 'reply' | 'attachment' | 'edit';

/** The plaintext inside an e2ee_room_v1 envelope. */
export interface RoomInner {
  room_id: string;
  type: RoomMessageType;
  body: string;
  reply_to_id?: string;
  /** For an edit: the message it replaces, so the edit cannot be moved onto another one. */
  message_id?: string;
  /** Encrypted attachment descriptors, checked by crypto/attachments.ts openFiles. */
  files?: unknown[];
  /** The sender's own ID for a message (its idempotency key), named again by its edits. */
  ref?: string;
  /** For an edit: what the edited message's files are, checked by crypto/attachments.ts. */
  original?: unknown;
  /** For an edit: its version, one past the newest this device has seen; the original is 0. */
  revision?: number;
}

export interface RoomEnvelope {
  alg: 'megolm.v1';
  sender_key: string;
  device_id: string;
  session_id: string;
  ciphertext: string;
}

/** A stored message as the server relays it. */
export interface SealedMessage {
  id: string;
  room_id: string;
  sender_id: string;
  body: string;
}

export type Opened =
  /** authenticated: the session came over Olm from a device its member's master key vouches
   * for; false for one from an unverified device or restored from the key backup.
   * proven: whether it counts as the newest version shown (from such a device, or from the
   * backup unless it was put there as only vouched: InboundRecord.vouched). */
  /** version: which one of an edited message this is; its hash is "" for number 0.
   * outside: the stored key that opened it, if that is kept out of the key backup because its
   * sender was not in the room as it arrived (InboundRecord.outside). */
  | { state: 'decrypted'; inner: RoomInner; authenticated: boolean; restored: boolean; proven: boolean; version: RevisionRecord; outside?: string }
  | { state: 'waiting'; sessionId: string }
  | { state: 'failed'; reason: string };

// --- Stored records ---

interface DeviceRecord {
  device_id: string;
  registered: boolean;
}

interface OlmRecord {
  pickle: string;
  used: number;
}

/** `pin:` a device's keys. Kept for good once its user's identity signed them (signed); a record
 * without the mark, from an earlier version, decides nothing and is replaced by a signed one. */
interface PinRecord {
  curve25519: string;
  ed25519: string;
  signed?: true;
}

/** `pqk:` the X-Wing key a device was once seen vouched for with: it gets no room key without it. */
interface PQRecord {
  xwing: string;
}

/** This device's X-Wing key pair; the seed AES-GCM-wrapped under a key derived from the pickle key. */
interface XWingRecord {
  public: string;
  iv: Uint8Array;
  ct: ArrayBuffer;
}

interface OutboundRecord {
  pickle: string;
  created_at: number;
  /** "user\ndevice" -> the curve25519 key the room key was sent to. */
  shared: Record<string, string>;
}

/** A member's device whose self-signature checked out and whose keys match the pin. */
export interface Target {
  user_id: string;
  device_id: string;
  curve25519: string;
  ed25519: string;
  /** Its X-Wing key, vouched for by its master key: its room keys are sealed to it (E7). */
  xwing?: string;
}

/** The Olm plaintext that carries a room key. */
interface RoomKeyPayload {
  type: typeof ROOM_KEY_TYPE;
  sender_user_id: string;
  sender_device_id: string;
  sender_ed25519: string;
  recipient_user_id: string;
  recipient_device_id: string;
  recipient_ed25519: string;
  content: { room_id: string; session_id: string; session_key: string; device_id: string };
}

/**
 * A call key (rtc/callE2EE.ts): the sender's 32 random bytes, unpadded base64. `gone` names
 * peers that hold no copy of it (the sender's most recent 64 departures, or the non-members a
 * receiver asked about), so receivers know it is not a key those peers hold.
 */
export interface CallKey { room_id: string; call_id: string; generation: number; key: string; gone: string[] }

/** The Olm plaintext that carries a call key: the key itself only sealed to X-Wing (`sealed_key`). */
interface CallKeyPayload {
  type: typeof CALL_KEY_TYPE;
  sender_user_id: string;
  sender_device_id: string;
  sender_ed25519: string;
  recipient_user_id: string;
  recipient_device_id: string;
  recipient_ed25519: string;
  content: Omit<CallKey, 'key'> & { sealed_key: string };
}

/** The same for a device with an X-Wing key: only the sealed session key travels (E7). */
interface RoomKeyPayloadV2 extends Omit<RoomKeyPayload, 'type' | 'content'> {
  type: typeof ROOM_KEY_TYPE_V2;
  content: { room_id: string; session_id: string; sealed_session_key: string; device_id: string };
}

const devKey = (t: { user_id: string; device_id: string }) => `${t.user_id}\n${t.device_id}`;
// What a room key was shared to: the curve25519 key, marked when it went sealed to an X-Wing
// key, so a device that gains one gets a new session rather than more under the old share.
const sharedTag = (t: Target) => (t.xwing ? `${t.curve25519}+pq` : t.curve25519);

async function xwingWrapKey(pickleKey: Uint8Array): Promise<CryptoKey> {
  const base = await crypto.subtle.importKey('raw', pickleKey as BufferSource, 'HKDF', false, ['deriveKey']);
  return crypto.subtle.deriveKey(
    { name: 'HKDF', hash: 'SHA-256', salt: new Uint8Array(0), info: new TextEncoder().encode('kymessages.local.v1/device-xwing') },
    base, { name: 'AES-GCM', length: 256 }, false, ['encrypt', 'decrypt'],
  );
}

function randomDeviceId(): string {
  const b = crypto.getRandomValues(new Uint8Array(16));
  return btoa(String.fromCharCode(...b)).replace(/\+/g, '-').replace(/\//g, '_').replace(/=+$/, '');
}

export function parseEnvelope(body: string): RoomEnvelope | undefined {
  const e = parseJSON(body);
  if (!isObj(e) || e.alg !== 'megolm.v1') return undefined;
  if (!isStr(e.sender_key, 64) || !isStr(e.device_id, 64) || !isStr(e.session_id, 128) || !isStr(e.ciphertext)) return undefined;
  return e as unknown as RoomEnvelope;
}

const INNER_TYPES: readonly RoomMessageType[] = ['text', 'reply', 'attachment', 'edit'];

function parseInner(s: string): RoomInner | undefined {
  const i = parseJSON(s);
  if (!isObj(i) || !isStr(i.room_id, 128) || typeof i.body !== 'string') return undefined;
  if (!INNER_TYPES.includes(i.type as RoomMessageType)) return undefined;
  if (i.reply_to_id !== undefined && !isStr(i.reply_to_id, 128)) return undefined;
  if (i.message_id !== undefined && !isStr(i.message_id, 128)) return undefined;
  if (i.files !== undefined && !Array.isArray(i.files)) return undefined;
  if (i.ref !== undefined && !isStr(i.ref, 128)) return undefined;
  if (i.revision !== undefined && (i.type !== 'edit' || !Number.isSafeInteger(i.revision) || (i.revision as number) < 1)) return undefined;
  return {
    room_id: i.room_id,
    type: i.type as RoomMessageType,
    body: i.body,
    ...(i.reply_to_id ? { reply_to_id: i.reply_to_id as string } : {}),
    ...(i.message_id ? { message_id: i.message_id as string } : {}),
    ...(i.files ? { files: i.files as unknown[] } : {}),
    ...(i.ref ? { ref: i.ref as string } : {}),
    ...(i.original !== undefined ? { original: i.original } : {}),
    ...(i.revision !== undefined ? { revision: i.revision as number } : {}),
  };
}

// Serializes crypto work per user: Web Locks across tabs, a promise chain where there are none.
const chains = new Map<string, Promise<unknown>>();
// signal gives up waiting for the lock (and, passed on by fn, its work): an aborted wait never
// runs fn, so the lock is never taken for a caller that left.
function withLock<T>(name: string, fn: () => Promise<T>, signal?: AbortSignal): Promise<T> {
  if (typeof navigator !== 'undefined' && navigator.locks?.request) {
    return (signal ? navigator.locks.request(name, { signal }, fn) : navigator.locks.request(name, fn)) as Promise<T>;
  }
  // As Web Locks: the signal ends only the wait for the lock; once fn runs, its result stands.
  let started = false;
  const turn = () => {
    signal?.throwIfAborted();
    started = true;
    return fn();
  };
  const run = (chains.get(name) ?? Promise.resolve()).then(turn, turn);
  chains.set(name, run.catch(() => undefined));
  if (!signal) return run;
  return new Promise<T>((resolve, reject) => {
    const stop = () => { if (!started) reject(signal.reason); };
    if (signal.aborted) return stop();
    signal.addEventListener('abort', stop, { once: true });
    run.then(resolve, reject).finally(() => signal.removeEventListener('abort', stop));
  });
}

/** An encrypted send from a device that is not verified (or an account with no identity yet). */
export class NotVerified extends Error {
  constructor(message = 'Set up encryption or verify this device to send encrypted messages.') {
    super(message);
  }
}

/** A key query that showed one member with two master keys: nothing of theirs is trusted. */
export class IdentityConflict extends Error {
  constructor(userId: string) { super(`The server showed two encryption identities for ${userId} at once, so neither is trusted. Nothing was sent.`); }
}

/** People's accepted identities, by user ID (verifiedDevices). */
type AcceptedIdentity = { master: TrustedMaster; listed: ReadonlySet<string>; tenantId: string };
type Identities = Map<string, AcceptedIdentity>;

/** `held:` user, device, curve25519 key and heldHash: that device's keys with its owner's signature, as
 * they came with the mail, kept while a change of their identity is open. Mail is gone once read, and
 * the signature is what shows after the acceptance whose device it was (recheckHeld). A device signed
 * again by another identity has an entry for each, and a room key names its own (InboundRecord.held). */
const HELD = 'held:';
const heldId = (user: string, device: string, curve25519: string, hash: string) => `${devKey({ user_id: user, device_id: device })}\n${curve25519}\n${hash}`;
/** SHA-256 (hex) of a device's signed keys. */
async function heldHash(d: SignedDevice): Promise<string> {
  const bytes = new TextEncoder().encode(JSON.stringify([d.device_id, d.curve25519, d.ed25519, d.xwing_key ?? null, d.master_signature]));
  return [...new Uint8Array(await crypto.subtle.digest('SHA-256', bytes))].map((b) => b.toString(16).padStart(2, '0')).join('');
}

export class DeviceChanged extends Error {
  constructor() { super('This browser device was replaced'); }
}

/** A message from before the session this device holds starts: a key backup page (restored
 * later) or a re-shared session may still cover it, so it is worth opening again. */
export const EARLY = 'This message was sent before this device could read the room.';

/**
 * Opens a stored e2ee_room_v1 message. The session must have come from the device that sent
 * it, for the room it is in; the plaintext must name that room; and its ratchet index may
 * belong to no other message. `expect` refuses an inner this message cannot be (its reason),
 * checked before the index is claimed for this message, so a substitute never takes it; it is
 * given only for the first envelope an edited message keeps, which is not a version to show.
 * A version older than one shown before is refused (OLDER). `whole` checks the rest of what the
 * message holds, for its caller: one it refuses is damaged, and never counts as shown.
 */
export async function openStored(store: Pick<CryptoStore, 'get' | 'putIfAbsent' | 'transact'>, key: Uint8Array, m: SealedMessage, expect?: (inner: RoomInner) => string | undefined, whole?: (inner: RoomInner) => Promise<boolean>): Promise<Opened> {
  const env = parseEnvelope(m.body);
  if (!env) return { state: 'failed', reason: 'This message is damaged.' };
  const rec = await store.get<InboundRecord>(inboundKey(env.sender_key, env.session_id));
  if (!rec) return { state: 'waiting', sessionId: env.session_id };
  if (rec.sender_key !== env.sender_key || rec.sender_device !== env.device_id || rec.sender_user !== m.sender_id) {
    return { state: 'failed', reason: 'This message did not come from the device it names.' };
  }
  if (rec.room_id !== m.room_id) return { state: 'failed', reason: 'This message was encrypted for another room.' };
  // An earlier-reaching copy from the key backup, bound to the same sender and room, reads only
  // what the verified copy cannot, and never as authenticated.
  const cover = await store.get<InboundRecord>(backupCoverKey(env.sender_key, env.session_id));
  const usable = cover && cover.room_id === rec.room_id && cover.sender_user === rec.sender_user && cover.sender_device === rec.sender_device ? cover : undefined;
  let opened = openWith(key, rec, env.ciphertext);
  let via = rec;
  if (!opened && usable) {
    opened = openWith(key, usable, env.ciphertext);
    via = usable;
  }
  if (!opened) return { state: 'failed', reason: EARLY };
  const { plaintext, index } = opened;
  const inner = parseInner(plaintext);
  if (!inner) return { state: 'failed', reason: 'This message is damaged.' };
  if (inner.room_id !== m.room_id) return { state: 'failed', reason: 'This message was encrypted for another room.' };
  if (inner.type === 'edit' && inner.message_id !== m.id) return { state: 'failed', reason: 'This edit belongs to another message.' };
  const refused = expect?.(inner);
  if (refused) return { state: 'failed', reason: refused };
  const seen = seenKey(env.sender_key, env.session_id, index);
  const version = await versionOf(inner.revision ?? 0, env.ciphertext);
  const proven = standing(via) >= 2;
  if (expect) {
    if ((await store.putIfAbsent(seen, m.id)) !== m.id) return { state: 'failed', reason: REPLAY };
  } else {
    // Only a version that is shown takes the index and counts, both in one step: a refused or
    // damaged one leaves the index to the message it belongs to. So look first, then decide again.
    const refusal = (owner: unknown, kept: unknown) => (owner !== undefined && owner !== m.id ? REPLAY
      : versionAfter(kept as RevisionRecord | undefined, version, proven).show ? undefined : OLDER);
    const early = refusal(await store.get(seen), await store.get(revisionKey(m)));
    if (early) return { state: 'failed', reason: early };
    if (whole && !(await whole(inner))) return { state: 'failed', reason: 'This message is damaged.' };
    let late: string | undefined;
    await store.transact([seen, revisionKey(m)], ([owner, current]) => {
      late = refusal(owner, current);
      if (late) return [];
      const { kept } = versionAfter(current as RevisionRecord | undefined, version, proven);
      return [[seen, m.id], ...(kept && kept !== current ? [[revisionKey(m), kept] as [string, unknown]] : [])];
    });
    if (late) return { state: 'failed', reason: late };
  }
  return { state: 'decrypted', inner, authenticated: via.verified === true && !via.from_backup, restored: via.from_backup === true, proven, version,
    ...(via.outside ? { outside: (via === rec ? inboundKey : backupCoverKey)(env.sender_key, env.session_id) } : {}) };
}

/** Whether a version of the message was shown that an unencrypted copy cannot replace. */
export async function wasEdited(store: Pick<CryptoStore, 'get'>, m: Omit<SealedMessage, 'body'>): Promise<boolean> {
  return (await store.get(revisionKey(m))) !== undefined;
}

function openWith(key: Uint8Array, rec: InboundRecord, ciphertext: string): { plaintext: string; index: number } | undefined {
  const session = InboundGroupSession.fromPickle(rec.pickle, key);
  try {
    const d = session.decrypt(ciphertext);
    try {
      return { plaintext: d.plaintext, index: d.messageIndex };
    } finally {
      d.free();
    }
  } catch {
    return undefined;
  } finally {
    session.free();
  }
}

/** No device of anyone else in the room has the room key, so nobody else could ever read the message. */
export class NoRecipient extends Error {
  /** why: nobody else has finished setting encryption up (`new`), the changed identity of a member
   * waits to be accepted (`changed`), or some have and none can get the key now (`later`).
   * userId: the member it is about, where it is about one. */
  constructor(readonly why: 'new' | 'changed' | 'later', readonly userId = '') {
    super({
      new: `Nobody else here has finished setting up ${names.chat} yet. Your message stays here. Send it again when someone has.`,
      changed: 'An encryption identity here changed. Accept the new identity at the top of this conversation, then send this again.',
      later: 'Nobody else here has a device that can receive encrypted messages right now. Try again later.',
    }[why]);
  }
}

/** A lookup's view of its own device (trusted), and which users can be reached at all (known). */
interface OwnView { trusted: boolean; known?: Set<string> }

export class CryptoEngine {
  private readonly listeners = new Set<(sessionIds: string[]) => void>();
  private readonly transient = new Set<() => void>();
  // A failure reported before anyone listened (the status check open starts): handed to the
  // first listener, so it is still retried.
  private missedTransient = false;
  private readonly backupState = new Set<(full: boolean) => void>();
  private readonly uploadRefused = new Set<(refused: boolean) => void>();
  private readonly adopted = new Set<() => void>();
  /** Sessions whose new key is on its way to the key backup, each with its upload (keySaved). */
  private readonly saving = new Map<string, Promise<void>>();
  /** Ends every wait for `saving`; shared until an upload ends. */
  private saveLimit: Promise<void> | undefined;
  /** Colleagues whose held keys were checked since the page opened (recheckHeld). */
  private readonly rechecked = new Set<string>();
  private readonly verdicts = new Set<(e: Rollback | NotVerified) => void>();
  private readonly identity: Identity;
  /** Messages whose send is not confirmed yet, kept in this device's store. */
  readonly unsent: UnsentMessages;

  private constructor(
    readonly userId: string,
    readonly deviceId: string,
    readonly curve25519: string,
    readonly ed25519: string,
    /** This device's X-Wing public key (E7). */
    readonly xwing: string,
    private readonly server: KeyServer,
    private readonly store: CryptoStore,
    private readonly key: Uint8Array,
  ) {
    this.unsent = new UnsentMessages(store, key, userId);
    this.identity = new Identity({
      userId, deviceId, curve25519, ed25519, xwing, server, store, pickleKey: key, locked: (fn, signal) => this.locked(fn, signal),
      onRestored: (ids) => { for (const fn of this.listeners) fn(ids); },
      onTransient: () => this.reportTransient(),
      onBackupState: (full) => { for (const fn of this.backupState) fn(full); },
      onUploadRefused: (refused) => { for (const fn of this.uploadRefused) fn(refused); },
      onAdopted: () => { for (const fn of this.adopted) fn(); },
    });
  }

  /** Restores this browser's device for userId, or creates one, and publishes its keys. */
  static async open(userId: string, server: KeyServer, store: CryptoStore, onIdentity?: (deviceId: string) => void, retired = false): Promise<CryptoEngine> {
    const key = await store.pickleKey();
    const ids = await withLock(lockName(userId), async () => {
      let device = await store.get<DeviceRecord>('device');
      let pickle = await store.get<string>('account');
      if (!device || !pickle) {
        const fresh = new Account();
        try {
          device = { device_id: randomDeviceId(), registered: false };
          pickle = fresh.pickle(key);
          await store.write([['device', device], ['account', pickle]]);
        } finally {
          fresh.free();
        }
      }
      // Every device has an X-Wing key (E7); one made before E7 gets it now.
      let xw = await store.get<XWingRecord>('xwing');
      if (!xw) {
        const k = pqc.xwingGenerate();
        const iv = crypto.getRandomValues(new Uint8Array(12));
        xw = { public: k.public, iv, ct: await crypto.subtle.encrypt({ name: 'AES-GCM', iv }, await xwingWrapKey(key), new TextEncoder().encode(k.seed)) };
        await store.write([['xwing', xw]]);
      }
      const account = Account.fromPickle(pickle, key);
      try {
        return { deviceId: device.device_id, curve: account.curve25519, ed: account.ed25519, xwing: xw.public };
      } finally {
        account.free();
      }
    });
    const engine = new CryptoEngine(userId, ids.deviceId, ids.curve, ids.ed, ids.xwing, server, store, key);
    onIdentity?.(engine.deviceId);
    if (retired) return engine; // opened only to read its mailbox: it publishes nothing
    await engine.publishKeys();
    // A device that holds the identity (one replaced by resetDevice too) makes sure it is signed.
    void engine.identity.status().catch(() => undefined);
    return engine;
  }

  /** Replace only this identity, under the same lock as crypto work; a concurrent replacement wins. */
  static resetDevice(userId: string, deviceId: string, store: CryptoStore): Promise<void> {
    return withLock(lockName(userId), async () => {
      if ((await store.get<DeviceRecord>('device'))?.device_id !== deviceId) return;
      const owned = [...(await store.list('olm:')), ...(await store.list('out:'))].map(([k]) => k);
      await store.write([[FORMER, appended(await store.get<string[]>(FORMER), [deviceId])]], ['device', 'account', 'fallback', 'xwing', ...owned]);
    });
  }

  /** Fast cache check; locked operations repeat it so a reset cannot race the work. */
  async assertCurrent(): Promise<void> {
    if ((await this.store.get<DeviceRecord>('device'))?.device_id !== this.deviceId) throw new DeviceChanged();
  }

  close(): void {
    this.identity.close();
    this.store.close();
  }

  /** Calls fn when background work (key backup, restore) failed for availability and waits for
   * a retry (identityStatus runs it again); returns an unsubscribe. */
  onTransient(fn: () => void): () => void {
    this.transient.add(fn);
    if (this.missedTransient) {
      this.missedTransient = false;
      fn();
    }
    return () => this.transient.delete(fn);
  }

  private reportTransient(): void {
    if (this.transient.size === 0) this.missedTransient = true;
    for (const fn of this.transient) fn();
  }

  /** Calls fn when whether the key backup refused sessions (it is full) changes. */
  onBackupState(fn: (full: boolean) => void): () => void {
    this.backupState.add(fn);
    return () => this.backupState.delete(fn);
  }

  /** Calls fn after each upload of waiting keys to the backup: whether it was refused for a reason that
   * is not retried by itself (the keys stay queued). */
  onUploadRefused(fn: (refused: boolean) => void): () => void {
    this.uploadRefused.add(fn);
    return () => this.uploadRefused.delete(fn);
  }

  /** Calls fn once this device durably took on the identity (before any backup paging). */
  onAdopted(fn: () => void): () => void {
    this.adopted.add(fn);
    return () => this.adopted.delete(fn);
  }

  /** Calls fn when a live operation (mailbox read, room check, send, retry) hits Rollback or NotVerified. */
  onVerdict(fn: (e: Rollback | NotVerified) => void): () => void {
    this.verdicts.add(fn);
    return () => this.verdicts.delete(fn);
  }

  private reportVerdict(e: unknown): void {
    if (e instanceof Rollback || e instanceof NotVerified) {
      for (const fn of this.verdicts) fn(e);
    }
  }

  /**
   * The work a retry resumes, awaited to the end: the mailbox, then the key backup restore in
   * progress and the backup queue (refused entries too). Throws what stopped it.
   */
  async resumeWork(): Promise<void> {
    await this.receive();
    try {
      await this.identity.drain();
    } catch (e) {
      this.reportVerdict(e);
      throw e;
    }
  }

  /**
   * Before this device and its store go: reads the mailbox, then sends every key that still waits to
   * the key backup, also when the mailbox could not be read. Throws what stopped either.
   */
  async finishBackup(): Promise<void> {
    const [read] = await Promise.allSettled([this.receive()]);
    await this.locked(() => this.identity.finishBackup());
    if (read.status === 'rejected') throw read.reason;
  }

  /** Calls fn with the IDs of room sessions whose keys just arrived; returns an unsubscribe. */
  onKeys(fn: (sessionIds: string[]) => void): () => void {
    this.listeners.add(fn);
    return () => this.listeners.delete(fn);
  }

  private locked<T>(fn: () => Promise<T>, signal?: AbortSignal): Promise<T> {
    return withLock(lockName(this.userId), async () => {
      await this.assertCurrent();
      return fn();
    }, signal);
  }

  private async loadAccount(): Promise<Account> {
    const pickle = await this.store.get<string>('account');
    if (!pickle) throw new Error('This device has no encryption account');
    return Account.fromPickle(pickle, this.key);
  }

  // --- Publishing this device's keys ---

  /**
   * Registers the device's self-signed identity on first use and keeps the server stocked with
   * signed one-time keys (topped up to the account's maximum, 50) and a fallback key. Returns the
   * stored one-time key count.
   */
  publishKeys(): Promise<number> {
    return this.locked(async () => {
      const account = await this.loadAccount();
      try {
        const extra: [string, unknown][] = [];
        if (!(await this.store.get<boolean>('fallback'))) {
          account.generateFallbackKey();
          extra.push(['fallback', true]);
        }
        let up = await this.uploadPending(account, extra);
        if (!up.fallback) {
          // The server holds no live fallback key (a restore retired it): publish a new one.
          account.generateFallbackKey();
          up = await this.uploadPending(account, []);
        }
        let count = up.count;
        const max = account.maxOneTimeKeys();
        if (count < max) {
          account.generateOneTimeKeys(max - count);
          count = (await this.uploadPending(account, [])).count;
        }
        return count;
      } finally {
        account.free();
      }
    });
  }

  private async uploadPending(account: Account, extra: [string, unknown][]): Promise<{ count: number; fallback: boolean }> {
    const device = (await this.store.get<DeviceRecord>('device'))!;
    const sign = ([keyId, key]: [string, string]): SignedKey => ({
      key_id: keyId,
      key,
      signature: account.sign(oneTimeKeySigned(this.userId, this.deviceId, keyId, key)),
    });
    const otks = Object.entries(JSON.parse(account.oneTimeKeys()) as Record<string, string>).map(sign);
    const [fallback] = Object.entries(JSON.parse(account.fallbackKey()) as Record<string, string>).map(sign);
    // Keep the new keys before they leave, so a failed upload retries the same keys.
    await this.store.write([['account', account.pickle(this.key)], ...extra]);
    const result = await this.server.upload({
      device_id: this.deviceId,
      ...(device.registered
        ? {}
        : {
            device_keys: {
              curve25519: this.curve25519,
              ed25519: this.ed25519,
              signature: account.sign(deviceSigned(this.userId, this.deviceId, this.curve25519, this.ed25519)),
            },
          }),
      one_time_keys: otks,
      ...(fallback ? { fallback_key: fallback } : {}),
    });
    account.markKeysAsPublished();
    await this.store.write([
      ['account', account.pickle(this.key)],
      ['device', { ...device, registered: true } satisfies DeviceRecord],
    ]);
    return result;
  }

  // --- Devices ---

  /**
   * The devices of userIds this device trusts, without itself: one stage-then-commit trust
   * decision, the same rules as agent-skill's kybot.py `trusted_devices` (spec §8):
   * 1. Every lookup batch is collected before anything is decided.
   * 2. Each user's final identity is the one master key every batch showed. A first-seen user
   *    shown two keys fails the lookup (IdentityConflict); a pinned user shown another key, or
   *    any record that does not verify, is blocked (a change waits for acceptance).
   * 3. Each user's final device list is the newest signed one seen for that identity, checked
   *    after every list seen has raised the mark: an older list counts for nothing, and a fork
   *    or a refused newest list trusts no device.
   * 4. A device is a recipient only when it is on its user's final list, cross-signed by the
   *    final key (a bot: on the owner's final bot list with the same keys), and matches its pin.
   * 5. Nothing is pinned or shared before 1–4; first sights wait for the synced pin set.
   */
  async verifiedDevices(userIds: string[], self?: OwnView, server = this.server, identities?: Identities): Promise<Target[]> {
    // A pin sync that fails: seeds of an identity the server no longer publishes mean this device
    // must verify again; a rolled-back pin set is the verdict the gate shows; anything else is
    // retried.
    function pinSyncFailed(e: unknown): never {
      if (e instanceof IdentityMoved) throw new NotVerified();
      if (e instanceof Rollback) throw e;
      throw e instanceof Transient ? e : new Transient(e instanceof Error ? e.message : 'Could not sync pinned identities');
    }
    // One authenticated pin sync before the whole check; a failure fails the check.
    await this.identity.beforeTrust(server).catch(pinSyncFailed);

    // 1. Collect every batch: each user's devices and bot list from the batch that named them,
    // and every master key record any batch showed (a bot's owner comes with its list).
    const ids = [...new Set(userIds)];
    const devices = new Map<string, DeviceKeys[]>();
    const botLists = new Map<string, unknown>();
    const records = new Map<string, unknown[]>();
    let tenant: string | undefined;
    for (let i = 0; i < ids.length; i += BATCH) {
      const batch = ids.slice(i, i + BATCH);
      let listed: QueryResult;
      try {
        listed = await server.query(batch);
      } catch (e) {
        throw e instanceof Transient ? e : new Transient(e instanceof Error ? e.message : 'Could not list devices');
      }
      if (tenant !== undefined && listed.tenant_id !== tenant) throw new Transient('The key server answered for another organization');
      tenant = listed.tenant_id;
      for (const u of batch) {
        devices.set(u, listed.devices?.[u] ?? []);
        if (isBotUser(u)) botLists.set(u, listed.bot_devices?.[u]);
      }
      if (isObj(listed.master_keys)) for (const [u, rec] of Object.entries(listed.master_keys)) records.set(u, [...(records.get(u) ?? []), rec]);
    }
    if (tenant === undefined) return [];
    const tenantId = tenant;
    // A person is once they have an identity: Chat lists their device before they answered whether
    // they are new, and nobody shares a key with it. A bot has none of its own.
    for (const u of ids) if (records.has(u) || (isBotUser(u) && devices.get(u)!.length > 0)) self?.known?.add(u);

    // 2–3. Resolve each needed identity once, from every record seen. Warnings go into pins;
    // first sights into sights.
    const pins: [string, unknown][] = [];
    const sights = new Map<string, string>();
    const finals = new Map<string, TrustedMaster | undefined>();
    const resolve = async (user: string): Promise<TrustedMaster | undefined> => {
      if (finals.has(user)) return finals.get(user);
      const recs = records.get(user) ?? [];
      let blocked = recs.length === 0;
      // Every record raises the list mark, in the order seen, and must name the same key. Only an
      // identity problem blocks: a refused list (older, forked) still answers the key, with no
      // devices, so the newest list below decides.
      for (const rec of recs) {
        const seen = sights.get(user);
        if (!(await this.identity.trustedMaster(user, rec, tenantId, pins, sights))) blocked = true;
        if (seen !== undefined && sights.get(user) !== seen) throw new IdentityConflict(user);
      }
      // The newest list (the first of equals), checked against the mark all of them raised.
      const final = blocked ? undefined : await this.identity.trustedMaster(user, recs.reduce((a, b) => (listEpoch(b) > listEpoch(a) ? b : a)), tenantId, pins, sights);
      finals.set(user, final);
      return final;
    };

    // 4. Derive recipients from final state only.
    const out: Target[] = [];
    const devicePins: [string, unknown][] = [];
    // What depends on a first-seen member, with the fingerprint it was checked against.
    const proposed: { user: string; fp: string; pins: [string, unknown][]; targets: Target[] }[] = [];
    for (const userId of ids) {
      // A bot has no key of its own: only its owner's final signed list vouches for its devices
      // (E4), so its trust waits on the owner's pin like the owner's own devices do.
      const bot = botLists.get(userId);
      if (isBotUser(userId) && !validBotList(bot)) continue;
      const pinUser = validBotList(bot) ? bot.owner_id : userId;
      const master = await resolve(pinUser);
      if (!master) continue;
      const fp = sights.get(pinUser);
      if (identities && master.listed && !isBotUser(userId)) identities.set(userId, { master, listed: master.listed, tenantId });
      const staged = { user: pinUser, fp: fp ?? '', pins: [] as [string, unknown][], targets: [] as Target[] };
      const vouched = validBotList(bot) && (await this.identity.trustedBot(userId, pinUser, master, tenantId, bot, staged.pins));
      const trusted = (d: DeviceKeys) => {
        if (!vouched) return this.identity.deviceTrusted(master, tenantId, userId, d);
        const v = vouched.get(d.device_id);
        return v !== undefined && v.curve25519 === d.curve25519 && v.ed25519 === d.ed25519;
      };
      for (const d of devices.get(userId) ?? []) {
        if (userId === this.userId && isObj(d) && d.device_id === this.deviceId) {
          // This device itself, with exactly its own keys, checked like any other (self
          // reports it), never a target. Other keys under its ID are not this device.
          if (self && this.isThisDevice(d) &&
            (await this.checkDevice(userId, d)) && this.identity.deviceTrusted(master, tenantId, userId, d)) self.trusted = true;
          continue;
        }
        const checked = await this.checkDevice(userId, d);
        if (!checked || !trusted(d as DeviceKeys)) continue;
        // E7: a key listed with a cross-signature that verified over it, or a bot's on its owner's
        // signed list. A device once seen with a key gets no room key without exactly that key.
        const xwing = vouched ? vouched.get(d.device_id)?.xwing_key : isStr((d as DeviceKeys).xwing_key, 4096) ? (d as DeviceKeys).xwing_key : undefined;
        const pqKey = `pqk:${devKey(checked.target)}`;
        const pq = await this.store.get<PQRecord>(pqKey);
        if (pq && pq.xwing !== xwing) continue;
        if (checked.pin) staged.pins.push(checked.pin);
        if (xwing && !pq) staged.pins.push([pqKey, { xwing } satisfies PQRecord]);
        staged.targets.push(xwing ? { ...checked.target, xwing } : checked.target);
      }
      if (fp !== undefined) proposed.push(staged);
      else {
        devicePins.push(...staged.pins);
        out.push(...staged.targets);
      }
    }

    // 5. Commit. A send this device may not make pins nobody: the warnings it found are kept,
    // the first sights (shared or this device's) wait for a send it may make.
    if (self && !self.trusted) {
      await this.store.write(pins);
      this.identity.afterWrites();
      throw new NotVerified();
    }
    await this.store.write(pins);
    // All first sights in one shared compare-and-swap, before any of them gets a key or any new
    // peer device pin is persisted: if the own identity moved, nothing new is pinned.
    let committed: Set<string>;
    try {
      committed = await this.identity.commitFirstSights(sights, server);
    } catch (e) {
      this.identity.afterWrites();
      pinSyncFailed(e);
    }
    const later: [string, unknown][] = [...devicePins];
    for (const c of proposed) {
      // Released only under exactly the fingerprint committed for its member.
      if (!committed.has(c.user) || sights.get(c.user) !== c.fp) {
        identities?.delete(c.user);
        continue;
      }
      later.push(...c.pins);
      out.push(...c.targets);
    }
    await this.store.write(later);
    this.identity.afterWrites();
    return out;
  }

  /**
   * A device of userId whose self-signature verifies and whose keys match its signed pin, with
   * the pin to store, once its user's identity vouched for it, when it has none; undefined otherwise.
   */
  private async checkDevice(userId: string, d: unknown): Promise<{ target: Target; pin?: [string, unknown] } | undefined> {
    if (!isObj(d) || !isStr(d.device_id, 64) || !DEVICE_ID.test(d.device_id)) return undefined;
    if (!isStr(d.curve25519, 64) || !isStr(d.ed25519, 64) || !isStr(d.signature, 128)) return undefined;
    if (!verifyEd25519(d.ed25519, deviceSigned(userId, d.device_id, d.curve25519, d.ed25519), d.signature)) return undefined;
    const target: Target = { user_id: userId, device_id: d.device_id, curve25519: d.curve25519, ed25519: d.ed25519 };
    const pinKey = `pin:${devKey(target)}`;
    const pin = await this.store.get<PinRecord>(pinKey);
    if (pin?.signed && (pin.curve25519 !== d.curve25519 || pin.ed25519 !== d.ed25519)) return undefined;
    return { target, pin: pin?.signed ? undefined : [pinKey, { curve25519: d.curve25519, ed25519: d.ed25519, signed: true } satisfies PinRecord] };
  }

  /**
   * The room's members and their verified devices, looked up afresh for every send: a cached
   * list would miss a member's new device (which could then never read what is sent meanwhile)
   * and could outlive a removal (whose member would keep getting keys). Two small requests per
   * send buy both.
   */
  private async devicesInRoom(roomId: string, self?: OwnView, server = this.server): Promise<{ members: string[]; devices: Target[] }> {
    const members = [...new Set(await server.roomMembers(roomId))];
    // The user's own entry is always read, so self can be answered from the same query.
    const ids = self && !members.includes(this.userId) ? [...members, this.userId] : members;
    return { members, devices: await this.verifiedDevices(ids, self, server) };
  }

  /**
   * Call when someone leaves or is removed: the room's session is dropped, so the next message
   * starts a new one they never receive. (A send that finds a sharer gone rotates anyway.)
   */
  async memberLeft(roomId: string): Promise<void> {
    await this.locked(() => this.store.write([], [`out:${roomId}`]));
  }

  // --- Calls (§7) ---

  /**
   * Seals this participant's call key over Olm to one device, or answers undefined when that
   * device is not a recipient under the same stage-then-commit trust decision as room keys
   * (`verifiedDevices`: on its user's final signed list, cross-signed by the final key). Refused
   * (NotVerified) unless this device is itself verified by the same query.
   */
  sealCallKey(to: { user_id: string; device_id: string }, ck: CallKey): Promise<string | undefined> {
    return this.locked(async () => {
      try {
        if (!(await this.identity.isVerified())) throw new NotVerified();
        const ids = to.user_id === this.userId ? [to.user_id] : [to.user_id, this.userId];
        const t = (await this.verifiedDevices(ids, { trusted: false })).find((d) => d.user_id === to.user_id && d.device_id === to.device_id);
        // No X-Wing key, no call key: a classical-only copy is what a later break of X25519 reads.
        if (!t?.xwing) return undefined;
        await this.openOlmSessions([t]);
        const found = await this.olmSessionFor(t.curve25519);
        if (!found) return undefined;
        const [k, s] = found;
        try {
          const payload: CallKeyPayload = {
            type: CALL_KEY_TYPE,
            sender_user_id: this.userId, sender_device_id: this.deviceId, sender_ed25519: this.ed25519,
            recipient_user_id: t.user_id, recipient_device_id: t.device_id, recipient_ed25519: t.ed25519,
            content: { room_id: ck.room_id, call_id: ck.call_id, generation: ck.generation, gone: ck.gone,
              sealed_key: pqc.callKeySeal(t.xwing, this.callKeyRef(this.userId, this.deviceId, this.curve25519, t, ck), ck.key) },
          };
          const enc = s.encrypt(JSON.stringify(payload));
          try {
            // The ratchet is saved before the message leaves, so a message key is never reused.
            await this.store.write([[k, { pickle: s.pickle(this.key), used: Date.now() } satisfies OlmRecord]]);
            return JSON.stringify({ algorithm: 'olm.v1', sender_key: this.curve25519, sender_device_id: this.deviceId, type: enc.type, body: enc.ciphertext });
          } finally {
            enc.free();
          }
        } finally {
          s.free();
        }
      } catch (e) {
        this.reportVerdict(e);
        throw e;
      }
    });
  }

  /**
   * Opens a call key sealed by sealCallKey. The sender must be a current device of fromUserId
   * under `verifiedDevices` (no send-time fallback: a call is live), the Olm message must decrypt
   * under that device's key, and the payload must name both ends exactly.
   */
  async openCallKey(fromUserId: string, sealed: string): Promise<CallKey> {
    const r = await this.locked(async () => {
      const c = parseJSON(sealed);
      if (!isObj(c) || c.algorithm !== 'olm.v1' || !isStr(c.sender_key, 64) || !isStr(c.sender_device_id, 64) || (c.type !== 0 && c.type !== 1) || !isStr(c.body, 8192)) {
        throw new Error('Malformed call key');
      }
      const sender = (await this.verifiedDevices([fromUserId])).find((d) => d.user_id === fromUserId && d.device_id === c.sender_device_id && d.curve25519 === c.sender_key);
      if (!sender) throw new Error('Call key from an unverified device');
      const { plaintext, preKey, writes } = await this.olmDecrypt(sender.curve25519, c.type, c.body);
      await this.store.write(writes);
      const p = parseJSON(plaintext);
      if (isObj(p) && p.type === 'kymessages.call_key.v2') throw new Error(OLD_CALL_CLIENT);
      if (
        !isObj(p) || p.type !== CALL_KEY_TYPE ||
        p.sender_user_id !== sender.user_id || p.sender_device_id !== sender.device_id || p.sender_ed25519 !== sender.ed25519 ||
        p.recipient_user_id !== this.userId || p.recipient_device_id !== this.deviceId || p.recipient_ed25519 !== this.ed25519 ||
        !isObj(p.content)
      ) {
        throw new Error('Call key addressed elsewhere');
      }
      const k = p.content;
      if (!isStr(k.room_id, 128) || !isStr(k.call_id, 128) || !Number.isSafeInteger(k.generation) || (k.generation as number) < 0 || !isStr(k.sealed_key, 8192) ||
        !Array.isArray(k.gone) || k.gone.length > 64 || !k.gone.every((g) => isStr(g, 64))) {
        throw new Error('Malformed call key');
      }
      const ck = { room_id: k.room_id, call_id: k.call_id, generation: k.generation as number, gone: k.gone as string[] };
      let key: string;
      try {
        key = pqc.callKeyOpen(await this.xwingSeed(), this.callKeyRef(sender.user_id, sender.device_id, sender.curve25519, { user_id: this.userId, device_id: this.deviceId }, ck), k.sealed_key);
      } catch (e) {
        if (isTransient(e)) throw e;
        throw new Error('Call key does not open');
      }
      if (!isStr(key, 43) || !CALL_KEY.test(key)) throw new Error('Malformed call key');
      return { preKey, key: { ...ck, key } };
    });
    if (r.preKey) await this.publishKeys().catch(() => undefined);
    return r.key;
  }

  // --- Identity (identity.ts) ---

  /** Seals queued room sessions to the key backup, after the current locked operation. A refusal is
   * reported by the upload itself (onUploadRefused). sessionId is the one whose key was just stored. */
  private backupSoon(sessionId: string): void {
    const sent = new Promise<void>((r) => setTimeout(r, 0)).then(() => this.locked(() => this.identity.flushBackup())).catch((e: unknown) => {
      if (isTransient(e)) this.reportTransient();
      else this.reportVerdict(e instanceof IdentityMoved ? new NotVerified() : e);
    }).finally(() => {
      if (this.saving.get(sessionId) === sent) this.saving.delete(sessionId);
      this.saveLimit = undefined; // the backup answers: whoever waits next has the whole time again
    });
    this.saving.set(sessionId, sent);
  }

  /**
   * Resolves once the new key of a session is in the key backup, so that a page closed right after a
   * message was read or sent leaves its key there. An upload that failed holds nothing up: the key
   * stays queued (`bq:`). Nor does a slow one, for more than KEY_SAVE_MS from the first wait on, so
   * the time an operation held the lock before does not count, and many messages together wait no
   * longer than one. Never call it with the lock held.
   */
  private keySaved(sessionId: string): Promise<void> {
    const sent = this.saving.get(sessionId);
    if (!sent) return Promise.resolve();
    this.saveLimit ??= new Promise<void>((r) => setTimeout(r, KEY_SAVE_MS));
    return Promise.race([sent, this.saveLimit]);
  }

  /**
   * Whether the user has an encryption identity and this device is verified by it: verified only
   * when this device passed the check its own sends make of it just now, unchecked when that
   * check could not be finished. A signature the server lost is sent again once.
   */
  async identityStatus(): Promise<IdentityStatus> {
    const st = await this.identity.status();
    if (st.state !== 'verified' && st.state !== 'unchecked') return st;
    const mine = async () => {
      const ok = await this.locked(() => this.thisDeviceListed());
      if (ok) await this.identity.signatureSeen();
      return ok;
    };
    try {
      if (await mine()) return { ...st, state: 'verified' };
      // Just now seen to be taken off the list.
      if (!(await this.identity.isVerified())) return await this.identity.status();
      // Its signature or its place on the list could not be sent yet: that is retried, no verdict.
      if (st.state === 'unchecked') return st;
      return (await this.identity.signAgain()) && (await mine()) ? st : { ...st, state: 'unlisted' };
    } catch (e) {
      if (!isTransient(e)) throw e;
      this.reportTransient();
      return { ...st, state: 'unchecked' };
    }
  }

  /** Whether d, listed under this device's ID, has exactly this device's three keys. */
  private isThisDevice(d: { curve25519?: unknown; ed25519?: unknown; xwing_key?: unknown }): boolean {
    return d.curve25519 === this.curve25519 && d.ed25519 === this.ed25519 && d.xwing_key === this.xwing;
  }

  /** A new identity (the first device, or a reset); upload happens on commit. */
  prepareIdentity(reset = false, keyring?: KeyringWrapSecrets): Promise<{ recoveryKey: string; commit(): Promise<void> }> {
    return this.identity.prepare(reset, keyring);
  }

  /** Puts this browser's newer identity back where the server lost it (IdentityStatus putBack). */
  putBackIdentity(): Promise<void> {
    return this.identity.putBack();
  }

  /** Verifies this device with the keyring's derived secrets (hosted sign-in). */
  restoreKeyring(secrets: KeyringWrapSecrets, confirmed?: string): Promise<number> {
    return this.identity.restoreKeyring(secrets, confirmed);
  }

  /** Whether another of the user's devices took this one off the list, and what verifying it takes. */
  removal(): Promise<{ id: string; newDevice: boolean } | undefined> {
    return this.identity.removal();
  }

  /** Verifies this device with the recovery key; answers the number of sessions restored. */
  restoreIdentity(recoveryKey: string): Promise<number> {
    return this.identity.restore(recoveryKey);
  }

  /**
   * Before an action this device's keys sign or seal: the check its own sends make of it, made
   * now, since a window may stay open long after the device left the signed list. NotVerified
   * when it is not on it; Transient when the check could not be finished. Lock held.
   */
  private async requireListed(signal?: AbortSignal): Promise<void> {
    try {
      if ((await this.identity.isVerified()) && (await this.thisDeviceListed(signal))) return;
      throw new NotVerified('This device is not on your list of verified devices now, so nothing was changed.');
    } catch (e) {
      this.reportVerdict(e);
      if (isTransient(e)) throw new Transient('This device could not be checked just now, so nothing was changed. Try again.');
      throw e;
    }
  }

  /**
   * On a verified device: a QR pairing to verify a new one. This device is checked when it
   * starts, and again before its keys go to the new device.
   */
  async offerVerification(): Promise<PairingOffer> {
    await this.locked(() => this.requireListed());
    const o = await this.identity.offer();
    return { ...o, approve: async (signal) => {
      await this.locked(() => this.requireListed(signal), signal);
      return o.approve(signal);
    } };
  }

  /**
   * Whether one of the user's own devices is verified: self-signed, cross-signed by this
   * device's master key and on its newest list. Only the user's own entry is read (no pin sync,
   * no colleague), and signal ends the wait for the lock and the request.
   */
  ownDeviceVerified(deviceId: string, signal?: AbortSignal): Promise<boolean> {
    return this.locked(() => this.ownListed(deviceId, signal), signal);
  }

  /** This very device, with exactly its three keys. Lock held. */
  private thisDeviceListed(signal?: AbortSignal): Promise<boolean> {
    return this.ownListed(this.deviceId, signal, (d) => this.isThisDevice(d));
  }

  private async ownListed(deviceId: string, signal?: AbortSignal, same: (d: DeviceKeys) => boolean = () => true): Promise<boolean> {
    const listed = await this.server.query([this.userId], signal);
    const master = await this.identity.trustedMaster(this.userId, listed.master_keys?.[this.userId], listed.tenant_id, [], new Map());
    if (!master) return false;
    const d = (listed.devices?.[this.userId] ?? []).find((x) => isObj(x) && x.device_id === deviceId);
    return !!d && same(d) && (await this.checkDevice(this.userId, d)) !== undefined && this.identity.deviceTrusted(master, listed.tenant_id, this.userId, d);
  }

  /** On a new device: joins a pairing from the code a verified device shows. */
  joinVerification(text: string): Promise<PairingJoin> {
    return this.identity.join(text);
  }

  identityChanges(): Promise<IdentityChange[]> {
    return this.identity.changes();
  }

  /**
   * KM-2 H3: the fingerprints to compare with userId, and whether they were verified, after a
   * pin sync so a mark made on another of the user's devices shows, and after the check of the
   * key the server lists now that every send makes. Throws when either cannot be done: a mark is
   * never shown for a key this device could not check. Undefined with no pin, or a change to accept.
   */
  colleagueIdentity(userId: string): Promise<{ own: string; theirs: string; verified: boolean } | undefined> {
    return this.locked(async () => {
      try {
        await this.identity.beforeTrust();
      } catch (e) {
        this.reportVerdict(e);
        throw e;
      }
      const listed = await this.server.query([userId]);
      const pins: [string, unknown][] = [];
      const master = await this.identity.trustedMaster(userId, listed.master_keys?.[userId], listed.tenant_id, pins, new Map());
      await this.store.write(pins);
      this.identity.afterWrites();
      const c = await this.identity.colleague(userId);
      if (c && !master) throw new Error('The key could not be checked.');
      return c;
    });
  }

  async markColleagueVerified(userId: string, fingerprint: string, verified: boolean): Promise<void> {
    await this.locked(() => this.requireListed());
    return this.identity.markVerified(userId, fingerprint, verified);
  }

  /** Accepts exactly the change shown (previous to fingerprint), or nothing. */
  async acceptIdentity(userId: string, previous: string, fingerprint: string): Promise<void> {
    await this.locked(() => this.requireListed());
    await this.identity.acceptChange(userId, previous, fingerprint);
    this.rechecked.delete(userId);
    await this.recheckHeld();
  }

  /**
   * Checks the held keys of colleagues whose identity change is settled by now, accepted here or on
   * another of the user's devices, against the identity accepted. One that arrived with that identity's
   * signature (InboundRecord.held), from a device it vouches for or did until it signed out
   * (signedOut), goes to the key backup, marked `vouched`: it never authenticates. A key without a kept
   * signature stays as it is. The signatures stay until this is done. It is tried once a colleague while the page is open; one the server shows no
   * newest list for is tried again at the next start. A failure is no failure of the caller's.
   */
  private async recheckHeld(): Promise<void> {
    try {
      // Asked without the lock first: mail does not wait for an upload when there is nothing to check.
      if ((await this.toRecheck()).users.length === 0) return;
      const sessions = await this.locked(async () => {
        const { users, kept } = await this.toRecheck();
        if (users.length === 0) return [];
        const identities: Identities = new Map();
        const trusted = await this.trustedSenders(users, identities);
        const backed = (r: InboundRecord | undefined): r is InboundRecord => {
          const accepted = r && standing(r) === 0 ? identities.get(r.sender_user) : undefined;
          if (!r || !accepted) return false;
          // Whose device it is now does not say which identity the key arrived under.
          const d = r.held === undefined ? undefined : kept.get(heldId(r.sender_user, r.sender_device, r.sender_key, r.held));
          if (!d) return false;
          const listed = trusted.has(`${devKey({ user_id: r.sender_user, device_id: r.sender_device })}\n${r.sender_key}`);
          return listed ? this.identity.crossSigned(accepted.master, accepted.tenantId, r.sender_user, d) : this.signedOut(accepted, r.sender_user, d);
        };
        const keys = [...(await this.store.list<InboundRecord>('in:')), ...(await this.store.list<InboundRecord>('inb:'))].filter(([, r]) => backed(r)).map(([k]) => k);
        const queued: string[] = [];
        // Read again as they are written: a message that opens meanwhile lifts `outside` without the lock.
        if (keys.length > 0) await this.store.transact(keys, (current) => current.flatMap((r, i): [string, unknown][] => {
          if (!backed(r as InboundRecord | undefined)) return [];
          const { held: _, ...rest } = r as InboundRecord;
          const now: InboundRecord = { ...rest, vouched: true };
          if (!worthBackup(now)) return [[keys[i], now]];
          queued.push(keys[i]);
          return [[keys[i], now], [backupQueueKey(keys[i]), keys[i]]];
        }));
        for (const u of users) this.rechecked.add(u);
        const settled = users.filter((u) => identities.has(u));
        await this.store.write([], [...kept.keys()].filter((k) => settled.includes(k.split('\n')[0])).map((k) => HELD + k));
        return queued.map((k) => k.split(':')[2]);
      });
      for (const id of new Set(sessions)) this.backupSoon(id);
    } catch (e) {
      if (isTransient(e)) this.reportTransient();
      else this.reportVerdict(e);
    }
  }

  /** Colleagues with held keys to check now, and the signed keys kept of their devices (HELD). */
  private async toRecheck(): Promise<{ users: string[]; kept: Map<string, SignedDevice> }> {
    const kept = new Map((await this.store.list<SignedDevice>(HELD)).map(([k, d]) => [k.slice(HELD.length), d]));
    const users: string[] = [];
    for (const u of new Set([...kept.keys()].map((k) => k.split('\n')[0]))) {
      if (!this.rechecked.has(u) && !(await this.identity.changeOpen(u))) users.push(u);
    }
    return { users, kept };
  }

  /** Whether device d of userId, which signed out, was theirs: it is off their newest list, and the
   * identity accepted signed exactly its keys (InboundRecord.vouched). One that is on the list and yet
   * not trusted (its signature withheld, or once taken off) is no such device. */
  private signedOut(accepted: AcceptedIdentity, userId: string, d: SignedDevice | undefined): boolean {
    return d !== undefined && !accepted.listed.has(d.device_id) && this.identity.crossSigned(accepted.master, accepted.tenantId, userId, d);
  }

  /** Checks a room's members' identities when it opens, so a reader sees a change before sending. */
  checkRoom(roomId: string): Promise<void> {
    return this.locked(async () => {
      try {
        await this.devicesInRoom(roomId);
      } catch (e) {
        this.reportVerdict(e);
        throw e;
      }
    });
  }

  /** The room's members, by a fresh query, whose changed identity this user has not accepted. */
  changedMembers(roomId: string): Promise<string[]> {
    return this.locked(async () => {
      try {
        const { members } = await this.devicesInRoom(roomId);
        const changed = new Set((await this.identity.changes()).map((c) => c.user_id));
        return members.filter((id) => changed.has(id));
      } catch (e) {
        this.reportVerdict(e);
        throw e;
      }
    });
  }

  // --- Bots (E4) ---

  /**
   * The owner's view of their bot: the devices it uploaded (self-signed), each with its
   * verification code, which the owner compares with the one the bot shows; and the ones this
   * user's signed list vouches for now.
   */
  botDevices(botId: string): Promise<{ uploaded: (BotDevice & { code: string })[]; vouched: BotDevice[]; epoch: number }> {
    return this.locked(async () => {
      const listed = await this.server.query([botId]);
      const uploaded: (BotDevice & { code: string })[] = [];
      for (const d of listed.devices?.[botId] ?? []) {
        const c = await this.checkDevice(botId, d);
        if (!c) continue;
        const x = isStr((d as DeviceKeys).xwing_key, 4096) ? { xwing_key: (d as DeviceKeys).xwing_key } : {};
        const dev = { device_id: c.target.device_id, curve25519: c.target.curve25519, ed25519: c.target.ed25519, ...x };
        uploaded.push({ ...dev, code: botDeviceCode(dev, botId) });
      }
      const rec = listed.bot_devices?.[botId];
      const mine = validBotList(rec) && rec.owner_id === this.userId ? rec : undefined;
      const floor = !mine && typeof listed.bot_epochs?.[botId] === 'number' && Number.isInteger(listed.bot_epochs[botId]) && listed.bot_epochs[botId] > 0 ? listed.bot_epochs[botId] : 0;
      let vouched: BotDevice[] = [];
      if (mine) {
        const master = await this.identity.trustedMaster(this.userId, listed.master_keys?.[this.userId], listed.tenant_id, [], new Map());
        if (master) vouched = [...(await this.identity.trustedBot(botId, this.userId, master, listed.tenant_id, mine)).values()];
      }
      return { uploaded, vouched, epoch: mine?.epoch ?? floor };
    });
  }

  /**
   * Changes the user's signed list for their bot by one device, signed by this device's master
   * key at the epoch after expectedEpoch: add (named with the code the owner compared, so keys the
   * server swapped in since are refused) replaces any entry under its ID; remove drops one. Every
   * other entry is copied from the newest list this device verifies, never from uploaded keys.
   * Only while this device is on the user's own signed list.
   */
  async vouchForBot(botId: string, expectedEpoch: number, change: { add?: BotDevice & { code: string }; remove?: string }): Promise<void> {
    const { add, remove } = change;
    if (add && botDeviceCode(add, botId) !== add.code) throw new Error('A device does not match its code.');
    await this.locked(async () => {
      await this.requireListed();
      const listed = await this.server.query([botId]);
      const rec = listed.bot_devices?.[botId];
      const mine = validBotList(rec) && rec.owner_id === this.userId ? rec : undefined;
      const floor = !mine && typeof listed.bot_epochs?.[botId] === 'number' && Number.isInteger(listed.bot_epochs[botId]) && listed.bot_epochs[botId] > 0 ? listed.bot_epochs[botId] : 0;
      if ((mine?.epoch ?? floor) !== expectedEpoch) throw new Error('The bot device list changed; reload it.');
      const master = mine && (await this.identity.trustedMaster(this.userId, listed.master_keys?.[this.userId], listed.tenant_id, [], new Map()));
      const kept = master ? await this.identity.trustedBot(botId, this.userId, master, listed.tenant_id, mine) : new Map<string, BotDevice>();
      // M2: a list at epoch > 0 that does not verify is never treated as empty, which would sign
      // away every device on it; nothing is signed.
      // Nothing this device checked vouches for it, but for a list seen before.
      const seen = await this.identity.botEpochSeen(botId, listed.tenant_id);
      if (kept.size === 0) signableCount(expectedEpoch, Math.min(expectedEpoch, seen), Math.max(seen + COUNT_STEP_MAX, BOT_COUNT_MAX));
      if (mine && expectedEpoch > 0 && kept.size !== mine.devices.length) throw new Error('The bot device list does not verify; nothing was signed.');
      if (remove !== undefined) kept.delete(remove);
      if (add) kept.set(add.device_id, { device_id: add.device_id, curve25519: add.curve25519, ed25519: add.ed25519, ...(add.xwing_key ? { xwing_key: add.xwing_key } : {}) });
      const list = [...kept.values()].map(({ device_id, curve25519, ed25519, xwing_key }) => ({ device_id, curve25519, ed25519, ...(xwing_key ? { xwing_key } : {}) }))
        .sort((a, b) => (a.device_id < b.device_id ? -1 : a.device_id > b.device_id ? 1 : 0));
      // Above every list colleagues can have seen of this one's, also where the server lost some.
      const epoch = Math.max(expectedEpoch, seen) + 1;
      const { version, signature } = await this.identity.signBotDevices(botId, epoch, list);
      await this.server.putBotDevices(botId, { version, expected_epoch: expectedEpoch, epoch, devices: list, signature });
      const after = await this.server.query([botId]);
      await this.identity.publishedBotList(botId, after.tenant_id, epoch, list);
    });
  }

  /** Takes devices off the user's signed device list (this one at sign-out). */
  delistDevices(deviceIds: string[]): Promise<void> {
    return this.identity.delist(deviceIds);
  }

  onIdentityChange(fn: () => void): () => void {
    return this.identity.onChange(fn);
  }

  // --- Olm ---

  private async olmSessionFor(curve: string): Promise<[string, Session] | undefined> {
    const rows = await this.store.list<OlmRecord>(`olm:${curve}:`);
    if (rows.length === 0) return undefined;
    const [k, r] = rows.reduce((a, b) => (b[1].used > a[1].used ? b : a));
    return [k, Session.fromPickle(r.pickle, this.key)];
  }

  /** Claims one-time keys for targets with no Olm session and opens sessions to them. */
  private async openOlmSessions(targets: Target[], server = this.server): Promise<void> {
    const missing: Target[] = [];
    for (const t of targets) {
      if ((await this.store.list<OlmRecord>(`olm:${t.curve25519}:`)).length === 0) missing.push(t);
    }
    const account = await this.loadAccount();
    try {
      for (let i = 0; i < missing.length; i += BATCH) {
        const batch = missing.slice(i, i + BATCH);
        const byDevice = new Map(batch.map((t) => [devKey(t), t]));
        const claimed = await server.claim(batch.map((t) => ({ user_id: t.user_id, device_id: t.device_id })));
        const puts: [string, unknown][] = [];
        for (const c of claimed) {
          const t = byDevice.get(devKey(c));
          if (!t || !isStr(c.key_id, 64) || !isStr(c.key, 64) || !isStr(c.signature, 128)) continue;
          if (!verifyEd25519(t.ed25519, oneTimeKeySigned(t.user_id, t.device_id, c.key_id, c.key), c.signature)) continue;
          byDevice.delete(devKey(c));
          let s: Session;
          try {
            s = account.createOutboundSession(t.curve25519, c.key);
          } catch {
            // A signed key the crypto core refuses (e.g. non-contributory): skip only this device,
            // so one bad device cannot stop the room's key reaching everyone else.
            continue;
          }
          try {
            puts.push([`olm:${t.curve25519}:${s.sessionId}`, { pickle: s.pickle(this.key), used: Date.now() } satisfies OlmRecord]);
          } finally {
            s.free();
          }
        }
        await this.store.write(puts);
      }
    } finally {
      account.free();
    }
  }

  /** Decrypts an Olm message from curve, starting an inbound session for a pre-key message. */
  // Decrypts one Olm message and returns the state it changed (the session, and for a pre-key
  // message the account whose one-time key it spent) without storing it: the caller stores it in
  // the same transaction as what the message delivered, so a failed write leaves both as they
  // were and the mail can be read again.
  private async olmDecrypt(curve: string, type: number, body: string): Promise<{ plaintext: string; preKey: boolean; writes: [string, unknown][] }> {
    for (const [k, r] of await this.store.list<OlmRecord>(`olm:${curve}:`)) {
      const s = Session.fromPickle(r.pickle, this.key);
      try {
        const plaintext = s.decrypt(type, body);
        return { plaintext, preKey: false, writes: [[k, { pickle: s.pickle(this.key), used: Date.now() } satisfies OlmRecord]] };
      } catch {
        // Not this session; try the next one.
      } finally {
        s.free();
      }
    }
    if (type !== 0) throw new Error('No Olm session for this message');
    const account = await this.loadAccount();
    try {
      const inbound = account.createInboundSession(curve, body);
      const s = inbound.takeSession();
      try {
        return {
          plaintext: inbound.plaintext,
          preKey: true,
          writes: [
            ['account', account.pickle(this.key)],
            [`olm:${curve}:${s.sessionId}`, { pickle: s.pickle(this.key), used: Date.now() } satisfies OlmRecord],
          ],
        };
      } finally {
        s.free();
        inbound.free();
      }
    } finally {
      account.free();
    }
  }

  // --- Sending ---

  private mustRotate(out: OutboundRecord, session: GroupSession, members: string[], devices: Target[]): boolean {
    if (session.messageIndex >= ROTATE_AFTER_MESSAGES || Date.now() - out.created_at >= ROTATE_AFTER_MS) return true;
    const memberSet = new Set(members);
    const current = new Map(devices.map((d) => [devKey(d), sharedTag(d)]));
    // Someone who had the key left, or one of their devices was removed or changed.
    return Object.entries(out.shared).some(([k, curve]) => !memberSet.has(k.split('\n')[0]) || current.get(k) !== curve);
  }

  /** Sends the session's key, from its current index, to targets over Olm. */
  private async shareRoomKey(roomId: string, session: GroupSession, targets: Target[], server = this.server): Promise<Target[]> {
    await this.openOlmSessions(targets, server);
    const sessionKey = session.sessionKey();
    const content = { room_id: roomId, session_id: session.sessionId, session_key: sessionKey, device_id: this.deviceId };
    const messages: ToDeviceMessage[] = [];
    const sent: Target[] = [];
    const puts: [string, unknown][] = [];
    for (const t of targets) {
      const found = await this.olmSessionFor(t.curve25519);
      if (!found) continue; // the device has no one-time keys left: it gets the key next time
      const [k, s] = found;
      try {
        const ends = {
          sender_user_id: this.userId,
          sender_device_id: this.deviceId,
          sender_ed25519: this.ed25519,
          recipient_user_id: t.user_id,
          recipient_device_id: t.device_id,
          recipient_ed25519: t.ed25519,
        };
        // A device with an X-Wing key gets only the sealed form: a later break of X25519 (Olm)
        // alone does not reveal what was recorded today (E7).
        const payload: RoomKeyPayload | RoomKeyPayloadV2 = t.xwing
          ? { type: ROOM_KEY_TYPE_V2, ...ends, content: { room_id: roomId, session_id: session.sessionId, device_id: this.deviceId,
            sealed_session_key: pqc.roomKeySeal(t.xwing, this.roomKeyRef(t, roomId, session.sessionId), sessionKey) } }
          : { type: ROOM_KEY_TYPE, ...ends, content };
        const enc = s.encrypt(JSON.stringify(payload));
        try {
          messages.push({
            user_id: t.user_id,
            device_id: t.device_id,
            type: ROOM_KEY_TYPE,
            content: JSON.stringify({ algorithm: 'olm.v1', sender_key: this.curve25519, type: enc.type, body: enc.ciphertext }),
          });
        } finally {
          enc.free();
        }
        puts.push([k, { pickle: s.pickle(this.key), used: Date.now() } satisfies OlmRecord]);
        sent.push(t);
      } finally {
        s.free();
      }
    }
    // Ratchets are saved before anything leaves, so a crash never reuses a message key.
    await this.store.write(puts);
    for (let i = 0; i < messages.length; i += BATCH) {
      await server.sendToDevice(this.deviceId, messages.slice(i, i + BATCH));
    }
    return sent;
  }

  /**
   * Encrypts a room message into an e2ee_room_v1 envelope (a JSON string), sharing or rotating
   * the room's Megolm session first as needed. signal ends the wait for the lock and every
   * request, as a lost connection would. The first message of a session waits for its key (keySaved).
   */
  async encrypt(roomId: string, inner: Omit<RoomInner, 'room_id'>, unsent?: UnsentMessage, signal?: AbortSignal): Promise<string> {
    const server = signal ? this.server.within(signal) : this.server;
    const envelope = await this.locked(async (): Promise<RoomEnvelope> => {
      try {
        // An unverified device trusts no one, so its message would reach no one, silently: it is
        // refused before any session is made or ratcheted, and sends once the device is verified.
        // Holding the seeds is not enough: this device must be cross-signed by the identity the
        // server publishes now and on its newest device list (not a stale or reset identity, not
        // a replacement still enrolling, not a retired device), judged from the send's own query.
        if (!(await this.identity.isVerified())) throw new NotVerified();
        // devicesInRoom refuses (NotVerified) unless this device is trusted by the send's own query.
        const known = new Set<string>();
        const { members, devices } = await this.devicesInRoom(roomId, { trusted: false, known }, server);
        // Judged by the very members the keys go to below, so nobody can join in between.
        if (unsent) await this.unsent.meantFor(unsent, members);
        const outKey = `out:${roomId}`;
        let out = await this.store.get<OutboundRecord>(outKey);
        let session = out ? GroupSession.fromPickle(out.pickle, this.key) : undefined;
        try {
          if (!out || !session || this.mustRotate(out, session, members, devices)) {
            session?.free();
            session = new GroupSession();
            out = { pickle: '', created_at: Date.now(), shared: {} };
            // This device reads its own messages through an inbound copy, like everyone else.
            const own = new InboundGroupSession(session.sessionKey());
            try {
              const k = inboundKey(this.curve25519, session.sessionId);
              await this.store.write([[k, {
                pickle: own.pickle(this.key),
                room_id: roomId,
                sender_user: this.userId,
                sender_device: this.deviceId,
                sender_key: this.curve25519,
                first_index: own.firstKnownIndex,
                verified: true,
              } satisfies InboundRecord], [backupQueueKey(k), k]]);
              this.backupSoon(session.sessionId);
            } finally {
              own.free();
            }
          }
          const need = devices.filter((d) => out!.shared[devKey(d)] !== sharedTag(d));
          if (need.length > 0) {
            for (const t of await this.shareRoomKey(roomId, session, need, server)) out.shared[devKey(t)] = sharedTag(t);
          }
          const others = members.filter((id) => id !== this.userId);
          if (others.length > 0 && !Object.keys(out.shared).some((k) => k.split('\n')[0] !== this.userId)) {
            // Kept, so the next try sends the key only to devices that still lack it.
            await this.store.write([[outKey, { ...out, pickle: session.pickle(this.key) } satisfies OutboundRecord]]);
            const changed = (await this.identity.changes()).find((c) => others.includes(c.user_id));
            if (changed) throw new NoRecipient('changed', changed.user_id);
            const people = others.filter((id) => !isBotUser(id));
            if (people.length === 0 || others.some((id) => known.has(id))) throw new NoRecipient('later');
            throw new NoRecipient('new', people.length === 1 ? people[0] : '');
          }
          const full: RoomInner = { ...inner, room_id: roomId, ...(inner.type === 'edit' ? { revision: await this.nextRevision(roomId, inner) } : {}) };
          const ciphertext = session.encrypt(JSON.stringify(full));
          await this.store.write([[outKey, { ...out, pickle: session.pickle(this.key) } satisfies OutboundRecord]]);
          return {
            alg: 'megolm.v1',
            sender_key: this.curve25519,
            device_id: this.deviceId,
            session_id: session.sessionId,
            ciphertext,
          };
        } finally {
          session?.free();
        }
      } catch (e) {
        this.reportVerdict(e);
        throw e;
      }
    }, signal);
    await this.keySaved(envelope.session_id);
    return JSON.stringify(envelope);
  }

  private roomKeyRef(to: { user_id: string; device_id: string }, roomId: string, sessionId: string): RoomKeyRef {
    return { sender_user: this.userId, sender_device: this.deviceId, sender_key: this.curve25519, recipient_user: to.user_id, recipient_device: to.device_id, room_id: roomId, session_id: sessionId };
  }

  private callKeyRef(senderUser: string, senderDevice: string, senderKey: string, to: { user_id: string; device_id: string }, ck: Omit<CallKey, 'key' | 'gone'>): CallKeyRef {
    return { sender_user: senderUser, sender_device: senderDevice, sender_key: senderKey, recipient_user: to.user_id, recipient_device: to.device_id,
      room_id: ck.room_id, call_id: ck.call_id, generation: ck.generation };
  }

  /** This device's X-Wing seed, unwrapped from under the pickle key. */
  private async xwingSeed(): Promise<string> {
    const xw = await this.store.get<XWingRecord>('xwing');
    if (!xw || xw.public !== this.xwing) throw new Error('This device has no X-Wing key');
    return new TextDecoder().decode(await crypto.subtle.decrypt({ name: 'AES-GCM', iv: xw.iv as BufferSource }, await xwingWrapKey(this.key), xw.ct));
  }

  /** Opens a session key sealed to this device's X-Wing key by sender (E7). */
  private async openRoomKey(sender: { user_id: string; device_id: string; curve25519: string }, roomId: string, sessionId: string, sealed: string): Promise<string> {
    const seed = await this.xwingSeed();
    const ref: RoomKeyRef = { sender_user: sender.user_id, sender_device: sender.device_id, sender_key: sender.curve25519, recipient_user: this.userId, recipient_device: this.deviceId, room_id: roomId, session_id: sessionId };
    try {
      return pqc.roomKeyOpen(seed, ref, sealed);
    } catch (e) {
      if (isTransient(e)) throw e;
      throw new Error('Room key does not open');
    }
  }

  // --- Receiving ---

  /** Opens a stored e2ee_room_v1 message with the room keys this device holds (openStored). One whose
   * key is new here waits for it to be saved (keySaved) before it shows. */
  async decrypt(m: SealedMessage, expect?: (inner: RoomInner) => string | undefined, whole?: (inner: RoomInner) => Promise<boolean>): Promise<Opened> {
    const opened = await openStored(this.store, this.key, m, expect, whole);
    if (opened.state !== 'decrypted') return opened;
    const sessionId = parseEnvelope(m.body)?.session_id ?? '';
    // It shows in any case; the next time it opens tries this again.
    if (opened.outside) await this.sentByMember(opened.outside, sessionId).catch(() => undefined);
    // Asked only now: the key may have been stored while this looked for it.
    await this.keySaved(sessionId);
    return opened;
  }

  /**
   * A message in the room opened with the key stored under ik, whose sender had left the room as it
   * arrived. The server takes messages only from members, so they sent it as one, and the key may go
   * to the key backup, if its sender is vouched for. That is the server's word, as its member list is.
   * This takes no lock: an operation that read the key before may write `outside` back, and the next
   * time the message opens lifts it again.
   */
  private async sentByMember(ik: string, sessionId: string): Promise<void> {
    let queued = false;
    await this.store.transact([ik], ([r]) => {
      queued = false;
      if (!(r as InboundRecord | undefined)?.outside) return [];
      const { outside: _, ...lifted } = r as InboundRecord;
      queued = worthBackup(lifted) && !lifted.from_backup;
      return [[ik, lifted], ...(queued ? [[backupQueueKey(ik), ik] as [string, unknown]] : [])];
    });
    if (queued) this.backupSoon(sessionId);
  }

  wasEdited(m: Omit<SealedMessage, 'body'>): Promise<boolean> {
    return wasEdited(this.store, m);
  }

  /** The revision of a new edit: past the version it was made from and every one shown here. */
  private async nextRevision(roomId: string, inner: { message_id?: string; revision?: number }): Promise<number> {
    const seen = await this.store.get<RevisionRecord>(revisionKey({ room_id: roomId, sender_id: this.userId, id: inner.message_id ?? '' }));
    const next = Math.max(inner.revision ?? 0, (seen?.n ?? 0) + 1);
    if (!Number.isSafeInteger(next)) throw new Error('This message cannot be edited any more.');
    return next;
  }

  /**
   * Reads the device's to-device mailbox and stores the room keys in it. Mail is acknowledged
   * once it is handled, kept or refused; a network failure leaves the rest for the next wake.
   * Returns the IDs of the room sessions that arrived. Then the held keys of colleagues whose
   * identity change is settled by now are checked (recheckHeld).
   */
  async receive(): Promise<string[]> {
    const fresh: string[] = [];
    let usedOneTimeKey = false;
    try {
      await this.receiveLocked(fresh, () => (usedOneTimeKey = true));
    } catch (e) {
      this.reportVerdict(e);
      throw e;
    } finally {
      // Keys already stored are announced even if a later ack or mailbox read fails: a retry
      // would find them known and announce nothing, leaving waiting messages stuck.
      if (fresh.length > 0) for (const fn of this.listeners) fn(fresh);
      if (usedOneTimeKey) await this.publishKeys().catch(() => undefined);
    }
    await this.recheckHeld();
    return fresh;
  }

  private receiveLocked(fresh: string[], spentOneTimeKey: () => void): Promise<void> {
    return this.locked(async () => {
      for (;;) {
        const mail = await this.server.mailbox(this.deviceId);
        if (mail.length === 0) return;
        const identities: Identities = new Map();
        const trusted = await this.trustedSenders(mail.map((m) => m.sender_user_id), identities);
        const handled: number[] = [];
        let stop = false;
        let failure: unknown;
        for (const m of mail) {
          try {
            const r = await this.handleMail(m, trusted, identities);
            if (r) {
              fresh.push(r.sessionId);
              if (r.preKey) spentOneTimeKey();
            }
          } catch (e) {
            // A network or local storage failure (IndexedDB raises DOMException: quota, an aborted
            // write, a store closed by another tab) keeps this mail and the rest for a retry; only
            // mail that is itself unreadable (bad shape, unverified sender, failed Olm) is dropped.
            if (isTransient(e)) {
              stop = true;
              failure = e;
              break;
            }
          }
          handled.push(m.id);
        }
        // Only the prefix handled before a failure is acknowledged; the rest stays queued, and
        // the drain still fails so its retry comes (keys already stored are announced anyway).
        if (handled.length > 0) await this.server.ack(this.deviceId, handled);
        if (stop) throw failure;
        if (mail.length < MAILBOX_PAGE) return;
      }
    });
  }

  /**
   * The devices of the senders whose master key vouches for them, as "user\ndevice\ncurve25519".
   * Only their sessions go to the key backup, so no one can fill a member's backup or bake an
   * impersonation into it by mailing room keys. A lookup that fails is a transient failure:
   * the mail stays queued rather than having its keys stored as unvouched. identities gets the
   * accepted identity of each sender whose newest device list the server shows (handleMail).
   */
  private async trustedSenders(senders: string[], identities: Identities): Promise<Set<string>> {
    const users = [...new Set(senders.filter((u) => isStr(u, 128)))];
    try {
      return new Set((await this.verifiedDevices(users, undefined, this.server, identities)).map((t) => `${devKey(t)}\n${t.curve25519}`));
    } catch (e) {
      // A rolled-back pin/device list or moved/unverified identity is a permanent verdict: the
      // mail stays queued without burning the transient retry budget, and the gate refreshes.
      if (isTransient(e) || e instanceof Rollback || e instanceof NotVerified) throw e;
      throw new Transient(e instanceof Error ? e.message : 'Could not check the senders');
    }
  }

  private async handleMail(m: Mail, trusted: Set<string>, identities: Identities): Promise<{ sessionId: string; preKey: boolean } | undefined> {
    if (m.type !== ROOM_KEY_TYPE) throw new Error('Unknown mail type');
    const c = parseJSON(m.content);
    if (!isObj(c) || c.algorithm !== 'olm.v1' || !isStr(c.sender_key, 64) || (c.type !== 0 && c.type !== 1) || !isStr(c.body)) {
      throw new Error('Malformed mail');
    }
    // The Olm identity must be the verified key of the device the server says sent the mail. The
    // mail carries that device's self-signed keys from when it was sent, so it stays readable
    // after the sender signs out; they are checked like listed keys, against the same pins. Mail
    // never pins: only verifiedDevices does, once the member's signed identity vouches for the device.
    const checked = isObj(m.sender_keys) && m.sender_keys.device_id === m.sender_device_id ? await this.checkDevice(m.sender_user_id, m.sender_keys) : undefined;
    if (!checked || checked.target.curve25519 !== c.sender_key) throw new Error('Mail from an unverified device');
    const sender = checked.target;
    const verified = trusted.has(`${devKey(sender)}\n${sender.curve25519}`);
    // A device its owner signed out after sending: the signature that came with the mail still says it was theirs.
    const accepted = identities.get(sender.user_id);
    const vouched = !verified && accepted !== undefined && this.signedOut(accepted, sender.user_id, m.sender_keys);
    // A change of the sender's identity waits for the user: what shows whose device it was stays until then.
    let signed: { hash: string; keys: SignedDevice } | undefined;
    if (!verified && !vouched && m.sender_keys?.master_signature !== undefined && (await this.identity.changeOpen(sender.user_id))) {
      const { device_id, curve25519, ed25519, xwing_key, master_signature } = m.sender_keys;
      const keys: SignedDevice = { device_id, curve25519, ed25519, xwing_key, master_signature };
      signed = { hash: await heldHash(keys), keys };
    }
    const { plaintext, preKey, writes } = await this.olmDecrypt(sender.curve25519, c.type, c.body);
    // The Olm step succeeded, so its state is kept even if what it carried is refused below.
    let bad: unknown;
    let room: { sessionId: string; key: string; record?: InboundRecord; cover?: InboundRecord } | undefined;
    try {
      room = await this.roomKey(plaintext, sender, verified, vouched, signed?.hash);
    } catch (e) {
      // A storage failure says nothing about the payload: keep the Olm state as it was, so the
      // queued mail decrypts again on retry. Only a definite refusal commits the spent state.
      if (isTransient(e)) throw e;
      bad = e;
    }
    const primary: [string, unknown][] = room?.record ? [[room.key, room.record]] : [];
    const cover: [string, unknown][] = room?.cover ? [[backupCoverKey(room.cover.sender_key, room.sessionId), room.cover]] : [];
    // Only a copy from a device its owner's identity vouches for, of a room its sender is in, is queued for the key backup.
    const backup = [...primary, ...cover].filter(([, r]) => worthBackup(r as InboundRecord) && !(r as InboundRecord).from_backup).map(([k]): [string, unknown] => [backupQueueKey(k), k]);
    const held: [string, unknown][] = signed && [room?.record, room?.cover].some((r) => r?.held === signed.hash)
      ? [[HELD + heldId(sender.user_id, sender.device_id, sender.curve25519, signed.hash), signed.keys]] : [];
    await this.store.write([...writes, ...primary, ...cover, ...backup, ...held]);
    if (held.length > 0) this.rechecked.delete(sender.user_id);
    if (room && backup.length > 0) this.backupSoon(room.sessionId);
    if (bad !== undefined) throw bad;
    return room ? { sessionId: room.sessionId, preKey } : undefined;
  }

  // Checks a decrypted room key and returns the record to store, or undefined when an equal or
  // better copy is already stored.
  private async roomKey(plaintext: string, sender: Target, verified: boolean, vouched: boolean, held: string | undefined): Promise<{ sessionId: string; key: string; record?: InboundRecord; cover?: InboundRecord } | undefined> {
    const p = parseJSON(plaintext);
    if (
      !isObj(p) || (p.type !== ROOM_KEY_TYPE && p.type !== ROOM_KEY_TYPE_V2) ||
      p.sender_user_id !== sender.user_id || p.sender_device_id !== sender.device_id || p.sender_ed25519 !== sender.ed25519 ||
      p.recipient_user_id !== this.userId || p.recipient_device_id !== this.deviceId || p.recipient_ed25519 !== this.ed25519 ||
      !isObj(p.content)
    ) {
      throw new Error('Room key addressed elsewhere');
    }
    const k = p.content;
    if (!isStr(k.room_id, 128) || !isStr(k.session_id, 128) || k.device_id !== sender.device_id) {
      throw new Error('Malformed room key');
    }
    // Daybreak DB-M2: once this device's X-Wing key is published under its master signature, a
    // classical wrap addressed to it is a downgrade. It is refused, never stored. (A device signed
    // before E7 takes v1 only until it signs itself again with its key.)
    if (p.type === ROOM_KEY_TYPE && (await this.store.get<{ xwing?: string }>('identity:signed'))?.xwing === this.xwing) {
      throw new Error('Classical room key refused: this device takes only post-quantum wraps');
    }
    // Daybreak DB-M1: a valid device signature is not room authority. This user must be a member
    // of the room the key is for, or the key is not stored (nor queued for the key backup): no
    // invented room, and none this user is not in. The sender may have left since sending: such a
    // key opens their messages here, marked `outside`, which keeps it out of the key backup.
    const members = await this.server.roomMembers(k.room_id);
    if (!members.includes(this.userId)) throw new Error('Room key for a room this user is not in');
    let sessionKey: string;
    if (p.type === ROOM_KEY_TYPE_V2) {
      if (!isStr(k.sealed_session_key, 8192)) throw new Error('Malformed room key');
      sessionKey = await this.openRoomKey({ user_id: sender.user_id, device_id: sender.device_id, curve25519: sender.curve25519 }, k.room_id, k.session_id, k.sealed_session_key);
    } else {
      if (!isStr(k.session_key)) throw new Error('Malformed room key');
      sessionKey = k.session_key;
    }
    const session = new InboundGroupSession(sessionKey);
    try {
      if (session.sessionId !== k.session_id) throw new Error('Room key does not match its session');
      const key = inboundKey(sender.curve25519, k.session_id);
      const known = await this.store.get<InboundRecord>(key);
      // A session is bound to its first sender and room.
      const same = known !== undefined && known.sender_key === sender.curve25519 && known.sender_user === sender.user_id &&
        known.sender_device === sender.device_id && known.room_id === k.room_id;
      // A session taken from a member stays one, whoever shares it again later.
      const outside = !members.includes(sender.user_id) && (!same || known.outside === true);
      const record: InboundRecord = {
        pickle: session.pickle(this.key),
        room_id: k.room_id,
        sender_user: sender.user_id,
        sender_device: sender.device_id,
        sender_key: sender.curve25519,
        first_index: session.firstKnownIndex,
        verified,
        ...(vouched ? { vouched } : {}),
        ...(held !== undefined ? { held } : {}),
        ...(outside ? { outside } : {}),
      };
      if (!known) return { sessionId: k.session_id, key, record };
      if (!same) return undefined;
      const placed = placeKey(known, await this.store.get<InboundRecord>(backupCoverKey(sender.curve25519, k.session_id)), record);
      if (placed.primary || placed.cover) return { sessionId: k.session_id, key, record: placed.primary, cover: placed.cover };
      if (standing(record) > 0 && standing(record) === standing(known) && known.outside && !outside) {
        const { outside: _, ...lifted } = known;
        return { sessionId: k.session_id, key, record: lifted };
      }
      return undefined;
    } finally {
      session.free();
    }
  }
}

/** The epoch of a master key record's device list, 0 without one (for picking the newest). */
function listEpoch(rec: unknown): number {
  return isObj(rec) && isObj(rec.device_list) && typeof rec.device_list.epoch === 'number' ? rec.device_list.epoch : 0;
}

function lockName(userId: string): string {
  return `kymessages-crypto-${userId}`;
}
