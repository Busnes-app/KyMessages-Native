/** Boundary checks for admin DTOs: each returns the narrowed value or throws. */
export class InvalidResponse extends Error {
  constructor() { super('Invalid response from the server'); }
}
export function obj(v: unknown): Record<string, unknown> {
  if (typeof v !== 'object' || v === null || Array.isArray(v)) throw new InvalidResponse();
  return v as Record<string, unknown>;
}
export function arr(v: unknown): unknown[] {
  if (!Array.isArray(v)) throw new InvalidResponse();
  return v;
}
export function str(v: unknown, max = 1024): string {
  if (typeof v !== 'string' || v.length > max) throw new InvalidResponse();
  return v;
}
export function bool(v: unknown): boolean {
  if (typeof v !== 'boolean') throw new InvalidResponse();
  return v;
}
export function count(v: unknown): number {
  if (typeof v !== 'number' || !Number.isSafeInteger(v) || v < 0) throw new InvalidResponse();
  return v;
}
export function iso(v: unknown): string {
  const s = str(v, 64);
  if (!Number.isFinite(Date.parse(s))) throw new InvalidResponse();
  return s;
}
export function oneOf<T extends string>(v: unknown, allowed: readonly T[]): T {
  if (typeof v !== 'string' || !(allowed as readonly string[]).includes(v)) throw new InvalidResponse();
  return v as T;
}
/** `f(v)` when the field is present; Go omits empty fields or sends null for them. */
export function opt<T>(v: unknown, f: (v: unknown) => T): T | undefined {
  return v === undefined || v === null ? undefined : f(v);
}

export interface SessionUser { id?: string; username: string; display_name: string; role: string; must_change_password: boolean; org_id?: string; sso_provider?: string; sso_subject?: string }
/** The `user` of /api/auth/me and the sign-in replies. */
export function parseUser(v: unknown): SessionUser {
  const o = obj(v);
  return {
    id: opt(o.id, (v) => str(v, 128)),
    username: str(o.username, 255),
    display_name: opt(o.display_name, str) ?? '',
    role: str(o.role, 32),
    must_change_password: bool(o.must_change_password),
    org_id: opt(o.org_id, (v) => str(v, 64)),
    sso_provider: opt(o.sso_provider, (v) => str(v, 32)),
    sso_subject: opt(o.sso_subject, (v) => str(v, 255)),
  };
}

/** How the session's sign-in handled the keyring handoff (hosted only): `declined` means it owes no key. */
export function parseSessionKeyring(v: unknown): 'expected' | 'declined' | undefined {
  return opt(v, (k) => oneOf(k, ['expected', 'declined'] as const));
}

/** What the server says about the sign-in behind a session (localData.ts). */
export function parseSignIn(v: unknown): { signIn?: string; priorEnded: boolean } {
  const o = obj(v);
  return { signIn: opt(o.sign_in, (s) => str(s, 64)), priorEnded: o.prior_ended === true };
}

export interface SiteSettings { app_name: string; chat_url: string; db_driver?: string; version?: string; sign_in_mode?: 'hosted' | 'email'; keyring?: { issuer: string; client_id: string; redirect_uri: string } }
/** The /api/settings fields the shell uses; the rest is tiered by role and not read here. */
export function parseSettings(v: unknown): SiteSettings {
  const o = obj(v);
  return {
    app_name: str(o.app_name), chat_url: opt(o.chat_url, str) ?? '', db_driver: opt(o.db_driver, (d) => str(d, 32)),
    version: opt(o.version, (d) => str(d, 64)),
    sign_in_mode: opt(o.sign_in_mode, (m) => oneOf(m, ['hosted', 'email'])),
    keyring: opt(o.keyring, (k) => { const r = obj(k); return { issuer: str(r.issuer, 512), client_id: str(r.client_id, 256), redirect_uri: str(r.redirect_uri, 1024) }; }),
  };
}
