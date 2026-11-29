import { readFileSync } from 'node:fs';
import { describe, expect, it, vi } from 'vitest';

// D11: runs public/sw.js against a fake worker scope and shows what the OS notification says.
async function notify(payload: Record<string, unknown>, chosen: boolean): Promise<string> {
  const handlers: Record<string, (e: unknown) => void> = {};
  const shown: string[] = [];
  const prefs = new Map<string, string>(chosen ? [['/__prefs/notification-room-titles', 'on']] : []);
  const scope = {
    addEventListener: (type: string, fn: (e: unknown) => void) => (handlers[type] = fn),
    clients: { matchAll: async () => [] },
    registration: { showNotification: vi.fn(async (title: string) => void shown.push(title)) },
    location: { origin: 'https://chat.example' },
    skipWaiting: () => undefined,
  };
  const caches = { open: async () => ({ match: async (k: string) => (prefs.has(k) ? new Response(prefs.get(k)) : undefined) }), keys: async () => [] };
  new Function('self', 'caches', readFileSync('public/sw.js', 'utf8'))(scope, caches);
  let done: Promise<unknown> = Promise.resolve();
  handlers.push({ data: { json: () => payload, text: () => '' }, waitUntil: (p: Promise<unknown>) => (done = p) });
  await done;
  return shown[0];
}

// What a server before #78 sent: the room's name inside the title.
const oldMessage = { kind: 'message', room_id: 'rm_1', room_name: 'Project Nightjar', sender_name: 'Alice', title: 'Alice in #Project Nightjar', body: 'New message' };
const oldCall = { kind: 'call', room_id: 'rm_1', room_name: 'Project Nightjar', sender_name: 'Alice', title: 'Incoming call in #Project Nightjar', body: 'Alice started a call' };

describe('service worker notification titles (D11)', () => {
  it('names no room unless the user chose it, whatever title the server sent', async () => {
    expect(await notify(oldMessage, false)).toBe('Alice');
    expect(await notify(oldCall, false)).toBe('Incoming call from Alice');
  });

  it('adds the room name once the user chose it', async () => {
    expect(await notify(oldMessage, true)).toBe('Alice in #Project Nightjar');
    expect(await notify(oldCall, true)).toBe('Incoming call from Alice in #Project Nightjar');
  });
});

describe('service worker update', () => {
  it('keeps the notification choice when it clears old caches', async () => {
    const handlers: Record<string, (e: unknown) => void> = {};
    const deleted: string[] = [];
    const scope = { addEventListener: (t: string, fn: (e: unknown) => void) => (handlers[t] = fn), clients: { claim: () => undefined }, skipWaiting: () => undefined };
    const caches = { keys: async () => ['ky-base-pwa-old', 'kym-prefs'], delete: async (k: string) => void deleted.push(k) };
    new Function('self', 'caches', readFileSync('public/sw.js', 'utf8'))(scope, caches);
    let done: Promise<unknown> = Promise.resolve();
    handlers.activate({ waitUntil: (p: Promise<unknown>) => (done = p) });
    await done;
    expect(deleted).toEqual(['ky-base-pwa-old']);
  });
});
