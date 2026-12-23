import 'fake-indexeddb/auto';
import { readFileSync } from 'node:fs';
import { afterEach, beforeAll, describe, expect, it, vi } from 'vitest';
import { botDeviceCode, CryptoEngine, type KeyServer, type SealedMessage } from './engine';
import { FakeKeyServer, TENANT } from './fakeKeyServer';
import { loadCryptoSync } from './index';
import { loadPQCFrom, pqc } from '../pqc/index';
import { deleteCryptoStores, openCryptoStore } from './store';

// agent-skill/tests/trust_scenarios.json (E2EE spec §8) through the browser engine; test_kybot.py
// Scenarios runs the same table through kybot.py. Dana (a_dana) has devices d1 and d2 and a bot
// vouched by d1; the sender is Erin (a_erin), whose lookup puts Dana alone in its first batch.

interface Scenario { name: string; expect: Record<string, boolean> }
const table = JSON.parse(readFileSync('../agent-skill/tests/trust_scenarios.json', 'utf8')) as { scenarios: Scenario[] };
const FILLERS = Array.from({ length: 99 }, (_, i) => `a_fill_${String(i).padStart(2, '0')}`);
const BOT = 'bot_helper';

beforeAll(async () => {
  loadCryptoSync(readFileSync('src/crypto/pkg/kycrypto_bg.wasm'));
  await loadPQCFrom(readFileSync('src/pqc/pqc.wasm'));
});

const opened: CryptoEngine[] = [];
afterEach(async () => {
  for (const e of opened.splice(0)) e.close();
  await deleteCryptoStores();
});

async function engine(userId: string, api: KeyServer, store: string): Promise<CryptoEngine> {
  const e = await CryptoEngine.open(userId, api, await openCryptoStore(store));
  opened.push(e);
  return e;
}

type Hook = (ids: string[], r: Awaited<ReturnType<KeyServer['query']>>) => void;

/** Dana's two devices and vouched bot, and Erin, whose key queries pass through hook. The bot
 * uploads its X-Wing key, as kybot.py does (E7); legacyBot: Dana vouches from before E7, without it. */
async function world(legacyBot = false) {
  const server = new FakeKeyServer();
  const d1 = await engine('a_dana', server.as('a_dana'), 'dana-d1');
  const gen = vi.spyOn(pqc, 'masterGenerate');
  const p = await d1.prepareIdentity();
  const danaSeed = gen.mock.results[0].value.seed as string;
  gen.mockRestore();
  await p.commit();
  const d2 = await engine('a_dana', server.as('a_dana'), 'dana-d2');
  await d2.restoreIdentity(p.recoveryKey);
  const bot = await engine(BOT, server.as(BOT), BOT);
  server.botOwners.set(BOT, 'a_dana');
  server.devices.get(BOT)!.get(bot.deviceId)!.xwing_key = bot.xwing;
  const up = (await d1.botDevices(BOT)).uploaded[0];
  if (legacyBot) {
    delete up.xwing_key;
    up.code = botDeviceCode(up, BOT);
  }
  await d1.vouchForBot(BOT, 0, { add: up });
  let hook: Hook | undefined;
  const base = server.as('a_erin');
  const erin = await engine('a_erin', { ...base, query: async (ids, signal) => {
    const r = await base.query(ids, signal);
    hook?.(ids, r);
    return r;
  } }, 'a_erin');
  await (await erin.prepareIdentity()).commit();
  const mailTo = (d: CryptoEngine) => (server.mail.get(`${d.userId}\n${d.deviceId}`) ?? []).length;
  // E7: what a device of Dana's carried before it had an X-Wing key (a v2 cross-signature).
  const legacy = (d: CryptoEngine) => {
    const rec = server.devices.get(d.userId)!.get(d.deviceId)!;
    delete rec.xwing_key;
    rec.master_signature = pqc.signDevice(danaSeed, TENANT, d.userId, d.deviceId, d.curve25519, d.ed25519);
  };
  return { server, d1, d2, bot, erin, mailTo, legacy, danaSeed, setHook: (h: Hook) => (hook = h) };
}

const masterView = (server: FakeKeyServer, user: string) => {
  const m = server.masters.get(user)!;
  return structuredClone({ version: m.version, master_key: m.master_key, self_signature: m.self_signature, device_list: m.device_list });
};

const post = (roomId: string, sender: CryptoEngine, body: string): SealedMessage => ({ id: `msg_${body}`, room_id: roomId, sender_id: sender.userId, body });

async function delisted(delayed: boolean) {
  const { server, d1, d2, erin } = await world();
  server.join('r', 'a_dana', 'a_erin');
  let sent: SealedMessage | undefined;
  const send = async () => { sent = post('r', d2, await d2.encrypt('r', { type: 'text', body: 'from d2' })); };
  if (delayed) await send();
  await d1.delistDevices([d2.deviceId]);
  if (!delayed) await send().catch(() => undefined);
  await erin.receive();
  const r = sent && (await erin.decrypt(sent));
  return { sent: sent !== undefined, readable: r?.state === 'decrypted' && r.inner.body === 'from d2' };
}

// Erin sends to Dana; edit plays the server (or Dana's past) before the send that counts.
async function pq(edit: (w: Awaited<ReturnType<typeof world>>) => Promise<void> | void, seenFirst = false) {
  const w = await world();
  w.server.join('r', 'a_dana', 'a_erin');
  if (seenFirst) {
    await w.erin.encrypt('r', { type: 'text', body: 'sees the keys' });
    w.server.mail.clear();
    await w.erin.memberLeft('r');
  }
  await edit(w);
  await w.erin.encrypt('r', { type: 'text', body: 'counts' });
  return { d1_gets_key: w.mailTo(w.d1) > 0, d2_gets_key: w.mailTo(w.d2) > 0 };
}
const d1Record = (w: Awaited<ReturnType<typeof world>>) => w.server.devices.get('a_dana')!.get(w.d1.deviceId)!;

// E7 PR 2: Erin sends to Dana's bot, vouched for with its X-Wing key unless legacyBot.
async function pqBot(edit: (w: Awaited<ReturnType<typeof world>>) => Promise<void> | void, seenFirst = false, legacyBot = false) {
  const w = await world(legacyBot);
  w.server.join('r', 'a_dana', BOT, 'a_erin');
  if (seenFirst) {
    await w.erin.encrypt('r', { type: 'text', body: 'sees the keys' });
    w.server.mail.clear();
    await w.erin.memberLeft('r');
  }
  await edit(w);
  await w.erin.encrypt('r', { type: 'text', body: 'counts' });
  return { bot_gets_key: w.mailTo(w.bot) > 0 };
}

const scenarios: Record<string, () => Promise<Record<string, boolean>>> = {
  pq_key_stripped: () => pq((w) => { delete d1Record(w).xwing_key; }),
  pq_key_swapped: () => pq((w) => { d1Record(w).xwing_key = pqc.xwingGenerate().public; }),
  pq_downgrade_after_seen: () => pq((w) => w.legacy(w.d1), true),
  pq_legacy_device: () => pq((w) => w.legacy(w.d1)),
  pq_bot_key_stripped: () => pqBot((w) => { w.setHook((_, r) => { for (const d of r.bot_devices?.[BOT]?.devices ?? []) delete d.xwing_key; }); }),
  // Dana signs a newer list without the key, as a client from before E7 would.
  pq_bot_downgrade_after_seen: () => pqBot((w) => {
    const l = w.server.botLists.get(BOT)!;
    const devices = l.devices.map(({ device_id, curve25519, ed25519 }) => ({ device_id, curve25519, ed25519 }));
    w.server.botLists.set(BOT, { ...l, epoch: l.epoch + 1, devices, signature: pqc.signBotDevices(w.danaSeed, TENANT, 'a_dana', l.version, BOT, l.epoch + 1, devices) });
  }, true),
  pq_bot_legacy: () => pqBot(() => undefined, false, true),
  async removal_seen_late() {
    const { server, d1, d2, erin, mailTo, setHook } = await world();
    server.join('r', 'a_dana', ...FILLERS, BOT, 'a_erin');
    const old = masterView(server, 'a_dana');
    await d1.delistDevices([d2.deviceId]);
    // The batch naming Dana gets her old list; the later one, with her bot, the new one.
    setHook((ids, r) => { if (ids.includes('a_dana')) r.master_keys!.a_dana = structuredClone(old); });
    server.mail.clear();
    await erin.encrypt('r', { type: 'text', body: 'after the removal' });
    return { d1_gets_key: mailTo(d1) > 0, d2_gets_key: mailTo(d2) > 0 };
  },
  async stale_list_in_later_batch() {
    const { server, d1, d2, erin, mailTo, setHook } = await world();
    server.join('r', 'a_dana', ...FILLERS, BOT, 'a_erin');
    const old = masterView(server, 'a_dana');
    await d1.delistDevices([d2.deviceId]);
    // The batch naming Dana gets her new list; the later one, with her bot, the old one.
    setHook((ids, r) => { if (!ids.includes('a_dana')) r.master_keys!.a_dana = structuredClone(old); });
    server.mail.clear();
    await erin.encrypt('r', { type: 'text', body: 'after the removal' });
    return { d1_gets_key: mailTo(d1) > 0, d2_gets_key: mailTo(d2) > 0 };
  },
  async identity_conflict_across_batches() {
    const { server, d1, bot, erin, mailTo, setHook } = await world();
    const frank = await engine('a_frank', server.as('a_frank'), 'a_frank'); // can always read, so the sends go out
    await (await frank.prepareIdentity()).commit();
    server.join('r', 'a_dana', ...FILLERS, BOT, 'a_erin', 'a_frank');
    await erin.encrypt('r', { type: 'text', body: 'pins Dana' });
    server.mail.clear();
    await erin.memberLeft('r');
    const mallory = pqc.masterGenerate();
    const forged = { version: 1, master_key: mallory.public_key, self_signature: pqc.signMaster(mallory.seed, TENANT, 'a_dana') };
    setHook((ids, r) => { if (!ids.includes('a_dana')) r.master_keys!.a_dana = forged; });
    await erin.encrypt('r', { type: 'text', body: 'two keys for Dana' });
    return { d1_gets_key: mailTo(d1) > 0, bot_gets_key: mailTo(bot) > 0 };
  },
  delisted_fresh_mail: () => delisted(false),
  delisted_delayed_mail: () => delisted(true),
};

describe('trust scenarios shared with kybot.py (spec §8)', () => {
  it('covers exactly the shared table', () => {
    expect(Object.keys(scenarios).sort()).toEqual(table.scenarios.map((s) => s.name).sort());
  });
  for (const s of table.scenarios) {
    it(s.name, async () => {
      expect(await scenarios[s.name]()).toEqual(s.expect);
    });
  }
});
