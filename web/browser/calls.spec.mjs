// E6: a real call between two people in two browser processes, frame-encrypted end to end.
// Each browser makes or verifies its own E3 identity through the real screens; the call key goes
// only over Olm on the `e2ee_key` signal. With those signals dropped on the wire, no video decodes:
// what the server relays is ciphertext, and a receiver plays nothing it cannot open.
import { createHmac } from 'node:crypto';
import { fileURLToPath } from 'node:url';
import { test, expect } from '@playwright/test';
import { ensureEncryption } from './identity.mjs';

const PEOPLE = { admin: 'BrowserUpdated456!', callee: 'CalleeUpdated456!', third: 'ThirdUpdated456!' };

async function login(page, username) {
  await page.goto('/');
  let r = await page.request.post('/api/auth/login', { data: { username, password: PEOPLE[username] } });
  for (let i = 0; i < 3 && r.status() === 429; i++) {
    await page.waitForTimeout(1000 * (Number(r.headers()['retry-after']) || 20));
    r = await page.request.post('/api/auth/login', { data: { username, password: PEOPLE[username] } });
  }
  expect(r.ok()).toBe(true);
  await page.goto('/');
}

async function openRoom(page, name) {
  await expect(page.getByRole('region', { name: 'Conversation' })).toBeVisible();
  await page.getByRole('complementary', { name: 'Workspace and conversations' }).locator('.chat-room-btn', { hasText: name }).first().click();
  // The last buttons of the room's header move the call buttons when they appear.
  await expect(page.getByRole('button', { name: 'Verify a device' })).toBeVisible();
}

const roomLists = /\/api\/v1\/(bootstrap|rooms)$/;

// Everyone in a call. A page trusts the identity it first sees for a colleague, and these accounts
// share rooms from earlier tests: a page that saw one before its owner replaced it would rightly
// refuse the new one's call keys. So no page has a room until everyone's identity is set up.
async function peopleInCall(browserType, browserName, usernames) {
  const people = [];
  try {
    for (const username of usernames) people.push(await person(browserType, browserName, username));
    for (const { context, askedAbout } of people) {
      expect(askedAbout.size, 'people whose keys a page asked for before all identities were set up').toBeLessThanOrEqual(1); // its own
      await context.unroute(roomLists);
    }
    return people;
  } catch (e) {
    for (const { browser } of people) await browser.close();
    throw e;
  }
}

// Has no rooms until peopleInCall lifts that; the test then reloads the page.
async function person(browserType, browserName, username) {
  const browser = await browserType.launch(browserName === 'firefox'
    ? { firefoxUserPrefs: { 'media.navigator.streams.fake': true, 'media.navigator.permission.disabled': true, 'media.peerconnection.ice.obfuscate_host_addresses': false } }
    : { args: ['--use-fake-device-for-media-stream', '--use-fake-ui-for-media-stream', '--disable-features=WebRtcHideLocalIpsWithMdns'] });
  const context = await browser.newContext({
    baseURL: test.info().project.use.baseURL,
    viewport: { width: 1280, height: 900 },
    ...(browserName === 'chromium' ? { permissions: ['camera', 'microphone'] } : {}),
  });
  // A screen to share without a picker: an animated canvas (headless browsers have none).
  await context.addInitScript(() => {
    navigator.mediaDevices.getDisplayMedia = async () => {
      const c = Object.assign(document.createElement('canvas'), { width: 640, height: 360 });
      const g = c.getContext('2d');
      let n = 0;
      setInterval(() => { g.fillStyle = `hsl(${(n += 7) % 360} 70% 50%)`; g.fillRect(0, 0, 640, 360); }, 50);
      return c.captureStream(15);
    };
  });
  await context.route(roomLists, async (route) => {
    if (route.request().method() !== 'GET') return route.continue();
    const response = await route.fetch();
    await route.fulfill({ response, json: { ...(await response.json()), rooms: [] } });
  });
  const askedAbout = new Set();
  context.on('request', (r) => {
    if (r.url().endsWith('/api/v1/keys/query')) for (const id of r.postDataJSON().user_ids) askedAbout.add(id);
  });
  const page = await context.newPage();
  if (process.env.KY_DEBUG_CALL) page.on('console', (m) => console.log(`[${username}] ${m.type()} ${m.text()}`.slice(0, 400)));
  await login(page, username);
  await ensureEncryption(page);
  await page.evaluate(async () => { // the note before a first call was read
    const { user } = await (await fetch('/api/auth/me')).json();
    localStorage.setItem(`kymessages-call-address-told:${user.id}`, '1');
  });
  return { browser, context, page, askedAbout };
}

const remoteCamera = '.ky-call-tile:not(.is-screen) video.ky-call-video:not(.is-mirrored)';
const screenVideo = '.ky-call-tile.is-screen video';

// Screens are left out of the camera check: one's own shared screen is shown unmirrored.
const videoDecodes = (page, selector) => page.locator(selector).evaluateAll((videos) =>
  videos.some((v) => v.videoWidth > 0 && v.currentTime > 0));
const remoteVideoDecodes = (page) => videoDecodes(page, remoteCamera);
const screenDecodes = (page) => videoDecodes(page, screenVideo);

// The camera as one solid colour, so a receiver can tell decrypted video from ciphertext
// decoded as noise (VP8's clear header lets a decoder show frames from either).
const PAINT = [230, 40, 200];
const paintCamera = (context) => context.addInitScript((rgb) => {
  const real = navigator.mediaDevices.getUserMedia.bind(navigator.mediaDevices);
  navigator.mediaDevices.getUserMedia = async (c) => {
    const audio = c?.audio ? await real({ audio: c.audio }) : new MediaStream();
    if (!c?.video) return audio;
    const canvas = Object.assign(document.createElement('canvas'), { width: 320, height: 240 });
    const g = canvas.getContext('2d');
    let n = 0;
    setInterval(() => {
      g.fillStyle = `rgb(${rgb})`;
      g.fillRect(0, 0, 320, 240);
      g.fillStyle = '#000';
      g.fillRect((n += 4) % 300, 0, 8, 8); // keeps frames coming
    }, 50);
    return new MediaStream([...audio.getTracks(), ...canvas.captureStream(15).getVideoTracks()]);
  };
}, PAINT.join(','));

// Whether a remote camera tile shows the painted colour at its centre (VP8 through the SFU can
// shift a channel by 40).
const remoteVideoPainted = (page) => page.evaluate((rgb) =>
  [...document.querySelectorAll('.ky-call-tile:not(.is-screen) video.ky-call-video:not(.is-mirrored)')].some((v) => {
    if (!v.videoWidth) return false;
    const c = Object.assign(document.createElement('canvas'), { width: v.videoWidth, height: v.videoHeight });
    const g = c.getContext('2d');
    g.drawImage(v, 0, 0);
    const px = g.getImageData(c.width >> 1, c.height >> 1, 1, 1).data;
    return rgb.every((x, i) => Math.abs(px[i] - x) < 60);
  }), PAINT);

// RTP arrives before the frame transform, which intentionally drops every frame without keys.
const videoPackets = (page, selector) => page.locator(selector).evaluateAll(async (videos) => {
  const tracks = new Set(videos.flatMap((v) => v.srcObject?.getVideoTracks() ?? []));
  let packets = 0;
  for (const pc of window.callPeerConnections) {
    for (const receiver of pc.getReceivers()) {
      if (!tracks.has(receiver.track)) continue;
      for (const stat of (await receiver.getStats()).values()) {
        if (stat.type === 'inbound-rtp') packets += stat.packetsReceived;
      }
    }
  }
  return packets;
});

async function call(browserType, browserName, dropKeys, join = 'video', paint = false, blocked = false) {
  const [a, b] = await peopleInCall(browserType, browserName, ['admin', 'callee']);
  try {
    if (paint) await paintCamera(a.context);
    if (blocked) {
      // A network that lets no direct link through, and a server that cannot take over.
      await a.context.addInitScript(() => {
        window.RTCPeerConnection = class extends RTCPeerConnection {
          constructor(config) { super({ ...config, iceTransportPolicy: 'relay' }); }
          addIceCandidate() { return Promise.resolve(); }
        };
      });
      for (const context of [a.context, b.context]) {
        await context.addInitScript(() => {
          const send = WebSocket.prototype.send;
          WebSocket.prototype.send = function (data) { if (typeof data !== 'string' || !data.includes('"call.ice_failed"')) send.call(this, data); };
        });
      }
    }
    if (dropKeys) {
      for (const context of [a.context, b.context]) {
        await context.addInitScript(() => {
          window.callPeerConnections = [];
          window.RTCPeerConnection = class extends RTCPeerConnection {
            constructor(...args) {
              super(...args);
              window.callPeerConnections.push(this);
            }
          };
        });
      }
      // A server that withholds call keys: the callee's socket loses every e2ee_key frame, both ways.
      await b.context.addInitScript(() => {
        const keep = (data) => typeof data !== 'string' || !data.includes('"e2ee_key"');
        const send = WebSocket.prototype.send;
        WebSocket.prototype.send = function (data) { if (keep(data)) send.call(this, data); };
        const desc = Object.getOwnPropertyDescriptor(WebSocket.prototype, 'onmessage');
        Object.defineProperty(WebSocket.prototype, 'onmessage', {
          set(fn) {
            desc.set.call(this, fn && ((e) => {
              if (!keep(e.data)) return;
              fn.call(this, e);
              if (typeof e.data !== 'string') return;
              const frame = JSON.parse(e.data);
              if (frame?.t === 'call.signal' && frame.d?.kind === 'offer') window.callOfferSeen = frame.d.call_id;
            }));
          },
          get() { return desc.get.call(this); },
        });
      });
    }
    const users = await (await a.page.request.get('/api/v1/users')).json();
    const callee = (users.users ?? users).find((u) => u.username === 'callee');
    const csrf = (await a.context.cookies()).find((c) => c.name === 'ky_csrf')?.value;
    const name = `E6 call ${test.info().project.name} ${dropKeys ? 'withheld' : blocked ? 'blocked' : 'keyed'} ${join} ${test.info().repeatEachIndex}`;
    const created = await a.page.request.post('/api/v1/rooms', { headers: { 'X-CSRF-Token': csrf }, data: { kind: 'channel', name, member_ids: [callee.id] } });
    expect(created.ok(), await created.text()).toBe(true);

    for (const p of [a.page, b.page]) {
      await p.reload();
      await openRoom(p, name);
      await expect(p.getByTitle('Connection: Live')).toBeVisible();
    }
    await a.page.getByRole('button', { name: 'Video call', exact: true }).click();
    await expect(a.page.locator('.ky-call-encryption')).toHaveText('End-to-end encrypted', { timeout: 15_000 });
    if (dropKeys) {
      // The server publishes the roster before returning the join. Deliver the real offer first.
      await b.page.route('**/calls/join', async (route) => {
        const response = await route.fetch();
        const { call_id } = await response.json();
        await b.page.waitForFunction((id) => window.callOfferSeen === id, call_id, { timeout: 15_000 });
        await route.fulfill({ response });
      }, { times: 1 });
    }
    await b.page.getByRole('button', { name: join === 'video' ? /^Join video call/ : /^Join audio call/ }).click();
    // Withheld keys end the claim on both sides.
    for (const p of dropKeys ? [a.page, b.page] : [b.page]) {
      await expect(p.locator('.ky-call-encryption')).toHaveText(dropKeys ? 'Encryption not ready' : 'End-to-end encrypted', { timeout: 15_000 });
    }
    return { a, b, roomId: (await created.json()).room.id, csrf };
  } catch (e) {
    await a.browser.close();
    await b.browser.close();
    throw e;
  }
}

test.describe('end-to-end encrypted calls', () => {
  test.beforeEach(() => {
    // One Chromium and one Firefox run: each makes two identities and two browsers.
    test.skip(!['light-1280', 'firefox-light-1280'].includes(test.info().project.name));
    test.setTimeout(150_000);
  });

  test('two people see and hear each other through frame encryption', async ({ playwright, browserName }) => {
    const { a, b } = await call(playwright[browserName], browserName, false);
    try {
      await expect.poll(() => remoteVideoDecodes(a.page), { timeout: 30_000 }).toBe(true);
      await expect.poll(() => remoteVideoDecodes(b.page), { timeout: 30_000 }).toBe(true);
      // A shared screen adds a transceiver the callee only meets in a renegotiation offer.
      await a.page.getByRole('button', { name: 'Share', exact: true }).click();
      await expect.poll(() => screenDecodes(b.page), { timeout: 30_000 }).toBe(true);
    } finally {
      await a.browser.close();
      await b.browser.close();
    }
  });

  test('a call that cannot connect ends on both sides and says why', async ({ playwright, browserName }) => {
    const { a, b } = await call(playwright[browserName], browserName, false, 'audio', false, true);
    try {
      await expect(b.page.getByText('Connecting…')).toBeVisible();
      for (const p of [a.page, b.page]) {
        await expect(p.getByRole('alert').filter({ hasText: 'The call could not connect.' })).toBeVisible({ timeout: 40_000 });
        await expect(p.getByRole('button', { name: 'Join again' })).toBeEnabled({ timeout: 15_000 });
        await expect(p.locator('.ky-call-encryption')).toHaveCount(0);
      }
    } finally {
      await a.browser.close();
      await b.browser.close();
    }
  });

  // Peer IDs are time-ordered, so the callee, who joins second, answers: the caller's video
  // arrives on a transceiver the callee only gets from the offer.
  test('an audio-only answerer sees the caller\'s video', async ({ playwright, browserName }) => {
    const { a, b } = await call(playwright[browserName], browserName, false, 'audio', true);
    try {
      await expect.poll(() => remoteVideoPainted(b.page), { timeout: 30_000 }).toBe(true);
      // The callee really sends no video.
      expect(await remoteVideoDecodes(a.page)).toBe(false);
    } finally {
      await a.browser.close();
      await b.browser.close();
    }
  });

  // E6 PR 2: a member-only call on the SFU is frame-encrypted with the members' call keys. A
  // participant the SFU lets in (a valid token, no keys) receives packets but never the picture.
  test('through the SFU, members see each other and the SFU forwards only ciphertext', async ({ playwright, browserName }) => {
    const sfu = process.env.KY_BROWSER_LIVEKIT_URL;
    if (!sfu && process.env.CI) throw new Error('CI runs this with a LiveKit server (KY_BROWSER_LIVEKIT_URL)');
    test.skip(!sfu, 'set KY_BROWSER_LIVEKIT_URL to a livekit-server with the fixture key (server.mjs)');
    const { a, b, roomId, csrf } = await call(playwright[browserName], browserName, false, 'video', true);
    // Like the members' browsers, Eve offers real host addresses: LiveKit cannot resolve mDNS ones.
    const eve = await playwright[browserName].launch(browserName === 'firefox'
      ? { firefoxUserPrefs: { 'media.peerconnection.ice.obfuscate_host_addresses': false } }
      : { args: ['--disable-features=WebRtcHideLocalIpsWithMdns'] });
    try {
      const moved = await a.page.request.post(`/api/v1/rooms/${roomId}/calls/escalate`, { headers: { 'X-CSRF-Token': csrf }, data: { reason: 'manual' } });
      expect(moved.ok(), await moved.text()).toBe(true);
      // The server names each SFU room for the epoch it was created at (mediaRoom: ky_<call>_e<epoch>).
      const { call: { call_id: callId, epoch } } = await moved.json();
      for (const p of [a.page, b.page]) {
        await expect(p.locator('.ky-call-mode-badge')).toContainText('Relayed', { timeout: 20_000 });
        // No question: members alone are end-to-end encrypted on the relay.
        await expect(p.locator('.ky-call-encryption')).toHaveText('End-to-end encrypted');
        await expect(p.getByRole('alertdialog')).toHaveCount(0);
      }
      await expect.poll(() => remoteVideoPainted(b.page), { timeout: 30_000 }).toBe(true);

      // Eve joins the SFU room as the server could let anyone, with livekit-client and no keys.
      const b64 = (o) => Buffer.from(JSON.stringify(o)).toString('base64url');
      const now = Math.floor(Date.now() / 1000);
      const body = `${b64({ alg: 'HS256', typ: 'JWT' })}.${b64({ iss: 'browserkey', sub: 'eve', nbf: now - 10, exp: now + 600, video: { room: `ky_${callId}_e${epoch}`, roomJoin: true, canSubscribe: true, canPublish: false } })}`;
      const token = `${body}.${createHmac('sha256', 'browser-livekit-fixture-secret-0123456789').update(body).digest('base64url')}`;
      const page = await (await eve.newContext()).newPage();
      if (process.env.KY_DEBUG_CALL) page.on('console', (m) => console.log(`[eve] ${m.type()} ${m.text()}`.slice(0, 400)));
      await page.setContent('<!doctype html><body></body>');
      await page.addScriptTag({ path: fileURLToPath(new URL('../node_modules/livekit-client/dist/livekit-client.umd.js', import.meta.url)) });
      await page.evaluate(async ({ url, token }) => {
        const room = new window.LivekitClient.Room({ adaptiveStream: false });
        window.eveTracks = [];
        room.on('trackSubscribed', (track) => {
          if (track.kind !== 'video') return;
          window.eveTracks.push(track);
          document.body.append(track.attach());
        });
        await room.connect(url, token);
      }, { url: sfu, token });
      const evePackets = () => page.evaluate(async () => {
        let n = 0;
        for (const t of window.eveTracks) for (const s of (await t.receiver?.getStats())?.values() ?? []) if (s.type === 'inbound-rtp') n += s.packetsReceived;
        return n;
      });
      await expect.poll(evePackets, { timeout: 30_000 }).toBeGreaterThan(60);
      // Both members' cameras: the caller's is the painted one.
      await expect.poll(() => page.evaluate(() => window.eveTracks.length), { timeout: 30_000 }).toBe(2);
      const evePainted = () => page.evaluate((rgb) => [...document.querySelectorAll('video')].some((v) => {
        if (!v.videoWidth) return false;
        const c = Object.assign(document.createElement('canvas'), { width: v.videoWidth, height: v.videoHeight });
        const g = c.getContext('2d');
        g.drawImage(v, 0, 0);
        const px = g.getImageData(c.width >> 1, c.height >> 1, 1, 1).data;
        return rgb.every((x, i) => Math.abs(px[i] - x) < 60);
      }), PAINT);
      for (let i = 0; i < 10; i++) {
        expect(await evePainted()).toBe(false);
        await page.waitForTimeout(300);
      }
      // The members still do.
      expect(await remoteVideoPainted(b.page)).toBe(true);
    } finally {
      await eve.close();
      await a.browser.close();
      await b.browser.close();
    }
  });

  // A camera a direct call has no room for: it starts only once everyone's call runs over the call
  // server, and not at all when that cannot be reached. The limit is the hosted server's; here the
  // page is told one of two people.
  for (const reachable of [true, false]) {
    test(`a camera that needs the call server ${reachable ? 'starts after the move' : 'stays off when the move fails'}`, async ({ playwright, browserName }) => {
      const sfu = process.env.KY_BROWSER_LIVEKIT_URL;
      if (!sfu && process.env.CI) throw new Error('CI runs this with a LiveKit server (KY_BROWSER_LIVEKIT_URL)');
      test.skip(!sfu, 'set KY_BROWSER_LIVEKIT_URL to a livekit-server with the fixture key (server.mjs)');
      test.setTimeout(300_000); // three browsers
      const people = await peopleInCall(playwright[browserName], browserName, ['admin', 'callee', 'third']);
      try {
        for (const p of people) {
          await p.context.addInitScript(() => {
            window.directLinks = [];
            window.RTCPeerConnection = class extends RTCPeerConnection {
              constructor(...args) {
                super(...args);
                window.directLinks.push(this);
              }
            };
            // Where the direct links stood whenever the camera was asked for.
            window.cameraAsked = [];
            const real = navigator.mediaDevices.getUserMedia.bind(navigator.mediaDevices);
            navigator.mediaDevices.getUserMedia = (c) => {
              if (c?.video) window.cameraAsked.push(window.directLinks.slice(0, 2).map((l) => l.connectionState));
              return real(c);
            };
          });
          if (!reachable) await p.context.routeWebSocket((url) => url.origin === new URL(sfu).origin, (ws) => ws.close());
          await p.context.route('**/calls/join', async (route) => {
            const response = await route.fetch();
            await route.fulfill({ response, json: { ...(await response.json()), direct_max_video: 2 } });
          });
        }
        const [a, b] = people;
        const users = await (await a.page.request.get('/api/v1/users')).json();
        const id = (name) => (users.users ?? users).find((u) => u.username === name).id;
        const csrf = (await a.context.cookies()).find((k) => k.name === 'ky_csrf')?.value;
        const name = `E6 camera ${test.info().project.name} ${reachable} ${test.info().repeatEachIndex}`;
        const created = await a.page.request.post('/api/v1/rooms', { headers: { 'X-CSRF-Token': csrf }, data: { kind: 'channel', name, member_ids: [id('callee'), id('third')] } });
        expect(created.ok(), await created.text()).toBe(true);
        for (const [i, { page }] of people.entries()) {
          await page.reload();
          await openRoom(page, name);
          await expect(page.getByTitle('Connection: Live')).toBeVisible();
          await page.getByRole('button', { name: i ? /^Join audio call/ : 'Audio call', exact: !i }).click();
          await expect(page.locator('.ky-call-encryption')).toHaveText('End-to-end encrypted', { timeout: 15_000 });
        }
        const links = () => a.page.evaluate(() => window.directLinks.slice(0, 2).map((l) => l.connectionState));
        await expect.poll(links, { timeout: 30_000 }).toEqual(['connected', 'connected']);
        const camera = a.page.getByRole('toolbar', { name: 'Call controls' }).getByRole('button', { name: /camera/i });
        await camera.click();
        if (reachable) {
          await expect.poll(() => remoteVideoDecodes(b.page), { timeout: 30_000 }).toBe(true);
          await expect(a.page.locator('.ky-call-mode-badge')).toContainText('Relayed');
          expect(await a.page.evaluate(() => window.cameraAsked)).toEqual([['closed', 'closed']]);
        } else {
          await expect(a.page.getByRole('status').filter({ hasText: /handoff failed|could not move/ })).toBeVisible({ timeout: 40_000 });
          expect(await a.page.evaluate(() => window.cameraAsked)).toEqual([]);
          expect(await remoteVideoDecodes(b.page)).toBe(false);
          expect(await links()).toEqual(['connected', 'connected']); // the call goes on
        }
      } finally {
        for (const p of people) await p.browser.close();
      }
    });
  }

  test('without the Olm call keys no video decodes', async ({ playwright, browserName }) => {
    const { a, b } = await call(playwright[browserName], browserName, true);
    try {
      // A negotiated track alone proves nothing arrived. Wait for RTP on each receive track.
      await expect(a.page.locator(remoteCamera)).toHaveCount(1, { timeout: 30_000 });
      await a.page.getByRole('button', { name: 'Share', exact: true }).click();
      await expect(b.page.locator(screenVideo)).toHaveCount(1, { timeout: 30_000 });
      await Promise.all([[a.page, remoteCamera], [b.page, remoteCamera], [b.page, screenVideo]].map(([page, selector]) =>
        expect.poll(() => videoPackets(page, selector), { timeout: 30_000 }).toBeGreaterThan(30)));
      expect(await remoteVideoDecodes(a.page)).toBe(false);
      expect(await remoteVideoDecodes(b.page)).toBe(false);
      expect(await screenDecodes(b.page)).toBe(false);
      for (const p of [a.page, b.page]) {
        await expect(p.locator('.ky-call-encryption')).toHaveText('Encryption not ready');
        await expect(p.locator('.ky-call-keys').first()).toBeVisible();
      }
    } finally {
      await a.browser.close();
      await b.browser.close();
    }
  });

  // A healthy call is never ended by the frame encryption: not by a hang-up from either side,
  // the camera, a shared screen, muting, a third person coming and going, an ICE restart, a
  // minute in a background tab, or someone dropping and coming back. Only a cipher that really
  // fails ends it, once, with the message. Both frame paths: the worker (RTCRtpScriptTransform)
  // and Chromium's encoded streams on the page, forced by hiding RTCRtpScriptTransform.
  for (const path of ['worker', 'encoded streams']) {
    test(`normal call changes never end it; a failed cipher ends it once (${path})`, async ({ playwright, browserName }) => {
      test.skip(browserName !== 'chromium', 'Chromium has both frame paths');
      const background = Number(process.env.KY_CALL_BACKGROUND_MS ?? 60_000);
      test.setTimeout(420_000 + background);
      const people = await peopleInCall(playwright.chromium, browserName, ['admin', 'callee', 'third']);
      const [a, b, c] = people;
      const log = (step) => console.log(`[${path}] ${step}`);
      try {
        for (const p of people) {
          await p.context.addInitScript((legacy) => {
            if (legacy) Object.defineProperty(window, 'RTCRtpScriptTransform', { value: undefined, configurable: true, writable: true });
            window.callPeerConnections = [];
            window.RTCPeerConnection = class extends RTCPeerConnection {
              constructor(...args) {
                super(...args);
                window.callPeerConnections.push(this);
              }
            };
            // Probes, read per step: the longest time any remote camera showed no new frame,
            // frame pipes that broke (both paths), frames that did not open (worker), and
            // recovery hellos sent (a hello with `have`), which would show a stall the call
            // recovered from on its own.
            const probe = window.callProbe = { longest: 0, videos: new Map(), pipes: 0, failed: 0, hellos: 0, ticks: 0 };
            probe.reset = () => {
              const now = performance.now();
              Object.assign(probe, { longest: 0, pipes: 0, failed: 0, hellos: 0 });
              for (const v of probe.videos.values()) v.at = now;
            };
            setInterval(() => {
              probe.ticks++;
              const now = performance.now();
              const seen = new Set();
              for (const v of document.querySelectorAll('.ky-call-tile:not(.is-screen) video.ky-call-video:not(.is-mirrored)')) {
                const id = v.srcObject?.getVideoTracks?.()[0]?.id;
                if (!id) continue;
                seen.add(id);
                const was = probe.videos.get(id);
                if (!was) {
                  probe.videos.set(id, { t: v.currentTime, at: now });
                  continue;
                }
                // A new tile's clock can start high and jump back: any change is a new frame.
                if (v.currentTime !== was.t) Object.assign(was, { t: v.currentTime, at: now });
                probe.longest = Math.max(probe.longest, now - was.at);
              }
              for (const id of [...probe.videos.keys()]) if (!seen.has(id)) probe.videos.delete(id);
            }, 200);
            const RealWorker = window.Worker;
            window.Worker = class extends RealWorker {
              constructor(...args) {
                super(...args);
                this.addEventListener('message', (e) => {
                  if (e.data?.pipe) probe.pipes++;
                  if (typeof e.data?.failed === 'string') probe.failed++;
                });
              }
            };
            for (const end of [window.RTCRtpSender, window.RTCRtpReceiver]) {
              const streams = end?.prototype.createEncodedStreams;
              if (!streams) continue;
              end.prototype.createEncodedStreams = function () {
                const made = streams.call(this);
                made.writable.callProbe = true;
                return made;
              };
            }
            const pipeTo = ReadableStream.prototype.pipeTo;
            ReadableStream.prototype.pipeTo = function (dest, opts) {
              const piped = pipeTo.call(this, dest, opts);
              if (dest?.callProbe) piped.catch(() => { probe.pipes++; });
              return piped;
            };
            const send = WebSocket.prototype.send;
            WebSocket.prototype.send = function (data) {
              if (typeof data === 'string' && data.includes('"e2ee_key"') && data.includes('"have"')) probe.hellos++;
              return send.call(this, data);
            };
          }, path === 'encoded streams');
        }
        const users = await (await a.page.request.get('/api/v1/users')).json();
        const id = (name) => (users.users ?? users).find((u) => u.username === name).id;
        const csrf = (await a.context.cookies()).find((k) => k.name === 'ky_csrf')?.value;
        const name = `E6 resilience ${path} ${test.info().repeatEachIndex}`;
        const created = await a.page.request.post('/api/v1/rooms', { headers: { 'X-CSRF-Token': csrf }, data: { kind: 'channel', name, member_ids: [id('callee'), id('third')] } });
        expect(created.ok(), await created.text()).toBe(true);
        for (const p of people) {
          await p.page.reload();
          await openRoom(p.page, name);
          await expect(p.page.getByTitle('Connection: Live')).toBeVisible();
        }
        const dock = (p) => p.page.getByRole('toolbar', { name: 'Call controls' });
        const errors = (p) => p.page.locator('.chat-banner-error');
        const inCall = async (...ps) => {
          for (const p of ps) {
            await expect(p.page.locator('.ky-call-encryption')).toHaveText('End-to-end encrypted');
            await expect(errors(p)).toHaveCount(0);
          }
        };
        // Still in the call without an error, whatever the encryption label says.
        const notEnded = async (...ps) => {
          for (const p of ps) {
            await expect(p.page.locator('.ky-call-encryption')).toBeVisible();
            await expect(errors(p)).toHaveCount(0);
          }
        };
        // Every remote camera tile is showing new frames, not a frozen last one.
        const flowing = (p, tiles) => expect.poll(() => p.page.locator(remoteCamera).evaluateAll(async (videos, n) => {
          if (videos.length !== n) return false;
          const before = videos.map((v) => v.currentTime);
          await new Promise((r) => setTimeout(r, 1200));
          return videos.every((v, i) => v.videoWidth > 0 && v.currentTime > before[i]);
        }, tiles), { timeout: 30_000 }).toBe(true);
        const enter = async (p) => {
          await p.page.getByRole('button', { name: /^Join video call/ }).click();
          await expect(p.page.locator('.ky-call-encryption')).toBeVisible({ timeout: 15_000 });
        };
        const join = async (p) => {
          await enter(p);
          await expect(p.page.locator('.ky-call-encryption')).toHaveText('End-to-end encrypted', { timeout: 15_000 });
        };
        const leave = (p) => dock(p).getByRole('button', { name: 'Leave', exact: true }).click();
        const who = (p) => (p === a ? 'A' : p === b ? 'B' : 'C');
        // Runs one step with the probes of ps reset first, logs what they saw, and fails when a
        // remote camera there showed no new frame for longer than the key-recovery target.
        // hold: false measures and logs the step without holding it to the bound.
        const step = async (label, ps, run, { hold = true } = {}) => {
          await Promise.all(ps.map((p) => p.page.evaluate(() => window.callProbe.reset())));
          await run();
          const seen = {};
          for (const p of ps) {
            seen[who(p)] = await p.page.evaluate(() => ({ gapMs: Math.round(window.callProbe.longest), pipes: window.callProbe.pipes, failed: window.callProbe.failed, hellos: window.callProbe.hellos }));
          }
          log(`${label}${hold ? '' : ' (measured, not held to the bound)'} ${JSON.stringify(seen)}`);
          if (!hold) return;
          for (const [p, r] of Object.entries(seen)) expect(r.gapMs, `${label}: ${p}'s longest time without a new remote frame`).toBeLessThanOrEqual(4500);
        };

        await a.page.getByRole('button', { name: 'Video call', exact: true }).click();
        await expect(a.page.locator('.ky-call-encryption')).toHaveText('End-to-end encrypted', { timeout: 15_000 });
        await join(b);
        // The path under test is the one in use.
        expect(a.page.workers().some((w) => w.url().includes('frameWorker'))).toBe(path === 'worker');
        await flowing(a, 1);
        await flowing(b, 1);
        await step('call up', [a, b], () => b.page.waitForTimeout(2000));

        await step('mute and unmute', [a, b], async () => {
          await dock(b).getByRole('button', { name: 'Mic' }).click();
          await expect(dock(b).getByRole('button', { name: 'Mic' })).toHaveAttribute('aria-pressed', 'false');
          await dock(b).getByRole('button', { name: 'Mic' }).click();
          await flowing(a, 1);
          await inCall(a, b);
        });

        // A's own camera is off for 3 s: only what A receives is held to the bound, and B's view
        // of A must come back afterwards.
        await step('camera off and on', [a], async () => {
          await dock(a).getByRole('button', { name: 'Camera' }).click();
          await expect(dock(a).getByRole('button', { name: 'Camera' })).toHaveAttribute('aria-pressed', 'false');
          await b.page.waitForTimeout(3000); // longer than the pipe grace
          await inCall(a, b);
          await dock(a).getByRole('button', { name: 'Camera' }).click();
          await flowing(b, 1);
          await inCall(a, b);
        });
        await step('after the camera came back', [a, b], () => b.page.waitForTimeout(2000));

        // An ICE restart rides on the next renegotiation: the screen share's.
        const ufrags = (p) => p.page.evaluate(() => window.callPeerConnections.filter((pc) => pc.connectionState !== 'closed')
          .map((pc) => /a=ice-ufrag:(\S+)/.exec(pc.localDescription?.sdp ?? '')?.[1]));
        await step('ICE restart, screen share on and off', [a, b], async () => {
          const before = await ufrags(a);
          await a.page.evaluate(() => { for (const pc of window.callPeerConnections) if (pc.connectionState !== 'closed') pc.restartIce(); });
          await dock(a).getByRole('button', { name: 'Share', exact: true }).click();
          await expect.poll(() => screenDecodes(b.page), { timeout: 30_000 }).toBe(true);
          await expect.poll(async () => (await ufrags(a)).some((u, i) => u && u !== before[i]), { timeout: 15_000 }).toBe(true);
          await flowing(b, 1);
          await dock(a).getByRole('button', { name: 'Share', exact: true }).click();
          await expect(b.page.locator(screenVideo)).toHaveCount(0, { timeout: 15_000 });
          await b.page.waitForTimeout(3000);
          await inCall(a, b);
          await flowing(b, 1);
        });

        await step('third person joined and left', [a, b], async () => {
          await join(c);
          await flowing(c, 2);
          await flowing(a, 2);
          await flowing(b, 2);
          await leave(c);
          await expect(a.page.locator(remoteCamera)).toHaveCount(1, { timeout: 15_000 });
          await b.page.waitForTimeout(3000);
          await inCall(a, b);
          await expect(errors(c)).toHaveCount(0);
          await flowing(a, 1);
          await flowing(b, 1);
        });

        // A starved tab for the background time. Headless Chromium can neither hide nor freeze
        // a page (it stays visible, and Page.setWebLifecycleState has no effect on a visible
        // page), so a suspended tab is covered by the unit tests' simulated sleep. Here the
        // caller's page runs 10 times slower while a third person joins and leaves, so it must
        // apply new call keys with little CPU: nobody's call may end, and what everyone sees
        // afterwards is held to the bound. During the slow interval the two who stay are measured
        // and logged, not held to it: a 10x slower encoder is not what the bound is about. The
        // encryption label is not held to it either: a page this slow gets new keys late, so for
        // a while its frames really do not open, and the label says so. It must be right again
        // once the tab has its normal speed back.
        const cdp = await a.context.newCDPSession(a.page);
        await cdp.send('Emulation.setCPUThrottlingRate', { rate: 10 });
        const slowStart = Date.now();
        await step(`caller's tab 10x slower for ${background} ms while a third person joins and leaves`, [a, b], async () => {
          await enter(c);
          await c.page.waitForTimeout(Math.max(0, background / 2 - (Date.now() - slowStart)));
          await notEnded(a, b, c);
          await leave(c);
          await expect(errors(c)).toHaveCount(0);
          await b.page.waitForTimeout(Math.max(0, background - (Date.now() - slowStart)));
          await notEnded(a, b);
        }, { hold: false });
        await cdp.send('Emulation.setCPUThrottlingRate', { rate: 1 });
        await step('after the slow tab recovered', [a, b], async () => {
          await flowing(a, 1);
          await flowing(b, 1);
          for (const p of [a, b]) await expect(p.page.locator('.ky-call-encryption')).toHaveText('End-to-end encrypted', { timeout: 15_000 });
          await inCall(a, b);
        });

        // The callee drops (the page goes away mid-call) and comes back.
        await step('drop and rejoin', [], async () => {
          await b.page.reload();
          await openRoom(b.page, name);
          await expect(b.page.getByTitle('Connection: Live')).toBeVisible();
          await join(b);
          await flowing(a, 1);
          await flowing(b, 1);
          await inCall(a, b);
        });
        await step('after the rejoin', [a, b], () => b.page.waitForTimeout(2000));

        // Hang-ups from each side: the other stays in the call, with no error.
        await step('hang-up from each side', [], async () => {
          await leave(b);
          await a.page.waitForTimeout(3000);
          await inCall(a);
          await expect(errors(b)).toHaveCount(0);
          await join(b);
          await flowing(a, 1);
          await leave(a);
          await b.page.waitForTimeout(3000);
          await inCall(b);
          await expect(errors(a)).toHaveCount(0);
          await join(a);
          await flowing(a, 1);
          await flowing(b, 1);
        });
        await step('after both rejoined', [a, b], () => b.page.waitForTimeout(2000));

        // Now break the callee's frame encryption on purpose: the call ends there, once, with
        // the message; the caller stays without an error.
        const breakCipher = () => { crypto.subtle.encrypt = () => Promise.reject(new Error('broken on purpose')); };
        if (path === 'worker') {
          const workers = b.page.workers().filter((w) => w.url().includes('frameWorker'));
          expect(workers).toHaveLength(1);
          await workers[0].evaluate(breakCipher);
        } else {
          await b.page.evaluate(breakCipher);
        }
        await expect(errors(b)).toHaveText('Encrypted call media stopped: the call encryption failed', { timeout: 15_000 });
        await expect(b.page.locator('.ky-call-encryption')).toHaveCount(0);
        await b.page.waitForTimeout(3000);
        await expect(errors(b)).toHaveCount(1);
        await inCall(a);
        log(`broken cipher ended the call once ${JSON.stringify(await a.page.evaluate(() => ({ pipes: window.callProbe.pipes, hellos: window.callProbe.hellos })))}`);
      } finally {
        for (const p of people) await p.browser.close();
      }
    });
  }
});
