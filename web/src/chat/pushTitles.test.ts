import { afterEach, describe, expect, it, vi } from 'vitest';
import { roomTitlesInNotifications, setRoomTitlesInNotifications } from './push';

function fakeCaches() {
  const stores = new Map<string, Map<string, string>>();
  return {
    stores,
    open: async (name: string) => {
      const m = stores.get(name) ?? new Map<string, string>();
      stores.set(name, m);
      return {
        match: async (k: string) => (m.has(k) ? new Response(m.get(k)) : undefined),
        put: async (k: string, r: Response) => void m.set(k, await r.text()),
        delete: async (k: string) => m.delete(k),
      };
    },
  };
}

afterEach(() => vi.unstubAllGlobals());

describe('room names in notifications (D11)', () => {
  it('is off until the user chooses it, and the service worker reads the same entry', async () => {
    const c = fakeCaches();
    vi.stubGlobal('caches', c);
    expect(await roomTitlesInNotifications()).toBe(false);
    await setRoomTitlesInNotifications(true);
    expect(await roomTitlesInNotifications()).toBe(true);
    // sw.js reads exactly this cache and key.
    expect(c.stores.get('kym-prefs')?.get('/__prefs/notification-room-titles')).toBe('on');
    await setRoomTitlesInNotifications(false);
    expect(await roomTitlesInNotifications()).toBe(false);
  });

  it('is off where the Cache API is missing', async () => {
    vi.stubGlobal('caches', undefined);
    expect(await roomTitlesInNotifications()).toBe(false);
  });
});
