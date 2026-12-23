/** Why the signed-in app cannot be served for now; false when it can. */
export type Unavailable = false | 'unavailable' | 'org_not_active';

/** Whether `res`, an answer of /api/auth/me, says that the session's organization is not active
 * (suspended, for example). The session stays valid and works again once the organization does. */
export async function isOrgNotActive(res: Response): Promise<boolean> {
  if (res.status !== 403) return false;
  const body: unknown = await res.clone().json().catch(() => null);
  return typeof body === 'object' && body !== null && 'code' in body && body.code === 'org_not_active';
}

/** Asks the server; false when it does not answer. */
export async function orgNotActive(): Promise<boolean> {
  try {
    return await isOrgNotActive(await fetch('/api/auth/me'));
  } catch {
    return false;
  }
}

/** How long to wait before asking again: 30 to 60 seconds. It can take days. */
export const orgRetryMs = () => 30_000 * (1 + Math.random());
