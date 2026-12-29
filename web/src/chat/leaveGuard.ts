// Asks before the page is left while something on it exists nowhere else.
const held = new Set<string>();

const warn = (e: BeforeUnloadEvent) => {
  e.preventDefault();
  e.returnValue = ''; // older browsers
};

export function holdPage(key: string): void {
  // Listening only while needed: the listener alone keeps a page out of the back/forward cache.
  if (held.size === 0) window.addEventListener('beforeunload', warn);
  held.add(key);
}

/** What leaving this page would lose. */
export const heldKeys = (): string[] => [...held];

export function releasePage(key: string): void {
  if (held.delete(key) && held.size === 0) window.removeEventListener('beforeunload', warn);
}
