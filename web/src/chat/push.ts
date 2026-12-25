import { deletePushSubscription, registerPushSubscription } from './client';
import type { ChatPushConfig } from './types';

const PREFS_CACHE = 'kym-prefs';

export type PushState =
  | { kind: 'unsupported' }
  | { kind: 'unavailable' }
  | { kind: 'denied' }
  | { kind: 'disabled' }
  | { kind: 'enabled'; endpoint: string };

function isBrowserPushSupported(): boolean {
  return (
    typeof window !== 'undefined' &&
    window.isSecureContext &&
    'serviceWorker' in navigator &&
    'PushManager' in window &&
    'Notification' in window
  );
}

function urlBase64ToUint8Array(base64Url: string): Uint8Array<ArrayBuffer> {
  const padding = '='.repeat((4 - (base64Url.length % 4)) % 4);
  const base64 = (base64Url + padding).replace(/-/g, '+').replace(/_/g, '/');
  const raw = window.atob(base64);
  const buf = new ArrayBuffer(raw.length);
  const out = new Uint8Array(buf);
  for (let i = 0; i < raw.length; i++) {
    out[i] = raw.charCodeAt(i);
  }
  return out;
}

function bytesToBase64Url(buf: ArrayBuffer | null): string {
  if (!buf) return '';
  const bytes = new Uint8Array(buf);
  let binary = '';
  for (let i = 0; i < bytes.length; i++) {
    binary += String.fromCharCode(bytes[i]);
  }
  return window.btoa(binary).replace(/\+/g, '-').replace(/\//g, '_').replace(/=+$/, '');
}

function extractKeys(sub: PushSubscription): { endpoint: string; p256dh: string; auth: string } | null {
  const p256dh = bytesToBase64Url(sub.getKey('p256dh'));
  const auth = bytesToBase64Url(sub.getKey('auth'));
  if (!sub.endpoint || !p256dh || !auth) return null;
  return { endpoint: sub.endpoint, p256dh, auth };
}

async function getReadyRegistration(): Promise<ServiceWorkerRegistration> {
  const existing = await navigator.serviceWorker.getRegistration('/');
  if (!existing) {
    await navigator.serviceWorker.register('/sw.js');
  }
  return navigator.serviceWorker.ready;
}

export async function getBrowserPushState(config: ChatPushConfig): Promise<PushState> {
  if (!isBrowserPushSupported()) return { kind: 'unsupported' };
  if (!config.available || !config.vapid_public_key) return { kind: 'unavailable' };
  if (Notification.permission === 'denied') return { kind: 'denied' };

  try {
    const reg = await navigator.serviceWorker.getRegistration('/');
    if (!reg) return { kind: 'disabled' };
    const sub = await reg.pushManager.getSubscription();
    if (!sub) return { kind: 'disabled' };
    return { kind: 'enabled', endpoint: sub.endpoint };
  } catch {
    return { kind: 'disabled' };
  }
}

function subscriptionMatchesVapidKey(sub: PushSubscription, vapidPublicKey: string): boolean {
  const existingKey = bytesToBase64Url(sub.options.applicationServerKey);
  if (!existingKey) return true;
  return existingKey === vapidPublicKey;
}

async function ensureFreshSubscription(
  reg: ServiceWorkerRegistration,
  vapidPublicKey: string,
): Promise<PushSubscription> {
  const existing = await reg.pushManager.getSubscription();
  if (existing && subscriptionMatchesVapidKey(existing, vapidPublicKey)) {
    return existing;
  }
  if (existing) {
    await existing.unsubscribe().catch(() => {});
  }
  return reg.pushManager.subscribe({
    userVisibleOnly: true,
    applicationServerKey: urlBase64ToUint8Array(vapidPublicKey),
  });
}

/**
 * Quietly re-registers an already-granted browser subscription with the server so
 * a fresh login, restored server, or rotated VAPID key keeps delivering notifications
 * without re-prompting.
 */
export async function syncExistingPushSubscription(config: ChatPushConfig): Promise<PushState> {
  const state = await getBrowserPushState(config);
  if (state.kind !== 'enabled' || !config.vapid_public_key) return state;

  try {
    const reg = await navigator.serviceWorker.getRegistration('/');
    if (!reg) return { kind: 'disabled' };
    const sub = await ensureFreshSubscription(reg, config.vapid_public_key);
    const keys = extractKeys(sub);
    if (!keys) return { kind: 'disabled' };
    await registerPushSubscription(keys);
    return { kind: 'enabled', endpoint: keys.endpoint };
  } catch {
    return state;
  }
}

export async function enableBrowserPush(vapidPublicKey: string): Promise<PushState> {
  if (!isBrowserPushSupported()) return { kind: 'unsupported' };
  if (!vapidPublicKey) return { kind: 'unavailable' };

  const permission =
    Notification.permission === 'granted' ? 'granted' : await Notification.requestPermission();
  if (permission !== 'granted') {
    return permission === 'denied' ? { kind: 'denied' } : { kind: 'disabled' };
  }

  const reg = await getReadyRegistration();
  const sub = await ensureFreshSubscription(reg, vapidPublicKey);
  const keys = extractKeys(sub);
  if (!keys) {
    throw new Error('Browser push subscription did not include encryption keys');
  }
  await registerPushSubscription(keys);
  return { kind: 'enabled', endpoint: keys.endpoint };
}

/** This browser's push endpoint, if it is subscribed. */
export async function browserPushEndpoint(): Promise<string> {
  if (!isBrowserPushSupported()) return '';
  try {
    const reg = await navigator.serviceWorker.getRegistration('/');
    return (await reg?.pushManager.getSubscription())?.endpoint ?? '';
  } catch {
    return '';
  }
}

/** Closes the notifications this app is showing (best-effort; none are sent while it is unavailable). */
export async function closeShownNotifications(): Promise<void> {
  if (typeof navigator === 'undefined' || !('serviceWorker' in navigator)) return;
  try {
    const reg = await navigator.serviceWorker.getRegistration('/');
    for (const n of (await reg?.getNotifications()) ?? []) n.close();
  } catch {
    // Nothing to close, or no access: notifications are only previews of what the page hides.
  }
}

/** Unsubscribes this browser only; the server record goes with sign-out. */
export async function unsubscribeBrowserPush(): Promise<void> {
  if (!isBrowserPushSupported()) return;
  try {
    const reg = await navigator.serviceWorker.getRegistration('/');
    await (await reg?.pushManager.getSubscription())?.unsubscribe();
  } catch {
    // Best-effort: the server no longer delivers to it.
  }
}

const FORGET_MS = 3_000;

/** Everything about notifications that belongs to the person who leaves this browser. Best effort: the
 * service worker and the push service may not answer, and others wait for this. */
export async function forgetNotifications(): Promise<void> {
  await Promise.race([
    Promise.all([
      closeShownNotifications(),
      unsubscribeBrowserPush(),
      typeof caches === 'undefined' ? undefined : caches.delete(PREFS_CACHE).catch(() => false),
    ]),
    new Promise((r) => setTimeout(r, FORGET_MS)),
  ]);
}

export async function disableBrowserPush(): Promise<PushState> {
  if (!isBrowserPushSupported()) return { kind: 'unsupported' };
  try {
    const reg = await navigator.serviceWorker.getRegistration('/');
    const sub = await reg?.pushManager.getSubscription();
    if (sub) {
      const endpoint = sub.endpoint;
      await Promise.allSettled([deletePushSubscription(endpoint), sub.unsubscribe()]);
    }
  } catch {
    // Best-effort unsubscribe.
  }
  return Notification.permission === 'denied' ? { kind: 'denied' } : { kind: 'disabled' };
}

// D11: notifications show no room name unless the user chose that, on this browser. The choice
// sits in the Cache API, which the service worker can read; sw.js uses the same names.
const ROOM_TITLES = '/__prefs/notification-room-titles';

export async function roomTitlesInNotifications(): Promise<boolean> {
  if (typeof caches === 'undefined') return false;
  const r = await (await caches.open(PREFS_CACHE)).match(ROOM_TITLES);
  return (await r?.text()) === 'on';
}

export async function setRoomTitlesInNotifications(on: boolean): Promise<void> {
  if (typeof caches === 'undefined') return;
  const c = await caches.open(PREFS_CACHE);
  if (on) await c.put(ROOM_TITLES, new Response('on'));
  else await c.delete(ROOM_TITLES);
}
