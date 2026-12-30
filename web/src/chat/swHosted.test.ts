import { readFileSync } from 'node:fs';
import { describe, expect, it, vi } from 'vitest';
import { hostedWorker } from '../../hostedWorker';

// Runs public/sw.js as the hosted build ships it, and as the self-hosted build does, against a fake
// worker scope. Whatever a push holds, the hosted one shows only its own texts.
const source = readFileSync('public/sw.js', 'utf8');
const HOSTED = hostedWorker(source);
const ORIGIN = 'https://chat.example';

interface Shown { title: string; options: NotificationOptions & { data: { kind: string; roomId: string; url: string } } }

function worker(code: string, windows: object[] = []) {
  const handlers: Record<string, (e: unknown) => void> = {};
  const shown: Shown[] = [];
  const openWindow = vi.fn(async () => undefined);
  const scope = {
    addEventListener: (type: string, fn: (e: unknown) => void) => (handlers[type] = fn),
    clients: { matchAll: async () => windows, openWindow },
    registration: { showNotification: async (title: string, options: Shown['options']) => void shown.push({ title, options }) },
    location: { origin: ORIGIN },
    skipWaiting: () => undefined,
  };
  // The user chose room names in notifications, in a version that still offered it.
  const caches = { open: async () => ({ match: async () => new Response('on') }), keys: async () => [] };
  new Function('self', 'caches', code)(scope, caches);
  const fire = async (type: string, event: object) => {
    let done: Promise<unknown> = Promise.resolve();
    handlers[type]({ ...event, waitUntil: (p: Promise<unknown>) => (done = p) });
    await done;
  };
  return {
    shown, openWindow,
    push: (data: unknown) => fire('push', { data: data === undefined ? null : { json: () => JSON.parse(typeof data === 'string' ? data : JSON.stringify(data)), text: () => String(data) } }),
    click: (data: unknown) => fire('notificationclick', { notification: { close: () => undefined, data } }),
  };
}

const hostile = {
  room_id: 'rm_1', room_name: 'Evil room', sender_name: 'Alice', title: 'Evil title', body: 'Evil text', url: 'https://evil.example/login',
  tag: 'evil-tag', icon: 'https://evil.example/i.png', badge: 'https://evil.example/b.png', image: 'https://evil.example/p.png',
  actions: [{ action: 'evil', title: 'Evil action' }], data: { url: '/evil' }, lang: 'evil', dir: 'rtl', silent: true, vibrate: [1], timestamp: 1,
};
const fixed = (kind: string, roomId: string) => ({
  icon: '/app-icon-192.png', badge: '/app-icon-192.png', tag: roomId ? `kymessages-${kind}-${roomId}` : `kymessages-${kind}`, renotify: true,
  requireInteraction: kind === 'call', data: { kind, roomId, url: roomId ? `/#room=${roomId}` : '/' },
});

describe('hosted notifications', () => {
  it.each([
    ['message', 'New message', fixed('message', 'rm_1')],
    ['call', 'Incoming call from Alice', fixed('call', 'rm_1')],
    ...['invitation', 'mention', 'missed_call', 'Message', '', '__proto__', 7, null, undefined, ['message']].map((k) => [k, 'New notification', fixed('other', '')]),
  ])('takes nothing else from a hostile push of kind %j', async (kind, title, options) => {
    const w = worker(HOSTED);
    await w.push({ ...hostile, kind });
    // toEqual on the whole call: no body, image, action or other field may be there.
    expect(w.shown).toStrictEqual([{ title, options }]);
  });

  it.each([['no data', undefined], ['text', 'Evil text'], ['a string', '"Evil text"'], ['null', 'null'], ['a list', '["message"]']])('shows its own text for %s', async (_, data) => {
    const w = worker(HOSTED);
    await w.push(data);
    expect(w.shown).toStrictEqual([{ title: 'New notification', options: fixed('other', '') }]);
  });

  it.each(['Evil text here', '../evil', 'rm_1&x=1', 'rm_1\n', 'é', 'a'.repeat(129), 7, null])('names no room by %j', async (room_id) => {
    const w = worker(HOSTED);
    await w.push({ ...hostile, kind: 'message', room_id });
    expect(w.shown[0].options).toStrictEqual(fixed('message', ''));
  });

  it.each([
    ['Alice\nPay this invoice', 'Alice Pay this invoice'],
    ['\u202eecilA\u2066\u200b\u0000\ud800', 'ecilA'],
    ['A'.repeat(41), `${'A'.repeat(39)}…`],
    ['A'.repeat(40), 'A'.repeat(40)],
    ['😀'.repeat(50), `${'😀'.repeat(39)}…`],
    ['A'.repeat(100_000), `${'A'.repeat(39)}…`],
  ])('keeps the name of a caller short and on one line: %j', async (sender_name, name) => {
    const w = worker(HOSTED);
    await w.push({ kind: 'call', room_id: 'rm_1', sender_name });
    expect(w.shown[0].title).toBe(`Incoming call from ${name}`);
  });

  it.each(['', ' \n ', '\u200b', undefined, 7, { toString: 'x' }])('leaves out a caller named %j', async (sender_name) => {
    const w = worker(HOSTED);
    await w.push({ kind: 'call', room_id: 'rm_1', sender_name });
    expect(w.shown[0].title).toBe('Incoming call');
  });

  it('opens only its own room address on a click, also for a notification an earlier version showed', async () => {
    for (const url of ['https://evil.example/', '//evil.example', '/api/auth/logout', '/meet/evil']) {
      const w = worker(HOSTED);
      await w.click({ kind: 'message', roomId: 'rm_1', url });
      await w.click({ kind: 'message', roomId: '../evil', url });
      expect(w.openWindow.mock.calls).toEqual([['/#room=rm_1'], ['/']]);
    }
    const client = { url: `${ORIGIN}/`, focus: vi.fn(), postMessage: vi.fn() };
    await worker(HOSTED, [client]).click({ roomId: 'rm_1', url: '/evil' });
    expect(client.postMessage).toHaveBeenCalledWith({ type: 'kymessages.navigate', roomId: 'rm_1', url: '/#room=rm_1' });
  });

  it('says nothing about a message in the room on screen, but does ring', async () => {
    const w = worker(HOSTED, [{ url: `${ORIGIN}/#room=rm_1`, focused: true, visibilityState: 'visible' }]);
    await w.push({ kind: 'message', room_id: 'rm_1' });
    expect(w.shown).toEqual([]);
    await w.push({ kind: 'call', room_id: 'rm_1' });
    expect(w.shown).toHaveLength(1);
  });
});

describe('self-hosted notifications', () => {
  it('stay as they are', async () => {
    const w = worker(source);
    await w.push({ kind: 'message', room_id: 'rm_1', room_name: 'Ops', sender_name: 'Alice', body: 'New message', url: '/#room=rm_1' });
    await w.push({ kind: 'call', room_id: 'rm_1', room_name: 'Ops', sender_name: 'Alice', body: 'Alice started a call', url: '/#room=rm_1' });
    expect(w.shown).toStrictEqual([
      { title: 'Alice in #Ops', options: { body: 'New message', ...fixed('message', 'rm_1') } },
      { title: 'Incoming call from Alice in #Ops', options: { body: 'Alice started a call', ...fixed('call', 'rm_1') } },
    ]);
  });
});

describe('the hosted build of the worker', () => {
  it('fails when the switch is missing or there twice', () => {
    expect(() => hostedWorker('')).toThrow('exactly one');
    expect(() => hostedWorker(source + source)).toThrow('exactly one');
  });
});
