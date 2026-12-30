import 'fake-indexeddb/auto';
import { readFileSync } from 'node:fs';
import { afterEach, describe, expect, it, vi, type MockInstance } from 'vitest';
import { abandonDevice, acceptIdentity, BACKUP_MS, changedMembers, checkRoomIdentities, closeDevice, dropUnsent, encryptionReadyFor, encryptionRetry, finishKeyBackup, identityStatus, KEY_SILENCE_MS, listUnsent, onIdentityChanged, StaleStatus, ownBots, ownDeviceVerified, prepareIdentity, joinVerification, restoreIdentity, restoreKeyringIdentity, forgetCryptoStore, keyGeneration, keysArrivedFor, lostAtSignOut, NOT_YET, onRoomKeys, openMessage, receiveRoomKeys, refuseUnsent, replaceDevice, RETIRE_MS, retireDevice, retryable, retryEncryptionNow, saveUnsent, sealRoomMessage, startE2EE, UNAVAILABLE, SignedOut, VERIFY_WAIT_MS } from './e2ee';
import { holdPage, releasePage } from './leaveGuard';
import { onReauthRequired } from '../api';
import { CryptoEngine, EARLY, NotVerified, type Opened, type RoomInner, type SealedMessage } from '../crypto/engine';
import { FakeKeyServer, TENANT } from '../crypto/fakeKeyServer';
import { pqc } from '../pqc/index';
import * as identityModule from '../crypto/identity';
import { type InboundRecord, isTransient, OLDER, REPLAY } from '../crypto/records';
import { sendMessage } from './client';
import { httpFake, type Block } from './httpFake';
import { SEAL_WAIT_MS } from './unsentSends';
import { openCryptoStore } from '../crypto/store';
import { parseMessage } from './types';

// Tests may replace the device read; everything else is the real store.
const deviceRead = vi.hoisted(() => ({ replace: undefined as undefined | (() => Promise<{ user_id: string; device_id: string }[]>) }));
vi.mock('../crypto/store', async (importOriginal) => {
  const real = await importOriginal<typeof import('../crypto/store')>();
  return { ...real, storedDevices: () => deviceRead.replace?.() ?? real.storedDevices() };
});

// Whether this session's keyring is open, as after a hosted sign-in.
const keyring = vi.hoisted(() => ({ open: false }));
vi.mock('./keyring', async (importOriginal) => ({ ...await importOriginal<typeof import('./keyring')>(), keyringActive: () => keyring.open }));

// jsdom cannot fetch the modules by URL; load them from disk instead.
vi.mock('../crypto/index', async (importOriginal) => {
  const real = await importOriginal<typeof import('../crypto/index')>();
  return { ...real, loadCrypto: async () => real.loadCryptoSync(readFileSync('src/crypto/pkg/kycrypto_bg.wasm')) };
});
vi.mock('../pqc/index', async (importOriginal) => {
  const real = await importOriginal<typeof import('../pqc/index')>();
  return { ...real, loadPQC: () => real.loadPQCFrom(readFileSync('src/pqc/pqc.wasm')) };
});

// Pending retirements, one localStorage key per device.
const pendingRetirements = () => Object.keys(localStorage).filter((k) => k.startsWith('kymessages-e2ee-retire:'))
  .map((k) => JSON.parse(localStorage.getItem(k) ?? 'null') as { user_id: string; device_id: string; deleted: boolean; delisted: boolean });

const decrypted = (inner: RoomInner): Opened => ({ state: 'decrypted', authenticated: true, restored: false, proven: true, inner, version: { n: inner.revision ?? 0, h: inner.revision ? `hash-${inner.revision}` : '' } });
/** Makes a spied decrypt open each envelope as given, asking its caller about the whole of it as the engine does. */
const opensAs = (decrypt: MockInstance<CryptoEngine['decrypt']>) => (open: (sealed: SealedMessage) => Opened) =>
  decrypt.mockImplementation(async (sealed, _expect, whole) => {
    const r = open(sealed);
    return r.state === 'decrypted' && whole && !(await whole(r.inner)) ? { state: 'failed', reason: 'This message is damaged.' } : r;
  });

const json = (v: unknown, status = 200) => new Response(JSON.stringify(v), { status, headers: { 'Content-Type': 'application/json' } });

afterEach(async () => {
  deviceRead.replace = undefined;
  keyring.open = false;
  await forgetCryptoStore();
  localStorage.clear();
  vi.unstubAllGlobals();
  vi.restoreAllMocks();
});

describe('messages kept until the server confirms them', () => {
  const m = { key: 'msg_key_0001', room_id: 'r1', room_name: 'general', body: 'not sent yet', files: [], sent_at: 1 };

  it('belong to the account that wrote them, outlive its device, and go with its sign-out', async () => {
    const server = new FakeKeyServer();
    server.join('r1', 'u_alice');
    const removed = new Set<string>();
    const as = (user: string) => vi.stubGlobal('fetch', vi.fn(httpFake(server, user, { fn: (_method, path, body) =>
      (path === '/api/v1/keys/upload' && removed.has(body.device_id) ? json({ error: 'Unknown device' }, 404) : undefined) })));
    as('u_alice');
    const first = await startE2EE('u_alice');
    await saveUnsent(m);

    as('u_bob'); // the same browser, another account
    await startE2EE('u_bob');
    expect(await listUnsent()).toEqual([]);

    as('u_alice');
    removed.add(first.deviceId); // removed from another session: this browser starts a new device
    server.devices.get('u_alice')?.delete(first.deviceId);
    expect((await startE2EE('u_alice')).deviceId).not.toBe(first.deviceId);
    expect(await listUnsent()).toEqual([m]);

    await forgetCryptoStore();
    await startE2EE('u_alice');
    expect(await listUnsent()).toEqual([]);
  });
});

it('goes on with the same device after a session that only ran out', async () => {
  const server = new FakeKeyServer();
  vi.stubGlobal('fetch', vi.fn(httpFake(server, 'u_alice')));
  const { deviceId } = await startE2EE('u_alice');
  closeDevice();
  expect(encryptionReadyFor('u_alice')).toBe(false);
  expect((await startE2EE('u_alice')).deviceId).toBe(deviceId);
  expect(pendingRetirements()).toEqual([]);
});

describe('a tab that starts its device late', () => {
  const stores = async () => (await indexedDB.databases()).map((d) => d.name);

  it('makes none, and leaves no store, once the session has ended', async () => {
    const server = new FakeKeyServer();
    vi.stubGlobal('fetch', vi.fn(httpFake(server, 'u_alice', { fn: (_method, path) => (path === '/api/auth/me' ? json({ authenticated: false }) : undefined) })));
    await expect(startE2EE('u_alice')).rejects.toThrow(SignedOut);
    expect(await stores()).not.toContain('kymessages-crypto-u_alice');
    expect(server.devices.get('u_alice')).toBeUndefined();
    expect(encryptionRetry().pending).toBe(false);
  });

  it('leaves alone what the store already held', async () => {
    const store = await openCryptoStore('u_alice');
    await store.write([['kept', 1]]);
    store.close();
    vi.stubGlobal('fetch', vi.fn(httpFake(new FakeKeyServer(), 'u_alice', { fn: (_method, path) => (path === '/api/auth/me' ? json({ authenticated: false }) : undefined) })));
    await expect(startE2EE('u_alice')).rejects.toThrow(SignedOut);
    const after = await openCryptoStore('u_alice');
    expect(await after.get('kept')).toBe(1);
    expect(await after.get('device')).toBeUndefined();
    after.close();
  });

  it('makes none while it cannot find out, and starts once it can', async () => {
    const server = new FakeKeyServer();
    let away = true;
    vi.stubGlobal('fetch', vi.fn(httpFake(server, 'u_alice', { fn: (_method, path) => (path === '/api/auth/me' && away ? json({ error: 'Unavailable' }, 503) : undefined) })));
    await expect(startE2EE('u_alice')).rejects.toThrow('Unavailable');
    const store = await openCryptoStore('u_alice');
    expect(await store.list('')).toEqual([]);
    store.close();
    expect(encryptionRetry().pending).toBe(true);
    away = false;
    await startE2EE('u_alice');
    expect(server.devices.get('u_alice')?.size).toBe(1);
  });

  it('is not asked about a device this browser already has', async () => {
    const server = new FakeKeyServer();
    const asked = vi.fn();
    vi.stubGlobal('fetch', vi.fn(httpFake(server, 'u_alice', { fn: (_method, path) => { if (path === '/api/auth/me') asked(); return undefined; } })));
    const first = await CryptoEngine.open('u_alice', server.as('u_alice'), await openCryptoStore('u_alice'));
    first.close();
    expect((await startE2EE('u_alice')).deviceId).toBe(first.deviceId);
    expect(asked).not.toHaveBeenCalled();
  });
});

describe('the signed-in device', () => {
  it('keeps decryptable inbound history, replay records and pins when startup gets a removed-device 404', async () => {
    const server = new FakeKeyServer();
    server.join('r1', 'u_alice');
    const removed = new Set<string>();
    const uploads: { device_id: string; device_keys?: unknown; one_time_keys: unknown[] }[] = [];
    const serve = (user: string) => httpFake(server, user, { fn: (_method, path, body) => {
      if (user !== 'u_alice' || path !== '/api/v1/keys/upload') return undefined;
      uploads.push(body);
      return removed.has(body.device_id) ? json({ error: 'Unknown device' }, 404) : undefined;
    } });
    vi.stubGlobal('fetch', vi.fn(serve('u_alice')));

    const beforeStartup = keyGeneration();
    expect(keysArrivedFor(undefined, beforeStartup)).toBe(false);
    const first = await startE2EE('u_alice');
    expect(keysArrivedFor(undefined, beforeStartup)).toBe(true);
    expect(keysArrivedFor(undefined, keyGeneration())).toBe(false);
    // Registered once, self-signed, then stocked with 50 one-time keys.
    expect(uploads[0].device_keys).toBeTruthy();
    expect(uploads.reduce((n, u) => n + u.one_time_keys.length, 0)).toBe(50);
    await (await prepareIdentity()).commit();

    const message = parseMessage({ id: 'old-message', room_id: 'r1', sender_id: 'u_alice', encoding: 'e2ee_room_v1', body: await first.encrypt('r1', { type: 'text', body: 'historical secret' }) });
    expect((await openMessage(message)).body).toBe('historical secret');
    const before = await openCryptoStore('u_alice');
    await before.write([['pin:u_peer\nDEVICE0001', { pinned: true }]]);
    const replay = await before.list('seen:');
    expect(replay).toHaveLength(1);
    before.close();

    vi.stubGlobal('fetch', vi.fn(serve('u_bob')));
    await startE2EE('u_bob'); // closes alice's device, keeping its store
    vi.stubGlobal('fetch', vi.fn(serve('u_alice')));
    removed.add(first.deviceId); // removed from another session
    server.devices.get('u_alice')?.delete(first.deviceId);
    const again = await startE2EE('u_alice');
    expect(again.deviceId).not.toBe(first.deviceId);
    expect(again.curve25519).not.toBe(first.curve25519);
    expect((await openMessage(message)).body).toBe('historical secret');
    const after = await openCryptoStore('u_alice');
    try {
      expect(await after.list('seen:')).toEqual(replay);
      expect(await after.get('pin:u_peer\nDEVICE0001')).toEqual({ pinned: true });
    } finally {
      after.close();
    }
  });

  it('retries a failed startup on concurrent sends after upload service recovery without reconnecting', async () => {
    const server = new FakeKeyServer();
    server.join('r1', 'u_alice');
    let unavailable = false;
    const uploads: string[] = [];
    const serve = (user: string) => httpFake(server, user, { fn: (_method, path, body) => {
      if (user !== 'u_alice' || path !== '/api/v1/keys/upload') return undefined;
      uploads.push(body.device_id);
      return unavailable ? json({ error: 'Try later' }, 503) : undefined;
    } });
    vi.stubGlobal('fetch', vi.fn(serve('u_alice')));
    const device = await startE2EE('u_alice');
    await (await prepareIdentity()).commit(); // a verified device, which may send
    vi.stubGlobal('fetch', vi.fn(serve('u_bob')));
    await startE2EE('u_bob');
    vi.stubGlobal('fetch', vi.fn(serve('u_alice')));
    unavailable = true;
    uploads.length = 0;
    await expect(startE2EE('u_alice')).rejects.toThrow('Try later');
    unavailable = false; // the socket never reconnects; the next sends must restart startup
    const envelopes = await Promise.all(['one', 'two', 'three'].map((body) => sealRoomMessage('r1', { type: 'text', body })));
    // One failed upload, then one coalesced startup of the same device.
    expect(uploads.length).toBeGreaterThanOrEqual(2);
    expect(new Set(uploads)).toEqual(new Set([device.deviceId]));
    for (const [i, body] of envelopes.entries()) {
      const opened = await openMessage(parseMessage({ id: `sent-${i}`, room_id: 'r1', sender_id: 'u_alice', encoding: 'e2ee_room_v1', body }));
      expect(opened.body).toBe(['one', 'two', 'three'][i]);
    }
  });

  it('refuses an encrypted send from a device that is not verified, and sends once it is', async () => {
    const server = new FakeKeyServer();
    server.join('r1', 'u_alice');
    vi.stubGlobal('fetch', vi.fn(httpFake(server, 'u_alice')));
    await startE2EE('u_alice');
    await expect(sealRoomMessage('r1', { type: 'text', body: 'to no one' })).rejects.toThrow(/verify this device/i);
    expect(server.sent).toEqual([]);
    await (await prepareIdentity()).commit();
    await expect(sealRoomMessage('r1', { type: 'text', body: 'self only' })).resolves.toMatch(/megolm/);
  });

  it('retires a device abandoned by a revoked session after the next sign-in', async () => {
    const deleted: string[] = [];
    vi.stubGlobal('fetch', vi.fn(async (input: RequestInfo | URL, init?: RequestInit) => {
      const url = String(input);
      if (url === '/api/v1/keys/upload') {
        const req = JSON.parse(String(init?.body)) as { one_time_keys: unknown[] };
        return json({ one_time_key_count: req.one_time_keys.length });
      }
      if (url.startsWith('/api/v1/keys/devices/') && init?.method === 'DELETE') {
        deleted.push(decodeURIComponent(url.slice('/api/v1/keys/devices/'.length)));
        return new Response(null, { status: 204 });
      }
      if (url.startsWith('/api/v1/to-device')) return json({ messages: [] });
      if (url === '/api/v1/keys/master') return json({ tenant_id: 'default', master: null });
      if (url === '/api/auth/me') return json({ authenticated: true });
      return json({ error: `unexpected ${url}` }, 404);
    }));
    const old = await startE2EE('u_alice');
    await abandonDevice(); // the session was revoked: nothing can be deleted yet
    expect(deleted).toEqual([]);
    const fresh = await startE2EE('u_alice');
    await vi.waitFor(() => expect(deleted).toEqual([old.deviceId]));
    expect(fresh.deviceId).not.toBe(old.deviceId);
    await vi.waitFor(() => expect(pendingRetirements()).toEqual([]));
  });

  it("retires another user's device whose store a sign-out wiped, at that user's next sign-in", async () => {
    const deleted: string[] = [];
    vi.stubGlobal('fetch', vi.fn(async (input: RequestInfo | URL, init?: RequestInit) => {
      const url = String(input);
      if (url === '/api/v1/keys/upload') {
        const req = JSON.parse(String(init?.body)) as { one_time_keys: unknown[] };
        return json({ one_time_key_count: req.one_time_keys.length });
      }
      if (url.startsWith('/api/v1/keys/devices/') && init?.method === 'DELETE') {
        deleted.push(decodeURIComponent(url.slice('/api/v1/keys/devices/'.length)));
        return new Response(null, { status: 204 });
      }
      if (url.startsWith('/api/v1/to-device')) return json({ messages: [] });
      if (url === '/api/v1/keys/master') return json({ tenant_id: 'default', master: null });
      if (url === '/api/auth/me') return json({ authenticated: true });
      return json({ error: `unexpected ${url}` }, 404);
    }));
    const bob = await startE2EE('u_bob'); // Bob used this shared browser
    await startE2EE('u_alice'); // then Alice signed in
    await forgetCryptoStore(); // and signed out, wiping every store here
    const bobAgain = await startE2EE('u_bob');
    await vi.waitFor(() => expect(deleted).toContain(bob.deviceId));
    expect(bobAgain.deviceId).not.toBe(bob.deviceId);
  });

  it.each([
    ['fails', () => Promise.reject(new DOMException('disk failure', 'UnknownError'))],
    ['never finishes', () => new Promise<never>(() => undefined)],
  ])('deletes local keys when reading the stored devices %s', async (_, read) => {
    vi.stubGlobal('fetch', vi.fn(async (input: RequestInfo | URL, init?: RequestInit) => {
      const url = String(input);
      if (url === '/api/v1/keys/upload') {
        const req = JSON.parse(String(init?.body)) as { one_time_keys: unknown[] };
        return json({ one_time_key_count: req.one_time_keys.length });
      }
      if (url.startsWith('/api/v1/to-device')) return json({ messages: [] });
      if (url === '/api/v1/keys/master') return json({ tenant_id: 'default', master: null });
      if (url === '/api/auth/me') return json({ authenticated: true });
      return json({ error: `unexpected ${url}` }, 404);
    }));
    await startE2EE('u_alice');
    deviceRead.replace = read;
    await forgetCryptoStore();
    expect((await indexedDB.databases()).filter((d) => d.name?.startsWith('kymessages-crypto-'))).toEqual([]);
  });

  it('deletes the store by name when the browser leaves it out of its list', async () => {
    vi.stubGlobal('fetch', vi.fn(async () => json({ error: 'down' }, 503)));
    void startE2EE('u_alice').catch(() => undefined); // still starting
    const stores = async () => (await indexedDB.databases()).filter((d) => d.name?.startsWith('kymessages-crypto-'));
    await vi.waitFor(async () => expect(await stores()).toHaveLength(1));
    const spy = vi.spyOn(indexedDB, 'databases').mockResolvedValue([]);
    await forgetCryptoStore();
    spy.mockRestore();
    expect(await stores()).toEqual([]);
  });

  it.each(['upload', 'mailbox'])('signs back in as the same user while the old %s remains stalled', async (stalledPath) => {
    let stalledSignal: AbortSignal | null | undefined;
    let release = () => {};
    let first = true;
    let stalled = false;
    vi.stubGlobal('fetch', vi.fn(async (input: RequestInfo | URL, init?: RequestInit) => {
      const url = String(input);
      const uploading = url === '/api/v1/keys/upload';
      const response = uploading
        ? json({ one_time_key_count: (JSON.parse(String(init?.body)) as { one_time_keys: unknown[] }).one_time_keys.length })
        : json({ messages: [] });
      if (first && (stalledPath === 'upload' ? uploading : url.startsWith('/api/v1/to-device?'))) {
        first = false;
        stalled = true;
        stalledSignal = init?.signal;
        return new Promise<Response>((resolve, reject) => {
          release = () => resolve(response);
          stalledSignal?.addEventListener('abort', () => reject(new DOMException('Stopped', 'AbortError')), { once: true });
        });
      }
      return response;
    }));
    const oldStart = startE2EE('u_alice').catch(() => undefined);
    await vi.waitFor(() => expect(stalled).toBe(true));
    await abandonDevice();
    let restartedId: string | undefined;
    const restarting = startE2EE('u_alice').then((e) => { restartedId = e.deviceId; });
    try {
      // Do not release the old response: stopping its entry must release the per-user lock.
      await vi.waitFor(() => expect(restartedId).toBeDefined());
      expect(stalledSignal?.aborted).toBe(true);
    } finally {
      release();
      await oldStart;
      await restarting;
    }
  });

  it('deletes local keys on revocation without waiting for a start-up stuck on the network', async () => {
    let releaseUpload: () => void = () => undefined;
    vi.stubGlobal('fetch', vi.fn((input: RequestInfo | URL, init?: RequestInit) => {
      const url = String(input);
      if (url === '/api/v1/keys/upload') {
        const req = JSON.parse(String(init?.body)) as { one_time_keys: unknown[] };
        // The key upload hangs, as on a dead connection.
        return new Promise<Response>((resolve) => {
          releaseUpload = () => resolve(json({ one_time_key_count: req.one_time_keys.length }));
        });
      }
      if (url.startsWith('/api/v1/to-device')) return Promise.resolve(json({ messages: [] }));
      if (url === '/api/auth/me') return Promise.resolve(json({ authenticated: true }));
      return Promise.resolve(json({ error: `unexpected ${url}` }, 404));
    }));
    const stores = async () => (await indexedDB.databases()).map((d) => d.name).filter((n) => n?.startsWith('kymessages-crypto-'));
    const starting = startE2EE('u_alice').catch((e: unknown) => e);
    await vi.waitFor(async () => expect(await stores()).toEqual(['kymessages-crypto-u_alice']));
    await vi.waitFor(() => expect(fetch).toHaveBeenCalledWith('/api/v1/keys/upload', expect.anything()));
    // The session is revoked while the upload is still pending.
    await abandonDevice();
    expect(await stores()).toEqual([]);
    expect(pendingRetirements()).toHaveLength(1);
    releaseUpload();
    await starting;
    // The cancelled start-up never brings the store back.
    await new Promise((r) => setTimeout(r, 50));
    expect(await stores()).toEqual([]);
  });

  it('gives up retiring the device when start-up is stuck, so sign-out goes on', async () => {
    vi.stubGlobal('fetch', vi.fn((input: RequestInfo | URL) => {
      const url = String(input);
      // The key upload never answers, as on a dead connection.
      if (url === '/api/v1/keys/upload') return new Promise<Response>(() => undefined);
      if (url === '/api/auth/me') return Promise.resolve(json({ authenticated: true }));
      return Promise.resolve(json({ error: `unexpected ${url}` }, 404));
    }));
    void startE2EE('u_alice').catch(() => undefined);
    vi.useFakeTimers({ toFake: ['setTimeout'] });
    try {
      const retiring = retireDevice().wait;
      await vi.advanceTimersByTimeAsync(RETIRE_MS);
      expect(await retiring).toBe(false);
    } finally {
      vi.useRealTimers();
    }
  });

  it('reopens waiting messages when another tab stores room keys', async () => {
    const heard = vi.fn();
    const off = onRoomKeys(heard);
    const before = keyGeneration();
    const otherTab = new BroadcastChannel('kymessages-room-keys');
    otherTab.postMessage(null);
    await vi.waitFor(() => expect(heard).toHaveBeenCalledTimes(1));
    expect(keyGeneration()).toBe(before + 1);
    otherTab.close();
    off();
  });

  it('marks a message whose open threw as worth trying again', async () => {
    vi.stubGlobal('fetch', vi.fn(async (input: RequestInfo | URL, init?: RequestInit) => {
      const url = String(input);
      if (url === '/api/v1/keys/upload') {
        const req = JSON.parse(String(init?.body)) as { one_time_keys: unknown[] };
        return json({ one_time_key_count: req.one_time_keys.length });
      }
      return json({ messages: [] });
    }));
    const e = await startE2EE('u_alice');
    await vi.waitFor(async () => expect((await openMessage(parseMessage({ id: 'x', room_id: 'r1', sender_id: 'u_bob', encoding: 'plain_v1', body: 'p' }))).body).toBe('p'));
    // A local storage failure while opening: not a verdict on the message.
    vi.spyOn(e, 'decrypt').mockRejectedValue(new DOMException('transaction aborted', 'AbortError'));
    const m = parseMessage({
      id: 'm1', room_id: 'r1', sender_id: 'u_bob', encoding: 'e2ee_room_v1',
      body: '{"alg":"megolm.v1","sender_key":"k","device_id":"DEVICE0001","session_id":"s","ciphertext":"AAAA"}',
    });
    await vi.waitFor(async () => expect((await openMessage(m)).e2ee).toEqual({ kind: 'failed', reason: NOT_YET, gen: expect.any(Number) }));
    expect(retryable(NOT_YET)).toBe(true);
    expect(retryable(UNAVAILABLE)).toBe(true);
    expect(retryable('This message was moved into another room.')).toBe(false);
  });

  it('does not recreate keys after another tab deleted the store, until this tab signs out', async () => {
    vi.stubGlobal('fetch', vi.fn(async (input: RequestInfo | URL, init?: RequestInit) => {
      const url = String(input);
      if (url === '/api/v1/keys/upload') {
        const req = JSON.parse(String(init?.body)) as { one_time_keys: unknown[] };
        return json({ one_time_key_count: req.one_time_keys.length });
      }
      return json({ messages: [] });
    }));
    const stores = async () => (await indexedDB.databases()).map((d) => d.name).filter((n) => n?.startsWith('kymessages-crypto-'));
    await startE2EE('u_alice');
    // Another tab signs out and deletes the store; this tab never hears why.
    await new Promise<void>((resolve, reject) => {
      const r = indexedDB.deleteDatabase('kymessages-crypto-u_alice');
      r.onsuccess = () => resolve();
      r.onerror = () => reject(r.error);
    });
    await expect(startE2EE('u_alice')).rejects.toThrow('reset in another tab');
    expect(await stores()).toEqual([]);
    await forgetCryptoStore(); // this tab's own sign-out
    await startE2EE('u_alice');
    expect(await stores()).toEqual(['kymessages-crypto-u_alice']);
  });

  it('reports whether sign-out removed the device from the server', async () => {
    let deleteStatus = 500;
    vi.stubGlobal('fetch', vi.fn(async (input: RequestInfo | URL, init?: RequestInit) => {
      const url = String(input);
      if (url === '/api/v1/keys/upload') {
        const req = JSON.parse(String(init?.body)) as { one_time_keys: unknown[] };
        return json({ one_time_key_count: req.one_time_keys.length });
      }
      if (url.startsWith('/api/v1/keys/devices/') && init?.method === 'DELETE') {
        return deleteStatus === 204 ? new Response(null, { status: 204 }) : json({ error: 'x' }, deleteStatus);
      }
      if (url.startsWith('/api/v1/to-device')) return json({ messages: [] });
      if (url === '/api/v1/keys/master') return json({ tenant_id: 'default', master: null });
      if (url === '/api/auth/me') return json({ authenticated: true });
      return json({ error: `unexpected ${url}` }, 404);
    }));
    await startE2EE('u_alice');
    expect(await retireDevice().wait).toBe(false); // a 5xx: the device is still listed
    deleteStatus = 404;
    expect(await retireDevice().wait).toBe(true); // already gone
    deleteStatus = 204;
    expect(await retireDevice().wait).toBe(true);
  });

  it.each(['before', 'after'])('replaces a late-retired device when logout fails %s deletion completes, preserving history', async (order) => {
    let finishDelete: (r: Response) => void = () => {};
    const deletion = new Promise<Response>((resolve) => { finishDelete = resolve; });
    vi.stubGlobal('fetch', vi.fn(async (input: RequestInfo | URL, init?: RequestInit) => {
      const url = String(input);
      if (url === '/api/v1/keys/upload') {
        const req = JSON.parse(String(init?.body)) as { one_time_keys: unknown[] };
        return json({ one_time_key_count: req.one_time_keys.length });
      }
      if (url.startsWith('/api/v1/keys/devices/') && init?.method === 'DELETE') return deletion;
      if (url === '/api/v1/keys/master') return json({ tenant_id: 'default', master: null });
      return json({ messages: [] });
    }));
    const old = await startE2EE('u_alice');
    const store = await openCryptoStore('u_alice');
    await store.write([['in:sender:session', { kept: true }], ['seen:sender:session:0', 'm1'], ['pin:peer', 'key']]);
    store.close();
    vi.useFakeTimers({ toFake: ['setTimeout'] });
    const retiring = retireDevice();
    try {
      await vi.advanceTimersByTimeAsync(RETIRE_MS);
      expect(await retiring.wait).toBe(false);
    } finally {
      vi.useRealTimers();
    }
    // App calls this on refused logout, whether deletion is still pending or already finished.
    if (order === 'after') {
      finishDelete(new Response(null, { status: 204 }));
      await new Promise((resolve) => setTimeout(resolve, 0));
    }
    const repairing = retiring.replaceIfRetired();
    finishDelete(new Response(null, { status: 204 }));
    await repairing;
    expect((await startE2EE('u_alice')).deviceId).not.toBe(old.deviceId);
    const after = await openCryptoStore('u_alice');
    try {
      expect(await after.get('in:sender:session')).toEqual({ kept: true });
      expect(await after.get('seen:sender:session:0')).toBe('m1');
      expect(await after.get('pin:peer')).toBe('key');
    } finally {
      after.close();
    }
  });

  it('does not recreate keys when a pending retirement finishes after session revocation', async () => {
    let finishDelete: (r: Response) => void = () => {};
    const deletion = new Promise<Response>((resolve) => { finishDelete = resolve; });
    vi.stubGlobal('fetch', vi.fn(async (input: RequestInfo | URL, init?: RequestInit) => {
      const url = String(input);
      if (url === '/api/v1/keys/upload') return json({ one_time_key_count: 50 });
      if (url.startsWith('/api/v1/keys/devices/') && init?.method === 'DELETE') return deletion;
      return json({ messages: [] });
    }));
    await startE2EE('u_alice');
    const retiring = retireDevice();
    const repairing = retiring.replaceIfRetired(); // refused logout, deletion still pending
    await abandonDevice(); // session revoked before that deletion finishes
    finishDelete(new Response(null, { status: 204 }));
    await repairing;
    expect((await indexedDB.databases()).filter((d) => d.name?.startsWith('kymessages-crypto-'))).toEqual([]);
  });

  it('keeps received room keys when it replaces a retired device after a refused sign-out', async () => {
    vi.stubGlobal('fetch', vi.fn(async (input: RequestInfo | URL, init?: RequestInit) => {
      const url = String(input);
      if (url === '/api/v1/keys/upload') {
        const req = JSON.parse(String(init?.body)) as { one_time_keys: unknown[] };
        return json({ one_time_key_count: req.one_time_keys.length });
      }
      if (url.startsWith('/api/v1/to-device')) return json({ messages: [] });
      if (url === '/api/v1/keys/master') return json({ tenant_id: 'default', master: null });
      if (url === '/api/auth/me') return json({ authenticated: true });
      return json({ error: `unexpected ${url}` }, 404);
    }));
    const old = await startE2EE('u_alice');
    // A room key this device received earlier, and a peer key it pinned.
    const store = await openCryptoStore('u_alice');
    await store.write([['in:senderkey:session1', { kept: true }], ['pin:u_bob\nDEV', { kept: true }]]);
    store.close();
    await replaceDevice();
    const fresh = await startE2EE('u_alice');
    expect(fresh.deviceId).not.toBe(old.deviceId);
    const after = await openCryptoStore('u_alice');
    try {
      expect(await after.get('in:senderkey:session1')).toEqual({ kept: true });
      expect(await after.get('pin:u_bob\nDEV')).toEqual({ kept: true });
    } finally {
      after.close();
    }
  });

  it('does not hold messages behind a device that is still starting', async () => {
    let release: ((r: Response) => void) | undefined;
    vi.stubGlobal('fetch', vi.fn((input: RequestInfo | URL) =>
      String(input) === '/api/v1/keys/upload'
        ? new Promise<Response>((resolve) => { release = resolve; }) // a stalled key upload
        : Promise.resolve(json({ messages: [] }))));
    const starting = startE2EE('u_alice');
    const m = parseMessage({
      id: 'm1', room_id: 'r1', sender_id: 'u_bob', encoding: 'e2ee_room_v1',
      body: '{"alg":"megolm.v1","sender_key":"k","device_id":"DEVICE0001","session_id":"s","ciphertext":"AAAA"}',
    });
    await vi.waitFor(() => expect(release).toBeDefined()); // the upload is in flight
    const reopened = vi.fn();
    const stop = onRoomKeys(reopened);
    expect((await openMessage(m)).e2ee).toEqual({ kind: 'failed', reason: UNAVAILABLE, gen: expect.any(Number) });
    stop();
    release!(json({ error: 'stop' }, 500));
    await starting.catch(() => undefined);
  });

  it('reopens what arrived during start-up only once the device is ready', async () => {
    vi.stubGlobal('fetch', vi.fn(async (input: RequestInfo | URL, init?: RequestInit) => {
      if (String(input) === '/api/v1/keys/upload') {
        const req = JSON.parse(String(init?.body)) as { one_time_keys: unknown[] };
        return json({ one_time_key_count: req.one_time_keys.length });
      }
      return json({ messages: [] });
    }));
    const m = parseMessage({
      id: 'm1', room_id: 'r1', sender_id: 'u_bob', encoding: 'e2ee_room_v1',
      body: '{"alg":"megolm.v1","sender_key":"k","device_id":"DEVICE0001","session_id":"s","ciphertext":"AAAA"}',
    });
    const seen: string[] = [];
    const stop = onRoomKeys(() => void openMessage(m).then((o) => seen.push(o.e2ee?.kind === 'failed' ? o.e2ee.reason : o.e2ee!.kind)));
    await startE2EE('u_alice');
    await vi.waitFor(() => expect(seen.length).toBeGreaterThan(0));
    stop();
    // The retry ran against the ready device: no longer "unavailable" (no key here, so waiting).
    expect(seen[0]).toBe('waiting');
  });

  it('marks files the server did not attach, reads edited files from the original, and calls malformed ones damaged', async () => {
    vi.stubGlobal('fetch', vi.fn(async (input: RequestInfo | URL, init?: RequestInit) => {
      if (String(input) === '/api/v1/keys/upload') {
        const req = JSON.parse(String(init?.body)) as { one_time_keys: unknown[] };
        return json({ one_time_key_count: req.one_time_keys.length });
      }
      return json({ messages: [] });
    }));
    const e = await startE2EE('u_alice');
    await vi.waitFor(async () => expect((await openMessage(parseMessage({ id: 'x', room_id: 'r1', sender_id: 'u_bob', encoding: 'plain_v1', body: 'p' }))).body).toBe('p'));
    const desc = (id: string) => ({
      attachment_id: id, v: 1, alg: 'A256GCM-STREAM', key: 'A'.repeat(43), nonce_prefix: 'A'.repeat(10),
      chunk_size: 65536, sha256: 'a'.repeat(64), ciphertext_size: 26, size: 10, name: `${id}.txt`, mime_type: 'text/plain',
    });
    const att = (id: string) => ({ id, room_id: 'r1', filename: 'encrypted.bin' });
    const m = parseMessage({
      id: 'm1', room_id: 'r1', sender_id: 'u_bob', encoding: 'e2ee_room_v1', attachments: [att('att_a'), att('att_plain')],
      body: '{"alg":"megolm.v1","sender_key":"k","device_id":"DEVICE0001","session_id":"s","ciphertext":"AAAA"}',
    });
    const decrypt = vi.spyOn(e, 'decrypt');
    const opens = opensAs(decrypt);
    opens(() => decrypted({ room_id: 'r1', type: 'attachment', body: '', ref: 'ref-m1-000001', files: [desc('att_a'), desc('att_elsewhere')] }));
    const opened = await openMessage(m);
    expect(opened.files?.map((f) => [f.attachment_id, f.missing ?? false])).toEqual([['att_a', false], ['att_elsewhere', true]]);
    expect(opened.files?.[0].name).toBe('att_a.txt');
    // An edit's files come from the envelope the message was first sent in, never from the edit.
    const edited = { ...m, original: '{"alg":"megolm.v1","sender_key":"k","device_id":"DEVICE0001","session_id":"s0","ciphertext":"BBBB"}' };
    opens((sealed) => sealed.body === edited.original
      ? decrypted({ room_id: 'r1', type: 'attachment', body: 'see file', ref: 'ref-m1-000001', files: [desc('att_a')] })
      : decrypted({ room_id: 'r1', type: 'edit', body: 'new caption', message_id: 'm1', original: { kind: 'e5', ref: 'ref-m1-000001', files: 1 } }));
    const openedEdit = await openMessage(edited);
    expect(openedEdit.body).toBe('new caption');
    expect(openedEdit.files?.map((f) => f.attachment_id)).toEqual(['att_a']);
    opens((sealed) => sealed.body === edited.original
      ? { state: 'failed', reason: 'This message was sent before this device could read the room.' }
      : decrypted({ room_id: 'r1', type: 'edit', body: 'new caption', message_id: 'm1', original: { kind: 'e5', ref: 'ref-m1-000001', files: 1 } }));
    const joiner = await openMessage(edited);
    expect(joiner.body).toBe('new caption');
    expect(joiner.files).toBeUndefined();
    expect(joiner.filesState?.reason).toMatch(/before this device/);
    // Its number is kept with it, and an unencrypted copy does not stand in for it.
    opens(() => decrypted({ room_id: 'r1', type: 'edit', body: 'v3', message_id: 'm1', revision: 3, original: { kind: 'e5', ref: 'ref-m1-000001', files: 0 } }));
    expect(await openMessage(m)).toMatchObject({ body: 'v3', revision: 3, revisionHash: 'hash-3' });
    const plain = (id: string) => openMessage(parseMessage({ id, room_id: 'r1', sender_id: 'u_bob', encoding: 'plain_v1', body: 'in the clear' }));
    expect((await plain('m1')).body).toBe('in the clear');
    vi.spyOn(e, 'wasEdited').mockImplementation(async (m) => m.id === 'm1');
    expect(await plain('m1')).toMatchObject({ body: '', e2ee: { kind: 'failed', reason: OLDER } });
    expect((await plain('m2')).body).toBe('in the clear');
    decrypt.mockReset();
    opens(() => decrypted({ room_id: 'r1', type: 'attachment', body: '', ref: 'ref-m1-000001', files: [{ ...desc('att_a'), chunk_size: 1 }] }));
    expect((await openMessage(m)).e2ee).toEqual({ kind: 'failed', reason: 'This message is damaged.' });
  });

  interface Envelope { type: RoomInner['type']; ref?: string; files?: number; message?: string; revision?: number; original?: unknown }
  interface OpenStep { message: string; envelope: string; first?: string | null; result: string; files?: string }
  const vectors = JSON.parse(readFileSync('../agent-skill/tests/edit_versions.json', 'utf8')) as { opens: { name: string; envelopes: Record<string, Envelope>; steps: OpenStep[] }[] };
  it.each(vectors.opens)('follows the shared vectors: $name', async ({ envelopes, steps }) => {
    const server = new FakeKeyServer();
    vi.stubGlobal('fetch', vi.fn(httpFake(server, 'u_alice')));
    await startE2EE('u_alice');
    await (await prepareIdentity()).commit();
    server.join('r1', 'u_alice');
    const row = (name: string) => `att_${name.replaceAll(' ', '_')}`;
    const file = (name: string) => ({
      attachment_id: row(name), v: 1, alg: 'A256GCM-STREAM', key: 'A'.repeat(43), nonce_prefix: 'A'.repeat(10),
      chunk_size: 65536, sha256: 'a'.repeat(64), ciphertext_size: 26, size: 10, name, mime_type: 'text/plain',
    });
    const sealed: Record<string, string> = {};
    for (const [body, v] of Object.entries(envelopes)) {
      sealed[body] = await sealRoomMessage('r1', { type: v.type, body, ref: v.ref, message_id: v.message, revision: v.revision, original: v.original,
        files: v.type === 'edit' ? undefined : Array.from({ length: v.files ?? 0 }, () => file(body)) } as Parameters<typeof sealRoomMessage>[1]);
    }
    for (const s of steps) {
      const m = await openMessage(parseMessage({
        id: s.message, room_id: 'r1', sender_id: 'u_alice', encoding: 'e2ee_room_v1', body: sealed[s.envelope],
        ...(s.first ? { original_body: sealed[s.first] } : {}), attachments: Object.keys(envelopes).map((n) => ({ id: row(n), room_id: 'r1', filename: 'encrypted.bin' })),
      }));
      const read = m.e2ee?.kind === 'decrypted' ? { result: 'shown', files: m.files?.length ? 'available' : m.filesState ? 'not available' : undefined }
        : { result: m.e2ee?.kind === 'failed' && m.e2ee.reason === OLDER ? 'older' : m.e2ee?.kind === 'failed' && m.e2ee.reason === REPLAY ? 'replay' : m.e2ee, files: undefined };
      expect({ step: s, ...read }).toEqual({ step: s, result: s.result, files: s.files });
      if (read.result === 'shown') expect(m.body).toBe(s.envelope);
    }
  });

  it('never opens (or claims) a kept original for a legacy, file-less or older edit', async () => {
    vi.stubGlobal('fetch', vi.fn(async (input: RequestInfo | URL, init?: RequestInit) => {
      if (String(input) === '/api/v1/keys/upload') {
        const req = JSON.parse(String(init?.body)) as { one_time_keys: unknown[] };
        return json({ one_time_key_count: req.one_time_keys.length });
      }
      return json({ messages: [] });
    }));
    const e = await startE2EE('u_alice');
    await vi.waitFor(async () => expect((await openMessage(parseMessage({ id: 'x', room_id: 'r1', sender_id: 'u_bob', encoding: 'plain_v1', body: 'p' }))).body).toBe('p'));
    // The server pairs each edit with another message's envelope as its "original".
    const elsewhere = '{"alg":"megolm.v1","sender_key":"k","device_id":"DEVICE0001","session_id":"s_other","ciphertext":"CCCC"}';
    const m = parseMessage({
      id: 'm1', room_id: 'r1', sender_id: 'u_bob', encoding: 'e2ee_room_v1', original_body: elsewhere,
      attachments: [{ id: 'att_old', room_id: 'r1', filename: 'old.pdf' }, { id: 'att_x', room_id: 'r1', filename: 'x.pdf' }],
      body: '{"alg":"megolm.v1","sender_key":"k","device_id":"DEVICE0001","session_id":"s","ciphertext":"AAAA"}',
    });
    const decrypt = vi.spyOn(e, 'decrypt');
    const opens = opensAs(decrypt);
    for (const original of [{ kind: 'legacy', rows: ['att_old'] }, { kind: 'e5', ref: 'ref-m1-000001', files: 0 }, undefined]) {
      decrypt.mockReset();
      opens(() => decrypted({ room_id: 'r1', type: 'edit', body: 'caption', message_id: 'm1', ...(original ? { original } : {}) }));
      const opened = await openMessage(m);
      expect(opened.body).toBe('caption');
      expect(decrypt).toHaveBeenCalledTimes(1);
      expect(decrypt.mock.calls.some(([sealed]) => sealed.body === elsewhere)).toBe(false);
    }
    // Legacy: only its named row is plaintext; older edit: its rows are unavailable.
    opens(() => decrypted({ room_id: 'r1', type: 'edit', body: 'caption', message_id: 'm1', original: { kind: 'legacy', rows: ['att_old'] } }));
    expect((await openMessage(m)).plainIds).toEqual(['att_old']);
    opens(() => decrypted({ room_id: 'r1', type: 'edit', body: 'caption', message_id: 'm1' }));
    expect((await openMessage(m)).filesState).toBeDefined();
    decrypt.mockReset();
  });

  it('refuses text whose sealed form would exceed the server envelope limit, before sealing', async () => {
    // 10 KiB of control characters is under the 16 KiB text limit but escapes to 60 KiB of JSON.
    await expect(sealRoomMessage('r1', { type: 'text', body: '\u0001'.repeat(10 << 10) })).rejects.toThrow('Message is too long');
    await expect(sealRoomMessage('r1', { type: 'text', body: 'x'.repeat((16 << 10) + 1) })).rejects.toThrow('Message is too long');
    // File descriptors count too, and say so instead of blaming the text.
    const many = Array.from({ length: 10 }, (_, i) => ({ attachment_id: `att_${i}`, name: 'n'.repeat(2000), key: 'k'.repeat(43), sha256: 'a'.repeat(64) }));
    await expect(sealRoomMessage('r1', { type: 'attachment', body: 'x'.repeat(16 << 10), files: many })).rejects.toThrow('send fewer files');
  });
});

describe('retirement from the signed device list', () => {
  it('keeps a sign-out pending until the removal is signed, even once the server row is gone', async () => {
    const deleted: string[] = [];
    let listed = true; // the account's identity lists devices; this browser is not verified
    const s = 'A'.repeat(64);
    const master = () => ({
      version: 1, master_key: s, self_signature: s, device_list: { epoch: 1, device_ids: ['SOMEDEVICE01'], signature: s },
      backup_key: { public_key: s, signature: s }, recovery: { wrapped_master_key: s, wrapped_backup_key: s }, pins: { counter: 0, sealed: '' },
    });
    vi.stubGlobal('fetch', vi.fn(async (input: RequestInfo | URL, init?: RequestInit) => {
      const url = String(input);
      if (url === '/api/v1/keys/upload') {
        const req = JSON.parse(String(init?.body)) as { one_time_keys: unknown[] };
        return json({ one_time_key_count: req.one_time_keys.length });
      }
      if (url.startsWith('/api/v1/keys/devices/') && init?.method === 'DELETE') {
        deleted.push(decodeURIComponent(url.slice('/api/v1/keys/devices/'.length)));
        return new Response(null, { status: 204 });
      }
      if (url === '/api/v1/keys/master') return json({ tenant_id: 'default', master: listed ? master() : null });
      if (url.startsWith('/api/v1/to-device')) return json({ messages: [] });
      if (url === '/api/auth/me') return json({ authenticated: true });
      return json({ error: `unexpected ${url}` }, 404);
    }));
    const e = await startE2EE('u_alice');
    const first = retireDevice(); // cannot sign itself off the list, so keys may still come
    expect([await first.wait, first.unsaved(), deleted]).toEqual([false, true, []]);
    expect(await retireDevice(true).wait).toBe(true);
    expect(deleted).toEqual([e.deviceId]);
    expect(pendingRetirements()).toEqual([expect.objectContaining({ device_id: e.deviceId, deleted: true, delisted: false })]);
    await forgetCryptoStore();
    // Next sign-in, the identity no longer lists devices: nothing is left to sign away.
    listed = false;
    await startE2EE('u_alice');
    await vi.waitFor(() => expect(pendingRetirements()).toEqual([]));
  });

  // Earlier builds kept one list; another tab records its own device while this one retires.
  it('keeps each pending device apart, so a tab retiring some never drops another tab\'s', async () => {
    localStorage.setItem('kymessages-e2ee-retire', JSON.stringify([{ user_id: 'u_alice', device_id: 'OLDDEVICE001' }]));
    const deleted: string[] = [];
    vi.stubGlobal('fetch', vi.fn(async (input: RequestInfo | URL, init?: RequestInit) => {
      const url = String(input);
      if (url === '/api/v1/keys/upload') return json({ one_time_key_count: 50 });
      if (url.startsWith('/api/v1/keys/devices/') && init?.method === 'DELETE') {
        deleted.push(decodeURIComponent(url.slice('/api/v1/keys/devices/'.length)));
        // Meanwhile another tab signs a different device out, which it records as pending.
        localStorage.setItem('kymessages-e2ee-retire:u_alice:OTHERTAB0001', JSON.stringify({ user_id: 'u_alice', device_id: 'OTHERTAB0001', deleted: false, delisted: false }));
        return new Response(null, { status: 204 });
      }
      if (url === '/api/v1/keys/master') return json({ tenant_id: 'default', master: null });
      return json({ messages: [] });
    }));
    await startE2EE('u_alice');
    await vi.waitFor(() => expect(deleted).toEqual(['OLDDEVICE001']));
    await vi.waitFor(() => expect(pendingRetirements().map((d) => d.device_id)).toEqual(['OTHERTAB0001']));
    expect(localStorage.getItem('kymessages-e2ee-retire')).toBeNull();
  });

  it('settles a sign-out whose removal from the list lands after sign-out moved on', async () => {
    let releaseMaster: () => void = () => {};
    const masterRead = new Promise<void>((r) => { releaseMaster = r; });
    let hold = false;
    vi.stubGlobal('fetch', vi.fn(async (input: RequestInfo | URL, init?: RequestInit) => {
      const url = String(input);
      if (url === '/api/v1/keys/upload') return json({ one_time_key_count: 50 });
      if (url.startsWith('/api/v1/keys/devices/') && init?.method === 'DELETE') return new Response(null, { status: 204 });
      if (url === '/api/v1/keys/master') {
        if (hold) await masterRead;
        return json({ tenant_id: 'default', master: null });
      }
      return json({ messages: [] });
    }));
    const e = await startE2EE('u_alice');
    hold = true; // the delist's identity read stalls past its bound
    vi.useFakeTimers({ toFake: ['setTimeout'] });
    let retiring: ReturnType<typeof retireDevice>;
    try {
      retiring = retireDevice(true);
      await vi.advanceTimersByTimeAsync(RETIRE_MS);
    } finally {
      vi.useRealTimers();
    }
    expect(await retiring.wait).toBe(true);
    expect(pendingRetirements()).toEqual([expect.objectContaining({ device_id: e.deviceId, deleted: true, delisted: false })]);
    releaseMaster(); // the late removal confirms, and the entry goes
    await vi.waitFor(() => expect(pendingRetirements()).toEqual([]));
  });

  it('replaces a device a refused sign-out took off the list though its deletion failed', async () => {
    vi.stubGlobal('fetch', vi.fn(async (input: RequestInfo | URL, init?: RequestInit) => {
      const url = String(input);
      if (url === '/api/v1/keys/upload') return json({ one_time_key_count: 50 });
      if (url.startsWith('/api/v1/keys/devices/') && init?.method === 'DELETE') return json({ error: 'try later' }, 503);
      if (url === '/api/v1/keys/master') return json({ tenant_id: 'default', master: null });
      return json({ messages: [] });
    }));
    const old = await startE2EE('u_alice');
    const retiring = retireDevice();
    expect(await retiring.wait).toBe(false);
    // The logout is refused (or cancelled): the retiring device no longer lists itself, so it is
    // replaced by one that does, and the old one stays pending.
    await retiring.replaceIfRetired();
    expect((await startE2EE('u_alice')).deviceId).not.toBe(old.deviceId);
    expect(pendingRetirements()).toEqual(expect.arrayContaining([expect.objectContaining({ device_id: old.deviceId })]));
  });
});

describe('retrying encryption work', () => {
  it('says work is waiting after a failed mailbox read, and clears once a retry ran', async () => {
    let down = false;
    vi.stubGlobal('fetch', vi.fn(async (input: RequestInfo | URL) => {
      const url = String(input);
      if (url === '/api/v1/keys/upload') return json({ one_time_key_count: 50 });
      if (url === '/api/v1/keys/master') return json({ tenant_id: 'default', master: null });
      if (url.startsWith('/api/v1/to-device')) return down ? json({ error: 'try later' }, 503) : json({ messages: [] });
      if (url === '/api/auth/me') return json({ authenticated: true });
      return json({ error: `unexpected ${url}` }, 404);
    }));
    await startE2EE('u_alice');
    down = true;
    receiveRoomKeys();
    await vi.waitFor(() => expect(encryptionRetry().pending).toBe(true));
    down = false;
    await retryEncryptionNow();
    expect(encryptionRetry().pending).toBe(false);
  });

  it('opens a message from before this device’s session again when keys arrive', () => {
    expect(retryable(EARLY)).toBe(true);
  });
});

// With fake timers: jumps to each next timer, pausing in real time for the async work between,
// until cond holds.
const realTimeout = globalThis.setTimeout;
async function until(cond: () => boolean): Promise<void> {
  for (let n = 0; n < 2000 && !cond(); n++) {
    await vi.advanceTimersToNextTimerAsync();
    await new Promise((r) => realTimeout(r, 5));
  }
  expect(cond()).toBe(true);
}

describe('Round 4: the retry pipeline over the real key routes', () => {
  it('awaits the backup it retries, stops after its schedule, and recovers by hand', async () => {
    const server = new FakeKeyServer();
    server.join('r1', 'u_alice');
    let backup: 'down' | 'hold' | 'up' = 'up';
    let release = () => {};
    let puts = 0;
    const block: { fn?: Block } = { fn: (method, path) => {
      if (method !== 'PUT' || path !== '/api/v1/keys/backup') return undefined;
      puts++;
      if (backup === 'down') return json({ error: 'down' }, 503);
      if (backup === 'hold') return new Promise<undefined>((r) => { release = () => r(undefined); });
      return undefined;
    } };
    vi.stubGlobal('fetch', vi.fn(httpFake(server, 'u_alice', block)));
    // Fake timers throughout, so the schedule's own timers are the ones advanced; vi.waitFor
    // advances them while it polls.
    vi.useFakeTimers({ toFake: ['setTimeout', 'clearTimeout'] });
    let spent = 0;
    try {
      await startE2EE('u_alice');
      await (await prepareIdentity()).commit();
      await vi.waitFor(() => expect(server.backups.get('u_alice')?.size ?? 0).toBe(0));
      backup = 'down';
      const sealed = sealRoomMessage('r1', { type: 'text', body: 'backed up later' });
      await vi.waitFor(() => expect(puts).toBe(1));
      await sealed;
      await vi.waitFor(() => expect(encryptionRetry()).toEqual({ pending: true, exhausted: false }), { interval: 1 });
      // Five scheduled retries, each awaiting a drain that fails, then no more by itself.
      // Each retry fires once the previous one finished (real async work) and scheduled it.
      for (let i = 0; i < 5; i++) await until(() => puts === i + 2);
      await vi.waitFor(() => expect(encryptionRetry()).toEqual({ pending: true, exhausted: true }), { interval: 1 });
      spent = puts;
      await vi.advanceTimersByTimeAsync(120_000);
      expect(puts).toBe(spent);
      expect(server.backups.get('u_alice')?.size ?? 0).toBe(0);

      // By hand, while the server still fails: tried, and scheduled again.
      await retryEncryptionNow();
      expect(puts).toBe(spent + 1);
      expect(encryptionRetry()).toEqual({ pending: true, exhausted: false });

      // The server is back but slow: pending holds until the write itself finished, and a second
      // retry joins the running one.
      backup = 'hold';
      const run = retryEncryptionNow();
      expect(retryEncryptionNow()).toBe(run);
      await vi.waitFor(() => expect(puts).toBe(spent + 2), { interval: 1 });
      expect(encryptionRetry().pending).toBe(true);
      release();
      await run;
    } finally {
      vi.useRealTimers();
    }
    expect(puts).toBe(spent + 2);
    expect(encryptionRetry()).toEqual({ pending: false, exhausted: false });
    expect(server.backups.get('u_alice')?.size).toBe(1);
  }, 60_000);

  it.each([[400, 1], [409, 2]])('says so when the key backup refuses an upload with %i, until one is taken', async (status, tries) => {
    const server = new FakeKeyServer();
    server.join('r1', 'u_alice');
    let refuse = false;
    let puts = 0;
    vi.stubGlobal('fetch', vi.fn(httpFake(server, 'u_alice', { fn: (method, path) => {
      if (method !== 'PUT' || path !== '/api/v1/keys/backup' || !refuse) return undefined;
      puts++;
      return json({ error: 'refused' }, status);
    } })));
    const stopped = { pending: true, exhausted: true };
    await startE2EE('u_alice');
    await (await prepareIdentity()).commit();
    await identityStatus();
    refuse = true;
    await sealRoomMessage('r1', { type: 'text', body: 'refused' });
    await vi.waitFor(() => expect(encryptionRetry()).toEqual(stopped));
    expect(puts).toBe(tries); // no retry by itself
    // By hand while it is still refused: the notice stays.
    await retryEncryptionNow();
    expect(puts).toBeGreaterThan(tries);
    expect(encryptionRetry()).toEqual(stopped);
    // Another upload that is taken sends the waiting key too, and the notice goes.
    refuse = false;
    await identityStatus();
    await vi.waitFor(() => expect(encryptionRetry()).toEqual({ pending: false, exhausted: false }));
    expect(server.backups.get('u_alice')?.size).toBe(1);
  });

  it('treats an unreachable or failing key server as unavailability, and a refusal as a verdict', async () => {
    const server = new FakeKeyServer();
    let mailbox: 'offline' | '429' | 'refused' | 'up' = 'up';
    vi.stubGlobal('fetch', vi.fn(httpFake(server, 'u_alice', { fn: (method, path) => {
      if (path !== '/api/v1/to-device' || method !== 'GET' || mailbox === 'up') return undefined;
      if (mailbox === 'offline') throw new TypeError('Failed to fetch');
      return mailbox === '429' ? json({ error: 'slow down' }, 429) : json({ error: 'bad request' }, 400);
    } })));
    await startE2EE('u_alice');
    for (const state of ['offline', '429'] as const) {
      mailbox = state;
      receiveRoomKeys();
      await vi.waitFor(() => expect(encryptionRetry().pending).toBe(true));
      mailbox = 'up';
      await retryEncryptionNow();
      expect(encryptionRetry().pending).toBe(false);
    }
    mailbox = 'refused';
    receiveRoomKeys();
    await new Promise((r) => setTimeout(r, 50));
    expect(encryptionRetry().pending).toBe(false);
    // A closed screen's abort is not unavailability.
    expect(isTransient(new DOMException('closed', 'AbortError'))).toBe(false);
  });
});

describe('Round 4: retirement races', () => {
  it('retires pending devices once verified, even when the backup restore that follows fails', async () => {
    const server = new FakeKeyServer();
    let backupDown = false;
    const deleted: string[] = [];
    vi.stubGlobal('fetch', vi.fn(httpFake(server, 'u_alice', { fn: (method, path) => {
      if (method === 'DELETE' && path.startsWith('/api/v1/keys/devices/')) deleted.push(decodeURIComponent(path.slice('/api/v1/keys/devices/'.length)));
      if (backupDown && method === 'GET' && path === '/api/v1/keys/backup') return json({ error: 'down' }, 503);
      return undefined;
    } })));
    const first = await startE2EE('u_alice');
    const p = await prepareIdentity();
    await p.commit();
    await forgetCryptoStore(); // a sign-out whose removal from the list did not land
    await startE2EE('u_alice');
    await vi.waitFor(() => expect(deleted).toContain(first.deviceId));
    expect(pendingRetirements()).toEqual([expect.objectContaining({ device_id: first.deviceId, deleted: true, delisted: false })]);
    backupDown = true;
    // Verified, with the restore left pending for the retry.
    expect(await restoreIdentity(p.recoveryKey)).toBe(0);
    await vi.waitFor(() => expect(pendingRetirements()).toEqual([]));
    expect(server.masters.get('u_alice')!.device_list!.device_ids).not.toContain(first.deviceId);
  });

  it('replaces a stored device whose retirement is pending instead of running it, and deletes only that one', async () => {
    const server = new FakeKeyServer();
    const deleted: string[] = [];
    vi.stubGlobal('fetch', vi.fn(httpFake(server, 'u_alice', { fn: (method, path) => {
      if (method === 'DELETE' && path.startsWith('/api/v1/keys/devices/')) deleted.push(decodeURIComponent(path.slice('/api/v1/keys/devices/'.length)));
      return undefined;
    } })));
    const old = await startE2EE('u_alice');
    localStorage.setItem(`kymessages-e2ee-retire:u_alice:${old.deviceId}`, JSON.stringify({ user_id: 'u_alice', device_id: old.deviceId, deleted: false, delisted: false }));
    vi.stubGlobal('fetch', vi.fn(httpFake(server, 'u_bob')));
    await startE2EE('u_bob'); // closes alice's device, keeping its store
    vi.stubGlobal('fetch', vi.fn(httpFake(server, 'u_alice', { fn: (method, path) => {
      if (method === 'DELETE' && path.startsWith('/api/v1/keys/devices/')) deleted.push(decodeURIComponent(path.slice('/api/v1/keys/devices/'.length)));
      return undefined;
    } })));
    const fresh = await startE2EE('u_alice');
    expect(fresh.deviceId).not.toBe(old.deviceId);
    await vi.waitFor(() => expect(deleted).toEqual([old.deviceId]));
    expect(server.devices.get('u_alice')?.has(fresh.deviceId)).toBe(true);
  });

  it('replaces the touched device when a refused sign-out ends its bounded attempt, though the deletion hangs', async () => {
    const server = new FakeKeyServer();
    vi.stubGlobal('fetch', vi.fn(httpFake(server, 'u_alice', { fn: (method, path) =>
      method === 'DELETE' && path.startsWith('/api/v1/keys/devices/') ? new Promise<Response>(() => undefined) : undefined })));
    const old = await startE2EE('u_alice');
    vi.useFakeTimers({ toFake: ['setTimeout'] });
    let repaired: Promise<void>;
    try {
      const retiring = retireDevice(true);
      await vi.advanceTimersByTimeAsync(RETIRE_MS);
      expect(await retiring.wait).toBe(false);
      repaired = retiring.replaceIfRetired();
      await vi.advanceTimersByTimeAsync(RETIRE_MS);
    } finally {
      vi.useRealTimers();
    }
    await repaired;
    expect((await startE2EE('u_alice')).deviceId).not.toBe(old.deviceId);
    expect(pendingRetirements()).toEqual(expect.arrayContaining([expect.objectContaining({ device_id: old.deviceId })]));
  });

  it('does not record a fully retired device again when a clean sign-out wipes the store', async () => {
    const server = new FakeKeyServer();
    vi.stubGlobal('fetch', vi.fn(httpFake(server, 'u_alice')));
    await startE2EE('u_alice');
    expect(await retireDevice().wait).toBe(true);
    await vi.waitFor(() => expect(pendingRetirements()).toEqual([]));
    await forgetCryptoStore();
    expect(pendingRetirements()).toEqual([]);
  });
});

describe('Round 5: retry sessions and lifecycle', () => {
  const deferred = () => {
    let resolve: (r?: Response) => void = () => {};
    const promise = new Promise<Response | undefined>((r) => { resolve = r; });
    return { promise, resolve };
  };

  it('ignores a failure from a signed-out session: it neither schedules nor changes the next user\'s', async () => {
    const server = new FakeKeyServer();
    server.join('r1', 'u_alice');
    let hold: ReturnType<typeof deferred> | undefined;
    const serveAlice = httpFake(server, 'u_alice', { fn: (method, path) => (method === 'PUT' && path === '/api/v1/keys/backup' && hold ? hold.promise : undefined) });
    // Alice's held write outlives her sign-out (it is not aborted), and then fails.
    vi.stubGlobal('fetch', vi.fn((input: RequestInfo | URL, init?: RequestInit) => serveAlice(input, { ...init, signal: undefined })));
    await startE2EE('u_alice');
    await (await prepareIdentity()).commit();
    hold = deferred();
    await sealRoomMessage('r1', { type: 'text', body: 'x' });
    await new Promise((r) => setTimeout(r, 100));
    await forgetCryptoStore();
    vi.stubGlobal('fetch', vi.fn(httpFake(server, 'u_bob')));
    await startE2EE('u_bob');
    hold.resolve(json({ error: 'down' }, 503));
    await new Promise((r) => setTimeout(r, 100));
    expect(encryptionRetry()).toEqual({ pending: false, exhausted: false });
  });

  it('starts another user with a budget of their own, whatever the previous one left waiting', async () => {
    const server = new FakeKeyServer();
    let mailboxDown = true;
    const serveAlice = httpFake(server, 'u_alice', { fn: (method, path) => (method === 'GET' && path === '/api/v1/to-device' && mailboxDown ? json({ error: 'down' }, 503) : undefined) });
    vi.stubGlobal('fetch', vi.fn(serveAlice));
    await startE2EE('u_alice');
    receiveRoomKeys();
    await vi.waitFor(() => expect(encryptionRetry().pending).toBe(true));
    // Another account in this browser, without a sign-out in between.
    vi.stubGlobal('fetch', vi.fn(httpFake(server, 'u_bob')));
    await startE2EE('u_bob');
    expect(encryptionRetry()).toEqual({ pending: false, exhausted: false });
    mailboxDown = false;
  });

  it('runs one more pass when a failure is reported while a retry runs', async () => {
    const server = new FakeKeyServer();
    let mailboxDown = false;
    let holdMaster: ReturnType<typeof deferred> | undefined;
    vi.stubGlobal('fetch', vi.fn(httpFake(server, 'u_alice', { fn: (method, path) => {
      if (method === 'GET' && path === '/api/v1/to-device' && mailboxDown) return json({ error: 'down' }, 503);
      if (method === 'GET' && path === '/api/v1/keys/master' && holdMaster) {
        const h = holdMaster;
        holdMaster = undefined;
        return h.promise;
      }
      return undefined;
    } })));
    await startE2EE('u_alice');
    await (await prepareIdentity()).commit();
    mailboxDown = true;
    receiveRoomKeys();
    await vi.waitFor(() => expect(encryptionRetry().pending).toBe(true));
    mailboxDown = false;
    // The retry reads the mailbox, then waits (without the lock) on the identity...
    const hold = deferred();
    holdMaster = hold;
    const run = retryEncryptionNow();
    await vi.waitFor(() => expect(holdMaster).toBeUndefined());
    // ...while a mailbox wake fails.
    mailboxDown = true;
    receiveRoomKeys();
    await new Promise((r) => setTimeout(r, 100));
    mailboxDown = false;
    hold.resolve(undefined);
    await run;
    expect(encryptionRetry().pending).toBe(true); // that failure earned one more pass
    await retryEncryptionNow();
    expect(encryptionRetry()).toEqual({ pending: false, exhausted: false });
  });

  it('aborts its own-device check while it waits on the server, and frees the lock', async () => {
    const server = new FakeKeyServer();
    server.join('r1', 'u_alice');
    let stall = false;
    vi.stubGlobal('fetch', vi.fn(httpFake(server, 'u_alice', { fn: (method, path) =>
      stall && method === 'POST' && path === '/api/v1/keys/query' ? new Promise<undefined>(() => undefined) : undefined })));
    const e = await startE2EE('u_alice');
    await (await prepareIdentity()).commit();
    stall = true;
    const ac = new AbortController();
    const check = ownDeviceVerified(e.deviceId, ac.signal);
    await new Promise((r) => setTimeout(r, 100));
    ac.abort(new DOMException('closed', 'AbortError'));
    await expect(check).rejects.toThrow('closed');
    stall = false;
    // The lock it held is free: a send (which takes it) goes through.
    await expect(sealRoomMessage('r1', { type: 'text', body: 'after' })).resolves.toMatch(/megolm/);
    expect(await ownDeviceVerified(e.deviceId)).toBe(true);
  });
});

it('lets a small upload to the key backup finish after the page closed, and no other request', async () => {
  const server = new FakeKeyServer();
  const rooms = Array.from({ length: 40 }, (_, i) => `r${i + 1}`);
  for (const r of rooms) server.join(r, 'u_alice');
  let down = false;
  const answer = httpFake(server, 'u_alice', { fn: (method, path) => (down && method === 'PUT' && path === '/api/v1/keys/backup' ? json({ error: 'down' }, 503) : undefined) });
  const sent: { backup: boolean; size: number; keepalive: boolean }[] = [];
  vi.stubGlobal('fetch', vi.fn((input: RequestInfo | URL, init?: RequestInit) => {
    sent.push({ backup: init?.method === 'PUT' && String(input).endsWith('/api/v1/keys/backup'), size: String(init?.body ?? '').length, keepalive: init?.keepalive === true });
    return answer(input, init);
  }));
  await startE2EE('u_alice');
  await (await prepareIdentity()).commit();
  await sealRoomMessage('r1', { type: 'text', body: 'saved' });
  const small = sent.filter((s) => s.backup);
  expect(small).toHaveLength(1);
  expect(small[0].size).toBeLessThan(60_000);
  expect(small[0].keepalive).toBe(true);
  expect(sent.filter((s) => !s.backup && s.keepalive)).toEqual([]);

  // Many keys at once: a browser would refuse the request with the flag, so it goes without.
  down = true;
  for (const r of rooms.slice(1)) await sealRoomMessage(r, { type: 'text', body: 'waits' });
  down = false;
  sent.length = 0;
  expect(await finishKeyBackup('u_alice')).toMatchObject({ keys: false });
  expect(server.backups.get('u_alice')?.size).toBe(rooms.length);
  const big = sent.filter((s) => s.backup);
  expect(big.some((s) => s.size > 60_000)).toBe(true);
  for (const s of big) expect(s.keepalive).toBe(s.size <= 60_000);
});

describe('signing out with keys that are not in the key backup yet', () => {
  const nothing = { keys: false, unsent: [] };
  const keysLeft = { keys: true, unsent: [] };

  /** alice's browser received bob's message and closed before its key reached the backup. */
  async function closedTooSoon() {
    const server = new FakeKeyServer();
    server.join('r1', 'u_alice', 'u_bob');
    const net: { backup: boolean | 'silent'; puts: number } = { backup: true, puts: 0 };
    vi.stubGlobal('fetch', vi.fn(httpFake(server, 'u_alice', { fn: (method, path) => {
      if (method !== 'PUT' || path !== '/api/v1/keys/backup') return undefined;
      net.puts++;
      if (net.backup === 'silent') return new Promise<undefined>(() => {});
      return net.backup ? undefined : json({ error: 'down' }, 503);
    } })));
    await startE2EE('u_alice');
    const p = await prepareIdentity();
    await p.commit();
    const bob = await CryptoEngine.open('u_bob', server.as('u_bob'), await openCryptoStore('u_bob'));
    await (await bob.prepareIdentity()).commit();
    const message = parseMessage({ id: 'm1', room_id: 'r1', sender_id: 'u_bob', encoding: 'e2ee_room_v1', body: await bob.encrypt('r1', { type: 'text', body: 'read once' }) });
    bob.close();
    net.backup = false;
    receiveRoomKeys();
    await vi.waitFor(async () => expect((await openMessage(message)).body).toBe('read once'));
    closeDevice();
    net.backup = true;
    return { server, net, message, recoveryKey: p.recoveryKey };
  }

  it('keeps the message readable after the next sign-in', async () => {
    const t = await closedTooSoon();
    void startE2EE('u_alice');
    expect(await finishKeyBackup('u_alice')).toEqual(nothing);
    await retireDevice().wait;
    await forgetCryptoStore();
    await startE2EE('u_alice');
    await restoreIdentity(t.recoveryKey);
    expect(await openMessage(t.message)).toMatchObject({ body: 'read once' });
  });

  it('says so when the backup refuses them, and keeps them for the next try', async () => {
    const t = await closedTooSoon();
    t.net.backup = false;
    await startE2EE('u_alice');
    expect(await finishKeyBackup('u_alice')).toEqual(keysLeft);
    expect((await openMessage(t.message)).body).toBe('read once');
    t.net.backup = true;
    expect(await finishKeyBackup('u_alice')).toEqual(nothing);
  });

  it('gives up after BACKUP_MS when the server is silent', async () => {
    const t = await closedTooSoon();
    t.net.backup = 'silent';
    await startE2EE('u_alice');
    const from = Date.now();
    expect(await finishKeyBackup('u_alice')).toEqual(keysLeft);
    expect(Date.now() - from).toBeLessThan(BACKUP_MS + 2500);
  }, 15_000);

  it('says so offline, where the device cannot start', async () => {
    await closedTooSoon();
    vi.stubGlobal('fetch', vi.fn(async () => { throw new TypeError('Failed to fetch'); }));
    void startE2EE('u_alice').catch(() => undefined);
    expect(await finishKeyBackup('u_alice')).toEqual(keysLeft);
  }, 15_000);

  it('only looks where no device runs', async () => {
    const t = await closedTooSoon();
    t.net.puts = 0;
    expect(await finishKeyBackup('u_alice')).toEqual(keysLeft);
    expect(await finishKeyBackup('u_nobody')).toEqual(nothing);
    expect(t.net.puts).toBe(0);
    await startE2EE('u_alice');
    expect(await finishKeyBackup('u_alice')).toEqual(nothing);
    closeDevice();
    expect(await finishKeyBackup('u_alice')).toEqual(nothing);
  });

  it('sends nothing while the published identity is not the one this device verified', async () => {
    const t = await closedTooSoon();
    const phone = await CryptoEngine.open('u_alice', t.server.as('u_alice'), await openCryptoStore('alice_phone'));
    await (await phone.prepareIdentity(true)).commit();
    phone.close();
    t.net.puts = 0;
    await startE2EE('u_alice');
    expect(await finishKeyBackup('u_alice')).toEqual(keysLeft);
    expect(t.net.puts).toBe(0);
  });

  it('sends keys that wait to be compared with the backup too', async () => {
    const t = await closedTooSoon();
    const store = await openCryptoStore('u_alice');
    const queued = await store.list<string>('bq:');
    expect(queued.length).toBeGreaterThan(0);
    await store.write(queued.map(([, ik]): [string, unknown] => [`bqr:${ik}`, ik]), queued.map(([k]) => k));
    store.close();
    expect(await finishKeyBackup('u_alice')).toEqual(keysLeft);
    await startE2EE('u_alice');
    expect(await finishKeyBackup('u_alice')).toEqual(nothing);
    expect(t.server.backups.get('u_alice')?.size).toBeGreaterThan(0);
  });

  it('tells keys that never go to the backup from those that wait, and still protects the ones that wait', async () => {
    const t = await closedTooSoon();
    // A second key of bob's, held here but not fit for the backup, beside the one that waits.
    const store = await openCryptoStore('u_alice');
    const [[key, record]] = await store.list<InboundRecord>('in:');
    await store.write([[`${key}x`, { ...record, verified: false }]]);
    store.close();
    t.net.backup = false;
    await startE2EE('u_alice');
    expect(await finishKeyBackup('u_alice')).toEqual({ keys: true, unsent: [], onlyHere: 'some' });
    // Not given up: the device stays until the person decides about the keys that wait.
    const retiring = retireDevice();
    expect(await retiring.wait).toBe(false);
    expect(retiring.unsaved()).toBe(true);
    expect(await lostAtSignOut('u_alice', false)).toEqual({ keys: true, unsent: [], onlyHere: 'some' });
    t.net.backup = true;
    expect(await finishKeyBackup('u_alice')).toEqual({ keys: false, unsent: [], onlyHere: 'some' });
  });

  it('warns when the keys held here cannot be counted, without giving up those that wait', async () => {
    await closedTooSoon();
    await startE2EE('u_alice');
    expect(await finishKeyBackup('u_alice')).toEqual(nothing);
    const count = vi.spyOn(identityModule, 'heldOnlyHere').mockRejectedValueOnce(new Error('read failed'));
    expect(await lostAtSignOut('u_alice')).toEqual({ ...nothing, onlyHere: 'unknown' });
    count.mockReturnValueOnce(new Promise(() => {})); // never answers
    expect(await lostAtSignOut('u_alice')).toEqual({ ...nothing, onlyHere: 'unknown' });
    const store = await openCryptoStore('u_alice');
    await store.write((await store.list<InboundRecord>('in:')).map(([k, r]) => [k, { ...r, outside: true }]));
    store.close();
    expect(await lostAtSignOut('u_alice')).toEqual({ ...nothing, onlyHere: 'some' });
  });

  it('says that it could not look when the store does not answer', async () => {
    await closedTooSoon();
    const open = vi.spyOn(indexedDB, 'open').mockImplementation(() => ({}) as IDBOpenDBRequest); // never answers
    try {
      expect(await lostAtSignOut('u_alice')).toEqual({ keys: true, onlyHere: 'unknown', unsent: [], unread: true });
    } finally {
      open.mockRestore();
    }
  });

  it('a key that arrives after the first upload still reaches the backup before the device goes', async () => {
    const t = await closedTooSoon();
    await startE2EE('u_alice');
    expect(await finishKeyBackup('u_alice')).toEqual(nothing);
    const bob = await CryptoEngine.open('u_bob', t.server.as('u_bob'), await openCryptoStore('u_bob'));
    await bob.memberLeft('r1'); // a new session, so a key this browser does not have
    const late = parseMessage({ id: 'm2', room_id: 'r1', sender_id: 'u_bob', encoding: 'e2ee_room_v1', body: await bob.encrypt('r1', { type: 'text', body: 'late' }) });
    bob.close();
    expect(await retireDevice().wait).toBe(true);
    expect(await lostAtSignOut('u_alice')).toEqual(nothing);
    await forgetCryptoStore();
    await startE2EE('u_alice');
    await restoreIdentity(t.recoveryKey);
    expect((await openMessage(late)).body).toBe('late');
  });

  // The page may be loaded again meanwhile: only the pending record then names the old device.
  it.each([
    ['the mailbox fails', 'to-device', 503, false],
    ['the mailbox answers badly', 'to-device', 200, false],
    ['the device list fails', 'list/reserve', 503, false],
    ['the device list answers badly', 'list/reserve', 200, false],
    ['the mailbox fails, across a reload', 'to-device', 503, true],
    ['the device list fails, across a reload', 'list/reserve', 503, true],
  ])('keeps the old device of someone who stays while %s', async (_, part, status, reload) => {
    const t = await closedTooSoon();
    let down = false;
    let refused = 0;
    vi.stubGlobal('fetch', vi.fn(httpFake(t.server, 'u_alice', { fn: (method, path) => {
      if (!down || !path.includes(part) || (part === 'to-device' && method !== 'GET')) return undefined;
      refused++;
      return json({ error: 'down' }, status);
    } })));
    const sendLate = async () => {
      const bob = await CryptoEngine.open('u_bob', t.server.as('u_bob'), await openCryptoStore('u_bob'));
      await bob.memberLeft('r1'); // a new session, so a key this browser does not have
      const late = parseMessage({ id: 'm2', room_id: 'r1', sender_id: 'u_bob', encoding: 'e2ee_room_v1', body: await bob.encrypt('r1', { type: 'text', body: 'late' }) });
      bob.close();
      return late;
    };
    const old = await startE2EE('u_alice');
    expect(await finishKeyBackup('u_alice')).toEqual(nothing);
    // Once the device is off the list nobody writes to it; before that, someone may at any time.
    let late = part === 'to-device' ? await sendLate() : undefined;
    const registered = () => t.server.devices.get('u_alice')?.has(old.deviceId);
    down = true;
    const retiring = retireDevice();
    expect([await retiring.wait, retiring.unsaved()]).toEqual([false, true]);

    const realTimeout = setTimeout;
    vi.useFakeTimers({ toFake: ['setTimeout', 'clearTimeout'] });
    /** Lets the schedule's time pass, with some real time for the work of each try. */
    const until = async (done: () => boolean) => {
      for (let i = 0; i < 1000 && !done(); i++) {
        await vi.advanceTimersByTimeAsync(500);
        await new Promise((r) => realTimeout(r, 5));
      }
      expect(done()).toBe(true);
    };
    try {
      void retiring.replaceIfRetired().catch(() => undefined);
      await until(() => encryptionRetry().pending); // said on the page, with "Retry now"
      await until(() => encryptionRetry().exhausted);
      const tries = refused;
      await vi.advanceTimersByTimeAsync(300_000); // it does not go on for ever by itself
      expect(refused).toBe(tries);
    } finally {
      vi.useRealTimers();
    }
    expect(registered()).toBe(true);
    late ??= await sendLate();

    let page: typeof import('./e2ee') = await import('./e2ee');
    if (reload) {
      closeDevice();
      vi.resetModules();
      page = await import('./e2ee');
      await expect(page.startE2EE('u_alice')).rejects.toThrow();
      await vi.waitFor(() => expect(page.encryptionRetry().pending).toBe(true));
      expect(registered()).toBe(true);
    }
    try {
      down = false;
      await page.retryEncryptionNow();
      expect((await page.startE2EE('u_alice')).deviceId).not.toBe(old.deviceId);
      expect((await page.openMessage(late)).body).toBe('late');
      await vi.waitFor(() => expect(registered()).toBe(false));
      expect(page.encryptionRetry()).toEqual({ pending: false, exhausted: false });
    } finally {
      if (reload) await page.forgetCryptoStore();
    }
  }, 30_000);

  it('gives someone who stays a new device at once when the old one can not be on the list', async () => {
    const t = await closedTooSoon();
    const phone = await CryptoEngine.open('u_alice', t.server.as('u_alice'), await openCryptoStore('alice_phone'));
    await (await phone.prepareIdentity(true)).commit(); // another identity by now
    phone.close();
    const old = await startE2EE('u_alice');
    const retiring = retireDevice();
    expect(await retiring.wait).toBe(false);
    await retiring.replaceIfRetired();
    expect((await startE2EE('u_alice')).deviceId).not.toBe(old.deviceId);
  });

  it('counts a message another tab is still saving, without Web Locks too, and not for ever', async () => {
    await closedTooSoon();
    await startE2EE('u_alice');
    expect(await finishKeyBackup('u_alice')).toEqual(nothing);
    vi.stubGlobal('navigator', {});
    const before = new Set(Object.keys(localStorage));
    vi.resetModules();
    const other = await import('./leaveGuard'); // the other tab: its save has not reached the store
    const key = crypto.randomUUID();
    vi.useFakeTimers({ toFake: ['Date', 'setInterval', 'clearInterval'] });
    try {
      other.holdPage(key);
      await other.holdSends();
      expect((await lostAtSignOut('u_alice')).unsent).toEqual([key]);
      // Random IDs and times only.
      const page = '[0-9a-f]{32}';
      const added = Object.keys(localStorage).filter((k) => !before.has(k));
      expect(added).toHaveLength(2);
      for (const k of added) {
        expect(k).toMatch(new RegExp(`^kymessages-(held:${page}:${key}|signing-out:${page})$`));
        expect(localStorage.getItem(k)).toMatch(/^\d{13}$/);
      }
      vi.setSystemTime(Date.now() + 3 * 60_000); // that tab crashed: its timer never ran
      expect(await lostAtSignOut('u_alice')).toEqual(nothing);
    } finally {
      other.releasePage(key);
      vi.useRealTimers();
    }
  });

  it('keeps the device, and the keys in its mailbox, while the last read of them has no answer', async () => {
    const t = await closedTooSoon();
    let stall = false;
    vi.stubGlobal('fetch', vi.fn(httpFake(t.server, 'u_alice', { fn: (method, path) =>
      stall && method === 'GET' && path.startsWith('/api/v1/to-device') ? new Promise<undefined>(() => {}) : undefined })));
    const e = await startE2EE('u_alice');
    expect(await finishKeyBackup('u_alice')).toEqual(nothing);
    const bob = await CryptoEngine.open('u_bob', t.server.as('u_bob'), await openCryptoStore('u_bob'));
    await bob.memberLeft('r1');
    await bob.encrypt('r1', { type: 'text', body: 'late' }); // its key reaches the mailbox
    bob.close();
    stall = true;
    const first = retireDevice();
    expect([await first.wait, first.unsaved()]).toEqual([false, true]);
    expect(t.server.devices.get('u_alice')?.has(e.deviceId)).toBe(true);
    expect(await lostAtSignOut('u_alice', !first.unsaved())).toEqual(keysLeft);
    expect(await retireDevice(true).wait).toBe(true); // the person gave them up
    expect(t.server.devices.get('u_alice')?.has(e.deviceId)).toBe(false);
  });

  it('counts messages that were not sent, kept in the store or only on this page', async () => {
    await closedTooSoon();
    await startE2EE('u_alice');
    const m = (key: string) => ({ key, room_id: 'r1', room_name: 'r', body: 'later', files: [], sent_at: 1 });
    await saveUnsent(m('k1'));
    await saveUnsent(m('k2'));
    await refuseUnsent('k2', 'refused');
    holdPage('k2'); // kept and held: one message
    holdPage('k3');
    expect(await finishKeyBackup('u_alice')).toEqual({ keys: false, unsent: ['k1', 'k2', 'k3'] });
    await dropUnsent('k1');
    releasePage('k2');
    releasePage('k3');
    closeDevice();
    expect(await finishKeyBackup('u_alice')).toEqual({ keys: false, unsent: ['k2'] });
    await startE2EE('u_alice');
    await dropUnsent('k2');
    expect(await finishKeyBackup('u_alice')).toEqual(nothing);
  });
});

describe('a message sent while this device is still being verified', () => {
  const secrets = { master: 'A'.repeat(43), backup: 'B'.repeat(42) + 'A' };
  const text = { type: 'text' as const, body: 'early' };

  /** A new browser of alice, whose identity another device made from the keyring's keys. */
  async function newBrowser() {
    const server = new FakeKeyServer();
    server.join('r1', 'u_alice');
    const phone = await CryptoEngine.open('u_alice', server.as('u_alice'), await openCryptoStore('alice_phone'));
    await (await phone.prepareIdentity(false, secrets)).commit();
    vi.stubGlobal('fetch', vi.fn(httpFake(server, 'u_alice')));
    await startE2EE('u_alice');
    return phone;
  }

  it('waits for the open keyring to verify it, then goes out', async () => {
    const phone = await newBrowser();
    keyring.open = true;
    const sent = sealRoomMessage('r1', text);
    await new Promise((r) => setTimeout(r, 100));
    await restoreKeyringIdentity(secrets);
    const from = Date.now();
    expect(await sent).toBeTruthy();
    expect(Date.now() - from).toBeLessThan(VERIFY_WAIT_MS / 2);
    phone.close();
  });

  it('fails at once where the person has to verify it, and goes out on the next try', async () => {
    const phone = await newBrowser();
    const from = Date.now();
    await expect(sealRoomMessage('r1', text)).rejects.toBeInstanceOf(NotVerified);
    expect(Date.now() - from).toBeLessThan(VERIFY_WAIT_MS / 2);
    await restoreKeyringIdentity(secrets);
    expect(await sealRoomMessage('r1', text)).toBeTruthy();
    phone.close();
  });

  it('fails at once on a device that another one took off the list', async () => {
    const phone = await newBrowser();
    await restoreKeyringIdentity(secrets);
    const { deviceId } = await startE2EE('u_alice');
    await phone.delistDevices([deviceId]);
    expect(await identityStatus()).toMatchObject({ state: 'unverified', removed: expect.any(String) });
    keyring.open = true;
    const from = Date.now();
    await expect(sealRoomMessage('r1', text)).rejects.toBeInstanceOf(NotVerified);
    expect(Date.now() - from).toBeLessThan(VERIFY_WAIT_MS / 2);
    phone.close();
  });

  it('stops waiting when the send is given up', async () => {
    const phone = await newBrowser();
    keyring.open = true;
    const stop = new AbortController();
    const sent = sealRoomMessage('r1', text, undefined, stop.signal);
    setTimeout(() => stop.abort(new Error('given up')), 100);
    await expect(sent).rejects.toThrow('given up');
    phone.close();
  });
});

describe('Round 5: bounded sign-out', () => {
  it('fences a refused sign-out that never reached a device: a slow start-up later keeps its device', async () => {
    const server = new FakeKeyServer();
    let release = () => {};
    let held = true;
    const deleted: string[] = [];
    vi.stubGlobal('fetch', vi.fn(httpFake(server, 'u_alice', { fn: (method, path) => {
      if (method === 'DELETE' && path.startsWith('/api/v1/keys/devices/')) deleted.push(path);
      if (method === 'POST' && path === '/api/v1/keys/upload' && held) return new Promise<undefined>((r) => { release = () => r(undefined); });
      return undefined;
    } })));
    const starting = startE2EE('u_alice');
    vi.useFakeTimers({ toFake: ['setTimeout'] });
    try {
      const retiring = retireDevice();
      await vi.advanceTimersByTimeAsync(RETIRE_MS);
      expect(await retiring.wait).toBe(false);
      const refused = retiring.replaceIfRetired();
      await vi.advanceTimersByTimeAsync(RETIRE_MS);
      await refused;
    } finally {
      vi.useRealTimers();
    }
    held = false;
    release();
    const e = await starting;
    await new Promise((r) => setTimeout(r, 200));
    expect(deleted).toEqual([]);
    expect(pendingRetirements()).toEqual([]);
    expect(server.devices.get('u_alice')?.has(e.deviceId)).toBe(true);
  });

  it('settles a double sign-out once, and one whose deletion answer was lost, keeping the identity', async () => {
    const server = new FakeKeyServer();
    server.join('r1', 'u_alice');
    let lose = false;
    const serve = httpFake(server, 'u_alice');
    vi.stubGlobal('fetch', vi.fn(async (input: RequestInfo | URL, init?: RequestInit) => {
      const r = await serve(input, init);
      // The deletion lands on the server, but its answer never arrives.
      if (lose && init?.method === 'DELETE') throw new TypeError('Failed to fetch');
      return r;
    }));
    await startE2EE('u_alice');
    // Twice at once: both finish, and nothing stays pending.
    expect(await Promise.all([retireDevice().wait, retireDevice().wait])).toEqual([true, true]);
    await vi.waitFor(() => expect(pendingRetirements()).toEqual([]));

    await forgetCryptoStore();
    const old = await startE2EE('u_alice');
    await (await prepareIdentity()).commit();
    const store = await openCryptoStore('u_alice');
    await store.write([['in:sender:session', { kept: true }]]);
    store.close();
    lose = true;
    const retiring = retireDevice();
    expect(await retiring.wait).toBe(false); // the outcome is unknown
    lose = false;
    await retiring.replaceIfRetired();
    const fresh = await startE2EE('u_alice');
    expect(fresh.deviceId).not.toBe(old.deviceId);
    // The replacement keeps the identity (no recovery key needed) and the room keys.
    expect(await identityStatus()).toMatchObject({ state: 'verified' });
    const after = await openCryptoStore('u_alice');
    expect(await after.get('in:sender:session')).toEqual({ kept: true });
    after.close();
    // The next start learns the old device is gone (404) and settles it.
    await vi.waitFor(() => expect(pendingRetirements()).toEqual([]));
  });
});

describe('Round 6', () => {
  it('fences a refused sign-out at once, so a start-up finishing in what was its second wait keeps its device', async () => {
    const server = new FakeKeyServer();
    let release = () => {};
    let held = true;
    const touched: string[] = [];
    vi.stubGlobal('fetch', vi.fn(httpFake(server, 'u_alice', { fn: (method, path) => {
      if ((method === 'DELETE' && path.startsWith('/api/v1/keys/devices/')) || path === '/api/v1/keys/devices/list/reserve') touched.push(`${method} ${path}`);
      if (method === 'POST' && path === '/api/v1/keys/upload' && held) return new Promise<undefined>((r) => { release = () => r(undefined); });
      return undefined;
    } })));
    const starting = startE2EE('u_alice');
    vi.useFakeTimers({ toFake: ['setTimeout'] });
    try {
      const retiring = retireDevice();
      await vi.advanceTimersByTimeAsync(RETIRE_MS);
      expect(await retiring.wait).toBe(false);
      const refused = retiring.replaceIfRetired();
      // The start-up finishes right after the refusal, inside the window the refusal used to
      // wait, before that window ends.
      held = false;
      release();
      await starting;
      await new Promise((r) => setImmediate(r));
      await vi.advanceTimersByTimeAsync(RETIRE_MS);
      await refused;
    } finally {
      vi.useRealTimers();
    }
    const e = await starting;
    await new Promise((r) => setTimeout(r, 200));
    expect(touched).toEqual([]);
    expect(pendingRetirements()).toEqual([]);
    expect(server.devices.get('u_alice')?.has(e.deviceId)).toBe(true);
    expect((await startE2EE('u_alice')).deviceId).toBe(e.deviceId);
  });

  it('keeps a failure reported during a pass even when the pass ends in a verdict', async () => {
    const server = new FakeKeyServer();
    server.refusesKept = true;
    let mailboxDown = false;
    let holdMaster: { promise: Promise<undefined>; resolve: () => void } | undefined;
    vi.stubGlobal('fetch', vi.fn(httpFake(server, 'u_alice', { fn: (method, path) => {
      if (method === 'GET' && path === '/api/v1/to-device' && mailboxDown) return json({ error: 'down' }, 503);
      if (method === 'GET' && path === '/api/v1/keys/master' && holdMaster) {
        const h = holdMaster;
        holdMaster = undefined;
        return h.promise;
      }
      return undefined;
    } })));
    await startE2EE('u_alice');
    const p = await prepareIdentity();
    await p.commit();
    // Alice sees her device list at a newer epoch, which the server later rolls back.
    const m = server.masters.get('u_alice')!;
    const seed = pqc.recoveryUnwrap(pqc.recoveryParse(p.recoveryKey), 'master-key', TENANT, 'u_alice', m.recovery.wrapped_master_key);
    const older = structuredClone(m.device_list!);
    const ids = older.device_ids;
    m.device_list = { epoch: older.epoch + 1, device_ids: ids, signature: pqc.signDeviceList(seed, TENANT, 'u_alice', m.version, older.epoch + 1, ids) };
    await identityStatus();
    mailboxDown = true;
    receiveRoomKeys();
    await vi.waitFor(() => expect(encryptionRetry().pending).toBe(true));
    mailboxDown = false;
    let resolve = () => {};
    holdMaster = { promise: new Promise<undefined>((r) => { resolve = () => r(undefined); }), resolve: () => resolve() };
    const run = retryEncryptionNow();
    await vi.waitFor(() => expect(holdMaster).toBeUndefined());
    mailboxDown = true;
    receiveRoomKeys(); // fails while the pass waits
    await new Promise((r) => setTimeout(r, 100));
    mailboxDown = false;
    m.device_list = older; // the pass then ends in a verdict: a rollback
    const announced = vi.fn();
    const off = onIdentityChanged(announced);
    resolve();
    await run;
    off();
    expect(encryptionRetry().pending).toBe(true);
    // The verdict reaches the gate, whose status now carries the reset action's problem.
    expect(announced).toHaveBeenCalled();
    expect(await identityStatus()).toMatchObject({ state: 'rollback' });
  });

  it('stops waiting for a starting device when its own-device check is aborted, leaving the start-up alone', async () => {
    const server = new FakeKeyServer();
    let release = () => {};
    let held = true;
    vi.stubGlobal('fetch', vi.fn(httpFake(server, 'u_alice', { fn: (method, path) =>
      method === 'POST' && path === '/api/v1/keys/upload' && held ? new Promise<undefined>((r) => { release = () => r(undefined); }) : undefined })));
    const starting = startE2EE('u_alice');
    await new Promise((r) => setTimeout(r, 50));
    const ac = new AbortController();
    const check = ownDeviceVerified('ANYDEVICE001', ac.signal);
    ac.abort(new DOMException('closed', 'AbortError'));
    await expect(check).rejects.toThrow('closed');
    held = false;
    release();
    expect((await starting).userId).toBe('u_alice');
  });
});

describe('Round 6: status checks share one run', () => {
  it('answers concurrent status requests from at most two checks, the last after every request', async () => {
    const server = new FakeKeyServer();
    let masters = 0;
    vi.stubGlobal('fetch', vi.fn(httpFake(server, 'u_alice', { fn: (method, path) => {
      if (method === 'GET' && path === '/api/v1/keys/master') masters++;
      return undefined;
    } })));
    await startE2EE('u_alice');
    await (await prepareIdentity()).commit();
    await new Promise((r) => setTimeout(r, 100));
    masters = 0;
    await identityStatus();
    const one = masters;
    expect(one).toBeGreaterThan(0);
    masters = 0;
    const all = await Promise.all(Array.from({ length: 5 }, () => identityStatus()));
    expect(all.every((s) => s.state === 'verified')).toBe(true);
    expect(masters).toBeLessThanOrEqual(2 * one);
  });
});

describe('verifying a browser that another device took off the list', () => {
  const secrets = { master: 'A'.repeat(43), backup: 'B'.repeat(42) + 'A' };

  /** u_alice's browser here, with its other device, which has just taken it off the list. */
  async function takenOff(keyring?: typeof secrets) {
    const server = new FakeKeyServer();
    const deleted: string[] = [];
    vi.stubGlobal('fetch', vi.fn(httpFake(server, 'u_alice', { fn: (method, path) => {
      if (method === 'DELETE' && path.startsWith('/api/v1/keys/devices/')) deleted.push(decodeURIComponent(path.slice('/api/v1/keys/devices/'.length)));
      return undefined;
    } })));
    const first = await startE2EE('u_alice');
    const p = await prepareIdentity(false, keyring);
    await p.commit();
    const phone = await CryptoEngine.open('u_alice', server.as('u_alice'), await openCryptoStore('alice_phone'));
    await (keyring ? phone.restoreKeyring(keyring) : phone.restoreIdentity(p.recoveryKey));
    await phone.delistDevices([first.deviceId]);
    const st = await identityStatus();
    expect(st).toMatchObject({ state: 'unverified', removed: expect.any(String) });
    const { removed } = st as { removed: string };
    const listed = () => server.masters.get('u_alice')!.device_list!.device_ids;
    expect(listed()).toEqual([phone.deviceId]);
    return { server, deleted, first: first.deviceId, phone, recoveryKey: p.recoveryKey, removed, listed };
  }

  it('gives it a new device ID, and deletes the old one', async () => {
    const t = await takenOff();
    await restoreIdentity(t.recoveryKey);
    const { deviceId } = await startE2EE('u_alice');
    expect(deviceId).not.toBe(t.first);
    expect(await identityStatus()).toMatchObject({ state: 'verified' });
    expect(t.listed()).toEqual([deviceId, t.phone.deviceId].sort());
    expect(await t.phone.ownDeviceVerified(deviceId)).toBe(true);
    await vi.waitFor(() => expect(t.deleted).toEqual([t.first]));
    await vi.waitFor(() => expect(pendingRetirements()).toEqual([]));
    t.phone.close();
  });

  it('pairs the new device ID, not the one taken off', async () => {
    const t = await takenOff();
    const offer = await t.phone.offerVerification();
    const join = await joinVerification(offer.text);
    const { deviceId } = await startE2EE('u_alice');
    expect(deviceId).not.toBe(t.first);
    expect(await offer.poll()).toMatchObject({ code: join.code, device: deviceId });
    await offer.approve();
    await join.finish();
    expect(await identityStatus()).toMatchObject({ state: 'verified' });
    expect(t.listed()).toEqual([deviceId, t.phone.deviceId].sort());
    t.phone.close();
  });

  it('hosted: takes the sign-in started for that removal, and no other', async () => {
    const t = await takenOff(secrets);
    for (const other of [undefined, 'another']) await expect(restoreKeyringIdentity(secrets, other)).rejects.toThrow(/took this one off/);
    expect((await startE2EE('u_alice')).deviceId).toBe(t.first);
    expect(t.listed()).toEqual([t.phone.deviceId]);
    await restoreKeyringIdentity(secrets, t.removed);
    const { deviceId } = await startE2EE('u_alice');
    expect(await identityStatus()).toMatchObject({ state: 'verified' });
    expect(t.listed()).toEqual([deviceId, t.phone.deviceId].sort());
    t.phone.close();
  });
});

describe('Round 7: status belongs to its device start-up', () => {
  it('never lets a status asked of a replaced device stall or answer for its replacement, which updates the gate', async () => {
    const server = new FakeKeyServer();
    let holdOnce: { promise: Promise<undefined>; release: () => void } | undefined;
    vi.stubGlobal('fetch', vi.fn(httpFake(server, 'u_alice', { fn: (method, path) => {
      if (method === 'GET' && path === '/api/v1/keys/master' && holdOnce) {
        const h = holdOnce;
        holdOnce = undefined;
        return h.promise;
      }
      return undefined;
    } })));
    const first = await startE2EE('u_alice');
    await (await prepareIdentity()).commit();
    await new Promise((r) => setTimeout(r, 100));
    let release = () => {};
    holdOnce = { promise: new Promise<undefined>((r) => { release = () => r(undefined); }), release: () => release() };
    const stale = identityStatus().catch((e: unknown) => e);
    await vi.waitFor(() => expect(holdOnce).toBeUndefined()); // that check is now stalled
    const announced = vi.fn();
    const off = onIdentityChanged(announced);
    await replaceDevice(first.deviceId);
    const fresh = await startE2EE('u_alice');
    expect(fresh.deviceId).not.toBe(first.deviceId);
    // The replacement announced itself, and its own status runs at once.
    await vi.waitFor(() => expect(announced).toHaveBeenCalled());
    expect(await identityStatus()).toMatchObject({ state: 'verified' });
    release();
    expect(await stale).toBeInstanceOf(StaleStatus);
    off();
  });
});

describe('Round 8: status and start-ups around a device reset', () => {
  // Counts device start-ups (each uploads keys) and can hold the next identity read.
  function serve(server: FakeKeyServer) {
    const s = { uploads: 0, hold: undefined as undefined | Promise<undefined> };
    vi.stubGlobal('fetch', vi.fn(httpFake(server, 'u_alice', { fn: (method, path) => {
      if (method === 'POST' && path === '/api/v1/keys/upload') s.uploads++;
      if (method === 'GET' && path === '/api/v1/keys/master' && s.hold) {
        const h = s.hold;
        s.hold = undefined;
        return h;
      }
      return undefined;
    } })));
    return s;
  }
  const tick = () => new Promise((r) => setTimeout(r, 50));

  it('fails a queued status stale while the device is replaced, and starts nothing until the reset is stored', async () => {
    const server = new FakeKeyServer();
    const s = serve(server);
    const first = await startE2EE('u_alice');
    await (await prepareIdentity()).commit();
    await new Promise((r) => setTimeout(r, 100));
    s.hold = new Promise<undefined>(() => {}); // the running check stalls
    const running = identityStatus().catch((e: unknown) => e);
    const queued = identityStatus().catch((e: unknown) => e);
    await vi.waitFor(() => expect(s.hold).toBeUndefined());
    let letReset = () => {};
    const gate = new Promise<void>((r) => { letReset = r; });
    const reset = CryptoEngine.resetDevice.bind(CryptoEngine);
    const spy = vi.spyOn(CryptoEngine, 'resetDevice').mockImplementation(async (...a) => { await gate; return reset(...a); });
    const peer = new BroadcastChannel('kymessages-room-keys');
    const heard: string[] = [];
    peer.onmessage = ({ data }: MessageEvent<{ type?: string } | null>) => { if (data?.type) heard.push(data.type); };
    const replaced = replaceDevice(first.deviceId);
    await vi.waitFor(() => expect(spy).toHaveBeenCalled());
    const uploads = s.uploads;
    expect(await running).toBeInstanceOf(StaleStatus);
    expect(await queued).toBeInstanceOf(StaleStatus);
    // A fresh check and a manual retry during the reset wait for it, starting nothing.
    const fresh = identityStatus();
    const retried = retryEncryptionNow();
    await tick();
    expect(s.uploads).toBe(uploads);
    expect(heard).toEqual(['device-reset']); // other tabs hear it is stored only once it is
    letReset();
    await replaced;
    await vi.waitFor(() => expect(heard).toEqual(['device-reset', 'device-reset-done']));
    peer.close();
    await retried;
    expect(await fresh).toMatchObject({ state: 'verified' });
    expect((await startE2EE('u_alice')).deviceId).not.toBe(first.deviceId);
  });

  it('answers a status asked of a start-up that then failed after sign-out as stale', async () => {
    const server = new FakeKeyServer();
    let fail = () => {};
    vi.stubGlobal('fetch', vi.fn(httpFake(server, 'u_alice', { fn: (method, path) =>
      method === 'POST' && path === '/api/v1/keys/upload' ? new Promise<Response>((r) => { fail = () => r(json({ error: 'down' }, 503)); }) : undefined })));
    void startE2EE('u_alice').catch(() => undefined);
    const asked = identityStatus().catch((e: unknown) => e);
    await vi.waitFor(() => expect(fail).not.toBe(undefined));
    await tick();
    await forgetCryptoStore();
    fail();
    expect(await asked).toBeInstanceOf(StaleStatus);
  });

  it('waits out another tab\'s reset of this device, then has the gate ask again', async () => {
    const server = new FakeKeyServer();
    const s = serve(server);
    const first = await startE2EE('u_alice');
    await (await prepareIdentity()).commit();
    await new Promise((r) => setTimeout(r, 100));
    const announced = vi.fn();
    const off = onIdentityChanged(announced);
    const otherTab = new BroadcastChannel('kymessages-room-keys');
    otherTab.postMessage({ type: 'device-reset', user_id: 'u_alice', device_id: first.deviceId, op: 'op-1' });
    await vi.waitFor(() => expect(encryptionReadyFor('u_alice')).toBe(false));
    const uploads = s.uploads;
    const fresh = identityStatus();
    await tick();
    // Before the reset is stored nothing starts, and the gate is not told yet.
    expect(s.uploads).toBe(uploads);
    expect(announced).not.toHaveBeenCalled();
    const store = await openCryptoStore('u_alice');
    await CryptoEngine.resetDevice('u_alice', first.deviceId, store);
    store.close();
    otherTab.postMessage({ type: 'device-reset-done', user_id: 'u_alice', device_id: first.deviceId, op: 'op-1' });
    await vi.waitFor(() => expect(announced).toHaveBeenCalled());
    expect(await fresh).toMatchObject({ state: 'verified' });
    expect((await startE2EE('u_alice')).deviceId).not.toBe(first.deviceId);
    otherTab.close();
    off();
  });

  it('ignores duplicate peer device-reset notices while one is already held', async () => {
    const server = new FakeKeyServer();
    const s = serve(server);
    const first = await startE2EE('u_alice');
    await (await prepareIdentity()).commit();
    await new Promise((r) => setTimeout(r, 100));
    const otherTab = new BroadcastChannel('kymessages-room-keys');
    otherTab.postMessage({ type: 'device-reset', user_id: 'u_alice', device_id: first.deviceId, op: 'op-dup' });
    await vi.waitFor(() => expect(encryptionReadyFor('u_alice')).toBe(false));
    const uploads = s.uploads;
    // Start a status check waiting on the first hold, then send a duplicate device-reset for the same op.
    const fresh = identityStatus();
    otherTab.postMessage({ type: 'device-reset', user_id: 'u_alice', device_id: first.deviceId, op: 'op-dup' });
    await tick();
    expect(s.uploads).toBe(uploads);
    const store = await openCryptoStore('u_alice');
    await CryptoEngine.resetDevice('u_alice', first.deviceId, store);
    store.close();
    otherTab.postMessage({ type: 'device-reset-done', user_id: 'u_alice', device_id: first.deviceId, op: 'op-dup' });
    expect(await fresh).toMatchObject({ state: 'verified' });
    expect((await startE2EE('u_alice')).deviceId).not.toBe(first.deviceId);
    otherTab.close();
  });
});

describe('Round 9: correlated reset holds, direct restart, live verdicts & hygiene', () => {
  function serveUser(server: FakeKeyServer, userRef: { current: string }, hooks?: {
    onUpload?: () => void;
    holdUpload?: () => Promise<undefined> | undefined;
    holdMaster?: () => Promise<undefined> | undefined;
  }) {
    vi.stubGlobal('fetch', vi.fn((input: RequestInfo | URL, init?: RequestInit) => {
      const url = typeof input === 'string' ? input : input instanceof URL ? input.toString() : input.url;
      const method = (init?.method ?? 'GET').toUpperCase();
      const path = new URL(url, 'http://localhost').pathname;
      const fn = httpFake(server, userRef.current, {
        fn: () => {
          if (method === 'POST' && path === '/api/v1/keys/upload') {
            hooks?.onUpload?.();
            return hooks?.holdUpload?.();
          }
          if (method === 'GET' && path === '/api/v1/keys/master') {
            return hooks?.holdMaster?.();
          }
          return undefined;
        },
      });
      return fn(input, init);
    }));
  }
  const tick = () => new Promise((r) => setTimeout(r, 50));

  it('correlates two peers\' overlapping holds, ignores mismatched/duplicate notices, and resolves fresh status only after both settle', async () => {
    const server = new FakeKeyServer();
    let uploads = 0;
    serveUser(server, { current: 'u_alice' }, { onUpload: () => { uploads++; } });
    const first = await startE2EE('u_alice');
    await (await prepareIdentity()).commit();
    await tick();

    const ch = new BroadcastChannel('kymessages-room-keys');
    ch.postMessage({ type: 'device-reset', user_id: 'u_alice', device_id: first.deviceId, op: 'op-a' });
    await vi.waitFor(() => expect(encryptionReadyFor('u_alice')).toBe(false));
    // Duplicate of op-a plus an independent second peer op-b.
    ch.postMessage({ type: 'device-reset', user_id: 'u_alice', device_id: first.deviceId, op: 'op-a' });
    ch.postMessage({ type: 'device-reset', user_id: 'u_alice', device_id: first.deviceId, op: 'op-b' });
    const uploadsBefore = uploads;
    const fresh = identityStatus();
    await tick();
    expect(uploads).toBe(uploadsBefore);

    // Mismatched completion does nothing.
    ch.postMessage({ type: 'device-reset-done', user_id: 'u_alice', device_id: first.deviceId, op: 'op-unknown' });
    await tick();
    expect(uploads).toBe(uploadsBefore);

    // Completing op-a does not release while op-b is still pending.
    ch.postMessage({ type: 'device-reset-done', user_id: 'u_alice', device_id: first.deviceId, op: 'op-a' });
    await tick();
    expect(uploads).toBe(uploadsBefore);

    // Completing op-b releases the hold and restarts with the replacement device.
    const store = await openCryptoStore('u_alice');
    await CryptoEngine.resetDevice('u_alice', first.deviceId, store);
    store.close();
    ch.postMessage({ type: 'device-reset-done', user_id: 'u_alice', device_id: first.deviceId, op: 'op-b' });
    expect(await fresh).toMatchObject({ state: 'verified' });
    expect((await startE2EE('u_alice')).deviceId).not.toBe(first.deviceId);
    ch.close();
  });

  it('tracks timeouts per peer attempt so a timed-out first op does not clear a later active hold', async () => {
    const server = new FakeKeyServer();
    let uploads = 0;
    serveUser(server, { current: 'u_alice' }, { onUpload: () => { uploads++; } });
    const first = await startE2EE('u_alice');
    await (await prepareIdentity()).commit();
    await tick();

    const ch = new BroadcastChannel('kymessages-room-keys');
    vi.useFakeTimers({ toFake: ['setTimeout', 'clearTimeout'] });
    try {
      ch.postMessage({ type: 'device-reset', user_id: 'u_alice', device_id: first.deviceId, op: 'op-1' });
      await vi.advanceTimersByTimeAsync(10);
      expect(encryptionReadyFor('u_alice')).toBe(false);
      const uploadsBefore = uploads;

      // Halfway through op-1's fallback window, op-2 arrives.
      await vi.advanceTimersByTimeAsync(6_000);
      ch.postMessage({ type: 'device-reset', user_id: 'u_alice', device_id: first.deviceId, op: 'op-2' });
      await vi.advanceTimersByTimeAsync(10);

      // op-1's 10s fallback expires at t=10s, but op-2 is still pending so nothing restarts yet.
      await vi.advanceTimersByTimeAsync(5_000);
      expect(uploads).toBe(uploadsBefore);

      // A late completion for the already-timed-out op-1 is ignored.
      ch.postMessage({ type: 'device-reset-done', user_id: 'u_alice', device_id: first.deviceId, op: 'op-1' });
      await vi.advanceTimersByTimeAsync(10);
      expect(uploads).toBe(uploadsBefore);

      // op-2's completion releases the hold and triggers the direct restart.
      vi.useRealTimers();
      const store = await openCryptoStore('u_alice');
      await CryptoEngine.resetDevice('u_alice', first.deviceId, store);
      store.close();
      ch.postMessage({ type: 'device-reset-done', user_id: 'u_alice', device_id: first.deviceId, op: 'op-2' });
      await vi.waitFor(() => expect(encryptionReadyFor('u_alice')).toBe(true));
      expect((await startE2EE('u_alice')).deviceId).not.toBe(first.deviceId);
    } finally {
      vi.useRealTimers();
      ch.close();
    }
  });

  it('restarts the still-current entry directly when the final peer hold resolves, even with no gate listener', async () => {
    const server = new FakeKeyServer();
    let uploads = 0;
    serveUser(server, { current: 'u_alice' }, { onUpload: () => { uploads++; } });
    const first = await startE2EE('u_alice');
    await (await prepareIdentity()).commit();
    await tick();

    // No onIdentityChanged listener subscribed at all.
    const ch = new BroadcastChannel('kymessages-room-keys');
    ch.postMessage({ type: 'device-reset', user_id: 'u_alice', device_id: first.deviceId, op: 'op-direct' });
    await vi.waitFor(() => expect(encryptionReadyFor('u_alice')).toBe(false));
    const uploadsBefore = uploads;
    const store = await openCryptoStore('u_alice');
    await CryptoEngine.resetDevice('u_alice', first.deviceId, store);
    store.close();
    ch.postMessage({ type: 'device-reset-done', user_id: 'u_alice', device_id: first.deviceId, op: 'op-direct' });

    await vi.waitFor(() => expect(encryptionReadyFor('u_alice')).toBe(true));
    expect(uploads).toBeGreaterThan(uploadsBefore);
    expect((await startE2EE('u_alice')).deviceId).not.toBe(first.deviceId);
    ch.close();
  });

  it('carries no peer-reset restart across sign-out or account switch', async () => {
    const server = new FakeKeyServer();
    const userRef = { current: 'u_alice' };
    let uploads = 0;
    serveUser(server, userRef, { onUpload: () => { uploads++; } });
    const alice = await startE2EE('u_alice');
    await tick();

    const ch = new BroadcastChannel('kymessages-room-keys');
    ch.postMessage({ type: 'device-reset', user_id: 'u_alice', device_id: alice.deviceId, op: 'op-signout' });
    await vi.waitFor(() => expect(encryptionReadyFor('u_alice')).toBe(false));

    // Sign out and switch to u_bob before op-signout finishes.
    await forgetCryptoStore();
    userRef.current = 'u_bob';
    const bob = await startE2EE('u_bob');
    await tick();
    const uploadsBob = uploads;

    ch.postMessage({ type: 'device-reset-done', user_id: 'u_alice', device_id: alice.deviceId, op: 'op-signout' });
    await tick();
    expect(uploads).toBe(uploadsBob);
    expect(encryptionReadyFor('u_bob')).toBe(true);
    expect(encryptionReadyFor('u_alice')).toBe(false);
    expect((await startE2EE('u_bob')).deviceId).toBe(bob.deviceId);
    ch.close();
  });

  it('does not let a peer completion bypass an overlapping local replaceDevice or a second replaceDevice overwrite the local fence', async () => {
    const server = new FakeKeyServer();
    let uploads = 0;
    serveUser(server, { current: 'u_alice' }, { onUpload: () => { uploads++; } });
    const first = await startE2EE('u_alice');
    await (await prepareIdentity()).commit();
    await tick();

    let releaseLocalReset!: () => void;
    const localBlocked = new Promise<void>((r) => { releaseLocalReset = r; });
    const realReset = CryptoEngine.resetDevice.bind(CryptoEngine);
    let resetCalls = 0;
    vi.spyOn(CryptoEngine, 'resetDevice').mockImplementation(async (...args) => {
      resetCalls++;
      await localBlocked;
      return realReset(...args);
    });

    const uploadsBefore = uploads;
    const r1 = replaceDevice(first.deviceId);
    await vi.waitFor(() => expect(resetCalls).toBe(1));
    // Second replaceDevice call after invalidation joins the active local fence instead of overwriting it.
    const r2 = replaceDevice(first.deviceId);
    expect(resetCalls).toBe(1);

    // Overlapping peer reset starts and finishes while the local reset is still blocked.
    const ch = new BroadcastChannel('kymessages-room-keys');
    ch.postMessage({ type: 'device-reset', user_id: 'u_alice', device_id: first.deviceId, op: 'op-overlap' });
    await tick();
    ch.postMessage({ type: 'device-reset-done', user_id: 'u_alice', device_id: first.deviceId, op: 'op-overlap' });
    await tick();
    // Peer completion must NOT bypass the still-running local reset hold.
    expect(uploads).toBe(uploadsBefore);

    // A second peer op starts while local is still running; releasing local alone still waits for op-after.
    ch.postMessage({ type: 'device-reset', user_id: 'u_alice', device_id: first.deviceId, op: 'op-after' });
    await tick();
    releaseLocalReset();
    await tick();
    expect(uploads).toBe(uploadsBefore);

    // Once op-after finishes, both r1 and r2 complete and start the replacement device.
    ch.postMessage({ type: 'device-reset-done', user_id: 'u_alice', device_id: first.deviceId, op: 'op-after' });
    await Promise.all([r1, r2]);
    expect(resetCalls).toBe(1);
    expect(uploads).toBeGreaterThan(uploadsBefore);
    expect((await startE2EE('u_alice')).deviceId).not.toBe(first.deviceId);
    ch.close();
  });

  it('maps a fresh status check awaiting restart to StaleStatus when signed out or invalidated mid-restart', async () => {
    const server = new FakeKeyServer();
    let releaseUpload!: () => void;
    let holdNextUpload = false;
    serveUser(server, { current: 'u_alice' }, {
      holdUpload: () => {
        if (!holdNextUpload) return undefined;
        holdNextUpload = false;
        return new Promise<undefined>((r) => { releaseUpload = () => r(undefined); });
      },
    });
    const first = await startE2EE('u_alice');
    await tick();

    const ch = new BroadcastChannel('kymessages-room-keys');
    ch.postMessage({ type: 'device-reset', user_id: 'u_alice', device_id: first.deviceId, op: 'op-stale' });
    await vi.waitFor(() => expect(encryptionReadyFor('u_alice')).toBe(false));

    // Fresh status check awaits the peer hold, then sign-out cancels it -> StaleStatus.
    const freshSignOut = identityStatus().catch((e: unknown) => e);
    await forgetCryptoStore();
    ch.postMessage({ type: 'device-reset-done', user_id: 'u_alice', device_id: first.deviceId, op: 'op-stale' });
    expect(await freshSignOut).toBeInstanceOf(StaleStatus);

    // Now test mid-restart invalidation: start again, invalidate via peer reset, let restart block on upload,
    // then sign out before upload finishes -> StaleStatus.
    const second = await startE2EE('u_alice');
    await tick();
    ch.postMessage({ type: 'device-reset', user_id: 'u_alice', device_id: second.deviceId, op: 'op-mid' });
    await vi.waitFor(() => expect(encryptionReadyFor('u_alice')).toBe(false));
    holdNextUpload = true;
    const freshMid = identityStatus().catch((e: unknown) => e);
    const store = await openCryptoStore('u_alice');
    await CryptoEngine.resetDevice('u_alice', second.deviceId, store);
    store.close();
    ch.postMessage({ type: 'device-reset-done', user_id: 'u_alice', device_id: second.deviceId, op: 'op-mid' });
    await tick();
    await forgetCryptoStore();
    releaseUpload?.();
    expect(await freshMid).toBeInstanceOf(StaleStatus);
    ch.close();
  });

  async function resetMasterOnServer(server: FakeKeyServer, userId: string): Promise<string> {
    const m = pqc.masterGenerate();
    const b = pqc.xwingGenerate();
    const rk = pqc.recoveryGenerate();
    const cur = server.masters.get(userId)!;
    const version = cur.version + 1;
    await server.as(userId).putMaster({
      expected_version: cur.version,
      master_key: m.public_key,
      self_signature: pqc.signMaster(m.seed, TENANT, userId),
      backup_key: { public_key: b.public, signature: pqc.signBackupKey(m.seed, TENANT, userId, version, b.public) },
      recovery: {
        wrapped_master_key: pqc.recoveryWrap(rk.key, 'master-key', TENANT, userId, m.seed),
        wrapped_backup_key: pqc.recoveryWrap(rk.key, 'backup-key', TENANT, userId, b.seed),
      },
    });
    return pqc.fingerprint(m.public_key);
  }

  it('gives a server restored from a backup the newer device list and pins back as they were signed, and none of it is sent before', async () => {
    const server = new FakeKeyServer();
    serveUser(server, { current: 'u_alice' });
    const alice = await startE2EE('u_alice');
    await (await prepareIdentity()).commit();
    const backup = server.backup();
    const bob = await CryptoEngine.open('u_bob', server.as('u_bob'), await openCryptoStore('u_bob_peer'));
    await (await bob.prepareIdentity()).commit();
    server.join('r1', 'u_alice', 'u_bob');
    await sealRoomMessage('r1', { type: 'text', body: 'pins bob' });
    bob.close();
    const before = structuredClone(server.masters.get('u_alice')!);
    const puts = (path: string) => vi.mocked(fetch).mock.calls.filter(([u, i]) => String(u) === path && i?.method === 'PUT').map(([, i]) => JSON.parse(String(i!.body)) as Record<string, unknown>);
    for (const b of puts('/api/v1/keys/devices/list')) expect(b).not.toHaveProperty('kept');
    for (const b of puts('/api/v1/keys/pins')) expect(b).not.toHaveProperty('counter');
    vi.mocked(fetch).mockClear();
    server.restoreFrom({ ...backup, devices: server.backup().devices });
    const lost = structuredClone(server.masters.get('u_alice')!);
    expect(lost.pins.counter).toBeLessThan(before.pins.counter);
    server.masters.get('u_alice')!.device_list = undefined; // the backup was made before the first list
    await alice.identityStatus();
    const { epoch, device_ids, signature } = before.device_list!;
    expect(puts('/api/v1/keys/devices/list')).toEqual([{ version: 1, expected_epoch: 0, epoch, device_ids, signature, kept: true }]);
    expect(puts('/api/v1/keys/pins')).toEqual([{ version: 1, expected_counter: lost.pins.counter, counter: before.pins.counter, sealed: before.pins.sealed, signature: expect.any(String) as string }]);
    expect(server.masters.get('u_alice')!.pins).toEqual(before.pins);
  });

  it('delivers live Rollback and NotVerified verdicts from receiveRoomKeys, checkRoomIdentities, and sealRoomMessage without acking mail or burning retry budget', async () => {
    const server = new FakeKeyServer();
    server.refusesKept = true;
    serveUser(server, { current: 'u_alice' });
    const alice = await startE2EE('u_alice');
    await (await prepareIdentity()).commit();
    // Create verified Bob on the same FakeKeyServer and send Alice a room key in r1.
    const bobStore = await openCryptoStore('u_bob_peer');
    const bob = await CryptoEngine.open('u_bob', server.as('u_bob'), bobStore);
    await (await bob.prepareIdentity()).commit();
    server.join('r1', 'u_alice', 'u_bob');
    await bob.encrypt('r1', { type: 'text', body: 'hi alice' });
    bob.close();
    const pendingMail = () => server.mail.get(`u_alice\n${alice.deviceId}`)?.length ?? 0;
    expect(pendingMail()).toBeGreaterThan(0);

    // 1. First test Rollback on ordinary receiveRoomKeys wake: snapshot pins at counter 0,
    // advance Alice's pin counter by sending in r2 to Carol, then roll back server pins to 0.
    const carolStore = await openCryptoStore('u_carol_peer');
    const carol = await CryptoEngine.open('u_carol', server.as('u_carol'), carolStore);
    await (await carol.prepareIdentity()).commit();
    server.join('r2', 'u_alice', 'u_carol');
    const oldPins = structuredClone(server.masters.get('u_alice')!.pins);
    await sealRoomMessage('r2', { type: 'text', body: 'advance pin counter' });
    carol.close();
    expect(server.masters.get('u_alice')!.pins.counter).toBeGreaterThan(oldPins.counter);
    server.masters.get('u_alice')!.pins = oldPins;

    const announced = vi.fn();
    const off = onIdentityChanged(announced);

    receiveRoomKeys();
    await vi.waitFor(() => expect(announced).toHaveBeenCalledTimes(1));
    expect(pendingMail()).toBeGreaterThan(0);
    expect(encryptionRetry().pending).toBe(false);

    // 2. Now reset Alice's identity on the server so receive/check/send hit NotVerified.
    await resetMasterOnServer(server, 'u_alice');

    announced.mockClear();
    receiveRoomKeys();
    await vi.waitFor(() => expect(announced).toHaveBeenCalledTimes(1));
    expect(pendingMail()).toBeGreaterThan(0);
    expect(encryptionRetry().pending).toBe(false);

    // 3. Room-open checkRoomIdentities delivers the verdict to the gate.
    announced.mockClear();
    checkRoomIdentities('r1');
    await vi.waitFor(() => expect(announced).toHaveBeenCalledTimes(1));

    // 4. sealRoomMessage delivers the verdict to the gate AND retains the original NotVerified error.
    announced.mockClear();
    await expect(sealRoomMessage('r1', { type: 'text', body: 'blocked' })).rejects.toBeInstanceOf(NotVerified);
    expect(announced).toHaveBeenCalledTimes(1);

    off();
  });

  it('never lets a stale account or entry verdict refresh a newer account', async () => {
    const server = new FakeKeyServer();
    const userRef = { current: 'u_alice' };
    let releaseMaster!: () => void;
    let holdNextMaster = false;
    serveUser(server, userRef, {
      holdMaster: () => {
        if (!holdNextMaster) return undefined;
        holdNextMaster = false;
        return new Promise<undefined>((r) => { releaseMaster = () => r(undefined); });
      },
    });
    const alice = await startE2EE('u_alice');
    await (await prepareIdentity()).commit();
    const bobStore = await openCryptoStore('u_bob_stale');
    const bob = await CryptoEngine.open('u_bob', server.as('u_bob'), bobStore);
    await (await bob.prepareIdentity()).commit();
    server.join('r1', 'u_alice', 'u_bob');
    await bob.encrypt('r1', { type: 'text', body: 'mail for alice' });
    bob.close();
    await resetMasterOnServer(server, 'u_alice');

    // Trigger receiveRoomKeys on Alice while her getMaster check is held in flight.
    holdNextMaster = true;
    receiveRoomKeys();
    await tick();

    // Sign out Alice and switch to Bob BEFORE Alice's in-flight verdict completes.
    await forgetCryptoStore();
    userRef.current = 'u_bob';
    await startE2EE('u_bob');
    const announced = vi.fn();
    const off = onIdentityChanged(announced);

    // Release Alice's stale verdict: it must NOT refresh Bob's gate.
    releaseMaster?.();
    await tick();
    expect(announced).not.toHaveBeenCalled();
    expect(alice.deviceId).toBeDefined();
    off();
  });

  it('does not start the engine or leak rejections when ownDeviceVerified is pre-aborted, and announces acceptIdentity once via engine', async () => {
    const server = new FakeKeyServer();
    let uploads = 0;
    serveUser(server, { current: 'u_alice' }, { onUpload: () => { uploads++; } });

    // Pre-aborted ownDeviceVerified before any startE2EE must reject immediately without starting.
    const ac = new AbortController();
    ac.abort(new DOMException('already closed', 'AbortError'));
    await expect(ownDeviceVerified('dev_other', ac.signal)).rejects.toThrow(/already closed/);
    expect(uploads).toBe(0);

    // acceptIdentity announces once (from engine's fenced onIdentityChange), not twice.
    const alice = await startE2EE('u_alice');
    await (await prepareIdentity()).commit();
    const bobStore = await openCryptoStore('u_bob_accept');
    const bob = await CryptoEngine.open('u_bob', server.as('u_bob'), bobStore);
    await (await bob.prepareIdentity()).commit();
    server.join('r1', 'u_alice', 'u_bob');
    await alice.encrypt('r1', { type: 'text', body: 'pin bob' });
    const prevFp = pqc.fingerprint(server.masters.get('u_bob')!.master_key);
    const nextFp = await resetMasterOnServer(server, 'u_bob');
    bob.close();
    await alice.checkRoom('r1');
    const announced = vi.fn();
    const off = onIdentityChanged(announced);
    await acceptIdentity('u_bob', prevFp, nextFp);
    expect(announced).toHaveBeenCalledTimes(1);
    off();
  });

  it('names the members whose identity changed, until the change is accepted', async () => {
    const server = new FakeKeyServer();
    serveUser(server, { current: 'u_alice' }, {});
    const alice = await startE2EE('u_alice');
    await (await prepareIdentity()).commit();
    const bob = await CryptoEngine.open('u_bob', server.as('u_bob'), await openCryptoStore('u_bob_unsent'));
    await (await bob.prepareIdentity()).commit();
    server.join('r1', 'u_alice', 'u_bob');
    server.join('r2', 'u_alice');
    await alice.encrypt('r1', { type: 'text', body: 'pin bob' });
    expect(await changedMembers('r1')).toEqual([]);
    const before = pqc.fingerprint(server.masters.get('u_bob')!.master_key);
    const after = await resetMasterOnServer(server, 'u_bob');
    bob.close();
    expect(await changedMembers('r1')).toEqual(['u_bob']); // from a fresh query, not a cached one
    expect(await changedMembers('r2')).toEqual([]);
    await expect(alice.encrypt('r1', { type: 'text', body: 'to bob' })).rejects.toMatchObject({ userId: 'u_bob', message: expect.stringMatching(/Accept the new identity/) });
    await acceptIdentity('u_bob', before, after);
    expect(await changedMembers('r1')).toEqual([]);
  });

  it('refuses a kept message a new member would read, by the members it encrypts for', async () => {
    const server = new FakeKeyServer();
    serveUser(server, { current: 'u_alice' }, {});
    await startE2EE('u_alice');
    await (await prepareIdentity()).commit();
    const bob = await CryptoEngine.open('u_bob', server.as('u_bob'), await openCryptoStore('u_bob_unsent'));
    await (await bob.prepareIdentity()).commit();
    server.join('r1', 'u_alice');
    const m = { key: 'k1', room_id: 'r1', room_name: 'r', body: 'secret', files: [], sent_at: 1 };
    await saveUnsent(m);
    await sealRoomMessage('r1', { type: 'text', body: 'secret' }, m);
    const [kept] = await listUnsent();
    expect(kept.members).toEqual(['u_alice']);

    server.join('r1', 'u_bob');
    const sent = server.sent.length;
    const reads = vi.mocked(fetch).mock.calls.length;
    await expect(sealRoomMessage('r1', { type: 'text', body: 'secret' }, kept)).rejects.toMatchObject({ userId: 'u_bob' });
    expect(server.sent.length).toBe(sent); // bob got no key
    const roomReads = vi.mocked(fetch).mock.calls.slice(reads).filter(([u]) => String(u).endsWith('/api/v1/rooms/r1'));
    expect(roomReads).toHaveLength(1); // judged by the one list the keys would go to
    await sealRoomMessage('r1', { type: 'text', body: 'secret' }, m); // a new Send, or Retry
    expect(server.sent.length).toBeGreaterThan(sent);
    bob.close();
  });
});

describe('sending while the key server is busy', () => {
  const people = async (block: (route: string) => Response | Promise<undefined> | undefined) => {
    const server = new FakeKeyServer();
    const posts: string[] = [];
    vi.stubGlobal('fetch', vi.fn(httpFake(server, 'u_alice', { fn: (method, path, body) => {
      if (`${method} ${path}` !== 'POST /api/v1/rooms/r1/messages') return block(`${method} ${path}`);
      posts.push(body.idempotency_key);
      return json({ message: { id: `m_${posts.length}`, room_id: 'r1', sender_id: 'u_alice', encoding: 'e2ee_room_v1', body: body.body } });
    } })));
    const open = async (user: string) => {
      const e = await CryptoEngine.open(user, server.as(user), await openCryptoStore(`${user}_busy_${crypto.randomUUID()}`));
      await (await e.prepareIdentity()).commit();
      return e;
    };
    await startE2EE('u_alice');
    await (await prepareIdentity()).commit();
    const [bob, dora] = [await open('u_bob'), await open('u_dora')];
    server.join('r1', 'u_alice', 'u_bob');
    const send = async (key: string) => {
      const unsent = { key, room_id: 'r1', room_name: '', body: key, files: [], sent_at: Date.now() };
      await saveUnsent(unsent);
      return sendMessage({ roomId: 'r1', body: key, files: [], idempotencyKey: key, unsent });
    };
    return { server, posts, send, close: () => { bob.close(); dora.close(); } };
  };

  it.each(['the first try stopped at the devices', 'it waited behind another message'])('gives nobody added since a message, although %s', async (what) => {
    let busy = 0;
    let turnedAway = 0;
    const { server, posts, send, close } = await people((route) => (route === 'POST /api/v1/keys/query' && busy-- > 0 ? (turnedAway++, json({ error: 'busy' }, 429)) : undefined));
    busy = 1;
    const sends = (what.includes('behind') ? ['msg_first', 'msg_second'] : ['msg_only']).map((k) => send(k).catch((e: unknown) => e));
    await vi.waitFor(() => expect(turnedAway).toBe(1));
    await vi.waitFor(async () => expect((await listUnsent()).every((m) => m.members?.join() === 'u_alice,u_bob')).toBe(true));
    server.join('r1', 'u_dora');
    for (const e of await Promise.all(sends)) expect(e).toMatchObject({ userId: 'u_dora' });
    expect(server.sent.filter((m) => m.to === 'u_dora')).toEqual([]);
    expect(posts).toEqual([]);
    close();
  });

  it.each(['GET /api/v1/keys/master', 'POST /api/v1/keys/query', 'POST /api/v1/keys/claim', 'PUT /api/v1/to-device'])('says when the server wants to be asked again: %s', async (route) => {
    let busy = false;
    const { close } = await people((r) => (busy && r === route ? new Response('{}', { status: 429, headers: { 'Retry-After': '60' } }) : undefined));
    busy = true;
    await expect(sealRoomMessage('r1', { type: 'text', body: 'x' })).rejects.toMatchObject({ status: 429, retryAfterMs: 60_000 });
    close();
  });

  it('stops waiting for the encryption lock when told to', async () => {
    let silent = false;
    let held = 0;
    const { close } = await people((r) => (silent && r === 'POST /api/v1/keys/query' ? (held++, new Promise<undefined>(() => undefined)) : undefined));
    silent = true;
    const [holder, waiting] = [new AbortController(), new AbortController()];
    const first = sealRoomMessage('r1', { type: 'text', body: 'holds the lock' }, undefined, holder.signal).catch((e: unknown) => e);
    await vi.waitFor(() => expect(held).toBe(1));
    const second = sealRoomMessage('r1', { type: 'text', body: 'waits' }, undefined, waiting.signal).catch((e: unknown) => e);
    waiting.abort(new Error('time is up'));
    expect(String(await second)).toContain('time is up');
    holder.abort(new Error('done'));
    expect(String(await first)).toContain('done');
    close();
  });

  it.each(['GET /api/v1/keys/master', 'GET /api/v1/rooms/r1', 'POST /api/v1/keys/query', 'POST /api/v1/keys/claim', 'PUT /api/v1/to-device'])('ends a message held up at %s, and the next one goes out', async (route) => {
    let asked = 0;
    let silent = false;
    // The member list is asked for once as Send is pressed; the second time is the encryption's.
    const at = route === 'GET /api/v1/rooms/r1' ? 2 : 1;
    const { posts, send, close } = await people((r) => (silent && r === route && ++asked === at ? new Promise<undefined>(() => undefined) : undefined));
    const limits: (() => void)[] = [];
    const start = globalThis.setTimeout;
    vi.spyOn(globalThis, 'setTimeout').mockImplementation(((f: () => void, ms?: number, ...a: unknown[]) =>
      (ms === SEAL_WAIT_MS ? limits.push(f) : start(f, ms, ...a))) as typeof setTimeout);
    silent = true;
    const first = send('msg_first').catch((e: unknown) => e);
    await vi.waitFor(() => expect(asked).toBe(at));
    const second = send('msg_second');
    await vi.waitFor(() => expect(limits).toHaveLength(2));
    limits[0](); // the first one's time is up
    expect(String(await first)).toContain('did not answer in time');
    expect((await second).id).toBe('m_1');
    expect(posts).toEqual(['msg_second']);
    close();
  });
});

describe('a key server that falls silent', () => {
  const never = () => new Promise<undefined>(() => undefined);
  /** Holds back the time limits on silence; runOut ends the ones running, limits lists them. */
  const holdSilence = () => {
    const limits = new Map<number, { f: () => void; ms: number }>();
    const { setTimeout: start, clearTimeout: stop } = globalThis;
    let id = -1;
    vi.spyOn(globalThis, 'setTimeout').mockImplementation(((f: () => void, ms?: number, ...a: unknown[]) => {
      if (ms === undefined || ms < KEY_SILENCE_MS) return start(f, ms, ...a);
      limits.set(--id, { f, ms });
      return id;
    }) as typeof setTimeout);
    vi.spyOn(globalThis, 'clearTimeout').mockImplementation(((t: number) => { if (!limits.delete(t)) stop(t); }) as typeof clearTimeout);
    const runOut = () => { for (const [k, { f }] of [...limits]) { limits.delete(k); f(); } };
    return { limits, runOut };
  };

  it.each([['the members', 'GET /api/v1/rooms/r1'], ['the devices', 'POST /api/v1/keys/query'], ['a one-time key', 'POST /api/v1/keys/claim'], ['the room key it took', 'PUT /api/v1/to-device']])(
    'holds up no later message once it was cut off while asked for %s', async (_, route) => {
      const server = new FakeKeyServer();
      const alices = httpFake(server, 'u_alice');
      let silent = false;
      vi.stubGlobal('fetch', vi.fn(async (input: RequestInfo | URL, init?: RequestInit) => {
        if (!silent || `${init?.method} ${String(input)}` !== route) return alices(input, init);
        if (init?.method === 'PUT') await alices(input, init); // taken, but the answer is lost
        return httpFake(server, 'u_alice', { fn: never })(input, init);
      }));
      const alice = await startE2EE('u_alice');
      await (await prepareIdentity()).commit();
      const bob = await CryptoEngine.open('u_bob', server.as('u_bob'), await openCryptoStore('u_bob_silent'));
      await (await bob.prepareIdentity()).commit();
      server.join('r1', 'u_alice', 'u_bob');

      const { limits, runOut } = holdSilence();
      silent = true;
      const first = sealRoomMessage('r1', { type: 'text', body: 'first' }).catch((e: unknown) => e);
      let sealed = false;
      const second = sealRoomMessage('r1', { type: 'text', body: 'second' }).finally(() => { sealed = true; });
      await vi.waitFor(() => expect(limits.size).toBe(1));
      await new Promise((r) => setTimeout(r, 20));
      expect(sealed).toBe(false); // it waits for the lock
      silent = false;
      runOut();
      const e = await first;
      expect(String(e)).toContain('did not answer in time');
      expect(isTransient(e)).toBe(true);
      const body = await second;
      expect(limits.size).toBe(0);
      await bob.receive();
      expect(await bob.decrypt({ id: 'm1', room_id: 'r1', sender_id: 'u_alice', body })).toMatchObject({ state: 'decrypted', inner: { body: 'second' } });
      expect(alice.deviceId).toBeTruthy();
      bob.close();
    });

  /** Answers with a body that sends each chunk when told to, and ends as fetch does on an abort. */
  const dripping = () => {
    let body!: ReadableStreamDefaultController<Uint8Array>;
    const fetched = vi.fn(async (_: RequestInfo | URL, init?: RequestInit) => {
      const res = new Response(new ReadableStream<Uint8Array>({ start: (c) => { body = c; } }));
      init?.signal?.addEventListener('abort', () => body.error(init.signal!.reason));
      return res;
    });
    vi.stubGlobal('fetch', fetched);
    return { send: (s: string) => body.enqueue(new TextEncoder().encode(s)), end: () => body.close(), fetched };
  };

  it('lets a slow answer finish and cuts off one that stops halfway', async () => {
    vi.useFakeTimers();
    try {
      let server = dripping();
      const slow = ownBots();
      for (const part of ['{"bo', 'ts":', '[]}']) {
        await vi.advanceTimersByTimeAsync(KEY_SILENCE_MS - 1);
        server.send(part);
      }
      await vi.advanceTimersByTimeAsync(0);
      server.end();
      expect(await slow).toEqual([]);
      expect(vi.getTimerCount()).toBe(0);

      server = dripping();
      const stalled = ownBots().catch((e: unknown) => e);
      await vi.advanceTimersByTimeAsync(0);
      server.send('{"bo');
      await vi.advanceTimersByTimeAsync(KEY_SILENCE_MS);
      expect(isTransient(await stalled)).toBe(true);
      expect(server.fetched).toHaveBeenCalledTimes(1); // it is not asked again by itself
    } finally {
      vi.useRealTimers();
    }
  });

  it('gives a large body time to leave, and a person time to confirm it is them', async () => {
    const { limits } = holdSilence();
    let confirm!: (ok: boolean) => void;
    const off = onReauthRequired(() => new Promise((r) => { confirm = r; }));
    const during: number[] = [];
    let asked = 0;
    vi.stubGlobal('fetch', vi.fn(async () => {
      during.push(...[...limits.values()].map((l) => l.ms));
      return asked++ === 0 ? json({ code: 'reauthentication_required', error: 'Confirm' }, 403) : json({ bots: [] });
    }));
    const bots = ownBots();
    await vi.waitFor(() => expect(confirm).toBeTruthy());
    expect(limits.size).toBe(0); // nothing runs out while they read the prompt
    confirm(true);
    expect(await bots).toEqual([]);
    expect(during).toEqual([KEY_SILENCE_MS, KEY_SILENCE_MS]);
    off();
    vi.unstubAllGlobals();

    const server = new FakeKeyServer();
    const uploads: number[] = [];
    vi.stubGlobal('fetch', vi.fn(async (input: RequestInfo | URL, init?: RequestInit) => {
      if (String(input).endsWith('/keys/upload')) uploads.push(Math.max(...[...limits.values()].map((l) => l.ms)) - KEY_SILENCE_MS - String(init?.body).length / 16);
      return httpFake(server, 'u_alice')(input, init);
    }));
    await startE2EE('u_alice');
    expect(uploads[0]).toBe(0);
  });
});
