export type KeyringErrorCode = 'continued_without_key' | 'downgrade_refused' | 'binding_expired' | 'seed_missing'
  | 'decrypt_failed' | 'rate_limited' | 'storage_unavailable' | 'invalid_return_to' | 'invalid_authorize_url';
export class KeyringError extends Error { readonly code: KeyringErrorCode; constructor(code: KeyringErrorCode, message?: string); }

/** The app's existing X-Wing WASM. `open` is `xwingOpen(seed, info, aad, packet)`. */
export interface XWingAdapter {
  generate(): Promise<{ seed: Uint8Array; publicKey: Uint8Array }>;
  open(seed: Uint8Array, info: Uint8Array, aad: Uint8Array, packet: Uint8Array): Promise<Uint8Array>;
}
export interface SeedRow { keyring_pk: string; seed: Uint8Array; expiresAt: number }
export interface CachedKek { scope: string[]; keyring_version: string; key_version: number; kek: CryptoKey; cachedAt: number }
export interface KeyringStore {
  putSeed(row: SeedRow): Promise<unknown>;
  getSeed(keyringPk: string): Promise<SeedRow | undefined>;
  deleteSeed(keyringPk: string): Promise<unknown>;
  /** Deletes every seed whose TTL has passed. */
  purgeSeeds(now: number): Promise<unknown>;
  putKek(record: CachedKek): Promise<unknown>;
  getKek(): Promise<CachedKek | undefined>;
  deleteKek(): Promise<unknown>;
}
export interface RawFragment { kh: string | null; kh_pk: string | null; kh_kv: string | null; kh_rv: string | null }
/** The body of the claimed `POST /api/auth/sso/keyring-binding`. */
export interface HandoffBinding { issuer: string; org_id: string; user_id: string; client_id: string; redirect_uri: string; code: string; nonce: string; keyring_pk: string }
export interface WrapContext { app: string; orgId: string; userId: string; purpose: string; keyVersion: number }

export const SEED_TTL_MS: number;
export const RETURN_HASH_KEY: string;
export function encodeBytes(bytes: Uint8Array): string;
export function safeReturnTo(value: string): string;
export function stashReturnTo(value: string, storage?: Pick<Storage, 'setItem' | 'removeItem'>): string;
export function restoreReturnHash(options?: { storage?: Pick<Storage, 'getItem' | 'removeItem'>; location?: Pick<Location, 'pathname' | 'search'>; history?: Pick<History, 'state' | 'replaceState'> }): boolean;
export function beginHandoff(options: { adapter: XWingAdapter; store: KeyringStore; now?: () => number }): Promise<string>;
export function assertAuthorizeUrl(url: string, options: { issuerOrigin: string; keyringPk: string }): string;
export function captureFragment(options?: { location?: Pick<Location, 'hash' | 'pathname' | 'search'>; history?: Pick<History, 'state' | 'replaceState'> }): RawFragment | null;
export function handoffTranscript(binding: HandoffBinding, fragment: { kh_kv: number | string; kh_rv: string }): { info: Uint8Array; aad: Uint8Array };
export function consumeHandoff(options: {
  fragment: RawFragment | null;
  binding: HandoffBinding | null;
  expected: { issuer: string; clientId: string; redirectUri: string };
  adapter: XWingAdapter;
  store: KeyringStore;
  /** Defaults to true. False keeps the new key in memory and clears any older cached key. */
  persistKek?: boolean;
  now?: () => number;
}): Promise<CachedKek>;
export function wipeSeed(store: KeyringStore, keyringPk: string): Promise<unknown>;
export function errorForStatus(status: number): KeyringError | null;
export function loadCachedKek(store: KeyringStore, scope: string[]): Promise<CachedKek | null>;
export function clearCachedKek(store: KeyringStore): Promise<unknown>;
export function openKeyringStore(app: string, idb?: IDBFactory): KeyringStore;
/** `purpose` must be `master` or `backup`; sealEnvelope and openEnvelope refuse those two. */
export function deriveSecret(kek: CryptoKey, ctx: WrapContext): Promise<Uint8Array>;
export function sealEnvelope(kek: CryptoKey, ctx: WrapContext, plaintext: Uint8Array): Promise<Uint8Array>;
export function openEnvelope(kek: CryptoKey, ctx: WrapContext, envelope: Uint8Array): Promise<Uint8Array>;
