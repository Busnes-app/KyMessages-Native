// The hosted build sets this to true (web/hostedWorker.ts).
const HOSTED = false;

const CACHE_NAME = 'ky-base-pwa-busnes-v4';
const ASSETS_TO_CACHE = [
  '/',
  '/index.html',
  '/manifest.json',
];

self.addEventListener('install', (event) => {
  event.waitUntil(
    caches.open(CACHE_NAME).then((cache) => {
      return cache.addAll(ASSETS_TO_CACHE);
    })
  );
  self.skipWaiting();
});

self.addEventListener('activate', (event) => {
  event.waitUntil(
    caches.keys().then((keys) => {
      return Promise.all(
        keys.map((key) => {
          // kym-prefs holds the user's notification choice (D11), not a stale shell.
          if (key !== CACHE_NAME && key !== 'kym-prefs') {
            return caches.delete(key);
          }
        })
      );
    })
  );
  self.clients.claim();
});

self.addEventListener('fetch', (event) => {
  const url = new URL(event.request.url);
  if (event.request.method !== 'GET' || url.origin !== self.location.origin) return;
  const shell = url.pathname === '/' || url.pathname === '/index.html';
  // Allow public shell/assets only, never API, SCIM, SSO or future dynamic routes.
  if (!shell && url.pathname !== '/manifest.json' && !url.pathname.startsWith('/assets/')) return;

  event.respondWith((async () => {
    const cache = await caches.open(CACHE_NAME);
    // HTML must refresh online so a deploy can advance its hashed asset URLs.
    if (!shell) {
      const cached = await cache.match(event.request);
      if (cached) return cached;
    }
    let response;
    try {
      response = await fetch(event.request);
    } catch (error) {
      const cached = await cache.match(event.request);
      if (cached) return cached;
      throw error;
    }
    if (response.status === 200 && response.type === 'basic' && !response.redirected) {
      // Storage/quota failures must not hide a successful network response.
      try { await cache.put(event.request, response.clone()); } catch {}
    }
    return response;
  })());
});

function sanitizeRelativeUrl(raw) {
  if (typeof raw !== 'string') return '/';
  const trimmed = raw.trim();
  if (!trimmed.startsWith('/') || trimmed.startsWith('//')) return '/';
  return trimmed;
}

async function roomTitlesChosen() {
  try {
    const r = await (await caches.open('kym-prefs')).match('/__prefs/notification-room-titles');
    return (await r?.text()) === 'on';
  } catch {
    return false;
  }
}

/** Whether the user is looking at this room now: a message there needs no notification. */
async function watching(roomId) {
  const openClients = await self.clients.matchAll({ type: 'window', includeUncontrolled: true });
  return openClients.some((c) => {
    if (!c.focused || c.visibilityState !== 'visible') return false;
    try {
      const parsed = new URL(c.url);
      const hashMatch = parsed.hash === `#room=${encodeURIComponent(roomId)}` || parsed.hash === `#room=${roomId}`;
      const queryMatch = parsed.searchParams.get('room') === roomId;
      return hashMatch || queryMatch;
    } catch {
      return false;
    }
  });
}

// The hosted app shows only end-to-end encrypted messages, and a push is not one. So nothing in it is
// shown or followed there: each notification comes from this list. A push only picks the entry, names
// a room by an ID of the right form, and gives a caller's name.
const roomIdOf = (v) => (typeof v === 'string' && /^[A-Za-z0-9_-]{1,128}$/.test(v) ? v : '');
const roomUrl = (roomId) => (roomId ? `/#room=${roomId}` : '/');

const MAX_CALLER = 40;
/** A name on one line, without control, direction or other invisible characters, and short. */
function callerName(v) {
  if (typeof v !== 'string') return '';
  const name = [...v.slice(0, 1000).replace(/\s+/gu, ' ').replace(/\p{C}/gu, '').trim()];
  return name.length > MAX_CALLER ? `${name.slice(0, MAX_CALLER - 1).join('').trimEnd()}…` : name.join('');
}

function hostedNotification(payload) {
  const roomId = roomIdOf(payload.room_id);
  const from = callerName(payload.sender_name);
  switch (payload.kind) {
    case 'message':
      return { kind: 'message', roomId, title: 'New message' };
    case 'call':
      return { kind: 'call', roomId, title: from ? `Incoming call from ${from}` : 'Incoming call' };
    default: // a kind this version does not know
      return { kind: 'other', roomId: '', title: 'New notification' };
  }
}

async function showHosted(payload) {
  const { kind, roomId, title } = hostedNotification(payload);
  if (kind === 'message' && roomId && (await watching(roomId))) return;
  await self.registration.showNotification(title, {
    icon: '/app-icon-192.png',
    badge: '/app-icon-192.png',
    tag: roomId ? `kymessages-${kind}-${roomId}` : `kymessages-${kind}`,
    renotify: true,
    requireInteraction: kind === 'call',
    data: { kind, roomId, url: roomUrl(roomId) },
  });
}

self.addEventListener('push', (event) => {
  let payload = {};
  if (event.data) {
    try {
      payload = event.data.json() || {};
    } catch {
      payload = { body: event.data.text() };
    }
  }
  if (HOSTED) {
    event.waitUntil(showHosted(payload));
    return;
  }
  const kind = payload.kind === 'call' ? 'call' : 'message';
  const roomId = typeof payload.room_id === 'string' ? payload.room_id : '';
  // D11: the title is built here from the sender alone, never taken from payload.title (an older
  // server put the room's name in it). The room's name is added only by the user's choice.
  const sender = typeof payload.sender_name === 'string' ? payload.sender_name.trim().slice(0, 100) : '';
  const baseTitle = kind === 'call' ? (sender ? `Incoming call from ${sender}` : 'Incoming call') : sender || 'New message';
  const roomName = typeof payload.room_name === 'string' ? payload.room_name.trim().slice(0, 100) : '';
  const body = typeof payload.body === 'string' && payload.body.trim() ? payload.body.trim() : 'New message';
  const targetUrl = sanitizeRelativeUrl(payload.url || (roomId ? `/#room=${encodeURIComponent(roomId)}` : '/'));

  event.waitUntil((async () => {
    // Skip OS notifications for messages when the user is actively viewing that room.
    if (kind !== 'call' && roomId && (await watching(roomId))) return;

    // D11: the room's name only by the user's choice on this browser (src/chat/push.ts).
    let title = baseTitle;
    if (roomName && (await roomTitlesChosen())) title = `${baseTitle} in #${roomName}`;
    await self.registration.showNotification(title, {
      body,
      icon: '/app-icon-192.png',
      badge: '/app-icon-192.png',
      tag: roomId ? `kymessages-${kind}-${roomId}` : `kymessages-${kind}`,
      renotify: true,
      requireInteraction: kind === 'call',
      data: {
        kind,
        roomId,
        url: targetUrl,
      },
    });
  })());
});

self.addEventListener('notificationclick', (event) => {
  event.notification.close();
  const data = event.notification.data || {};
  const roomId = HOSTED ? roomIdOf(data.roomId) : typeof data.roomId === 'string' ? data.roomId : '';
  // Hosted: also for a notification that an earlier version of this worker showed.
  const safeUrl = HOSTED ? roomUrl(roomId) : sanitizeRelativeUrl(data.url || (roomId ? `/#room=${encodeURIComponent(roomId)}` : '/'));

  event.waitUntil((async () => {
    const windowClients = await self.clients.matchAll({ type: 'window', includeUncontrolled: true });
    for (const client of windowClients) {
      try {
        const parsed = new URL(client.url);
        if (parsed.origin !== self.location.origin) continue;
        await client.focus();
        client.postMessage({ type: 'kymessages.navigate', roomId, url: safeUrl });
        return;
      } catch {
        // Ignore malformed client URLs.
      }
    }
    if (self.clients.openWindow) {
      await self.clients.openWindow(safeUrl);
    }
  })());
});
