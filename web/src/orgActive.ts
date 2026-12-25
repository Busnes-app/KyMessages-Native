import { dataMark, mustDelete, sameSignIn, type Mark } from './localData';

/** Why the signed-in app cannot be served for now; false when it can. */
export type Unavailable = false | 'unavailable' | 'org_not_active';

/** Whether `res`, an answer of /api/auth/me, says that the session's organization is not active
 * (suspended, for example). The session stays valid and works again once the organization does. */
export async function isOrgNotActive(res: Response): Promise<boolean> {
  if (res.status !== 403) return false;
  const body: unknown = await res.clone().json().catch(() => null);
  return typeof body === 'object' && body !== null && 'code' in body && body.code === 'org_not_active';
}

/** Why the server refuses this session: its organization is not active, or it is over and what this
 * browser stored goes ('ended') or stays ('expired'). '' while nobody knows, or it is not refused. */
export type SessionState = '' | 'org_not_active' | 'ended' | 'expired';

/** The answer, and what was recorded here (localData) when it was asked: that sign-in is meant. */
export interface SessionAnswer { state: SessionState; mark: Mark }

/** Asks the server; '' when it does not answer. */
export async function sessionState(): Promise<SessionAnswer> {
  const mark = dataMark();
  return { state: await askState(mark), mark };
}

async function askState(mark: Mark): Promise<SessionState> {
  try {
    const res = await fetch('/api/auth/me');
    if (await isOrgNotActive(res)) return 'org_not_active';
    const me: unknown = res.ok ? await res.json() : null;
    if (typeof me !== 'object' || me === null || !('authenticated' in me) || me.authenticated !== false) return '';
    const reason = 'reason' in me ? me.reason : undefined;
    // This browser's new cookie is on its way, or somebody signed in in another tab meanwhile.
    if (reason === 'renewed' || !sameSignIn(mark)) return '';
    return (await mustDelete(reason, res)) ? 'ended' : 'expired';
  } catch {
    return '';
  }
}

/** How long to wait before asking again: 30 to 60 seconds. It can take days. */
export const orgRetryMs = () => 30_000 * (1 + Math.random());
