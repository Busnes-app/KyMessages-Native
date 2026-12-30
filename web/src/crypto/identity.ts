// The user's post-quantum encryption identity on this device (E3 of
// docs/superpowers/specs/2026-11-22-e2ee-design.md, §3.1): the hybrid ML-DSA-65 + Ed25519 master
// key that vouches for the user's devices, the master-signed device list, TOFU pins of
// colleagues' master keys (synced between the user's own verified devices), the recovery key,
// the X-Wing key backup and QR device verification. Every primitive is the Go code in
// internal/e2eeid, run as WebAssembly (pqc/).
//
// Nothing the server says is trusted: master keys must carry a valid self-binding and match the
// pin, devices must carry the pinned master key's signature and be on its newest device list,
// recovery wraps and transfers must open to the very key the server publishes, and backup
// entries must carry the master key's MAC. A device that is not verified trusts nobody.
// Nothing the server says can delete this device's copy of the master and backup seeds.
import { InboundGroupSession } from './index';
import { b64, ensurePQC, pqc, PQCUnavailable, unb64, type BackupRef, type BotDevice, type Hybrid } from '../pqc/index';
import type { CryptoStore, HistoryStore } from './store';
import { backupCoverKey, backupQueueKey, backupRefusedKey, Conflict, IdentityMoved, inboundKey, isObj, isStr, isTransient, parseJSON, placeKey, sleep, standing, TakenOff, Transient, worthBackup, type InboundRecord } from './records';
import { names } from '../brand';

/** The two 32-byte secrets (unpadded base64) derived from the keyring subkey that wrap the master
 * and backup seeds in place of the recovery key (spec §3.2, owner option b). */
export interface KeyringWrapSecrets { master: string; backup: string }

// --- The key server, as the identity needs it (chat/e2ee.ts implements it over HTTP) ---

export interface DeviceList {
  epoch: number;
  device_ids: string[];
  signature: Hybrid;
}

export interface MasterKeyRecord {
  version: number;
  master_key: Hybrid;
  self_signature: Hybrid;
  device_list?: DeviceList;
}

export interface OwnMaster extends MasterKeyRecord {
  backup_key: { public_key: string; signature: Hybrid };
  /** Bumped by each deletion of the key backup; backup writes are signed for one generation. */
  backup_generation: number;
  recovery: { wrapped_master_key: string; wrapped_backup_key: string };
  pins: { counter: number; sealed: string };
}

export interface MasterPut {
  expected_version: number;
  master_key: Hybrid;
  self_signature: Hybrid;
  backup_key: { public_key: string; signature: Hybrid };
  recovery: { wrapped_master_key: string; wrapped_backup_key: string };
}

export interface BackupEntry extends BackupRef {
  sealed: string;
}

export interface BackupCursor {
  room_id: string;
  sender_key: string;
  session_id: string;
}

export interface PairingState {
  pairing_id: string;
  initiator_device: string;
  new_device: string;
  ephemeral_key: string;
  sealed: boolean;
}

export interface OwnAnswer {
  tenant_id: string;
  /** The server's last restore from a backup, 0 for none; only compared with the one seen before. */
  restore?: number;
  master: OwnMaster | null;
}

/** Writes answer Conflict when the identity, pin set, device list or backup version moved on. */
export interface IdentityServer {
  /** signal: the asking screen closed or its deadline passed, so the read is dropped. */
  getMaster(signal?: AbortSignal): Promise<OwnAnswer>;
  /** kept: this device puts its identity back by itself; a refusal asks the user nothing. */
  putMaster(req: MasterPut, kept?: boolean): Promise<number>;
  /** signature: the master key's kymessages.pins-write.v1 signature over this write. counter: the
   * one the set is stored at, by default the next after expectedCounter. */
  putPins(version: number, expectedCounter: number, sealed: string, signature: Hybrid, counter?: number): Promise<void>;
  /** Reserves the next epoch for the list with this digest while the list is at expectedEpoch,
   * answering the epoch to sign and how long the reservation holds; Conflict (with retryInMs
   * while another device's reservation holds it) otherwise. */
  /** signature: the master key's kymessages.device-list-reserve.v1 signature over the reservation. */
  reserveDeviceList(version: number, expectedEpoch: number, digest: string, signature: Hybrid): Promise<{ epoch: number; expires_in_ms: number }>;
  putDeviceList(version: number, expectedEpoch: number, epoch: number, deviceIds: string[], signature: Hybrid): Promise<void>;
  /** Puts a list back that this device saw and the server lost, exactly as it was signed. */
  putKeptDeviceList(version: number, list: DeviceList): Promise<void>;
  /** xwingKey: the device's X-Wing key, which the signature then covers (kymessages.device.v3). */
  signDevice(deviceId: string, version: number, signature: Hybrid, xwingKey?: string): Promise<void>;
  getBackup(version: number, after: BackupCursor): Promise<{ sessions: BackupEntry[]; more: boolean }>;
  /** signature: the master key's kymessages.backup-write.v1 signature over the batch, for one
   * backup generation. refused: indexes of entries that did not fit the server's caps. */
  putBackup(version: number, generation: number, sessions: BackupEntry[], signature: Hybrid): Promise<{ refused: number[] }>;
  pairingStart(deviceId: string): Promise<{ pairing_id: string; expires_in_ms: number }>;
  // signal: the screen that asked closed, so the request is dropped.
  pairingGet(id: string, signal?: AbortSignal): Promise<PairingState>;
  pairingJoin(id: string, deviceId: string, ephemeralKey: string): Promise<void>;
  pairingSeal(id: string, deviceId: string, sealed: string, signal?: AbortSignal): Promise<void>;
  /** The sealed keys, once; Conflict while none are waiting yet. */
  pairingConsume(id: string, deviceId: string, signal?: AbortSignal): Promise<{ initiator_device: string; sealed: string }>;
  /** unsealedOnly: cancel only while no keys were sealed to it (the verified device's cancel). */
  pairingCancel(id: string, unsealedOnly?: boolean): Promise<void>;
}

export type IdentityStatus =
  /** quarantined: this device set aside the seeds of an identity the server no longer lists. */
  /** putBack: they are newer than what the server shows, and it takes them back from a fresh sign-in
   * only (Identity.putBack). */
  /** removed: another of the user's devices took this one off the signed list; names that removal,
   * which a hosted sign-in started for it lifts (Identity.restoreKeyring). */
  | { state: 'none'; quarantined: boolean; putBack?: true; removed?: string }
  | { state: 'unverified'; fingerprint: string; quarantined: boolean; putBack?: true; removed?: string }
  /** This device holds the identity; one state says how it stands, so nothing reads as verified
   * next to a problem. verified: the server shows it as its identity signed it, checked just now.
   * unchecked: that check could not be finished (an outage), which says nothing either way.
   * unlisted: the server does not show it so, and no send works. rollback, fork: the server showed
   * this identity's device list or pin set older than this device has seen, or two lists at one
   * epoch; nothing is trusted or signed over it, and resetting the identity is the way out.
   * restoring: sessions from the key backup are still being read in. backupFull: the server's cap
   * refused sessions, which stay queued here. */
  | { state: 'verified' | 'unchecked' | 'unlisted' | Rollback['kind']; fingerprint: string; restoring: boolean; backupFull: boolean };

/** A colleague whose master key changed since it was pinned. */
export interface IdentityChange {
  user_id: string;
  fingerprint: string;
  previous: string;
}

export interface PairingOffer {
  /** What the QR code and the copyable code carry. */
  text: string;
  /** Milliseconds the pairing stays open, by the server's clock. */
  expiresInMs: number;
  /** The comparison code once the new device has joined. */
  poll(signal?: AbortSignal): Promise<{ code: string; device: string } | undefined>;
  /** Sends the keys to the device that showed the code poll returned. */
  approve(signal?: AbortSignal): Promise<void>;
  cancel(): Promise<void>;
}

export interface PairingJoin {
  /** The six digits to compare with the verified device's screen, before finish. */
  code: string;
  /** Waits for the verified device's approval, then verifies this device; returns restored sessions. */
  finish(signal?: AbortSignal): Promise<number>;
  cancel(): Promise<void>;
}

export type SignedDevice = { device_id: string; curve25519: string; ed25519: string; master_signature?: unknown; xwing_key?: unknown };

/** A colleague's trusted master key and the devices on its newest device list. */
export interface TrustedMaster {
  key: Hybrid;
  devices: ReadonlySet<string>;
  /** That newest list as signed, also with devices once taken off it. Only when the server showed it
   * itself: signed, not older than one seen, not forked. */
  listed?: ReadonlySet<string>;
}

// --- Stored records ---

interface LocalIdentity {
  tenant_id: string;
  version: number;
  fingerprint: string;
  master_key: Hybrid;
  backup_key: string;
  seeds: { iv: Uint8Array; ct: ArrayBuffer };
}

/**
 * A pinned colleague. n counts the pin's changes; an accepted change records the fingerprint it
 * replaced (prev), so another device adopts it only as a change from exactly its own pin.
 * verified (KM-2 H3) says the user compared this fingerprint out of band; vn counts its changes,
 * so the newest mark wins across the user's devices. A changed key starts without it.
 */
interface PinRecord {
  fingerprint: string;
  n: number;
  accepted: boolean;
  prev?: string;
  verified?: boolean;
  vn?: number;
}

interface RestoreCursor {
  version: number;
  after: BackupCursor;
  count: number;
  /** Not read before this time (afterRestore). */
  at?: number;
}

/** The newest signed list seen for one identity. A person's is kept whole: it proves itself, so this
 * device can put it back, or go by it, when the server was restored from a backup and lost it.
 * removed: the devices seen taken off it, whose IDs never come back. fork: two lists were seen at
 * this epoch; it stays a fork, whichever the server shows next, until a signed one at a higher epoch. */
interface ListMark {
  epoch: number;
  digest: string;
  fork?: boolean;
  list?: { device_ids: string[]; signature: Hybrid };
  removed?: string[];
}

/** The newest synced pin set seen, kept to put it back; only its counter before sets were kept. */
type PinsMark = number | { counter: number; sealed: string };
const pinsCounter = (m: PinsMark | undefined) => (typeof m === 'object' ? m.counter : m ?? 0);

const IDENTITY = 'identity';

/** What a store holds that is lost with it: keys that are not in the key backup (waiting to be sent,
 * refused, or to be compared with it), and whether it has an identity at all. */
export async function unsavedKeys(store: Pick<CryptoStore, 'get' | 'list'>): Promise<{ keys: boolean; identity: boolean }> {
  const queued = (await Promise.all(['bq:', 'bqf:', 'bqr:'].map((prefix) => store.list<string>(prefix)))).flat();
  let keys = false;
  for (const [, ik] of queued) if (!keys) keys = worthBackup(await store.get<InboundRecord>(ik));
  return { keys, identity: (await store.get(IDENTITY)) !== undefined };
}

/** Whether a store holds a room key that is lost with it and never goes into the key backup (worthBackup),
 * unless another copy of its session that does reaches as far back. */
export async function heldOnlyHere(store: Pick<CryptoStore, 'list'>): Promise<boolean> {
  const primary = new Map(await store.list<InboundRecord>('in:'));
  const cover = new Map((await store.list<InboundRecord>('inb:')).map(([k, r]) => [k.replace(/^inb:/, 'in:'), r]));
  const saved = (r: InboundRecord | undefined, from: number) => worthBackup(r) && r.first_index <= from;
  const lost = (r: InboundRecord, other: InboundRecord | undefined) => !saved(r, r.first_index) && !saved(other, r.first_index);
  return [...primary].some(([k, r]) => lost(r, cover.get(k))) || [...cover].some(([k, r]) => lost(r, primary.get(k)));
}

/** The newest published identity this browser held, kept to put it back (KeptRecord). */
const RECORD = 'identity:record';
type KeptRecord = Pick<OwnMaster, 'version' | 'master_key' | 'self_signature' | 'backup_key' | 'recovery'> & {
  tenant_id: string;
  /** The master key it replaced, for an identity made in this browser over another one. */
  replaced?: Hybrid;
};
/** An identity the user made in this browser, with the master key it replaced, if any. */
type MadeHere = Pick<KeptRecord, 'replaced'>;
/** After a restore of the server everybody comes back at once: the key backup is read within this time. */
const RESTORE_SPREAD_MS = 5 * 60_000;
/** Room keys to add to the backup unless reading it shows them there. */
const refillKey = (ik: string) => `bqr:${ik}`;
/** Tries to put something back while the user's other devices do the same. */
const PUT_BACK_TRIES = 3;
/** The restore of the server this device last acted on, and when. */
const RESTORED = 'identity:restored';
const DAY_MS = 86_400_000;
/** A restored server numbers the next list at least this far up (internal/store/restore.go), so a
 * list that much newer may lack a device because its addition was lost: that is no removal, except
 * for this browser's own IDs (observeMark). */
const LIST_JUMP = 1_000;
const REMOVED_MAX = 200;
const SIGNED = 'identity:signed';
/** The newest pin set counter seen for one identity: scoped to org, fingerprint and version. */
const pinsMark = (l: { tenant_id: string; fingerprint: string; version: number }) => `pins:hwm:${l.tenant_id}:${l.fingerprint}:${l.version}`;
/** The device keys the signature was sent again for (signAgain), until the server shows one. */
const RESIGNED = 'identity:resigned';
const RESTORE = 'backup:restore';
/** Whether this browser has read one identity's key backup to its end. */
const WHOLE = 'backup:whole';
/** next: where the read is, until it reaches the end. RESTORE says so too, but a tab with an earlier
 * version deletes that at its own limit of 2,000 keys; it does not know this record. */
interface WholeRecord {
  id: string;
  next?: RestoreCursor;
}
const wholeMark = (l: { tenant_id: string; fingerprint: string; version: number }) => `${l.tenant_id}:${l.fingerprint}:${l.version}`;
interface EnrollingRecord {
  tenant_id: string;
  version: number;
  fingerprint: string;
}

/** Set while this device took on an identity but is not yet both signed and listed. */
const ENROLLING = 'identity:enrolling';

export function abortable<T>(p: Promise<T>, signal?: AbortSignal, late?: () => Error | undefined): Promise<T> {
  if (!signal) return p;
  const timedOut = late?.();
  if (timedOut) return Promise.reject(timedOut);
  if (signal.aborted) return Promise.reject(signal.reason);
  return new Promise<T>((resolve, reject) => {
    const onAbort = () => reject(late?.() ?? signal.reason);
    signal.addEventListener('abort', onAbort, { once: true });
    p.then(resolve, reject).finally(() => signal.removeEventListener('abort', onAbort));
  });
}
const backupStart = (version: number): RestoreCursor => ({ version, after: { room_id: '', sender_key: '', session_id: '' }, count: 0 });
const previousKey = (fp: string, version: number) => `identity:previous:${fp}:${version}`;
const pinKey = (userId: string) => `mpin:${userId}`;
const changeKey = (userId: string) => `mchg:${userId}`;
/** The newest device list seen for one identity: scoped to org, user, fingerprint and version. */
const listKey = (tenantId: string, userId: string, fingerprint: string, version: number) => `dlh:${tenantId}:${userId}:${fingerprint}:${version}`;
/** The newest owner-signed list seen for one bot, per owner identity (E4). */
const botKey = (tenantId: string, botId: string, ownerId: string, fingerprint: string) => `blh:${tenantId}:${botId}:${ownerId}:${fingerprint}`;
const botOwnerKey = (tenantId: string, botId: string) => `bown:${tenantId}:${botId}`;
const RETIRING = 'identity:retiring';
/** Another of the user's devices took this browser (as device) off the signed list. Until its user
 * verifies it again, it does nothing in the identity's name, though the seeds stay stored. by: the
 * device that verification is for, which goes on with it by itself. null once lifted. */
const TAKEN_OFF = 'identity:taken-off';
interface TakenOffRecord { id: string; device: string; by?: string }
/** The IDs this browser's device had before (CryptoEngine.resetDevice), until its present one is listed:
 * a new ID never stands in for one that was taken off. */
export const FORMER = 'identity:former';
/** The devices this browser took off the list itself (a sign-out, an abandoned device): no removal by another.
 * list: the signature of the list that does it, until that very list was taken or seen. No two are the
 * same, and another device may publish an equal list where this one's never arrived. */
const SELF_REMOVED = 'identity:self-removed';
interface SelfRemoved { device: string; list?: Hybrid }
const selfRemoved = (was: SelfRemoved[] | undefined, devices: string[], list?: Hybrid): SelfRemoved[] => {
  const kept = (was ?? []).filter((r) => !devices.includes(r.device) || (list && !r.list));
  return [...kept, ...devices.filter((d) => !kept.some((r) => r.device === d)).map((device) => ({ device, ...(list ? { list } : {}) }))].slice(-REMOVED_MAX);
};
/** items with more at the end, each once, the newest `most` of them. */
export const appended = (items: string[] | undefined, more: string[], most = REMOVED_MAX) => [...new Set([...(items ?? []), ...more])].slice(-most);
const BACKUP_BATCH = 100;
const BACKUP_PAGE_MAX = 200;
/** Ends a restore from a server that never stops paging; well above any server's own cap. */
const BACKUP_MAX_SESSIONS = 100_000;
const PAIRING_POLL_MS = 1500;
/** How long a new device waits for approval: a little past the server's pairing lifetime. */
const PAIRING_WAIT_MS = 4 * 60_000;
/** Consecutive failures (the network, the server) a pairing poll rides out before giving up. */
const PAIRING_RETRIES = 5;
/** Attempts at a device list edit. */
const LIST_ATTEMPTS = 4;
const LIST_BACKOFF_MS = 500;
/** The longest wait for another device's reservation to lapse: past the server's lease
 * (E2EEDeviceListReservation, 30 s), so an abandoned one never fails an edit early. */
export const LIST_WAIT_MAX_MS = 31_000;
const LIST_HOLD_POLL_MS = 1_000;

/** The server showed an identity's device list or pin set older than seen (or a forked list). */
export class Rollback extends Error {
  constructor(readonly kind: 'rollback' | 'fork', message: string) {
    super(message);
  }
}

/** This device is not verified: it is on no signed device list, and can sign none. */
export class CannotList extends Error {}

/** The server shows an older identity than this browser held; taking that one on would lose the newer. */
export class NewerIdentity extends Error {
  constructor() {
    super('This browser has newer encryption keys for your account than the server shows. Nothing was changed. Try again later, ask your administrator, or reset your identity.');
  }
}

const listVerdict = (kind: 'rollback' | 'fork') =>
  new Rollback(kind, kind === 'fork' ? 'The server showed two device lists at once.' : 'The server returned an older device list than this device has seen.');

// Signature checks are pure, and every send lists every member's keys again: verify each
// distinct (statement, signature) once. Keys are SHA-256 of the inputs, not the inputs; a
// check that threw (the module was not loaded) is not remembered.
const verified = new Map<string, boolean>();
// A module that is not running throws PQCUnavailable through: that is no verdict on the
// signature, so it must not read as "does not verify".
function memo(fields: string[], check: () => boolean): boolean {
  const key = pqc.hash(...fields);
  const hit = verified.get(key);
  if (hit !== undefined) return hit;
  let ok: boolean;
  try {
    ok = check();
  } catch (e) {
    if (isTransient(e)) throw e;
    return false;
  }
  if (verified.size >= 4096) verified.clear();
  verified.set(key, ok);
  return ok;
}

// A tagged hybridsig key is 2000 bytes and a signature 3389; base64 makes them 2667 and 4519.
const isHybrid = (v: unknown): v is Hybrid => isStr(v, 8192);

/** A bot's device list as the owner signed it (E4), from a key query. */
export interface BotDeviceList {
  owner_id: string;
  version: number;
  epoch: number;
  devices: BotDevice[];
  signature: Hybrid;
}

/** The furthest a number only the server names may lie past the newest one this device can check. */
export const COUNT_STEP_MAX = 1_000_000;
/** What a bot's number may be at in any case: each restore of the server raises it by up to 100,000 with
 * no signature that shows it, so a browser that did not see the bot's lists meanwhile may find it further
 * up than one step. That is 10,000 restores, and leaves nearly all numbers to sign with. */
export const BOT_COUNT_MAX = 1_000_000_000;

/**
 * Throws unless n, which the server names without a signature, may be signed: a count at or a
 * little past known. A signature over an absurd one would be the last this account could give.
 */
export function signableCount(n: unknown, known: number, most = known + COUNT_STEP_MAX): void {
  if (!Number.isSafeInteger(n) || (n as number) < known || (n as number) > most) {
    throw new Error('The server named an impossible number; nothing was signed.');
  }
}

const DEVICE_RE = /^[A-Za-z0-9_-]{1,64}$/;
const isKey = (v: unknown) => isStr(v, 64) && /^[A-Za-z0-9+/]{43}$/.test(v);

/** Whether v is a canonical bot device list: sorted, distinct devices with well-formed keys. */
export function validBotList(v: unknown): v is BotDeviceList {
  if (!isObj(v) || !isStr(v.owner_id, 128) || !isHybrid(v.signature) || !Array.isArray(v.devices) || v.devices.length > 100) return false;
  if (!Number.isSafeInteger(v.version) || (v.version as number) < 1 || !Number.isSafeInteger(v.epoch) || (v.epoch as number) < 1) return false;
  return v.devices.every((d: unknown, i: number, all: unknown[]) => isObj(d) && isStr(d.device_id, 64) && DEVICE_RE.test(d.device_id)
    && isKey(d.curve25519) && isKey(d.ed25519) && (d.xwing_key === undefined || isStr(d.xwing_key, 4096)) && (i === 0 || (all[i - 1] as BotDevice).device_id < d.device_id));
}

/** Names a bot list's content at its epoch, X-Wing keys (E7) included, to tell forks apart. */
const botListDigest = (devices: BotDevice[]) =>
  pqc.hash('kymessages.bot-devices', ...devices.flatMap((d) => [d.device_id, d.curve25519, d.ed25519, ...(d.xwing_key ? [d.xwing_key] : [])]));

export function validMaster(v: unknown): v is MasterKeyRecord {
  return isObj(v) && typeof v.version === 'number' && v.version >= 1 && isHybrid(v.master_key) && isHybrid(v.self_signature);
}

function validList(v: unknown): v is DeviceList {
  return isObj(v) && typeof v.epoch === 'number' && v.epoch >= 1 && Array.isArray(v.device_ids) &&
    v.device_ids.every((d) => isStr(d, 64)) && isHybrid(v.signature);
}

const validPin = (p: unknown): p is PinRecord =>
  isObj(p) && isStr(p.fingerprint, 64) && /^[0-9a-f]{64}$/.test(p.fingerprint) && typeof p.n === 'number' && typeof p.accepted === 'boolean' &&
  (p.prev === undefined || isStr(p.prev, 64)) && (p.verified === undefined || typeof p.verified === 'boolean') &&
  (p.vn === undefined || (Number.isSafeInteger(p.vn) && (p.vn as number) >= 0));

/** Pin sets compared by content, whatever order their keys arrived in. */
function canon(pins: Record<string, PinRecord>): string {
  return JSON.stringify(Object.keys(pins).sort().map((u) => [u, pins[u].fingerprint, pins[u].n, pins[u].accepted, pins[u].prev ?? '', pins[u].verified === true, pins[u].vn ?? 0]));
}

/** Groups a 64-hex-digit fingerprint for people to compare. */
export function formatFingerprint(fp: string): string {
  return fp.toUpperCase().match(/.{1,4}/g)?.join(' ') ?? fp;
}

const cursorAfter = (a: BackupCursor, b: BackupCursor) =>
  a.room_id !== b.room_id ? a.room_id > b.room_id : a.sender_key !== b.sender_key ? a.sender_key > b.sender_key : a.session_id > b.session_id;

const unlockRefusal = () => `Your ${names.account} key does not unlock this encryption identity.`;

/** The master and backup seeds, as unpadded base64. */
interface Seeds { master: string; backup: string }

/** The seeds must be exactly the published identity, whose statements must verify. */
function checkOwn(user: string, tenantId: string, master: OwnMaster, masterSeed: string, backupSeed: string, fingerprint: string): void {
  const ok = validMaster(master) &&
    pqc.masterPublic(masterSeed).fingerprint === fingerprint && pqc.fingerprint(master.master_key) === fingerprint &&
    pqc.verifyMaster(master.master_key, tenantId, user, master.self_signature) &&
    pqc.xwingPublic(backupSeed) === master.backup_key.public_key &&
    pqc.verifyBackupKey(master.master_key, tenantId, user, master.version, master.backup_key.public_key, master.backup_key.signature);
  if (!ok) throw new Error('The keys do not match this account’s published identity.');
}

/** The seeds the wraps in master open to under secrets: exactly the published identity's, or an
 * error (refusal when the secrets do not open them). */
function openOwnSeeds(user: string, tenantId: string, master: OwnMaster, secrets: KeyringWrapSecrets, refusal: string): Seeds {
  let seeds: Seeds;
  try {
    seeds = {
      master: pqc.recoveryUnwrap(secrets.master, 'master-key', tenantId, user, master.recovery.wrapped_master_key),
      backup: pqc.recoveryUnwrap(secrets.backup, 'backup-key', tenantId, user, master.recovery.wrapped_backup_key),
    };
  } catch {
    throw new Error(refusal);
  }
  checkOwn(user, tenantId, master, seeds.master, seeds.backup, pqc.fingerprint(master.master_key));
  return seeds;
}

/** Opens one page of the key backup that follows `from`: what to write to store, the sessions it
 * brings and where the page ends. */
async function openBackupPage(store: Pick<CryptoStore, 'get'>, pickleKey: Uint8Array, seeds: Seeds, sessions: BackupEntry[], from: BackupCursor):
  Promise<{ writes: [string, unknown][]; restored: string[]; covered: string[]; after: BackupCursor }> {
  if (sessions.length > BACKUP_PAGE_MAX) throw new Error('The key backup sent an oversized page');
  const writes: [string, unknown][] = [];
  const restored: string[] = [];
  const covered: string[] = []; // sessions held here that the backup has from as early a message on
  let after = from;
  for (const e of sessions) {
    // The server pages in a fixed order; going back (a loop) or sideways ends the restore.
    if (!cursorAfter(e, after)) throw new Error('The key backup did not page forward');
    after = { room_id: e.room_id, sender_key: e.sender_key, session_id: e.session_id };
    const key = inboundKey(e.sender_key, e.session_id);
    const known = await store.get<InboundRecord>(key);
    // What this device can read already is not opened again, but for a key it waits to put back
    // (afterRestore), as only an entry that opens shows that the backup has it, and for one that
    // stands lower than an entry can (standing).
    if (known && known.room_id === e.room_id && known.first_index <= e.first_index && standing(known) >= 2 && !(await store.get(refillKey(key)))) continue;
    const rec = openEntry(seeds, pickleKey, e);
    if (!rec) continue;
    if (known && (known.room_id !== rec.room_id || known.sender_user !== rec.sender_user || known.sender_device !== rec.sender_device)) continue;
    const coverKey = backupCoverKey(rec.sender_key, e.session_id);
    const cover = await store.get<InboundRecord>(coverKey);
    if (known && rec.first_index <= known.first_index) covered.push(key);
    if (cover && rec.first_index <= cover.first_index) covered.push(coverKey);
    const placed = placeKey(known, cover, rec);
    if (!placed.primary && !placed.cover) continue;
    if (placed.primary) writes.push([key, placed.primary]);
    if (placed.cover) writes.push([coverKey, placed.cover]);
    if (known && placed.primary && known.first_index < rec.first_index) {
      // The backup's own copy is in charge now. The one it moved aside reaches further back than the
      // backup does, so that one goes there, from its new place.
      covered.push(key);
      if (placed.cover && worthBackup(placed.cover)) writes.push([backupQueueKey(coverKey), coverKey]);
    }
    restored.push(e.session_id);
  }
  return { writes, restored, covered, after };
}

function openEntry(seeds: Seeds, pickleKey: Uint8Array, e: BackupEntry): InboundRecord | undefined {
  let s: InboundGroupSession | undefined;
  try {
    const p = parseJSON(unb64(pqc.backupOpen(seeds.backup, seeds.master, e, e.sealed)));
    if (!isObj(p) || p.v !== 1 || p.room_id !== e.room_id || p.session_id !== e.session_id || p.sender_key !== e.sender_key ||
      p.first_index !== e.first_index || !isStr(p.session_key) || !isStr(p.sender_user, 128) || !isStr(p.sender_device, 64)) return undefined;
    s = InboundGroupSession.import(p.session_key);
    if (s.sessionId !== e.session_id || s.firstKnownIndex !== e.first_index) return undefined;
    return { pickle: s.pickle(pickleKey), room_id: e.room_id, sender_user: p.sender_user, sender_device: p.sender_device,
      sender_key: e.sender_key, first_index: s.firstKnownIndex, from_backup: true, ...(p.vouched === undefined ? { verified: true } : { verified: false, vouched: true }) };
  } catch (err) {
    // An entry that does not open is skipped; a module that is not running stops the page,
    // so the cursor does not move past entries never tried.
    if (isTransient(err)) throw err;
    return undefined;
  } finally {
    s?.free();
  }
}

/**
 * Reads the whole key backup into store with the secrets that open this account's identity, and
 * nothing else: no device is made, signed or listed, and nothing is written to the server. For
 * reading history without setting this browser up (export/). `patient` runs each request,
 * so the caller can wait out a busy server. False when the account has no identity.
 */
export async function readKeyBackup(userId: string, server: Pick<IdentityServer, 'getMaster' | 'getBackup'>, store: HistoryStore, secrets: KeyringWrapSecrets,
  patient: <T>(ask: () => Promise<T>) => Promise<T>): Promise<boolean> {
  const { tenant_id, master } = await patient(() => server.getMaster());
  if (!master) return false;
  const seeds = openOwnSeeds(userId, tenant_id, master, secrets, unlockRefusal());
  const pickleKey = await store.pickleKey();
  let after: BackupCursor = { room_id: '', sender_key: '', session_id: '' };
  for (let seen = 0; seen < BACKUP_MAX_SESSIONS;) {
    const from = after;
    const page = await patient(() => server.getBackup(master.version, from));
    const opened = await openBackupPage(store, pickleKey, seeds, page.sessions, from);
    await store.write(opened.writes);
    after = opened.after;
    seen += page.sessions.length;
    if (!page.more || page.sessions.length === 0) break;
  }
  return true;
}

export interface IdentityContext {
  userId: string;
  deviceId: string;
  curve25519: string;
  ed25519: string;
  /** This device's X-Wing public key (E7), which its cross-signature covers. */
  xwing?: string;
  server: IdentityServer;
  store: CryptoStore;
  pickleKey: Uint8Array;
  /** Runs fn under the device's per-user lock (not re-entrant). */
  locked<T>(fn: () => Promise<T>, signal?: AbortSignal): Promise<T>;
  /** Called with the session IDs a restored backup page stored, so waiting messages reopen. */
  onRestored?(sessionIds: string[]): void;
  /** Called when background work (restore, backup) failed for availability and should be retried. */
  onTransient?(): void;
  /** Called when whether the backup refused sessions changes. */
  onBackupState?(full: boolean): void;
  /** Called after each upload of waiting keys: whether it was refused for a reason no retry waits for. */
  onUploadRefused?(refused: boolean): void;
  /** Called once this device stored and listed the identity it took on. */
  onAdopted?(): void;
}

export class Identity {
  private readonly listeners = new Set<() => void>();
  private changed = false;
  private restoring?: Promise<number>;
  private backupGen?: { version: number; generation: number };
  private backupFull?: boolean;
  private readLater?: ReturnType<typeof setTimeout>;

  constructor(private readonly ctx: IdentityContext) {}

  /** Calls fn when this device's identity, a pinned identity or a pending change changes. */
  onChange(fn: () => void): () => void {
    this.listeners.add(fn);
    return () => this.listeners.delete(fn);
  }

  /** The device is closed: nothing is read later. */
  close(): void {
    clearTimeout(this.readLater);
  }

  private notify(): void {
    for (const fn of this.listeners) fn();
  }

  // --- Local secrets, under a key derived from the store's pickle key ---

  private async seedKey(): Promise<CryptoKey> {
    const base = await crypto.subtle.importKey('raw', this.ctx.pickleKey as BufferSource, 'HKDF', false, ['deriveKey']);
    return crypto.subtle.deriveKey(
      { name: 'HKDF', hash: 'SHA-256', salt: new Uint8Array(0), info: new TextEncoder().encode('kymessages.local.v1/identity') },
      base, { name: 'AES-GCM', length: 256 }, false, ['encrypt', 'decrypt'],
    );
  }

  private async sealLocal(tenantId: string, master: OwnMaster, masterSeed: string, backupSeed: string): Promise<LocalIdentity> {
    const iv = crypto.getRandomValues(new Uint8Array(12));
    const ct = await crypto.subtle.encrypt({ name: 'AES-GCM', iv }, await this.seedKey(), new TextEncoder().encode(JSON.stringify({ master: masterSeed, backup: backupSeed })));
    return { tenant_id: tenantId, version: master.version, fingerprint: pqc.fingerprint(master.master_key), master_key: master.master_key, backup_key: master.backup_key.public_key, seeds: { iv, ct } };
  }

  private async seeds(l: LocalIdentity): Promise<Seeds> {
    const pt = await crypto.subtle.decrypt({ name: 'AES-GCM', iv: l.seeds.iv as BufferSource }, await this.seedKey(), l.seeds.ct);
    return JSON.parse(new TextDecoder().decode(pt)) as Seeds;
  }

  /** The identity this browser stores, also while it may not act for it. */
  private stored(): Promise<LocalIdentity | undefined> {
    return this.ctx.store.get<LocalIdentity>(IDENTITY);
  }

  /** The identity this device acts for: none while it is taken off the list (TAKEN_OFF). */
  private async local(): Promise<LocalIdentity | undefined> {
    return (await this.takenOff()) ? undefined : this.stored();
  }

  /** The removal that keeps this device from acting for the identity, if any. */
  private async takenOff(): Promise<TakenOffRecord | undefined> {
    const off = await this.ctx.store.get<TakenOffRecord | null>(TAKEN_OFF);
    return off && off.by !== this.ctx.deviceId ? off : undefined;
  }

  /** The same for the screens; newDevice: the removed ID is still in use, and verifying needs a new one. */
  async removal(): Promise<{ id: string; newDevice: boolean } | undefined> {
    const off = await this.takenOff();
    return off && { id: off.id, newDevice: off.device === this.ctx.deviceId };
  }

  /**
   * Throws TakenOff, and notes it, when the newest list l's identity signed was signed without this
   * device by another of the user's. leaving: this device is taking itself off right now, and whoever
   * was first, it finishes that. One transaction, so callers need no lock.
   */
  private async refuseTakenOff(l: { tenant_id: string; fingerprint: string; version: number }, leaving: boolean): Promise<void> {
    const { deviceId, userId } = this.ctx;
    let off = false;
    let found = false;
    await this.ctx.store.transact([TAKEN_OFF, FORMER, SELF_REMOVED, 'device', listKey(l.tenant_id, userId, l.fingerprint, l.version)], (got) => {
      const [record, former, own, device, mark] = got as [TakenOffRecord | null | undefined, string[] | undefined, SelfRemoved[] | undefined, { device_id: string } | undefined, ListMark | undefined];
      off = !!record && record.by !== deviceId;
      const landed = (own ?? []).filter((r) => r.list && r.list === mark?.list?.signature).map((r) => r.device);
      const mine = landed.length ? selfRemoved(own, landed) : own;
      const writes: [string, unknown][] = landed.length ? [[SELF_REMOVED, mine]] : [];
      if (off || !mark?.removed || mark.fork || device?.device_id !== deviceId) return writes;
      const gone = [...(leaving ? [] : [deviceId]), ...(former ?? [])].find((d) => mark.removed!.includes(d) && !mine?.some((r) => r.device === d && !r.list));
      if (gone === undefined) return writes;
      off = found = true;
      return [...writes, [TAKEN_OFF, { id: crypto.randomUUID(), device: gone } satisfies TakenOffRecord]];
    });
    if (found) this.notify();
    if (off) throw new TakenOff();
  }

  /** Whether this device holds the user's current master key (it is verified). */
  async isVerified(): Promise<boolean> {
    return (await this.local()) !== undefined;
  }

  /**
   * Sets this device's identity aside, never deleting it: a server answer (a bumped version, a
   * restore, no identity at all) cannot destroy the user's last copy of the seeds. It comes back
   * by itself if the server lists that same identity again.
   */
  private async quarantine(l: LocalIdentity): Promise<void> {
    await this.ctx.store.write([[previousKey(l.fingerprint, l.version), l]], [IDENTITY, SIGNED]);
  }

  private async hasQuarantined(): Promise<boolean> {
    return (await this.ctx.store.list('identity:previous:')).length > 0;
  }

  // --- Trust: what the engine shares room keys with ---

  /**
   * userId's master key from a key query, with the devices on its newest signed device list, if
   * this device is verified and the key is validly self-bound in tenantId, has no pending change
   * and matches the pin; undefined otherwise. A mismatch is recorded as a change (pin writes go
   * into writes). A first sight is only proposed, into sights: the caller trusts it after
   * commitFirstSights stored it in the synced pin set. Lock held.
   */
  async trustedMaster(userId: string, rec: unknown, tenantId: string, writes: [string, unknown][], sights: Map<string, string>): Promise<TrustedMaster | undefined> {
    const own = await this.local();
    // An unverified device cannot check anyone: it pins nobody and trusts nobody.
    if (!own || own.tenant_id !== tenantId) return undefined;
    if (!validMaster(rec)) return undefined;
    const k = rec.master_key;
    const s = rec.self_signature;
    if (!memo(['master', tenantId, userId, k, s], () => pqc.verifyMaster(k, tenantId, userId, s))) return undefined;
    const fp = pqc.fingerprint(k);
    if (userId === this.ctx.userId) {
      // The user's own key is pinned by verification itself, never by first sight.
      return own.fingerprint === fp && own.version === rec.version ? this.withList(userId, rec, tenantId) : undefined;
    }
    // A pending change blocks this member until it is accepted, even if the server goes back to
    // serving the old key. A newer verified key replaces the candidate shown, trusted no more.
    const c = await this.ctx.store.get<IdentityChange>(changeKey(userId));
    if (c) {
      if (fp !== c.fingerprint && fp !== c.previous) {
        writes.push([changeKey(userId), { ...c, fingerprint: fp } satisfies IdentityChange]);
        this.changed = true;
      }
      return undefined;
    }
    const pin = await this.ctx.store.get<PinRecord>(pinKey(userId));
    if (!pin) {
      // Not trusted until the synced pin set holds it: another of the user's devices may be
      // pinning a different key for this member right now.
      sights.set(userId, fp);
      return this.withList(userId, rec, tenantId);
    }
    if (pin.fingerprint !== fp) {
      writes.push([changeKey(userId), { user_id: userId, fingerprint: fp, previous: pin.fingerprint } satisfies IdentityChange]);
      this.changed = true;
      return undefined;
    }
    return this.withList(userId, rec, tenantId);
  }

  /**
   * Commits first sights to the synced pin set in one compare-and-swap (a conflict refetches and
   * evaluates the winner) and answers the members whose pin is now exactly the key proposed,
   * with no pending change. A failure commits nothing and throws. Lock held.
   */
  async commitFirstSights(sights: Map<string, string>, server = this.ctx.server): Promise<Set<string>> {
    const ok = new Set<string>();
    if (sights.size === 0) return ok;
    await this.syncPins(sights, undefined, undefined, server);
    for (const [user, fp] of sights) {
      const pin = await this.ctx.store.get<PinRecord>(pinKey(user));
      if (pin?.fingerprint === fp && !(await this.ctx.store.get(changeKey(user)))) ok.add(user);
    }
    return ok;
  }

  /**
   * The devices on rec's signed device list. The newest epoch seen per user and identity version
   * is remembered, so a server serving an older list (one that still names a removed device)
   * gets no device trusted.
   */
  private async withList(userId: string, rec: MasterKeyRecord, tenantId: string): Promise<TrustedMaster> {
    const none: TrustedMaster = { key: rec.master_key, devices: new Set() };
    const fp = pqc.fingerprint(rec.master_key);
    const dl = rec.device_list;
    if (dl !== undefined && !this.signedList(rec.master_key, tenantId, userId, rec.version, dl)) return none;
    // A rolled-back list (one that may still name a removed device), a fork at one epoch, or a
    // missing list after one was seen: no device of this user is trusted; for this device's own
    // current identity it is a rollback/fork verdict the gate must show.
    let seen: 'ok' | 'rollback' | 'fork';
    try {
      seen = await this.observeList(tenantId, userId, fp, rec.version, dl);
    } catch (e) {
      if (e instanceof TakenOff) return none;
      throw e;
    }
    const mark = await this.ctx.store.get<ListMark>(listKey(tenantId, userId, fp, rec.version));
    if (seen !== 'ok') {
      if (userId === this.ctx.userId) {
        const own = await this.local();
        if (own && own.tenant_id === tenantId && own.version === rec.version && own.fingerprint === fp) throw listVerdict(seen);
      }
      // A server that lost the newest list: that one still counts, until the user's device puts it back.
      if (seen === 'fork' || mark?.fork || !mark?.list) return none;
    }
    const ids = seen === 'ok' ? dl?.device_ids : mark?.list?.device_ids;
    return { key: rec.master_key, devices: new Set(ids?.filter((d) => !mark?.removed?.includes(d))), ...(seen === 'ok' && dl ? { listed: new Set(dl.device_ids) } : {}) };
  }

  /** Whether dl is canonical (sorted, distinct) and signed by key for exactly this identity. */
  private signedList(key: Hybrid, tenantId: string, userId: string, version: number, dl: unknown): dl is DeviceList {
    if (!validList(dl)) return false;
    const ids = dl.device_ids;
    if (ids.some((d, i) => i > 0 && ids[i - 1] >= d)) return false;
    return memo(['list', tenantId, userId, String(version), String(dl.epoch), JSON.stringify(ids), key, dl.signature],
      () => pqc.verifyDeviceList(key, tenantId, userId, version, dl.epoch, ids, dl.signature));
  }

  /**
   * Records dl as seen for one identity and says whether it is acceptable: 'ok' when it is the
   * newest seen (or exactly the newest), 'rollback' when older (or missing once one was seen),
   * 'fork' when another list was seen at the same epoch. The mark only rises, in one storage
   * transaction, so a status check and an unlocked sign-out cannot lower it; a list no newer
   * than the mark is checked without a write. TakenOff when the user's own newest list says so.
   */
  private async observeList(tenantId: string, userId: string, fp: string, version: number, dl: DeviceList | undefined, leaving = false): Promise<'ok' | 'rollback' | 'fork'> {
    const own = userId === this.ctx.userId ? [this.ctx.deviceId, ...((await this.ctx.store.get<string[]>(FORMER)) ?? [])] : [];
    const seen = await this.observeMark(listKey(tenantId, userId, fp, version),
      dl && { epoch: dl.epoch, digest: pqc.hash('kymessages.device-list', ...dl.device_ids), list: { device_ids: dl.device_ids, signature: dl.signature } }, own);
    if (seen === 'ok' && userId === this.ctx.userId) await this.refuseTakenOff({ tenant_id: tenantId, fingerprint: fp, version }, leaving);
    return seen;
  }

  /** observeList's mark for any signed list: one epoch and digest per key, only rising. own: this browser's
   * device IDs, whose absence counts after a jump too; it rather asks for one verification too many. */
  private async observeMark(key: string, dl: Omit<ListMark, 'fork' | 'removed'> | undefined, own: string[] = []): Promise<'ok' | 'rollback' | 'fork'> {
    const seen = await this.ctx.store.get<ListMark>(key);
    if (!dl) return seen ? 'rollback' : 'ok';
    const { epoch, digest, list } = dl;
    const next = (cur?: ListMark): ListMark => {
      if (cur && epoch <= cur.epoch) return list && !cur.list && cur.epoch === epoch && cur.digest === digest ? { ...cur, list } : cur;
      if (!list) return { epoch, digest };
      const removed = new Set(cur?.removed);
      for (const d of cur?.list?.device_ids ?? []) if (!list.device_ids.includes(d) && (epoch - cur!.epoch < LIST_JUMP || own.includes(d))) removed.add(d);
      return { epoch, digest, list, removed: [...removed].slice(-REMOVED_MAX) };
    };
    const mark = seen && next(seen) === seen ? seen : (await this.ctx.store.update<ListMark>(key, next))!;
    if (mark.epoch > epoch) return 'rollback';
    if (mark.fork) return 'fork';
    if (mark.digest === digest) return 'ok';
    await this.ctx.store.update<ListMark>(key, (cur) => (cur && cur.epoch === epoch ? { ...cur, fork: true } : cur));
    return 'fork';
  }

  /** The epoch of the newest list of the user's own bot this device has seen, 0 for none. */
  async botEpochSeen(botId: string, tenantId: string): Promise<number> {
    const l = await this.local();
    return l ? (await this.ctx.store.get<ListMark>(botKey(tenantId, botId, this.ctx.userId, l.fingerprint)))?.epoch ?? 0 : 0;
  }

  // --- After a restore of the server from a backup ---

  /**
   * The user's identity as the server shows it. Where the server lost what this device saw of its own
   * identity l, l's newest device list and pin set are put back first: both are signed and numbered,
   * so nothing here rests on the server's word. What it refuses stays as it shows it, and reads as a
   * rollback. TakenOff once this device no longer acts for l.
   */
  private async ownMaster(l: LocalIdentity, server = this.ctx.server): Promise<OwnAnswer> {
    const refused = new Set<'list' | 'pins'>();
    for (let tries = 0; ; tries++) {
      if (await this.takenOff()) throw new TakenOff();
      const got = await server.getMaster();
      const m = got.master;
      if (!m || got.tenant_id !== l.tenant_id || m.version !== l.version || m.master_key !== l.master_key || tries === PUT_BACK_TRIES) return got;
      // Another of the user's devices may put its own back at the same moment. Whichever loses looks
      // again, and goes on as long as the server's is still older than this one's.
      let again = false;
      const back = async (what: 'list' | 'pins', write: () => Promise<void>) => {
        if (refused.has(what)) return;
        try {
          await write();
          again = true;
        } catch (e) {
          if (isTransient(e)) throw e;
          if (e instanceof Conflict) again = true;
          else refused.add(what);
        }
      };
      const mark = await this.ctx.store.get<ListMark>(listKey(l.tenant_id, this.ctx.userId, l.fingerprint, l.version));
      const list = mark && !mark.fork && mark.epoch > (m.device_list?.epoch ?? 0) ? mark.list : undefined;
      if (list) await back('list', () => server.putKeptDeviceList(l.version, { epoch: mark!.epoch, ...list }));
      const pins = await this.ctx.store.get<PinsMark>(pinsMark(l));
      if (typeof pins === 'object' && pins.counter > m.pins.counter) {
        const { master: seed } = await this.seeds(l);
        const signature = pqc.signPinsWrite(seed, l.tenant_id, this.ctx.userId, l.version, pins.counter, pins.sealed);
        await back('pins', () => server.putPins(l.version, m.pins.counter, pins.sealed, signature, pins.counter));
      }
      if (!again) return got;
    }
  }

  /** The write that puts this browser's own identity back, exactly as it was published, where the server
   * lost it: it shows none, or exactly the one that this one replaced. Any other is not this browser's
   * to replace. Undefined when there is nothing to put back. Lock held. */
  private async lostIdentity({ tenant_id: tenantId, master }: OwnAnswer): Promise<MasterPut | undefined> {
    if (await this.takenOff()) return undefined;
    const shown = master?.version ?? 0;
    const rec = await this.ctx.store.get<KeptRecord>(RECORD);
    if (rec?.version !== shown + 1 || rec.tenant_id !== tenantId || (master && master.master_key !== rec.replaced)) return undefined;
    const l = (await this.local()) ?? (await this.ctx.store.get<LocalIdentity>(previousKey(pqc.fingerprint(rec.master_key), rec.version)));
    if (!l || l.tenant_id !== tenantId || l.version !== rec.version || l.master_key !== rec.master_key) return undefined;
    // A new identity has an empty backup and no signature of this device.
    await this.ctx.store.write(await this.backupAll(backupQueueKey), [SIGNED, RESIGNED]);
    return { expected_version: shown, master_key: rec.master_key, self_signature: rec.self_signature, backup_key: rec.backup_key, recovery: rec.recovery };
  }

  /** Puts it back in passing: 'done' is to look again, 'sign-in' that the server wants a fresher one. */
  private async putIdentityBack(shown: OwnAnswer): Promise<'done' | 'sign-in' | undefined> {
    const put = await this.lostIdentity(shown);
    if (!put) return undefined;
    try {
      await this.ctx.server.putMaster(put, true);
    } catch (e) {
      if (isTransient(e)) throw e;
      if (!(e instanceof Conflict)) return (e as { status?: number }).status === 403 ? 'sign-in' : undefined;
    }
    return 'done';
  }

  /** The user asks for it (IdentityStatus putBack): a refusal opens "Confirm it's you", which must not
   * hold the lock. The next status takes the identity on again. */
  async putBack(): Promise<void> {
    const shown = await this.ctx.server.getMaster();
    const put = await this.ctx.locked(() => this.lostIdentity(shown));
    if (put) await this.ctx.server.putMaster(put).catch((e: unknown) => { if (!(e instanceof Conflict)) throw e; });
  }

  /** Keeps the newest identity this browser held. made: the user made this one here, over whatever was
   * there before (replaced), which counts no longer. */
  private async keepRecord(tenant_id: string, m: OwnMaster, made?: MadeHere): Promise<void> {
    const { version, master_key, self_signature, backup_key, recovery } = m;
    const kept = await this.ctx.store.get<KeptRecord>(RECORD);
    if (kept?.tenant_id === tenant_id && (kept.version === version ? kept.master_key === master_key : kept.version > version && !made)) return;
    await this.ctx.store.write([[RECORD, { tenant_id, version, master_key, self_signature, backup_key, recovery, ...made } satisfies KeptRecord]]);
  }

  /** The newest version of the user's identity this browser held in the org, set aside ones included. */
  private async newestHeld(tenantId: string): Promise<number> {
    const kept = await this.ctx.store.get<KeptRecord>(RECORD);
    if (kept?.tenant_id === tenantId) return kept.version;
    const held = [await this.stored(), ...(await this.ctx.store.list<LocalIdentity>('identity:previous:')).map(([, v]) => v)];
    return Math.max(0, ...held.map((h) => (h?.tenant_id === tenantId ? h.version : 0)));
  }

  /** Every checked room key this device holds itself, as entries of the backup queue. */
  private async backupQueue(): Promise<[string, unknown][]> {
    const all = [...(await this.ctx.store.list<InboundRecord>('in:')), ...(await this.ctx.store.list<InboundRecord>('inb:'))];
    return all.filter(([, r]) => worthBackup(r) && !r.from_backup).map(([k]) => [backupQueueKey(k), k]);
  }

  /** The same with the keys that came out of the backup, covers included: a server that was restored may
   * lack those too. */
  private async backupAll(key: (ik: string) => string): Promise<[string, unknown][]> {
    const all = [...(await this.ctx.store.list<InboundRecord>('in:')), ...(await this.ctx.store.list<InboundRecord>('inb:'))];
    return all.filter(([, r]) => worthBackup(r)).map(([k]) => [key(k), k]);
  }

  /** After another restore of the server every room gets a new session for sending, since keys that
   * colleagues had not fetched are gone. The key backup is read again some minutes later, and then gets
   * the keys it lost. Nothing is trusted because of it, and it happens at most once a day. Lock held. */
  private async afterRestore(l: LocalIdentity, restore: number): Promise<void> {
    const last = await this.ctx.store.get<{ restore: number; at: number }>(RESTORED);
    const now = Date.now();
    if (restore === (last?.restore ?? 0) || (last && Math.abs(now - last.at) < DAY_MS)) return;
    const sending = (await this.ctx.store.list('out:')).map(([k]) => k);
    const cursor: RestoreCursor = { ...backupStart(l.version), at: now + Math.floor(Math.random() * RESTORE_SPREAD_MS) };
    await this.ctx.store.write([...(await this.backupAll(refillKey)), [RESTORE, cursor], [RESTORED, { restore, at: now }]], sending);
  }

  /**
   * Runs before every trust check (a send, a room open, a mailbox read), with the lock held: a
   * verified device syncs the pin set first, so no first sight is decided against a stale set.
   * A failed sync fails the check; it never decides trust by itself.
   */
  async beforeTrust(server = this.ctx.server): Promise<void> {
    if (await this.local()) await this.syncPins(undefined, undefined, undefined, server);
  }

  /**
   * Whether device d of userId is on master's device list and carries its cross-signature: over
   * its X-Wing key too (kymessages.device.v3) when the server lists one, so a listed key is
   * always the one the master key vouched for.
   */
  deviceTrusted(master: TrustedMaster, tenantId: string, userId: string, d: SignedDevice): boolean {
    return master.devices.has(d.device_id) && this.crossSigned(master, tenantId, userId, d);
  }

  /** Whether device d of userId carries master's cross-signature, on its device list or not. */
  crossSigned(master: Pick<TrustedMaster, 'key'>, tenantId: string, userId: string, d: SignedDevice): boolean {
    const s = d.master_signature;
    if (!isHybrid(s)) return false;
    const x = d.xwing_key;
    if (x !== undefined) {
      return isStr(x, 4096) && memo(['device.v3', tenantId, userId, d.device_id, d.curve25519, d.ed25519, x, master.key, s],
        () => pqc.verifyDeviceV3(master.key, tenantId, userId, d.device_id, d.curve25519, d.ed25519, x, s));
    }
    return memo(['device', tenantId, userId, d.device_id, d.curve25519, d.ed25519, master.key, s],
      () => pqc.verifyDevice(master.key, tenantId, userId, d.device_id, d.curve25519, d.ed25519, s));
  }

  /**
   * The devices of bot botId that owner (the bot's owner's trusted master key) vouches for, on
   * the newest owner-signed list seen (E4): by device ID, with their keys. A list that is not
   * validly signed, older than one seen (a removal undone), forked, or missing once seen vouches
   * for nothing. A first-seen owner's pin goes into writes when given (staged), else is stored.
   */
  async trustedBot(botId: string, ownerId: string, owner: TrustedMaster, tenantId: string, rec: unknown, writes?: [string, unknown][]): Promise<Map<string, BotDevice>> {
    const none = new Map<string, BotDevice>();
    // A bot's owner is pinned on first sight: the server cannot later name another member, whose
    // valid signature would then vouch for devices of its choosing.
    const pinned = await this.ctx.store.get<string>(botOwnerKey(tenantId, botId));
    if (pinned !== undefined && pinned !== ownerId) return none;
    const fp = pqc.fingerprint(owner.key);
    const valid = validBotList(rec) && rec.owner_id === ownerId;
    if (valid && !memo(['bot', tenantId, ownerId, String(rec.version), botId, String(rec.epoch), JSON.stringify(rec.devices), owner.key, rec.signature],
      () => pqc.verifyBotDevices(owner.key, tenantId, ownerId, rec.version, botId, rec.epoch, rec.devices, rec.signature))) return none;
    // Marked per bot and owner identity: any version of that key, since the list names its version.
    const seen = await this.observeMark(botKey(tenantId, botId, ownerId, fp), valid ? { epoch: rec.epoch, digest: botListDigest(rec.devices) } : undefined);
    if (seen !== 'ok' || !valid) return none;
    if (pinned === undefined) {
      if (writes) writes.push([botOwnerKey(tenantId, botId), ownerId]);
      else await this.ctx.store.write([[botOwnerKey(tenantId, botId), ownerId]]);
    }
    return new Map(rec.devices.map((d) => [d.device_id, d]));
  }

  /**
   * The owner's signature over their bot's devices at epoch (E4), by this device's master key:
   * only a verified device signs, and only for its current identity.
   */
  async signBotDevices(botId: string, epoch: number, devices: BotDevice[]): Promise<{ version: number; signature: Hybrid }> {
    const l = await this.local();
    if (!l) throw new Error('Only a verified device can vouch for a bot.');
    const seeds = await this.seeds(l);
    const sorted = [...devices].sort((a, b) => (a.device_id < b.device_id ? -1 : a.device_id > b.device_id ? 1 : 0));
    return { version: l.version, signature: pqc.signBotDevices(seeds.master, l.tenant_id, this.ctx.userId, l.version, botId, epoch, sorted) };
  }

  /** Records a bot list this device published as seen, so the server cannot show an older one. */
  async publishedBotList(botId: string, tenantId: string, epoch: number, devices: BotDevice[]): Promise<void> {
    const l = await this.local();
    if (!l || l.tenant_id !== tenantId) return;
    await this.observeMark(botKey(tenantId, botId, this.ctx.userId, l.fingerprint), { epoch, digest: botListDigest(devices) });
  }

  /** After trustedMaster's writes are stored: announce changes. */
  afterWrites(): void {
    if (this.changed) {
      this.changed = false;
      this.notify();
    }
  }

  /**
   * KM-2 H3: what the verification screen compares. Own and colleague fingerprints are the
   * pinned ones; none is returned while a change is pending (the change prompt shows instead).
   * verified says the user marked exactly this colleague fingerprint as compared; a later key
   * reads as not verified again. Until D7's key-transparency log, this is the only check of a
   * first-seen key that does not come from the server.
   */
  async colleague(userId: string): Promise<{ own: string; theirs: string; verified: boolean } | undefined> {
    const l = await this.local();
    if (!l) return undefined;
    const pin = await this.ctx.store.get<PinRecord>(pinKey(userId));
    if (!pin || !validPin(pin) || (await this.ctx.store.get(changeKey(userId)))) return undefined;
    return { own: l.fingerprint, theirs: pin.fingerprint, verified: pin.verified === true };
  }

  /**
   * Marks userId's pinned key verified (or not), only if it is still exactly fingerprint. The
   * mark is part of the synced pin set, so the user's other devices see it; it is stored here
   * only once the signed shared write took it.
   */
  markVerified(userId: string, fingerprint: string, verified: boolean): Promise<void> {
    return this.ctx.locked(async () => {
      const c = await this.colleague(userId);
      if (!c || c.theirs !== fingerprint) throw new Error('This key changed; compare it again.');
      try {
        await this.syncPins(new Map(), undefined, { user: userId, fingerprint, verified });
      } finally {
        this.notify();
      }
    });
  }

  changes(): Promise<IdentityChange[]> {
    return this.ctx.store.list<IdentityChange>('mchg:').then((rows) => rows.map(([, v]) => v));
  }

  /**
   * The viewer accepts userId's change from previous to fingerprint, exactly as shown. It syncs
   * the pin set first and checks, on every attempt, that the pending change is exactly that,
   * this device's pin is previous and the shared pin is previous (or already the new key): if
   * another tab or another of the user's devices moved either on, nothing is accepted and the
   * refreshed prompt shows. The pin changes here only once the signed shared write took it.
   */
  acceptChange(userId: string, previous: string, fingerprint: string): Promise<void> {
    return this.ctx.locked(async () => {
      try {
        await this.syncPins(new Map(), { user: userId, previous, fingerprint });
      } finally {
        this.notify();
      }
    });
  }

  /** Whether a change of userId's identity waits for the user to accept it. */
  async changeOpen(userId: string): Promise<boolean> {
    return (await this.ctx.store.get(changeKey(userId))) !== undefined;
  }

  // --- This device's state ---

  /**
   * Whether the user has an identity and this device holds it. A verified device makes sure it
   * is cross-signed and on the device list, resumes a key backup restore and drains its backup
   * queue. A device whose identity the server no longer lists sets its seeds aside, and one that
   * was taken off the list does nothing for it.
   */
  status(): Promise<IdentityStatus> {
    return this.ctx.locked(() => this.checkStatus().catch((e: unknown) => {
      if (e instanceof TakenOff) return this.checkStatus();
      throw e;
    }));
  }

  private async checkStatus(): Promise<IdentityStatus> {
    const off = await this.takenOff();
    const removed = off ? { removed: off.id } : {};
    const kept = await this.stored();
    let l = off ? undefined : kept;
    const own = () => (l ? this.ownMaster(l) : this.ctx.server.getMaster());
    let answer = await own();
    const back = await this.putIdentityBack(answer);
    if (back === 'done') answer = await own();
    const putBack = back === 'sign-in' ? { putBack: true as const } : {};
    const { tenant_id } = answer;
    let { master } = answer;
    if (!master) {
      if (kept) {
        await this.quarantine(kept);
        this.notify();
      }
      return { state: 'none', quarantined: await this.hasQuarantined(), ...putBack, ...removed };
    }
    if (!validMaster(master) || !pqc.verifyMaster(master.master_key, tenant_id, this.ctx.userId, master.self_signature)) {
      throw new Error('The server sent an encryption identity that does not verify');
    }
    const fp = pqc.fingerprint(master.master_key);
    const { version } = master;
    const current = (x?: LocalIdentity) => !!x && x.fingerprint === fp && x.version === version && x.tenant_id === tenant_id;
    if (!l && !off) {
      // The server lists an identity set aside earlier again: take it back.
      const prev = await this.ctx.store.get<LocalIdentity>(previousKey(fp, master.version));
      if (current(prev) && version >= (await this.newestHeld(tenant_id))) {
        await this.ctx.store.write([[IDENTITY, prev]], [previousKey(fp, master.version)]);
        l = prev;
        master = (await own()).master ?? master;
      }
    }
    if (l && current(l)) {
      this.backupGen = { version: master.version, generation: master.backup_generation };
      await this.keepRecord(tenant_id, master);
      await this.afterRestore(l, answer.restore ?? 0);
      let state: 'verified' | 'unchecked' | Rollback['kind'] = 'verified';
      // A cross-signature that cannot be stored now (the network) is retried, not fatal.
      await this.signOwnDevice(l).catch((e: unknown) => {
        if (!isTransient(e)) throw e;
        state = 'unchecked';
        this.later(e);
      });
      // A rolled-back or forked list or pin set is reported, never signed over: re-signing an
      // old roster, or an empty pin set, to get past the mark would bring back what the newer
      // state removed. Resetting the identity is the way out (the UI offers it).
      try {
        if (master.pins.counter < pinsCounter(await this.ctx.store.get<PinsMark>(pinsMark(l)))) throw new Rollback('rollback', 'pin set rolled back');
        // Under the lock: a list another device holds is not waited for here, but retried.
        await this.ensureListed(l, false);
        await this.enrolled(true, l);
      } catch (e) {
        if (isTransient(e)) {
          state = 'unchecked';
          this.later(e);
        } else if (!(e instanceof Rollback)) throw e;
        else state = e.kind;
      }
      await this.catchUp(l);
      // A failed resume keeps its cursor, shows as restoring, and is retried.
      void this.resumeRestore().catch((e: unknown) => this.later(e));
      void this.ctx.locked(() => this.flushBackup(true)).catch((e: unknown) => this.later(e));
      const restoring = (await this.ctx.store.get(RESTORE)) !== undefined;
      const backupFull = (await this.ctx.store.list('bqf:')).length > 0;
      this.backupFull = backupFull;
      return { state, fingerprint: fp, restoring, backupFull };
    }
    if (kept && !current(kept)) {
      await this.quarantine(kept);
      this.notify();
    }
    return { state: 'unverified', fingerprint: fp, quarantined: await this.hasQuarantined(), ...putBack, ...removed };
  }

  /**
   * Resumes a pending key backup restore and drains the backup queue, refused entries included,
   * awaiting both; throws what stopped them. Nothing to do without an identity.
   */
  async drain(): Promise<void> {
    const l = await this.local();
    if (l) await this.drainFor(l).catch((e: unknown) => { if (!(e instanceof TakenOff)) throw e; }); // the status says so
  }

  private async drainFor(l: LocalIdentity): Promise<void> {
    // A cross-signature that failed (a replacement device signing itself) is retried here.
    await this.ctx.locked(() => this.signOwnDevice(l));
    // Unlocked: a listing given up under the lock (another device held the list) waits here. A
    // rollback or fork is a verdict the status reports; the restore and the backup still run.
    let verdict: Rollback | undefined;
    try {
      await this.ensureListed(l);
      await this.enrolled(false, l);
    } catch (e) {
      if (!(e instanceof Rollback)) throw e;
      verdict = e;
    }
    await this.resumeRestore();
    await this.ctx.locked(() => this.flushBackup(true));
    if (verdict) throw verdict;
  }

  /** Tells the UI when whether refused sessions wait changes; nothing is redone. */
  private async backupStateChanged(): Promise<void> {
    const full = (await this.ctx.store.list('bqf:')).length > 0;
    if (full === this.backupFull) return;
    this.backupFull = full;
    this.ctx.onBackupState?.(full);
  }

  /** A failure for availability asks for a retry and is swallowed; anything else is thrown. */
  private unlessTransient(e: unknown): void {
    if (!isTransient(e)) throw e;
    this.later(e);
  }

  /**
   * Once this device is signed and listed after taking on the identity, the enrollment is
   * durable: pending retirements can be signed now (before any backup page is read).
   * Confirmation and removal of ENROLLING run in one per-user lock transaction (reusing the
   * caller's lock when locked is true), bound to the identity/marker that is being confirmed.
   */
  private async enrolled(locked: boolean, expected?: { tenant_id: string; version: number; fingerprint: string }): Promise<void> {
    const run = <T>(fn: () => Promise<T>) => (locked ? fn() : this.ctx.locked(fn));
    try {
      const confirm = async (last = false): Promise<boolean> => {
        const l = await this.local();
        const marker = await this.ctx.store.get<EnrollingRecord | boolean>(ENROLLING);
        const signed = await this.ctx.store.get<{ version: number; device_id: string }>(SIGNED);
        if (!l || !marker || signed?.version !== l.version || signed.device_id !== this.ctx.deviceId) return false;
        if (expected && (l.tenant_id !== expected.tenant_id || l.version !== expected.version || l.fingerprint !== expected.fingerprint)) return false;
        if (typeof marker === 'object' && (marker.tenant_id !== l.tenant_id || marker.version !== l.version || marker.fingerprint !== l.fingerprint)) return false;
        // Confirmed only against the authenticated current master this device holds.
        const { tenant_id, master } = await this.ownMaster(l);
        if (!master || !validMaster(master) || tenant_id !== l.tenant_id || master.version !== l.version ||
          pqc.fingerprint(master.master_key) !== l.fingerprint ||
          !pqc.verifyMaster(master.master_key, tenant_id, this.ctx.userId, master.self_signature)) return false;
        const dl = master.device_list;
        // An unauthenticated list neither confirms nor counts as absence. Once the current master
        // is authenticated, a missing list after an authenticated list was seen IS rollback and
        // keeps the marker; any authenticated list is observed before membership counts.
        if (dl !== undefined && !this.signedList(l.master_key, l.tenant_id, this.ctx.userId, l.version, dl)) return false;
        const seen = await this.observeList(l.tenant_id, this.ctx.userId, l.fingerprint, l.version, dl);
        // A sign-out waits for no lock: it may have published a newer list since this one was read.
        if (seen === 'rollback' && !last) return confirm(true);
        if (seen !== 'ok') throw listVerdict(seen);
        if (!dl || !dl.device_ids.includes(this.ctx.deviceId)) return false;
        // Listed: only now is an earlier removal lifted, unless another came meanwhile.
        await this.ctx.store.update<TakenOffRecord | null>(TAKEN_OFF, (off) => (off?.by === this.ctx.deviceId ? null : off));
        await this.ctx.store.write([], [ENROLLING]);
        return true;
      };
      const confirmed = await run(() => confirm());
      if (confirmed) this.ctx.onAdopted?.();
    } catch (e) {
      // Enrollment already happened; failing to confirm it for availability is retried.
      if (e instanceof Rollback) throw e;
      this.unlessTransient(e);
    }
  }

  /** Background work that failed for availability asks for a retry. */
  private later(e: unknown): void {
    if (isTransient(e)) this.ctx.onTransient?.();
  }

  /**
   * Signs this device once more: the server does not show the signature this device sent it. Once
   * for these device keys, in whichever tab, until signatureSeen; answers whether it did.
   */
  signAgain(): Promise<boolean> {
    return this.ctx.locked(async () => {
      const l = await this.local();
      if (!l) return false;
      const { deviceId, curve25519, ed25519, xwing } = this.ctx;
      const keys = JSON.stringify([l.fingerprint, l.version, deviceId, curve25519, ed25519, xwing]);
      if ((await this.ctx.store.get<string>(RESIGNED)) === keys) return false;
      await this.ctx.store.write([], [SIGNED]);
      await this.signOwnDevice(l);
      await this.ctx.store.write([[RESIGNED, keys]]);
      return true;
    });
  }

  /** The server shows this device as signed: a signature lost later is sent again. */
  async signatureSeen(): Promise<void> {
    if ((await this.ctx.store.get(RESIGNED)) !== undefined) await this.ctx.store.write([], [RESIGNED]);
  }

  /** Records the list l's identity signed, if the server shows one: TakenOff when it says so, no other verdict. */
  private async observeOwn(l: LocalIdentity, { tenant_id, master }: OwnAnswer): Promise<void> {
    const dl = master?.device_list;
    if (tenant_id !== l.tenant_id || master?.version !== l.version || !this.signedList(l.master_key, tenant_id, this.ctx.userId, l.version, dl)) return;
    await this.observeList(tenant_id, this.ctx.userId, l.fingerprint, l.version, dl);
  }

  private async signOwnDevice(l: LocalIdentity): Promise<void> {
    // A device reset keeps the identity but makes a new device ID, which needs its own signature.
    // A device signed before it had an X-Wing key (E7) is signed again, with it.
    const signed = await this.ctx.store.get<{ version: number; device_id: string; xwing?: string }>(SIGNED);
    const { xwing } = this.ctx;
    if (signed?.version === l.version && signed.device_id === this.ctx.deviceId && signed.xwing === xwing) return;
    // Not before the newest list was seen: it may be without this device because another took it off.
    await this.observeOwn(l, await this.ownMaster(l));
    const seeds = await this.seeds(l);
    const { userId, deviceId, curve25519, ed25519 } = this.ctx;
    const sig = xwing
      ? pqc.signDeviceV3(seeds.master, l.tenant_id, userId, deviceId, curve25519, ed25519, xwing)
      : pqc.signDevice(seeds.master, l.tenant_id, userId, deviceId, curve25519, ed25519);
    await this.ctx.server.signDevice(deviceId, l.version, sig, xwing);
    await this.ctx.store.write([[SIGNED, { version: l.version, device_id: deviceId, ...(xwing ? { xwing } : {}) }]]);
  }

  /**
   * Rewrites the signed device list with change applied. The list it starts from must be signed
   * by this device's own master key for exactly this org, user and version, canonical, and not
   * older than (nor a fork of) the newest this device has seen (Rollback otherwise); a missing
   * list is a start only when this device has seen none. The next epoch is reserved for exactly
   * the proposed list before it is signed, so a proposal that loses to another device's is never
   * signed: on a conflict this refetches and applies change to the winner. guard, checked on
   * every attempt before reserving, can call the edit off: an edit that started before the guard
   * turned false either published first (and a later edit sees its result) or loses its
   * reservation and stops. Throws when the identity moved on or the list keeps changing.
   */
  private async editList(l: LocalIdentity, change: (ids: Set<string>) => void, opts: { guard?: () => Promise<boolean>; removing?: string[]; waitHeld?: boolean } = {}): Promise<void> {
    const seeds = await this.seeds(l);
    const user = this.ctx.userId;
    const leaving = opts.removing?.includes(this.ctx.deviceId);
    const started = Date.now();
    let wait = 0;
    for (let attempt = 0; attempt < LIST_ATTEMPTS;) {
      if (wait > 0) await new Promise((r) => setTimeout(r, wait));
      const { tenant_id, master } = await this.ownMaster(l);
      if (!master || tenant_id !== l.tenant_id || master.version !== l.version || pqc.fingerprint(master.master_key) !== l.fingerprint) {
        throw new IdentityMoved('The encryption identity changed; the device list was not edited.');
      }
      const cur = master.device_list;
      if (cur !== undefined && !this.signedList(l.master_key, l.tenant_id, user, l.version, cur)) {
        throw new Error('The server’s device list is not signed by this identity.');
      }
      const seen = await this.observeList(l.tenant_id, user, l.fingerprint, l.version, cur, leaving);
      if (seen !== 'ok') throw listVerdict(seen);
      const ids = new Set(cur?.device_ids ?? []);
      const before = [...ids].join('\n');
      // A device taken off before is back on a list signed after a restore: it goes again.
      const { removed } = (await this.ctx.store.get<ListMark>(listKey(l.tenant_id, user, l.fingerprint, l.version))) ?? {};
      for (const d of removed ?? []) ids.delete(d);
      change(ids);
      const next = [...ids].sort();
      // A removal that changes nothing still publishes: reserving orders it
      // after any edit already holding the list, such as an enrollment of the device removed.
      if (cur && next.join('\n') === before && !opts.removing) return;
      // Checked right before reserving, so an enrollment cannot reserve after a sign-out began.
      if (opts.guard && !(await opts.guard())) return;
      // Not those another device took off first.
      const mine = opts.removing?.filter((d) => !removed?.includes(d)) ?? [];
      const expected = cur?.epoch ?? 0;
      try {
        // The lease is counted from before the request, on the monotonic clock: a grant that
        // arrives late has less left than it says, and one already spent is not signed under.
        // Reserving takes the master key too, so a session without the seed cannot hold the list.
        const digest = pqc.hash('kymessages.device-list', ...next);
        const proof = pqc.signDeviceListReserve(seeds.master, l.tenant_id, user, l.version, expected, digest);
        const asked = performance.now();
        const r = await this.ctx.server.reserveDeviceList(l.version, expected, digest, proof);
        const until = asked + r.expires_in_ms;
        // Signed only once reserved, for the epoch reserved, and never under a reservation known
        // to have lapsed; a lost reservation discards this signature unsent.
        if (performance.now() >= until) throw new Conflict('The reservation lapsed');
        signableCount(r.epoch, expected + 1);
        const signature = pqc.signDeviceList(seeds.master, l.tenant_id, user, l.version, r.epoch, next);
        if (performance.now() >= until) throw new Conflict('The reservation lapsed');
        // Noted before it shows on the list, but this device's own only once the server took it.
        if (mine.length) await this.ctx.store.update<SelfRemoved[]>(SELF_REMOVED, (was) => selfRemoved(was, mine, signature));
        await this.ctx.server.putDeviceList(l.version, expected, r.epoch, next, signature);
        if (mine.length) await this.ctx.store.update<SelfRemoved[]>(SELF_REMOVED, (was) => selfRemoved(was, mine));
        // Finalized: only a list the server took is recorded as seen.
        await this.observeList(l.tenant_id, user, l.fingerprint, l.version, { epoch: r.epoch, device_ids: next, signature }, leaving);
        return;
      } catch (e) {
        if (!(e instanceof Conflict)) throw e;
        if (e.retryInMs !== undefined && opts.waitHeld === false) throw new Transient('Another device is changing the device list');
        if (e.retryInMs !== undefined && Date.now() - started < LIST_WAIT_MAX_MS) {
          // Another device's reservation holds the list: look again shortly (its edit usually
          // lands at once) until it lapses, however long the server's lease.
          wait = Math.min(e.retryInMs + LIST_BACKOFF_MS, LIST_HOLD_POLL_MS);
          continue;
        }
        // The list moved on (or the wait ran out): back off briefly and edit the winner.
        wait = LIST_BACKOFF_MS * 2 ** attempt++;
      }
    }
    throw new Error('The device list kept changing; try again.');
  }

  /** Adds this device to the list unless it is retiring (a sign-out is taking it off), checked
   * right before every reservation so an enrollment in flight cannot undo a sign-out. waitHeld
   * false (under the per-user lock) gives up at once on a list another device holds. */
  private async ensureListed(l: LocalIdentity, waitHeld = true): Promise<void> {
    await this.editList(l, (ids) => ids.add(this.ctx.deviceId), { guard: async () => (await this.ctx.store.get<string>(RETIRING)) !== this.ctx.deviceId, waitHeld });
    const { list } = (await this.ctx.store.get<ListMark>(listKey(l.tenant_id, this.ctx.userId, l.fingerprint, l.version))) ?? {};
    if (list?.device_ids.includes(this.ctx.deviceId) && (await this.ctx.store.get(FORMER)) !== undefined) await this.ctx.store.write([], [FORMER]);
  }

  /**
   * Takes devices off the signed list (this one at sign-out, abandoned ones after) and resolves
   * once the signed removal is stored; throws otherwise. This device marks itself retiring first,
   * so nothing here adds it back. Not under the per-user lock: sign-out must never wait behind
   * another tab's crypto work, and the server's compare-and-swap orders concurrent edits.
   */
  async delist(deviceIds: string[]): Promise<void> {
    if (deviceIds.includes(this.ctx.deviceId)) await this.ctx.store.write([[RETIRING, this.ctx.deviceId]]);
    const l = await this.local();
    if (!l) {
      // With no identity, or none that lists devices, there is nothing to sign away.
      const { master } = await this.ctx.server.getMaster();
      if (!master?.device_list) return;
      throw new CannotList('Only a verified device can change the device list.');
    }
    await this.editList(l, (ids) => deviceIds.forEach((d) => ids.delete(d)), { removing: deviceIds });
    // Said here, whatever the list's number did: after a jump the lists alone show no removal.
    await this.ctx.store.update<ListMark>(listKey(l.tenant_id, this.ctx.userId, l.fingerprint, l.version), (cur) =>
      (cur ? { ...cur, removed: appended(cur.removed, deviceIds) } : cur));
  }

  /**
   * A new identity for the user's first device (or a reset, which colleagues see as an identity
   * change). The version it replaces is read now, so commit never replaces an identity made
   * meanwhile. Nothing is uploaded until commit, which the UI calls only after the user confirms
   * they saved the recovery key; a commit retried after a lost answer is harmless. Where the
   * server lists no identity but this browser held one, only a reset makes another.
   */
  async prepare(reset: boolean, keyring?: KeyringWrapSecrets): Promise<{ recoveryKey: string; commit(): Promise<void> }> {
    const { tenant_id, master: current } = await this.ctx.server.getMaster();
    if (current && !reset) throw new Conflict('This account already has an encryption identity');
    const l = await this.stored();
    const held = [...(l ? [l] : []), ...(await this.ctx.store.list<LocalIdentity>('identity:previous:')).map(([, v]) => v)];
    if (!reset && held.length > 0) throw new Error('This account had an encryption identity in this browser; nothing was changed.');
    // Its version is not signed for this device to check, unless this browser held that identity.
    if (current) signableCount(current.version, Math.max(1, ...held.filter((h) => h.version <= current.version).map((h) => h.version)));
    const expected = current?.version ?? 0;
    const version = expected + 1;
    const user = this.ctx.userId;
    const master = pqc.masterGenerate();
    const backup = pqc.xwingGenerate();
    // Hosted: the keyring's two derived secrets wrap the seeds, so there is no recovery key to show.
    const recovery = keyring ? { key: keyring.master, text: '' } : pqc.recoveryGenerate();
    const backupSecret = keyring?.backup ?? recovery.key;
    const own: OwnMaster = {
      version,
      master_key: master.public_key,
      self_signature: pqc.signMaster(master.seed, tenant_id, user),
      backup_key: { public_key: backup.public, signature: pqc.signBackupKey(master.seed, tenant_id, user, version, backup.public) },
      backup_generation: 0,
      recovery: {
        wrapped_master_key: pqc.recoveryWrap(recovery.key, 'master-key', tenant_id, user, master.seed),
        wrapped_backup_key: pqc.recoveryWrap(backupSecret, 'backup-key', tenant_id, user, backup.seed),
      },
      pins: { counter: 0, sealed: '' },
    };
    // What is uploaded must restore with the key the user is about to save.
    checkOwn(user, tenant_id, own,
      pqc.recoveryUnwrap(recovery.key, 'master-key', tenant_id, user, own.recovery.wrapped_master_key),
      pqc.recoveryUnwrap(backupSecret, 'backup-key', tenant_id, user, own.recovery.wrapped_backup_key),
      master.fingerprint);
    return {
      recoveryKey: recovery.text,
      commit: async () => {
        try {
          const stored = await this.ctx.server.putMaster({ expected_version: expected, master_key: own.master_key, self_signature: own.self_signature, backup_key: own.backup_key, recovery: own.recovery });
          if (stored !== version) throw new Conflict('The encryption identity changed meanwhile');
        } catch (e) {
          // A retry whose first answer was lost finds its own identity already stored.
          if (!(e instanceof Conflict)) throw e;
          const { master: now } = await this.ctx.server.getMaster();
          if (now?.master_key !== own.master_key || now.version !== version) throw e;
        }
        await this.adopt(tenant_id, master.fingerprint, master.seed, backup.seed, undefined, { replaced: current?.master_key });
      },
    };
  }

  /** Verifies this device with the recovery key; returns how many sessions the backup restored. */
  async restore(recoveryText: string): Promise<number> {
    let key: string;
    try {
      key = pqc.recoveryParse(recoveryText);
    } catch {
      throw new Error('That is not a valid recovery key. Check it for typos.');
    }
    return this.restoreWith({ master: key, backup: key }, 'That recovery key does not unlock this account.');
  }

  /** Verifies this device with the keyring's derived secrets (hosted): the master wrap opens
   * under one, the backup wrap under the other, and both must match the published identity. The key
   * alone does not bring back a device that was taken off the list: confirmed names the removal
   * (IdentityStatus removed) its user signed in again for. */
  restoreKeyring(secrets: KeyringWrapSecrets, confirmed?: string): Promise<number> {
    return this.restoreWith(secrets, unlockRefusal(), (off) => off.id === confirmed);
  }

  private async restoreWith(secrets: KeyringWrapSecrets, refusal: string, lifts?: (off: TakenOffRecord) => boolean): Promise<number> {
    const { tenant_id, master } = await this.ctx.server.getMaster();
    if (!master) throw new Error('This account has no encryption identity to restore.');
    const seeds = openOwnSeeds(this.ctx.userId, tenant_id, master, secrets, refusal);
    return this.adopt(tenant_id, pqc.fingerprint(master.master_key), seeds.master, seeds.backup, undefined, undefined, lifts);
  }

  /**
   * Takes the identity on: stores it, signs this device and lists it, syncs pins, then reads the
   * key backup in (resumable, one page per lock) and seals what this device holds to it.
   */
  private async adopt(tenantId: string, fingerprint: string, masterSeed: string, backupSeed: string, abort?: { signal: AbortSignal; late: () => Error | undefined }, made?: MadeHere,
    lifts: (off: TakenOffRecord) => boolean = () => true): Promise<number> {
    // The screen's close and the deadline call this off at any point up to the seed write.
    const stop = () => {
      const timedOut = abort?.late();
      if (timedOut) throw timedOut;
      abort?.signal.throwIfAborted();
    };
    // Everything before the seed write is one sequence under the lock, ending with a fresh read
    // of the identity right before the write. A failure of that sequence for availability
    // releases the lock and runs it again whole (a few times), with the seeds held here: a
    // consumed transfer cannot be consumed again. Nothing after the write is replayed.
    let local: LocalIdentity | undefined;
    for (let attempt = 0; !local; attempt++) {
      stop();
      try {
        local = await this.ctx.locked(async () => {
          // Every verified room key this device already holds goes to the backup too.
          // A new identity has a new, empty backup: what an old one refused is tried again.
          const queue = await this.backupQueue();
          const refused = await this.ctx.store.list<string>('bqf:');
          queue.push(...refused.map(([, ik]): [string, unknown] => [backupQueueKey(ik), ik]));
          // A device ID that was taken off never comes back; its user verifies a new one.
          const off = made ? undefined : await this.takenOff();
          if (off && (off.device === this.ctx.deviceId || !lifts(off))) throw new TakenOff();
          // The identity as published now: its org, master key and the backup key it signed,
          // which the seeds must derive; its backup generation is the one written for.
          const { tenant_id: tenantNow, master: now, restore: restored } = await this.ctx.server.getMaster(abort?.signal);
          if (!now || tenantNow !== tenantId || pqc.fingerprint(now.master_key) !== fingerprint) {
            throw new Error('This account’s encryption identity changed meanwhile. Start again.');
          }
          checkOwn(this.ctx.userId, tenantId, now, masterSeed, backupSeed, fingerprint);
          // This browser's own baseline, checked on every try: another tab may have taken on a
          // newer identity, or another at the same version, which this one never overwrites;
          // an older one (a reset) is replaced as intended. The very same identity (another
          // attempt adopted it) keeps its restore and backup progress.
          const held = await this.local();
          // One made here just now replaces whatever was held: that is what the user asked for.
          if (!made && now.version < (await this.newestHeld(tenantId))) throw new NewerIdentity();
          const same = held?.tenant_id === tenantId && held.version === now.version && held.fingerprint === fingerprint;
          if (!same && held?.tenant_id === tenantId && held.version >= now.version) {
            throw new Error('This browser took on another encryption identity meanwhile. Start again.');
          }
          const next = same ? held : await this.sealLocal(tenantId, now, masterSeed, backupSeed);
          // The last point the screen or its deadline can still call this off.
          stop();
          // The seeds are durable from here: enrollment (signing and listing this device) and
          // the backup read that then fail for availability are finished by the bounded retry.
          const enrolling: EnrollingRecord = { tenant_id: next.tenant_id, version: next.version, fingerprint: next.fingerprint };
          if (!same) {
            // The IDs whose removal this verification answers are done with; the list decides on the others.
            const { removed } = (await this.ctx.store.get<ListMark>(listKey(tenantId, this.ctx.userId, fingerprint, now.version))) ?? {};
            const former = made ? [] : ((await this.ctx.store.get<string[]>(FORMER)) ?? []).filter((d) => !removed?.includes(d));
            await this.ctx.store.write([[IDENTITY, next], [RESTORE, backupStart(next.version)], [WHOLE, { id: wholeMark(next), next: backupStart(next.version) } satisfies WholeRecord], [RESTORED, { restore: restored ?? 0, at: 0 }], [ENROLLING, enrolling], ...queue,
              ...(off ? [[TAKEN_OFF, { ...off, by: this.ctx.deviceId } satisfies TakenOffRecord] as [string, unknown]] : []),
              ...(former.length ? [[FORMER, former] as [string, unknown]] : [])],
            [SIGNED, ...(former.length ? [] : [FORMER]), ...(made ? [TAKEN_OFF] : []), ...refused.map(([k]) => k)]);
          }
          await this.keepRecord(tenantId, now, made);
          this.backupGen = { version: now.version, generation: now.backup_generation };
          return next;
        }, abort?.signal);
      } catch (e) {
        // A deadline that ran out (waiting for the lock too) reads as the pairing's own timeout.
        const timedOut = abort?.late();
        if (timedOut) throw timedOut;
        if (abort?.signal.aborted || !isTransient(e) || attempt >= PAIRING_RETRIES) throw e;
        if (e instanceof PQCUnavailable) {
          await abortable(ensurePQC(), abort?.signal, abort?.late).catch((err: unknown) => {
            if (!(err instanceof PQCUnavailable)) throw err;
          });
        }
        await sleep(PAIRING_POLL_MS, abort?.signal).catch(() => undefined);
      }
    }
    // The seeds are durable from here: availability errors in post-write lock acquisition,
    // signing, listing, backup-state or confirmation use pending/retry handling, while permanent
    // verdicts still propagate and the closing notification always runs.
    try {
      await this.ctx.locked(async () => {
        await this.signOwnDevice(local).catch((e: unknown) => this.unlessTransient(e));
        await this.syncPins().catch((e: unknown) => {
          if (e instanceof Rollback) throw e;
          this.later(e);
        });
      }).catch((e: unknown) => this.unlessTransient(e));
      // Outside the lock: waiting out another device's reservation must not hold every tab.
      await this.ensureListed(local).catch((e: unknown) => this.unlessTransient(e));
      await this.backupStateChanged().catch((e: unknown) => this.unlessTransient(e));
      await this.enrolled(false, local);
    } finally {
      this.notify();
    }
    // The identity is taken on: a backup read that fails for availability now leaves its cursor
    // pending for the retry; it is not a failed verification.
    const restored = await this.resumeRestore().catch((e: unknown) => {
      this.unlessTransient(e);
      return 0;
    });
    await this.ctx.locked(() => this.flushBackup()).catch((e: unknown) => this.later(e));
    return restored;
  }

  // --- Pins shared with the user's other devices ---

  /**
   * Merges this device's pins with the sealed set on the server and writes the result back. A
   * pin never silently changes: a different fingerprint is adopted only as an accepted change
   * from exactly this device's pin, and any other disagreement is kept as a pending change. The
   * counter's high-water mark refuses a rolled-back set (Rollback). sights are first sights to
   * add: each is stored here only once the server took a set holding it, and one another device
   * pinned first wins (this device's key for that member becomes a pending change). Lock held.
   */
  async syncPins(sights: ReadonlyMap<string, string> = new Map(), accept?: { user: string; previous: string; fingerprint: string },
    verify?: { user: string; fingerprint: string; verified: boolean }, server = this.ctx.server): Promise<void> {
    const l = await this.local();
    if (!l) {
      if (accept) throw new Error('Only a verified device can accept an identity change.');
      return;
    }
    const seeds = await this.seeds(l);
    const mark = pinsMark(l);
    for (let attempt = 0; attempt < 3; attempt++) {
      const { tenant_id, master } = await this.ownMaster(l, server);
      if (!master || !validMaster(master) || tenant_id !== l.tenant_id || master.version !== l.version ||
        pqc.fingerprint(master.master_key) !== l.fingerprint ||
        !pqc.verifyMaster(master.master_key, tenant_id, this.ctx.userId, master.self_signature)) {
        throw new IdentityMoved('The encryption identity changed; check this device again.');
      }
      const counter = master.pins.counter;
      if (counter < pinsCounter(await this.ctx.store.get<PinsMark>(mark))) throw new Rollback('rollback', 'The server returned an older pin set than this device has seen.');
      const dl = master.device_list;
      if (dl === undefined || this.signedList(l.master_key, l.tenant_id, this.ctx.userId, l.version, dl)) {
        const seen = await this.observeList(l.tenant_id, this.ctx.userId, l.fingerprint, l.version, dl);
        if (seen !== 'ok') throw listVerdict(seen);
      }
      const remote: Record<string, PinRecord> = {};
      if (counter > 0) {
        // A set that does not open is an error, never an empty set: local pins stay as they are.
        const p = parseJSON(unb64(pqc.pinsOpen(seeds.master, l.tenant_id, this.ctx.userId, counter, master.pins.sealed)));
        if (!isObj(p)) throw new Error('The synced pin set does not open.');
        for (const [u, r] of Object.entries(p)) if (validPin(r)) remote[u] = r;
      }
      await this.keepPins(mark, counter, master.pins.sealed);
      const local = new Map((await this.ctx.store.list<PinRecord>('mpin:')).filter(([, v]) => validPin(v)).map(([k, v]) => [k.slice(5), v]));
      const merged: Record<string, PinRecord> = {};
      const writes: [string, unknown][] = [];
      const deletes: string[] = [];
      // KM-2 H3 marks were once device-local (mvfy:<user>): one joins its pin as a change, then goes.
      for (const [k, fp] of await this.ctx.store.list<string>('mvfy:')) {
        const a = local.get(k.slice(5));
        if (a && a.fingerprint === fp && a.vn === undefined) {
          const m: PinRecord = { ...a, verified: true, vn: 1 };
          local.set(k.slice(5), m);
          writes.push([k.replace('mvfy:', 'mpin:'), m]);
        }
        deletes.push(k);
      }
      // First sights become pins only after the server took them (tentative until then).
      const tentative: [string, unknown][] = [];
      for (const [user, fp] of sights) {
        if (user === this.ctx.userId || local.has(user)) continue;
        const r = remote[user];
        if (!r) {
          const pin: PinRecord = { fingerprint: fp, n: 1, accepted: false };
          merged[user] = pin;
          tentative.push([pinKey(user), pin]);
        } else if (r.fingerprint !== fp) {
          // Another device pinned a different key first: that pin stands, this one is a change.
          writes.push([changeKey(user), { user_id: user, fingerprint: fp, previous: r.fingerprint } satisfies IdentityChange]);
          this.changed = true;
        }
      }
      for (const user of new Set([...local.keys(), ...Object.keys(remote)])) {
        if (user === this.ctx.userId) continue;
        const a = local.get(user);
        const r = remote[user];
        if (!a || !r) {
          merged[user] = (a ?? r)!;
          if (!a) writes.push([pinKey(user), r]);
          continue;
        }
        if (a.fingerprint === r.fingerprint) {
          const newer = r.n > a.n ? r : a;
          // The newer mark wins; two different marks at one count read as not verified.
          const av = a.vn ?? 0;
          const rv = r.vn ?? 0;
          const v = av === rv ? a.verified === true && r.verified === true : (av > rv ? a : r).verified === true;
          const m: PinRecord = { fingerprint: a.fingerprint, n: Math.max(a.n, r.n), accepted: a.accepted || r.accepted, ...(newer.prev ? { prev: newer.prev } : {}),
            ...(av || rv ? { verified: v, vn: Math.max(av, rv) } : {}) };
          merged[user] = m;
          if (canon({ x: m }) !== canon({ x: a })) writes.push([pinKey(user), m]);
          // Agreeing again settles a pending change to this same key.
          if ((await this.ctx.store.get<IdentityChange>(changeKey(user)))?.fingerprint === a.fingerprint) deletes.push(changeKey(user));
          continue;
        }
        if (r.accepted && r.n > a.n && r.prev === a.fingerprint) {
          // Accepted on another of the user's devices, as a change from exactly this pin. A
          // prompt here for that same key is settled; one for yet another key now changes from
          // the new pin, so it is never accepted against the pin it replaced.
          merged[user] = r;
          writes.push([pinKey(user), r]);
          const c = await this.ctx.store.get<IdentityChange>(changeKey(user));
          if (c?.fingerprint === r.fingerprint) deletes.push(changeKey(user));
          else if (c) writes.push([changeKey(user), { ...c, previous: r.fingerprint } satisfies IdentityChange]);
          this.changed = true;
          continue;
        }
        if (a.accepted && a.n > r.n && a.prev === r.fingerprint) {
          // Accepted here, as a change from exactly the synced pin: the set takes ours.
          merged[user] = a;
          continue;
        }
        // Two devices disagree (or a change came over more than one hop): the set keeps its pin,
        // this device keeps its own and a pending change, and the user decides here.
        merged[user] = r;
        const c = await this.ctx.store.get<IdentityChange>(changeKey(user));
        if (!c) {
          writes.push([changeKey(user), { user_id: user, fingerprint: r.fingerprint, previous: a.fingerprint } satisfies IdentityChange]);
          this.changed = true;
        }
      }
      await this.ctx.store.write(writes, deletes);
      if (this.changed || deletes.length > 0) {
        this.changed = false;
        this.notify();
      }
      // An accept is checked against the state just synced, not the one the prompt was drawn
      // from. The shared pin must be exactly the old key (then the new one replaces it) or already
      // the new key (another device accepted it, perhaps over more hops: that record is adopted
      // as it is). Anything else, a missing shared pin included, accepts nothing: this attempt
      // still writes the synced set, so the user retries against a confirmed baseline.
      let accepted: PinRecord | undefined;
      let adopted: PinRecord | undefined;
      let rebased: IdentityChange | undefined;
      let refused = false;
      if (accept) {
        const pin = await this.ctx.store.get<PinRecord>(pinKey(accept.user));
        const c = await this.ctx.store.get<IdentityChange>(changeKey(accept.user));
        const shared = remote[accept.user];
        if (shared?.fingerprint === accept.fingerprint) {
          // Settled already (another device accepted this key): the verified shared record is
          // adopted as it is. A pending change here for yet another key is not what the user
          // clicked: it stays, rebased onto the adopted pin, and the click is refused.
          adopted = shared;
          if (c && c.fingerprint !== accept.fingerprint) {
            rebased = { ...c, previous: shared.fingerprint };
            refused = true;
          }
        } else if (!shared || shared.fingerprint !== accept.previous || pin?.fingerprint !== accept.previous ||
          c?.previous !== accept.previous || c.fingerprint !== accept.fingerprint) {
          refused = true;
        } else {
          accepted = { fingerprint: accept.fingerprint, n: Math.max(pin.n, shared.n) + 1, accepted: true, prev: accept.previous };
          merged[accept.user] = accepted;
        }
      }
      // A mark applies only to exactly the shared pin it was made on, with no change pending.
      let marked: PinRecord | undefined;
      if (verify) {
        const m = merged[verify.user];
        if (!m || m.fingerprint !== verify.fingerprint || (await this.ctx.store.get(changeKey(verify.user)))) throw new Error('This key changed; compare it again.');
        marked = { ...m, verified: verify.verified, vn: (m.vn ?? 0) + 1 };
        merged[verify.user] = marked;
      }
      if (canon(merged) !== canon(remote)) {
        const sealed = pqc.pinsSeal(seeds.master, l.tenant_id, this.ctx.userId, counter + 1, b64(JSON.stringify(merged)));
        const signature = pqc.signPinsWrite(seeds.master, l.tenant_id, this.ctx.userId, l.version, counter + 1, sealed);
        try {
          await server.putPins(l.version, counter, sealed, signature);
        } catch (e) {
          if (!(e instanceof Conflict)) throw e;
          continue; // refetch: the winner's set is merged (and an accept checked) again
        }
        await this.keepPins(mark, counter + 1, sealed);
      }
      // putIfAbsent: a pin another tab stored meanwhile is never overwritten.
      for (const [k, v] of tentative) await this.ctx.store.putIfAbsent(k, v);
      if (verify && marked) await this.ctx.store.write([[pinKey(verify.user), marked]], []);
      const took = accepted ?? adopted;
      if (accept && took) {
        await this.ctx.store.write([[pinKey(accept.user), took], ...(rebased ? [[changeKey(accept.user), rebased] as [string, unknown]] : [])], rebased ? [] : [changeKey(accept.user)]);
      }
      if (refused) throw new Error('This identity changed again. Check the new fingerprint before accepting.');
      return;
    }
    throw new Error('The synced pin set kept changing; try again.');
  }

  /** Keeps the newest pin set seen; the counter only rises. */
  private async keepPins(mark: string, counter: number, sealed: string): Promise<void> {
    await this.ctx.store.update<PinsMark>(mark, (cur) => (cur === undefined || counter > pinsCounter(cur) || (cur === counter && counter > 0) ? { counter, sealed } : cur));
  }

  // --- Key backup ---

  /** The backup generation writes are signed for: cached from the identity, refetched after a
   * conflict (a deletion elsewhere starts a new one, and what it refused is tried again). Every
   * read sees the newest device list too: TakenOff when that is without this device. */
  private async generation(l: LocalIdentity, refetch: boolean): Promise<number> {
    if (!refetch && this.backupGen?.version === l.version) return this.backupGen.generation;
    const shown = await this.ctx.server.getMaster();
    const { tenant_id, master } = shown;
    if (!master || tenant_id !== l.tenant_id || master.version !== l.version) throw new IdentityMoved('The encryption identity changed');
    await this.observeOwn(l, shown);
    const was = this.backupGen?.version === l.version ? this.backupGen.generation : undefined;
    this.backupGen = { version: l.version, generation: master.backup_generation };
    if (was !== undefined && master.backup_generation !== was) {
      const refused = await this.ctx.store.list<string>('bqf:');
      await this.ctx.store.write(refused.map(([, ik]): [string, unknown] => [backupQueueKey(ik), ik]), refused.map(([k]) => k));
    }
    return master.backup_generation;
  }

  /**
   * Seals queued room sessions to the backup key; a bad entry is dropped alone. Entries the
   * server refused for its caps stay queued apart (bqf:), retried with refused (on status) and
   * shown as the backup being full until they fit. Everything stays queued while this device is
   * taken off the list, until the new one is listed (enrolled). Lock held.
   */
  async flushBackup(refused = false): Promise<void> {
    const l = await this.local();
    if (!l || (await this.ctx.store.get(TAKEN_OFF))) {
      this.ctx.onUploadRefused?.(false); // the status says so
      return;
    }
    let queue = await this.ctx.store.list<string>('bq:');
    if (refused) {
      // A session queued afresh while its refused entry waits is sent once: the refused entry
      // stays queued (it is kept until it lands), so its fresh twin goes now.
      const waiting = await this.ctx.store.list<string>('bqf:');
      const held = new Set(waiting.map(([, ik]) => ik));
      const twins = queue.filter(([, ik]) => held.has(ik));
      if (twins.length > 0) await this.ctx.store.write([], twins.map(([k]) => k));
      queue = [...queue.filter(([, ik]) => !held.has(ik)), ...waiting];
    }
    // Entries that waited apart (bqf:) and were not tried now keep a refusal said about them.
    const taken = async () => {
      if (refused || (await this.ctx.store.list('bqf:')).length === 0) this.ctx.onUploadRefused?.(false);
    };
    if (queue.length === 0) return taken();
    try {
      const seeds = await this.seeds(l);
      await this.generation(l, true); // once per flush, before anything is uploaded
      await this.flushBatches(l, seeds, queue);
      await taken();
    } catch (e) {
      // The identity status says these itself.
      const said = e instanceof IdentityMoved || e instanceof Rollback;
      if (said) this.ctx.onUploadRefused?.(false);
      // The keys stay queued, but nothing tries them again soon. A closing device's abort is no answer.
      else if (!isTransient(e) && !(e instanceof DOMException && e.name === 'AbortError')) this.ctx.onUploadRefused?.(true);
      if (!(e instanceof TakenOff)) throw e;
    } finally {
      // What landed is durable even when a later batch failed: the notice follows it.
      await this.backupStateChanged().catch(() => undefined);
    }
  }

  /** flushBackup for everything that waits, also what only waits to be compared with the backup
   * (bqr:): sending a key the backup has changes nothing. Lock held. */
  async finishBackup(): Promise<void> {
    const refill = await this.ctx.store.list<string>('bqr:');
    if (refill.length > 0) await this.ctx.store.write(refill.map(([, ik]): [string, unknown] => [backupQueueKey(ik), ik]), refill.map(([k]) => k));
    await this.flushBackup(true);
  }

  private async flushBatches(l: LocalIdentity, seeds: { master: string; backup: string }, queue: [string, string][]): Promise<void> {
    for (let i = 0; i < queue.length; i += BACKUP_BATCH) {
      const entries: BackupEntry[] = [];
      const keys: [string, string][] = [];
      const done: string[] = [];
      for (const [qk, ik] of queue.slice(i, i + BACKUP_BATCH)) {
        done.push(qk);
        const rec = await this.ctx.store.get<InboundRecord>(ik);
        if (!worthBackup(rec)) continue;
        let s: InboundGroupSession | undefined;
        try {
          s = InboundGroupSession.fromPickle(rec.pickle, this.ctx.pickleKey);
          const ref: BackupRef = { room_id: rec.room_id, sender_key: rec.sender_key, session_id: s.sessionId, first_index: s.firstKnownIndex };
          const payload = { v: 1, ...ref, sender_user: rec.sender_user, sender_device: rec.sender_device, session_key: s.exportAtFirstKnownIndex(), ...(rec.vouched ? { vouched: true } : {}) };
          entries.push({ ...ref, sealed: pqc.backupSeal(l.backup_key, seeds.master, ref, b64(JSON.stringify(payload))) });
          keys.push([qk, ik]);
        } catch (e) {
          // An unavailable module stops the flush with the queue kept; only an unreadable
          // pickle is dropped from it.
          if (isTransient(e)) throw e;
        } finally {
          s?.free();
        }
      }
      const keep: [string, unknown][] = [];
      if (entries.length > 0) {
        const put = async (refetch: boolean) => {
          const gen = await this.generation(l, refetch);
          return this.ctx.server.putBackup(l.version, gen, entries, pqc.signBackupWrite(seeds.master, l.tenant_id, this.ctx.userId, l.version, gen, entries));
        };
        const res = await put(false).catch((e: unknown) => {
          if (e instanceof Conflict) return put(true);
          throw e;
        });
        for (const n of new Set(res.refused)) {
          const k = keys[n];
          if (k) keep.push([backupRefusedKey(k[1]), k[1]]);
        }
      }
      // A refused entry moves to bqf: (or stays there); everything else in the batch is done.
      const kept = new Set(keep.map(([k]) => k));
      await this.ctx.store.write(keep, done.filter((k) => !kept.has(k)));
      // Durable now: the notice follows, even if a later batch stalls.
      await this.backupStateChanged();
    }
  }

  /** Earlier versions stopped reading a backup in at 2,000 keys and kept no note of it, so a browser
   * without the record reads it in once more. A read under way, or due later (afterRestore), goes on
   * as it is: each began at the first key. One whose cursor is gone goes on where it was. */
  private async catchUp(l: LocalIdentity): Promise<void> {
    const { store } = this.ctx;
    const id = wholeMark(l);
    const whole = await store.get<WholeRecord>(WHOLE);
    const known = whole?.id === id;
    if (known && !whole.next) return;
    const cur = await store.get<RestoreCursor>(RESTORE);
    const reading = cur?.version === l.version;
    if (known && reading) return;
    const next = reading ? cur : (known && whole.next) || backupStart(l.version);
    await store.write([[WHOLE, { id, next } satisfies WholeRecord], [RESTORE, next]]);
  }

  /** Reads the rest of the key backup in, if a restore is pending; one restore at a time. */
  private resumeRestore(): Promise<number> {
    this.restoring ??= this.restoreAll().finally(() => {
      this.restoring = undefined;
    });
    return this.restoring;
  }

  // Page by page, each under its own lock, so sends and other tabs are never held for a whole
  // backup. The cursor is stored after every page, so a reload resumes where this stopped.
  private async restoreAll(): Promise<number> {
    let total = 0;
    for (;;) {
      const step = await this.ctx.locked(() => this.restorePage());
      if (!step) return total;
      if (step.wait !== undefined) {
        clearTimeout(this.readLater);
        this.readLater = setTimeout(() => {
          void this.resumeRestore().then(() => this.ctx.locked(() => this.flushBackup())).catch((e: unknown) => this.later(e));
        }, step.wait);
        return total;
      }
      total += step.count;
      if (step.done) {
        this.notify();
        return total;
      }
    }
  }

  private async restorePage(): Promise<{ count: number; done: boolean; wait?: number } | undefined> {
    const l = await this.local();
    if (!l) return undefined;
    const id = wholeMark(l);
    const whole = await this.ctx.store.get<WholeRecord>(WHOLE);
    const known = whole?.id === id;
    const cur = (await this.ctx.store.get<RestoreCursor>(RESTORE)) ?? (known ? whole.next : undefined);
    if (!cur) return undefined;
    if (cur.version !== l.version) {
      await this.ctx.store.write([], [RESTORE]);
      return { count: 0, done: true };
    }
    const wait = (cur.at ?? 0) - Date.now();
    if (wait > 0 && wait <= RESTORE_SPREAD_MS) return { count: 0, done: false, wait };
    const seeds = await this.seeds(l);
    const page = await this.ctx.server.getBackup(l.version, cur.after);
    const { writes, restored, covered, after } = await openBackupPage(this.ctx.store, this.ctx.pickleKey, seeds, page.sessions, cur.after);
    const seen = cur.count + page.sessions.length;
    const done = !page.more || page.sessions.length === 0 || seen >= BACKUP_MAX_SESSIONS;
    const gone = covered.map(refillKey);
    if (done) {
      // What the backup turned out not to have goes into it.
      const rest = (await this.ctx.store.list<string>('bqr:')).filter(([, ik]) => !covered.includes(ik));
      writes.push(...rest.map(([, ik]): [string, unknown] => [backupQueueKey(ik), ik]));
      writes.push([WHOLE, { id } satisfies WholeRecord]);
      gone.push(...rest.map(([k]) => k), RESTORE);
    } else {
      const next: RestoreCursor = { version: cur.version, after, count: seen };
      writes.push([RESTORE, next]);
      // A backup read whole before stays so while it is read again (afterRestore).
      if (!known || whole.next) writes.push([WHOLE, { id, next } satisfies WholeRecord]);
    }
    await this.ctx.store.write(writes, gone);
    if (restored.length > 0) this.ctx.onRestored?.(restored);
    return { count: restored.length, done };
  }

  // --- QR verification ---

  /** On a verified device: opens a pairing and the code to show the new device. */
  async offer(): Promise<PairingOffer> {
    const l = await this.local();
    if (!l) throw new Error('Only a verified device can verify another.');
    const { pairing_id: id, expires_in_ms } = await this.ctx.server.pairingStart(this.ctx.deviceId);
    const { secret, text } = pqc.qrNew(id, l.fingerprint);
    let joined: { key: string; device: string } | undefined;
    return {
      text,
      expiresInMs: expires_in_ms,
      poll: async (signal) => {
        const st = await this.ctx.server.pairingGet(id, signal);
        if (!st.new_device || !st.ephemeral_key) return undefined;
        joined = { key: st.ephemeral_key, device: st.new_device };
        return { code: pqc.comparisonCode(secret, id, st.new_device, st.ephemeral_key), device: st.new_device };
      },
      approve: async (signal) => {
        // Sealed to the very key and device whose code the user compared, never ones fetched
        // afterwards.
        if (!joined) throw new Error('No device has joined yet.');
        const seeds = await this.seeds(l);
        await this.ctx.server.pairingSeal(id, this.ctx.deviceId, pqc.transferSeal(joined.key, secret, id, this.ctx.deviceId, joined.device, seeds.master, seeds.backup), signal);
      },
      // A seal whose answer was lost may still have landed: never take those keys back.
      cancel: () => this.ctx.server.pairingCancel(id, true),
    };
  }

  /** On the new device: joins the pairing a verified device shows as text (QR or copied). */
  async join(text: string): Promise<PairingJoin> {
    let q: { pairing_id: string; secret: string; fingerprint: string };
    try {
      q = pqc.qrParse(text);
    } catch {
      throw new Error(`That is not a verification code from ${names.chat}.`);
    }
    const { tenant_id, master } = await this.ctx.server.getMaster();
    if (!master || !validMaster(master) || !pqc.verifyMaster(master.master_key, tenant_id, this.ctx.userId, master.self_signature) ||
      pqc.fingerprint(master.master_key) !== q.fingerprint) {
      throw new Error('This code belongs to another identity than the one the server lists for you.');
    }
    const eph = pqc.xwingGenerate();
    await this.ctx.server.pairingJoin(q.pairing_id, this.ctx.deviceId, eph.public);
    return {
      code: pqc.comparisonCode(q.secret, q.pairing_id, this.ctx.deviceId, eph.public),
      finish: async (signal) => {
        // Bounded: stops at the pairing's lifetime (the deadline aborts a request in flight too),
        // and after a few failures in a row; a pairing the server no longer has (404) ends it.
        const deadline = new AbortController();
        const timer = setTimeout(() => deadline.abort(new DOMException('The pairing wait ran out', 'TimeoutError')), PAIRING_WAIT_MS);
        const stop = signal ? AbortSignal.any([signal, deadline.signal]) : deadline.signal;
        const late = () => new Error('The other device did not approve in time. Start again.');
        let failures = 0;
        let got: { initiator_device: string; sealed: string } | undefined;
        // The deadline and the screen's signal stay live through the fresh identity read and the
        // adoption's lock, up to the last check before the seeds are written.
        try {
          while (!got) {
            signal?.throwIfAborted();
            if (deadline.signal.aborted) throw late();
            try {
              got = await this.ctx.server.pairingConsume(q.pairing_id, this.ctx.deviceId, stop);
              break;
            } catch (e) {
              signal?.throwIfAborted();
              if (deadline.signal.aborted) throw late();
              if ((e as { status?: number }).status === 404) throw new Error('This verification was cancelled or expired. Start again.');
              if (!(e instanceof Conflict) && ++failures > PAIRING_RETRIES) throw e;
              if (e instanceof Conflict) failures = 0;
            }
            await sleep(PAIRING_POLL_MS, stop).catch(() => undefined);
          }
          const timedOut = () => (deadline.signal.aborted ? late() : undefined);
          let keys: { master_seed: string; backup_seed: string };
          for (let attempt = 0; ; attempt++) {
            signal?.throwIfAborted();
            if (deadline.signal.aborted) throw late();
            try {
              keys = pqc.transferOpen(eph.seed, q.secret, q.pairing_id, got.initiator_device, this.ctx.deviceId, got.sealed);
              break;
            } catch (e) {
              // Only module unavailability is retried (holding the consumed transfer response);
              // bad transfer data fails definitively at once.
              if (!(e instanceof PQCUnavailable)) {
                throw new Error('The keys from the other device did not open. Start again.');
              }
              signal?.throwIfAborted();
              if (deadline.signal.aborted) throw late();
              if (attempt >= PAIRING_RETRIES) throw e;
              try {
                await abortable(ensurePQC(), stop, timedOut);
              } catch (reloadErr) {
                if (!(reloadErr instanceof PQCUnavailable)) throw reloadErr;
                await sleep(PAIRING_POLL_MS, stop).catch(() => undefined);
              }
            }
          }
          // The approval may have taken minutes: adoption reads the identity again right before
          // it writes (its version, backup key and generation as published then) and checks the
          // seeds against that, so nothing stale is adopted.
          return await this.adopt(tenant_id, q.fingerprint, keys.master_seed, keys.backup_seed, { signal: stop, late: timedOut });
        } finally {
          clearTimeout(timer);
        }
      },
      cancel: () => this.ctx.server.pairingCancel(q.pairing_id),
    };
  }
}
