// Generates call-key-rotation-vectors.json (rotation v2 §5.4): transcripts of keys delivered to a
// receiver and frames it must or must not open, replayed by web (callInterop.test.ts) and Android.
// Run: node web/src/rtc/call-key-rotation-vectors.gen.mjs > web/src/rtc/call-key-rotation-vectors.json
import { webcrypto as crypto } from 'node:crypto';

const enc = new TextEncoder();
const b64 = (b) => Buffer.from(b).toString('base64');
const sha = async (s) => new Uint8Array(await crypto.subtle.digest('SHA-256', enc.encode(s)));
const KEY_RING = 16;

async function frameKey(raw) {
  const base = await crypto.subtle.importKey('raw', raw, 'HKDF', false, ['deriveKey']);
  return crypto.subtle.deriveKey({ name: 'HKDF', hash: 'SHA-256', salt: enc.encode('LKFrameEncryptionKey'), info: new Uint8Array(128) }, base, { name: 'AES-GCM', length: 256 }, false, ['encrypt']);
}

const keys = new Map();
async function rawKey(sender, g) {
  const id = `${sender}:${g}`;
  if (!keys.has(id)) keys.set(id, (await sha(`kymessages rotation vector key ${id}`)));
  return keys.get(id);
}

// An Opus frame: TOC byte clear (the AAD), then ciphertext+tag, IV, IV length, key index.
async function frame(sender, g, n) {
  const raw = await rawKey(sender, g);
  const iv = (await sha(`kymessages rotation vector iv ${sender}:${g}:${n}`)).slice(0, 12);
  const header = new Uint8Array([0xf8]);
  const plain = new Uint8Array([n & 0xff, g & 0xff, (g >> 8) & 0xff, (g >> 16) & 0xff, 0x5a, 0x5a, 0x5a, 0x5a]);
  const sealed = new Uint8Array(await crypto.subtle.encrypt({ name: 'AES-GCM', iv, additionalData: header }, await frameKey(raw), plain));
  const out = new Uint8Array(1 + sealed.length + 12 + 2);
  out.set(header, 0);
  out.set(sealed, 1);
  out.set(iv, 1 + sealed.length);
  out[out.length - 2] = 12;
  out[out.length - 1] = g % KEY_RING;
  return b64(out);
}

// The receiver models: both install a sender's key at generation % 16 and take only a newer
// generation. P2P (web FrameCipher, Android's P2P cryptor) keeps the last four slots used; SFU
// (LiveKit's key handler) keeps all sixteen.
function receiver(kind) {
  const peers = new Map();
  return {
    deliver(peer, g) {
      const p = peers.get(peer) ?? { newest: -1, slots: new Map() };
      peers.set(peer, p);
      if (g <= p.newest) return false;
      p.newest = g;
      p.slots.delete(g % KEY_RING);
      p.slots.set(g % KEY_RING, g);
      if (kind === 'p2p') while (p.slots.size > 4) p.slots.delete(p.slots.keys().next().value);
      return true;
    },
    opens(peer, g) {
      return peers.get(peer)?.slots.get(g % KEY_RING) === g;
    },
  };
}

const transcripts = [];
async function transcript(name, receiverKind, script) {
  const r = receiver(receiverKind);
  const steps = [];
  let n = 0;
  const api = {
    deliver: async (peer, g) => steps.push({ deliver: { peer, generation: g, key: b64(await rawKey(peer, g)) }, installed: r.deliver(peer, g) }),
    frame: async (peer, g) => steps.push({ frame: { peer, generation: g, data: await frame(peer, g, n++) }, opens: r.opens(peer, g) }),
  };
  await script(api);
  transcripts.push({ name, receiver: receiverKind, steps });
}

const oldGens = Array.from({ length: 40 }, (_, i) => i + 1);
const newGens = Array.from({ length: 41 }, (_, i) => 1 + 16 * i);
for (const kind of ['p2p', 'sfu']) {
  await transcript(`1. old sender (+1) to ${kind}: generations 1-40, slot wraps twice`, kind, async (t) => {
    for (const g of oldGens) { await t.deliver('old', g); await t.frame('old', g); if (g > 1) await t.frame('old', g - 1); }
  });
  await transcript(`2. new sender (+16) to ${kind}: generations 1-641, always slot 1`, kind, async (t) => {
    for (const g of newGens) { await t.deliver('new', g); await t.frame('new', g); if (g > 1) await t.frame('new', g - 16); }
  });
  await transcript(`3. reordered keys to ${kind}: the last two delivered in reverse`, kind, async (t) => {
    for (const g of oldGens.slice(0, 38)) await t.deliver('old', g);
    await t.deliver('old', 40); await t.deliver('old', 39); await t.frame('old', 40); await t.frame('old', 39);
    for (const g of newGens.slice(0, 38)) await t.deliver('new', g);
    await t.deliver('new', newGens[39]); await t.deliver('new', newGens[38]); await t.frame('new', newGens[39]); await t.frame('new', newGens[38]);
  });
  await transcript(`4. five frames reordered across a switch, to ${kind}`, kind, async (t) => {
    await t.deliver('old', 7); await t.deliver('old', 8);
    for (let i = 0; i < 5; i++) await t.frame('old', 7);
    await t.deliver('new', 17); await t.deliver('new', 33);
    for (let i = 0; i < 5; i++) await t.frame('new', 17);
  });
  await transcript(`5. wraparound: an old sender through slots 15, 0, 1 beside a new sender in slot 1, to ${kind}`, kind, async (t) => {
    await t.deliver('new', 17);
    for (const g of [15, 16, 17]) { await t.deliver('old', g); await t.frame('old', g); await t.frame('new', 17); }
  });
}

process.stdout.write(JSON.stringify({
  version: 1,
  spec: 'docs/superpowers/specs/2026-12-19-call-key-rotation-v2-design.md §5.4',
  format: 'Opus frames: 1 clear TOC byte (AAD) | AES-256-GCM ciphertext+tag | IV (12) | 12 | generation % 16. Key: HKDF-SHA256(raw, salt "LKFrameEncryptionKey", info 128 zero bytes). A receiver takes only a newer generation, at generation % 16; p2p keeps the last 4 slots used, sfu all 16.',
  transcripts,
}, null, 1) + '\n');
