import { appMark } from '../ky-ui/appmarks';

/** One suite app from `GET /api/v1/suite/apps`: KyIdentity client ID, name and launch URL. */
export interface SuiteApp {
  id: string;
  name: string;
  url: string;
}

/** Chat's own KyIdentity client ID: the rail marks it as the current app. */
const SELF = 'kymessage';

function isSafeAppUrl(url: string): boolean {
  return url.startsWith('https://') || url.startsWith('http://');
}

/** The ky-ui app rail: suite apps this account may open, Chat marked current. Nothing when empty. */
export function AppRail({ apps }: { apps: ReadonlyArray<SuiteApp> }) {
  if (apps.length === 0) return null;
  return (
    <nav className="ky-app-rail" aria-label="Apps">
      <p className="ky-app-rail-label" aria-hidden="true">Apps</p>
      <ul>
        {apps.map((app) => (
          <li key={app.id}>
            <a
              href={app.url}
              title={app.name}
              aria-label={app.name}
              aria-current={app.id === SELF ? 'page' : undefined}
            >
              <img src={appMark(app.id)} width={24} height={24} alt="" />
            </a>
          </li>
        ))}
      </ul>
    </nav>
  );
}

/** Loads the signed-in user's suite apps; returns [] on any failure or malformed answer. */
export async function loadSuiteApps(): Promise<SuiteApp[]> {
  try {
    const resp = await fetch('/api/v1/suite/apps');
    if (!resp.ok) return [];
    const body: unknown = await resp.json();
    if (!body || typeof body !== 'object' || !('apps' in body) || !Array.isArray(body.apps)) return [];
    return body.apps.filter(
      (item): item is SuiteApp =>
        typeof item === 'object' &&
        item !== null &&
        typeof item.id === 'string' && item.id.length > 0 &&
        typeof item.name === 'string' && item.name.length > 0 &&
        typeof item.url === 'string' && isSafeAppUrl(item.url),
    );
  } catch {
    return [];
  }
}
