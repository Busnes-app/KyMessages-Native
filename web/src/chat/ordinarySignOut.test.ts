import 'fake-indexeddb/auto';
import { readFileSync } from 'node:fs';
import { afterEach, beforeAll, expect, it, vi } from 'vitest';
import { CryptoEngine, type SealedMessage } from '../crypto/engine';
import { FakeKeyServer } from '../crypto/fakeKeyServer';
import { heldOnlyHere } from '../crypto/identity';
import { openCryptoStore } from '../crypto/store';
import { finishKeyBackup, forgetCryptoStore, identityStatus, prepareIdentity, retireDevice, sealRoomMessage, startE2EE } from './e2ee';
import { httpFake } from './httpFake';

vi.mock('../crypto/index', async (o) => { const r = await o<typeof import('../crypto/index')>(); return { ...r, loadCrypto: async () => r.loadCryptoSync(readFileSync('src/crypto/pkg/kycrypto_bg.wasm')) }; });
vi.mock('../pqc/index', async (o) => { const r = await o<typeof import('../pqc/index')>(); return { ...r, loadPQC: () => r.loadPQCFrom(readFileSync('src/pqc/pqc.wasm')) }; });
beforeAll(async () => { await (await import('../crypto/index')).loadCrypto(); await (await import('../pqc/index')).loadPQC(); });
afterEach(async () => { await forgetCryptoStore(); vi.unstubAllGlobals(); });

// A message stays readable on the reader's next browser, whichever of the two came first. Alice goes through the page's own sign-out (finishKeyBackup, then retireDevice), as App.tsx does.
it.each([['reader opened Chat before the sign-out', true], ['reader opens Chat afterwards', false]])('%s', async (_n, before) => {
  const server = new FakeKeyServer();
  const bob = await CryptoEngine.open('u_bob', server.as('u_bob'), await openCryptoStore('bob1'));
  const p = await bob.prepareIdentity(); await p.commit();
  server.join('r', 'u_alice', 'u_bob');
  vi.stubGlobal('fetch', vi.fn(httpFake(server, 'u_alice', {})));
  await startE2EE('u_alice');
  await (await prepareIdentity()).commit();
  await identityStatus();
  const sealed = await sealRoomMessage('r', { type: 'text', body: 'hello' });
  const m = { id: 'm1', room_id: 'r', sender_id: 'u_alice', body: typeof sealed === 'string' ? sealed : (sealed as { body: string }).body } as SealedMessage;
  if (before) await bob.receive();
  await finishKeyBackup('u_alice');
  expect(await retireDevice().wait).toBe(true);
  expect(server.devices.get('u_alice')?.size ?? 0).toBe(0);
  await bob.receive();
  const here = await bob.decrypt(m);
  await bob.finishBackup();
  const s = await openCryptoStore('bob1');
  const only = await heldOnlyHere(s); s.close();
  const next = await CryptoEngine.open('u_bob', server.as('u_bob'), await openCryptoStore('bob2'));
  await next.restoreIdentity(p.recoveryKey);
  await next.receive();
  const there = await next.decrypt(m);
  expect(here.state).toBe('decrypted');
  expect(only).toBe(false);
  expect(there).toMatchObject({ state: 'decrypted', authenticated: false, restored: true, proven: before });
  bob.close(); next.close();
});
