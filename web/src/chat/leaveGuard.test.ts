import { afterEach, expect, it, vi } from 'vitest';
import { heldInTabs, holdPage, holdSends, releasePage, releaseSends, sendsHeld } from './leaveGuard';

afterEach(() => { vi.useRealTimers(); vi.unstubAllGlobals(); localStorage.clear(); });

it('tells the other tabs what only this page holds, for as long as it does', async () => {
  // Web Locks as the browser shares them between tabs.
  const names: string[] = ['kymessages-held:other-tab', 'something-else'];
  vi.stubGlobal('navigator', { locks: {
    request: async (name: string, _: unknown, fn: () => Promise<void>) => {
      names.push(name);
      await fn();
      names.splice(names.indexOf(name), 1);
    },
    query: async () => ({ held: names.map((name) => ({ name })), pending: [] }),
  } });
  holdPage('mine');
  holdPage('mine');
  expect(names.filter((n) => n === 'kymessages-held:mine')).toHaveLength(1);
  expect((await heldInTabs()).sort()).toEqual(['mine', 'other-tab']);
  releasePage('mine');
  await vi.waitFor(async () => expect(await heldInTabs()).toEqual(['other-tab']));
});

it('stops sends for a limited time, so a tab that dies while signing out blocks nobody for long', async () => {
  await holdSends();
  expect(sendsHeld()).toBe(true);
  vi.useFakeTimers({ toFake: ['Date'], now: Date.now() + 60_000 });
  expect(sendsHeld()).toBe(false);
  vi.setSystemTime(Date.now() - 24 * 3600_000); // the clock was set back
  expect(sendsHeld()).toBe(false);
  vi.useRealTimers();
  await holdSends();
  releaseSends();
  expect(sendsHeld()).toBe(false);
});
