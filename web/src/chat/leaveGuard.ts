// Asks before the page is left while something on it exists nowhere else.
const held = new Set<string>();
// The same for the other tabs of this browser, as Web Locks: they end with the page that holds them.
const LOCK = 'kymessages-held:';
const locks = () => (typeof navigator === 'undefined' ? undefined : navigator.locks);
const releases = new Map<string, () => void>();
// Browsers without Web Locks: one localStorage entry for each, with the time it ends unless the page
// says it again. Background pages may run a timer only once a minute.
const HELD_MS = 3 * 60_000;
const HELD_AGAIN_MS = 30_000;
/** This page, among the tabs of this browser: always 32 characters. No randomUUID: a page on plain http has none. */
const PAGE = Array.from(crypto.getRandomValues(new Uint8Array(16)), (b) => b.toString(16).padStart(2, '0')).join('');

/** Notes until when something counts, for every tab. */
function note(name: string, ms: number): void {
  try {
    localStorage.setItem(name, String(Date.now() + ms));
  } catch {
    // No storage: the other tabs do not hear of it.
  }
}

function unnote(name: string): void {
  try {
    localStorage.removeItem(name);
  } catch {
    // As above.
  }
}

/** The names under prefix that still count. Drops those that ran out, or are from before the clock was set back. */
function noted(prefix: string, ms: number): string[] {
  try {
    const names = Array.from({ length: localStorage.length }, (_, i) => localStorage.key(i) ?? '').filter((n) => n.startsWith(prefix));
    return names.filter((n) => {
      const left = Number(localStorage.getItem(n)) - Date.now();
      if (left > 0 && left <= ms) return true;
      localStorage.removeItem(n);
      return false;
    });
  } catch {
    return [];
  }
}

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
  if (!locks()) {
    const name = `${LOCK}${PAGE}:${key}`;
    note(name, HELD_MS);
    const again = setInterval(() => note(name, HELD_MS), HELD_AGAIN_MS);
    releases.set(key, () => { clearInterval(again); unnote(name); });
    return;
  }
  const done = new Promise<void>((r) => releases.set(key, r));
  // Shared: a Retry in one tab never waits for another tab that holds the same message.
  void locks()?.request(LOCK + key, { mode: 'shared' }, () => done).catch(() => undefined);
}

/** What leaving this page would lose. */
export const heldKeys = (): string[] => [...held];

/** What leaving this page or any other tab would lose. */
export async function heldInTabs(): Promise<string[]> {
  if (!locks()) return [...new Set([...held, ...noted(LOCK, HELD_MS).map((n) => n.slice(LOCK.length + PAGE.length + 1))])];
  const all = await locks()!.query();
  const names = [...(all.held ?? []), ...(all.pending ?? [])].map((l) => l.name ?? '');
  return [...new Set([...held, ...names.filter((n) => n.startsWith(LOCK)).map((n) => n.slice(LOCK.length))])];
}

export function releasePage(key: string): void {
  releases.get(key)?.();
  releases.delete(key);
  if (held.delete(key) && held.size === 0) window.removeEventListener('beforeunload', warn);
}

// Every tab of this browser shares the store a sign-out deletes, so none may start a send once the
// last look at it begins. A time, not a flag: a tab that dies during its sign-out blocks nobody for
// long. The tab says it again while its sign-out runs, however long the server takes (see HELD_AGAIN_MS
// for a page in the background). One entry for each tab: two may sign out at once, and one that stops
// ends only its own.
const NO_SENDS = 'kymessages-signing-out:';
const NO_SENDS_MS = 2 * 60_000;
const NO_SENDS_AGAIN_MS = 20_000;
const SETTLE_MS = 100;
let sayingAgain: ReturnType<typeof setInterval> | undefined;

/** Stops new sends in every tab, until releaseSends. Resolves once one that had just begun is held (holdPage) for all to see. */
export async function holdSends(): Promise<void> {
  const say = () => note(NO_SENDS + PAGE, NO_SENDS_MS);
  letHoldRunOut();
  say();
  sayingAgain = setInterval(say, NO_SENDS_AGAIN_MS);
  await new Promise((r) => setTimeout(r, SETTLE_MS));
}

/** While the person is asked, however long that takes: the hold is not said again, so it runs out by
 * itself. Whoever goes on after the answer calls holdSends and looks again. */
export function letHoldRunOut(): void {
  clearInterval(sayingAgain);
  sayingAgain = undefined;
}

/** Ends this tab's hold; another tab's stays. */
export function releaseSends(): void {
  letHoldRunOut();
  unnote(NO_SENDS + PAGE);
}

export const sendsHeld = (): boolean => noted(NO_SENDS, NO_SENDS_MS).length > 0;
