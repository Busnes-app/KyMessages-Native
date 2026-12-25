/** Web Locks for tests, one name only: a waiting request can be given up. */
export function stubLocks(): void {
  let last: Promise<unknown> = Promise.resolve();
  const request = (_: string, { signal }: { signal: AbortSignal }, fn: () => Promise<unknown>) => {
    const free = last.catch(() => undefined);
    const turn = Promise.race([free, new Promise((_r, reject) => { signal.addEventListener('abort', () => reject(signal.reason as Error)); })]).then(fn);
    last = Promise.allSettled([free, turn]);
    return turn;
  };
  Object.defineProperty(navigator, 'locks', { configurable: true, value: { request } });
}

export function unstubLocks(): void {
  Reflect.deleteProperty(navigator, 'locks');
}
