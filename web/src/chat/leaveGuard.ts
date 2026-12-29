// Asks before the page is left while something on it exists nowhere else.
const held = new Set<string>();
// The same for the other tabs of this browser, as Web Locks: they end with the page that holds them.
const LOCK = 'kymessages-held:';
const locks = () => (typeof navigator === 'undefined' ? undefined : navigator.locks);
const releases = new Map<string, () => void>();

const warn = (e: BeforeUnloadEvent) => {
  e.preventDefault();
  e.returnValue = ''; // older browsers
};

/** `mine`: only this page asks. Otherwise a sign-out in any tab counts it as an unsent message. */
export function holdPage(key: string, mine = false): void {
  // Listening only while needed: the listener alone keeps a page out of the back/forward cache.
  if (held.size === 0) window.addEventListener('beforeunload', warn);
  held.add(key);
  if (mine || releases.has(key)) return;
  const done = new Promise<void>((r) => releases.set(key, r));
  // Shared: a Retry in one tab never waits for another tab that holds the same message.
  void locks()?.request(LOCK + key, { mode: 'shared' }, () => done).catch(() => undefined);
}

/** What leaving this page would lose. */
export const heldKeys = (): string[] => [...held];

/** What leaving this page or any other tab would lose. */
export async function heldInTabs(): Promise<string[]> {
  const all = await locks()?.query();
  const names = [...(all?.held ?? []), ...(all?.pending ?? [])].map((l) => l.name ?? '');
  return [...new Set([...held, ...names.filter((n) => n.startsWith(LOCK)).map((n) => n.slice(LOCK.length))])];
}

export function releasePage(key: string): void {
  releases.get(key)?.();
  releases.delete(key);
  if (held.delete(key) && held.size === 0) window.removeEventListener('beforeunload', warn);
}

// Every tab of this browser shares the store a sign-out deletes, so none may start a send once the
// last look at it begins. A time, not a flag: a tab that dies during its sign-out blocks nobody for long.
const NO_SENDS = 'kymessages-signing-out';
const NO_SENDS_MS = 60_000;
const SETTLE_MS = 100;

/** Stops new sends in every tab. Resolves once one that had just begun has been written to the store. */
export async function holdSends(): Promise<void> {
  try {
    localStorage.setItem(NO_SENDS, String(Date.now() + NO_SENDS_MS));
  } catch {
    // No storage: then only this tab stops sending.
  }
  await new Promise((r) => setTimeout(r, SETTLE_MS));
}

export function releaseSends(): void {
  try {
    localStorage.removeItem(NO_SENDS);
  } catch {
    // As above.
  }
}

export function sendsHeld(): boolean {
  try {
    const left = Number(localStorage.getItem(NO_SENDS)) - Date.now();
    return left > 0 && left <= NO_SENDS_MS; // not after the clock was set back
  } catch {
    return false;
  }
}
