import { afterEach, expect, it, vi } from 'vitest';
import { heldInTabs, holdPage, holdSends, letHoldRunOut, releasePage, releaseSends, sendsHeld } from './leaveGuard';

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
  vi.useFakeTimers({ toFake: ['Date'], now: Date.now() + 2 * 60_000 }); // no timer ran: the page is gone
  expect(sendsHeld()).toBe(false);
  vi.setSystemTime(Date.now() - 24 * 3600_000); // the clock was set back
  expect(sendsHeld()).toBe(false);
  vi.useRealTimers();
  await holdSends();
  releaseSends();
  expect(sendsHeld()).toBe(false);
});

it('stops sends for as long as the sign-out runs, and lets that run out while the person is asked', async () => {
  vi.useFakeTimers({ toFake: ['Date', 'setInterval', 'clearInterval'] });
  const other = await otherTab();
  await holdSends();
  await holdSends(); // looked again: still only one timer to end
  for (let i = 0; i < 20; i++) {
    await vi.advanceTimersByTimeAsync(30_000); // ten minutes without an answer to the logout
    expect(other.sendsHeld()).toBe(true);
  }
  letHoldRunOut();
  expect(other.sendsHeld()).toBe(true);
  await vi.advanceTimersByTimeAsync(2 * 60_000);
  expect(other.sendsHeld()).toBe(false);

  await holdSends(); // after the answer
  releaseSends();
  await vi.advanceTimersByTimeAsync(60_000); // and it is not said again
  expect(other.sendsHeld()).toBe(false);
});

/** The same module as another tab loads it: its own state, the same localStorage. */
async function otherTab() {
  vi.resetModules();
  return import('./leaveGuard');
}

it('leaves the hold of another tab that signs out at the same time', async () => {
  const other = await otherTab();
  await Promise.all([holdSends(), other.holdSends()]);
  other.releaseSends();
  expect([sendsHeld(), other.sendsHeld()]).toEqual([true, true]);
  releaseSends();
  expect([sendsHeld(), other.sendsHeld()]).toEqual([false, false]);
});

it('tells the other tabs without Web Locks too, until the page lets go or is gone', async () => {
  vi.stubGlobal('navigator', {});
  vi.useFakeTimers({ toFake: ['Date', 'setInterval', 'clearInterval'] });
  const other = await otherTab();
  other.holdPage('slow');
  other.holdPage('guest', true); // no sign-out deletes it
  expect(await heldInTabs()).toEqual(['slow']);
  await vi.advanceTimersByTimeAsync(10 * 60_000); // still held
  expect(await heldInTabs()).toEqual(['slow']);
  other.releasePage('slow');
  other.releasePage('guest');
  expect(await heldInTabs()).toEqual([]);
  await vi.advanceTimersByTimeAsync(60_000); // and it is not said again
  expect(await heldInTabs()).toEqual([]);

  other.holdPage('crashed');
  vi.setSystemTime(Date.now() + 3 * 60_000); // no timer ran: the page is gone
  expect(await heldInTabs()).toEqual([]);
  expect(localStorage.length).toBe(0);
  other.releasePage('crashed');
});

it('loads on a plain http page, which has neither randomUUID nor Web Locks, and still counts the other tabs', async () => {
  vi.stubGlobal('navigator', {});
  vi.stubGlobal('crypto', { getRandomValues: crypto.getRandomValues.bind(crypto) });
  const [here, other] = [await otherTab(), await otherTab()];
  other.holdPage('slow');
  expect(await here.heldInTabs()).toEqual(['slow']);
  other.releasePage('slow');
  expect(await here.heldInTabs()).toEqual([]);
});
