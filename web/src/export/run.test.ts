import 'fake-indexeddb/auto';
import { readFileSync } from 'node:fs';
import { afterEach, beforeAll, beforeEach, describe, expect, it, vi } from 'vitest';
import { ChatRequestError } from '../chat/client';
import { httpFake } from '../chat/httpFake';
import { parseRoomSummary, type ChatRoomSummary } from '../chat/types';
import { encryptBlob } from '../crypto/attachments';
import { CryptoEngine } from '../crypto/engine';
import { FakeKeyServer } from '../crypto/fakeKeyServer';
import { loadCryptoSync } from '../crypto/index';
import { deleteCryptoStores, openCryptoStore } from '../crypto/store';
import { loadPQCFrom } from '../pqc/index';
import { RoomsJoined, runExport, type ExportRequest } from './run';

vi.mock('../crypto/index', async (importOriginal) => {
  const real = await importOriginal<typeof import('../crypto/index')>();
  return { ...real, loadCrypto: async () => real.loadCryptoSync(readFileSync('src/crypto/pkg/kycrypto_bg.wasm')) };
});
vi.mock('../pqc/index', async (importOriginal) => {
  const real = await importOriginal<typeof import('../pqc/index')>();
  return { ...real, loadPQC: () => real.loadPQCFrom(readFileSync('src/pqc/pqc.wasm')) };
});

beforeAll(async () => {
  loadCryptoSync(readFileSync('src/crypto/pkg/kycrypto_bg.wasm'));
  await loadPQCFrom(readFileSync('src/pqc/pqc.wasm'));
});

const SECRETS = { master: btoa('\x01'.repeat(32)).replace(/=/g, ''), backup: btoa('\x02'.repeat(32)).replace(/=/g, '') };
const json = (v: unknown, status = 200) => new Response(JSON.stringify(v), { status, headers: { 'Content-Type': 'application/json' } });

interface Row { id: string; seq: number; sender_id: string; sender_name: string; body: string; encoding: string; created_at: number; [k: string]: unknown }

/** The server as one member's browser sees it: rooms, messages, files and the key routes. */
class World {
  readonly keys = new FakeKeyServer();
  readonly rooms = new Map<string, { name: string; kind: string; rows: Row[]; last?: number }>();
  readonly files = new Map<string, Uint8Array>();
  readonly calls: { method: string; path: string; query: URLSearchParams; at: number }[] = [];
  readonly engines: CryptoEngine[] = [];
  /** Answers a request instead of the server. */
  answer: (path: string) => Response | undefined | Promise<Response | undefined> = () => undefined;
  filesOpen = 0;
  filesPeak = 0;

  async device(user: string, store: string): Promise<CryptoEngine> {
    const e = await CryptoEngine.open(user, this.keys.as(user), await openCryptoStore(store));
    this.engines.push(e);
    return e;
  }

  room(id: string, name: string, kind = 'channel'): void {
    this.rooms.set(id, { name, kind, rows: [] });
    this.keys.join(id, 'u_alice', 'u_bob');
  }

  post(room: string, row: Partial<Row>): Row {
    const rows = this.rooms.get(room)!.rows;
    const seq = rows.length + 1;
    const full = { id: `${room}-m${seq}`, seq, room_id: room, sender_id: 'u_bob', sender_name: 'Bob', body: '', encoding: 'plain_v1', created_at: 1_700_000_000_000 + seq * 1000, ...row };
    rows.push(full);
    return full;
  }

  async send(room: string, from: CryptoEngine, body: string, inner: Record<string, unknown> = {}, row: Partial<Row> = {}): Promise<Row> {
    return this.post(room, { sender_id: from.userId, sender_name: from.userId === 'u_bob' ? 'Bob' : 'Alice', encoding: 'e2ee_room_v1', body: await from.encrypt(room, { type: 'text', body, ...inner }), ...row });
  }

  summaries(): ChatRoomSummary[] {
    return [...this.rooms].map(([id, r]) => parseRoomSummary({ id, tenant_id: 't', kind: r.kind, name: r.name, topic: '', is_private: true, last_seq: r.last ?? r.rows.length, created_by: 'u_bob', created_at: 1, role: 'member', last_read_seq: 0, unread_count: 0, notify_mode: 'all' }));
  }

  fetch = async (input: RequestInfo | URL, init?: RequestInit): Promise<Response> => {
    const url = new URL(String(input), 'http://x');
    const method = init?.method ?? 'GET';
    this.calls.push({ method, path: url.pathname, query: url.searchParams, at: Date.now() });
    const held = await this.answer(url.pathname + url.search);
    if (held) return held;
    if (url.pathname.startsWith('/api/v1/keys/')) return httpFake(this.keys, 'u_alice')(input, init);
    if (url.pathname === '/api/v1/rooms') return json({ rooms: this.summaries().map((r) => ({ ...r, tenant_id: 't' })) });
    if (url.pathname === '/api/v1/users') return json({ users: [{ id: 'u_alice', username: 'alice', display_name: 'Alice' }, { id: 'u_bob', username: 'bob', display_name: 'Bob' }] });
    const file = /^\/api\/v1\/attachments\/(.+)$/.exec(url.pathname);
    if (file) {
      this.filesPeak = Math.max(this.filesPeak, ++this.filesOpen);
      await new Promise((r) => setTimeout(r, 5));
      this.filesOpen--;
      const bytes = this.files.get(file[1]);
      return bytes ? new Response(bytes as BodyInit) : json({ error: 'Attachment not found' }, 404);
    }
    const m = /^\/api\/v1\/rooms\/([^/]+)(\/messages)?$/.exec(url.pathname);
    const room = m && this.rooms.get(m[1]);
    if (!m || !room) return json({ error: 'Room not found' }, 404);
    const member = (id: string) => ({ tenant_id: 't', room_id: m[1], user_id: id, role: 'member', last_read_seq: 0, notify_mode: 'all', joined_at: 1 });
    if (!m[2]) return json({ room: { ...this.summaries().find((r) => r.id === m[1]) }, member: member('u_alice'), members: [member('u_alice'), member('u_bob')] });
    const before = Number(url.searchParams.get('before'));
    const older = room.rows.filter((r) => r.seq < before);
    const limit = Number(url.searchParams.get('limit'));
    return json({ messages: older.slice(-limit), has_more: older.length > limit });
  };
}

/** The entries of a stored zip, read through its central directory. */
async function unzip(zip: Blob): Promise<Map<string, Uint8Array>> {
  const bytes = new Uint8Array(await zip.arrayBuffer());
  const v = new DataView(bytes.buffer);
  const end = bytes.length - 22;
  expect(v.getUint32(end, true)).toBe(0x06054b50);
  const out = new Map<string, Uint8Array>();
  for (let i = 0, at = v.getUint32(end + 16, true); i < v.getUint16(end + 10, true); i++) {
    expect(v.getUint32(at, true)).toBe(0x02014b50);
    const size = v.getUint32(at + 20, true);
    const name = v.getUint16(at + 28, true);
    const local = v.getUint32(at + 42, true);
    const start = local + 30 + v.getUint16(local + 26, true);
    out.set(new TextDecoder().decode(bytes.subarray(at + 46, at + 46 + name)), bytes.slice(start, start + size));
    at += 46 + name;
  }
  return out;
}

let world: World;
let alice: CryptoEngine;
let bob: CryptoEngine;
beforeEach(async () => {
  world = new World();
  // Alice's other browser and Bob's; the browser that exports holds nothing.
  alice = await world.device('u_alice', 'alice_other');
  await (await alice.prepareIdentity(false, SECRETS)).commit();
  bob = await world.device('u_bob', 'bob');
  await (await bob.prepareIdentity()).commit();
  vi.stubGlobal('fetch', vi.fn(world.fetch));
});
afterEach(async () => {
  for (const e of world.engines) e.close();
  vi.useRealTimers();
  vi.unstubAllGlobals();
  localStorage.clear();
  await deleteCryptoStores();
});

/** The other browser reads its mail, so the room keys are in the key backup. */
async function backedUp(sessions: number): Promise<void> {
  await alice.receive();
  await vi.waitFor(() => expect(world.keys.backups.get('u_alice')?.size).toBe(sessions));
  world.calls.length = 0;
}

async function run(over: Partial<ExportRequest> = {}) {
  const rooms = over.rooms ?? world.summaries();
  const parts: { zip: Blob; name: string }[] = [];
  const result = await runExport({
    user: { id: 'u_alice', name: 'Alice' }, appName: 'KyMessages', rooms, shown: rooms, secrets: SECRETS, signal: new AbortController().signal,
    onProgress: () => undefined, onSignedOut: async () => false, checkPerson: async () => undefined, onPart: (zip, name) => { parts.push({ zip, name }); }, ...over,
  });
  const files = new Map<string, Uint8Array>();
  for (const p of parts) for (const [k, v] of await unzip(p.zip)) files.set(k, v);
  const text = (path: string) => new TextDecoder().decode(files.get(path));
  // eslint-disable-next-line @typescript-eslint/no-explicit-any
  const room = (dir: string) => JSON.parse(text(`rooms/${dir}/messages.json`)) as any;
  return { parts, result, files, text, room };
}

async function upload(id: string, content: string): Promise<Record<string, unknown>> {
  const { ciphertext, sealed } = await encryptBlob(new Blob([content]), 'file');
  world.files.set(id, ciphertext);
  return { attachment_id: id, ...sealed, name: `${id}.txt`, mime_type: 'text/plain' };
}
const row = (id: string, size = 1) => ({ id, room_id: 'r1', filename: 'encrypted.bin', mime_type: 'application/octet-stream', size_bytes: size });

describe('export from a browser that holds nothing', () => {
  it('opens messages and files with the account key, and only reads', async () => {
    world.room('r1', 'General');
    await world.send('r1', bob, 'hello <b>Alice</b>');
    const mine = await world.send('r1', alice, 'my answer', { type: 'reply', reply_to_id: 'r1-m1' }, { reply_to_id: 'r1-m1', reactions: [{ emoji: '👍', user_ids: ['u_bob'], count: 1 }] });
    await world.send('r1', bob, 'a file', { type: 'attachment', ref: 'client_ref_1', files: [await upload('f1', 'file content')] }, { attachments: [row('f1')] });
    await backedUp(2);

    const x = await run();
    expect(x.result).toEqual({ upTo: expect.any(Date), problems: 0, incomplete: false, stopped: undefined });
    expect(x.parts.map((p) => p.name)).toEqual([expect.stringMatching(/^kymessages-export-\d{4}-\d\d-\d\d-\d{4}\.zip$/)]);
    expect(x.room('1-General').messages.map((m: { text: string }) => m.text)).toEqual(['hello <b>Alice</b>', 'my answer', 'a file']);
    expect(x.room('1-General').messages.map((m: { notes: string[] }) => m.notes)).toEqual([
      ['Restored from your key backup: the sender’s device could not be checked'], ['Restored from your key backup'], ['Restored from your key backup: the sender’s device could not be checked'],
    ]);
    expect(x.room('1-General').messages[1]).toMatchObject({ id: mine.id, sender: 'Alice', encrypted: true, reply_to_id: 'r1-m1', reactions: [{ emoji: '👍', user_ids: ['u_bob'] }] });
    const [file] = x.room('1-General').messages[2].files as { path: string }[];
    expect(file.path).toBe('rooms/1-General/files/3-1-f1.txt');
    expect(x.text(file.path)).toBe('file content');
    // The page escapes what people wrote and refuses to load anything.
    const page = x.text('rooms/1-General/messages.html');
    expect(page).toContain('hello &#60;b&#62;Alice&#60;/b&#62;');
    expect(page).not.toContain('<b>Alice');
    expect(page).toContain("default-src 'none'");
    expect(page).toContain('href="files/3-1-f1.txt"');
    expect(page).toContain('href="#m-r1-m1"');
    expect(page).toContain('<article id="m-r1-m1">');
    expect(page).not.toContain('not in this export');
    expect(x.text('index.html')).toContain('Everything in these rooms was exported.');
    // Neither the file keys nor the sealed text are in the export.
    for (const name of x.files.keys()) if (/\.(html|json)$/.test(name)) expect(x.text(name)).not.toMatch(/nonce_prefix|ciphertext|session_id/);

    expect(new Set(world.calls.map((c) => c.method))).toEqual(new Set(['GET']));
    expect((await indexedDB.databases()).map((d) => d.name).sort()).toEqual(['kymessages-crypto-alice_other', 'kymessages-crypto-bob']);
    expect(world.keys.devices.get('u_alice')?.size).toBe(1);
  });

  it('names every message and file it cannot read', async () => {
    world.room('r1', 'General');
    await world.send('r1', bob, 'readable');
    await backedUp(1);
    world.post('r1', { encoding: 'e2ee_room_v1', body: JSON.stringify({ alg: 'megolm.v1', sender_key: 'k', device_id: 'd', session_id: 'unknown', ciphertext: 'x' }) });
    const damaged = await upload('f2', 'was changed');
    world.files.get('f2')![0] ^= 1;
    const files = [await upload('gone', 'not there'), damaged, await upload('f3', 'unattached')];
    world.files.delete('gone');
    await world.send('r1', bob, 'three files', { type: 'attachment', ref: 'client_ref_2', files }, { attachments: [row('gone'), row('f2'), row('extra')] });

    const x = await run();
    expect(x.result.problems).toBe(5);
    const messages = x.room('1-General').messages as { text: string; problem?: string; files: { path?: string; problem?: string }[] }[];
    expect(messages[1]).toMatchObject({ text: '', problem: expect.stringMatching(/its key is not in this browser/) });
    expect(messages[2].files.map((f) => f.path)).toEqual([undefined, undefined, undefined]);
    const index = x.text('index.html');
    for (const what of ['gone.txt', 'f2.txt', 'f3.txt', 'no longer available', 'damaged or was changed', 'files that this message does not name', 'its key is not in this browser']) expect(index).toContain(what);
    expect(index).toContain('messages.html#m-r1-m2');
  });

  it('says so when the account key does not open the key backup, and exports the rest', async () => {
    world.room('r1', 'General');
    await world.send('r1', bob, 'sealed');
    world.post('r1', { sender_id: 'bot_1', sender_name: 'Bot', body: 'from a bot', attachments: [row('plain', 5)] });
    world.files.set('plain', new TextEncoder().encode('plain'));
    await backedUp(1);
    const x = await run({ secrets: { master: SECRETS.backup, backup: SECRETS.master } });
    expect(x.text('index.html')).toContain('Your key backup could not be read');
    expect(x.parts.map((p) => p.name)).toEqual([expect.stringMatching(/-incomplete\.zip$/)]);
    expect(x.room('1-General').messages).toMatchObject([{ problem: expect.any(String) }, { text: 'from a bot', notes: ['Not encrypted (bot)'] }]);
    expect(x.text('rooms/1-General/files/2-1-encrypted.bin')).toBe('plain');
  });
});

it('is not complete when only the key backup could not be read', async () => {
  world.room('r1', 'General');
  world.post('r1', { sender_id: 'bot_1', body: 'from a bot' });
  const x = await run({ secrets: { master: SECRETS.backup, backup: SECRETS.master } });
  expect(x.result).toEqual({ upTo: expect.any(Date), problems: 0, incomplete: true, stopped: undefined });
  expect(x.parts.map((p) => p.name)).toEqual([expect.stringMatching(/-incomplete\.zip$/)]);
  expect(x.text('index.html')).toContain('This export is not complete: the note above says why.');
  expect(x.text('index.html')).not.toContain('Everything in these rooms was exported.');
});

it('reads with the keys this browser holds, without changing its store', async () => {
  world.room('r1', 'General');
  const here = await world.device('u_alice', 'u_alice');
  await here.restoreKeyring(SECRETS);
  await world.send('r1', bob, 'sent to this browser');
  await here.receive();
  here.close();
  const dump = async () => {
    const store = await openCryptoStore('u_alice');
    try { return JSON.stringify((await store.list('')).map(([k]) => k)); } finally { store.close(); }
  };
  const before = await dump();
  const x = await run({ secrets: undefined });
  expect(x.room('1-General').messages).toMatchObject([{ text: 'sent to this browser', notes: [] }]);
  expect(await dump()).toBe(before);
});

it('keeps a deleted message as deleted, without looking for its files', async () => {
  world.room('r1', 'General');
  world.post('r1', { sender_id: 'bot_1', deleted_at: 1_700_000_005_000, attachments: [row('p1')] });
  const x = await run({ secrets: undefined });
  expect(x.result.problems).toBe(0);
  expect(x.text('rooms/1-General/messages.html')).toContain('Message deleted');
  expect(world.calls.some((c) => c.path.includes('/attachments/'))).toBe(false);
});

it('takes the rooms as they are when it starts, not as they were when the list was shown', async () => {
  world.room('r1', 'General');
  world.room('r2', 'Left since');
  world.post('r1', { sender_id: 'bot_1', body: 'old' });
  const rooms = world.summaries();
  world.post('r1', { sender_id: 'bot_1', body: 'sent since' });
  world.rooms.delete('r2');
  const before = Date.now();
  const x = await run({ secrets: undefined, rooms });
  expect(x.room('1-General').messages.map((m: { text: string }) => m.text)).toEqual(['old', 'sent since']);
  expect(x.text('index.html')).toContain('This room is no longer available to you.');
  // The index names the time the rooms were read.
  expect(x.result.upTo.getTime()).toBeGreaterThanOrEqual(before);
  expect(x.text('index.html')).toContain(`It goes up to <time datetime="${x.result.upTo.toISOString()}">`);

  // A room joined since is neither added nor left out: nothing starts.
  const shown = world.summaries();
  world.room('r3', 'Joined since');
  world.calls.length = 0;
  const onPart = vi.fn();
  const refused = await run({ secrets: undefined, rooms: shown, onPart }).catch((e: unknown) => e);
  expect(refused).toBeInstanceOf(RoomsJoined);
  expect((refused as RoomsJoined).joined.map((r) => r.name)).toEqual(['Joined since']);
  expect((refused as RoomsJoined).rooms.map((r) => r.id)).toEqual(['r1', 'r3']);
  expect(world.calls.map((c) => c.path)).toEqual(['/api/v1/rooms']);
  expect(onPart).not.toHaveBeenCalled();
});

describe('a long room', () => {
  const body = 'x'.repeat(200);
  const link = (page: string, to: string) => new RegExp(`href="${to}"`).test(page);

  it('is written in ranges that are handed over as parts, linked from the index on', async () => {
    world.room('r1', 'Long');
    // A reply in the same range, one to an earlier range, and one to a message that is missing.
    const replies: Record<number, string> = { 45: 'r1-m44', 41: 'r1-m12', 25: 'r1-m12', 30: 'r1-m3' };
    for (let i = 1; i <= 45; i++) world.post('r1', { sender_id: 'bot_1', sender_name: `Bot ${i}`, body: `${i} ${body}`, ...(replies[i] ? { reply_to_id: replies[i] } : {}) });
    world.post('r1', { sender_id: 'bot_1', attachments: [row('none')] });
    world.rooms.get('r1')!.rows.splice(2, 1); // number 3 does not arrive
    world.rooms.get('r1')!.last = 46;
    const x = await run({ secrets: undefined, rangeSize: 10, partBytes: 12_000 });
    expect(x.parts.length).toBeGreaterThan(3);
    for (const p of x.parts) expect(p.zip.size).toBeLessThan(14_000);
    const dir = 'rooms/1-Long';
    const ranges = ['1-10', '11-20', '21-30', '31-40', '41-50'];
    expect([...x.files.keys()].filter((f) => f.startsWith(dir)).sort()).toEqual([...ranges.flatMap((r) => [`${dir}/messages-${r}.html`, `${dir}/messages-${r}.json`]), `${dir}/messages.html`, `${dir}/messages.json`].sort());

    // Every message once, in order, by the names messages.json lists.
    const about = x.room('1-Long');
    expect(about.message_files.map((f: { file: string }) => f.file)).toEqual(ranges.map((r) => `messages-${r}.json`));
    const all = about.message_files.flatMap((f: { file: string }) => JSON.parse(x.text(`${dir}/${f.file}`)).messages) as { seq: number; text: string }[];
    expect(all.map((m) => m.seq)).toEqual(Array.from({ length: 46 }, (_, i) => i + 1).filter((n) => n !== 3));
    expect(about.room.problems).toEqual([{ what: 'Message number 3', reason: 'The server did not send them.' }]);

    // Pages: from the index to the room, to each range, and from range to range.
    const page = (r: string) => x.text(`${dir}/messages-${r}.html`);
    expect(link(x.text('index.html'), 'rooms/1-Long/messages.html')).toBe(true);
    ranges.forEach((r, i) => {
      expect(link(x.text(`${dir}/messages.html`), `messages-${r}.html`)).toBe(true);
      expect(link(page(r), 'messages.html')).toBe(true);
      expect(/Older messages/.test(page(r))).toBe(i > 0);
      expect(/Newer messages/.test(page(r))).toBe(i < 4);
      if (i > 0) expect(link(page(r), `messages-${ranges[i - 1]}.html`)).toBe(true);
      if (i < 4) expect(link(page(r), `messages-${ranges[i + 1]}.html`)).toBe(true);
    });
    expect(page('1-10')).toContain('Message number 3: The server did not send them.');
    // The index leads a problem to the page of its message.
    expect(link(x.text('index.html'), 'rooms/1-Long/messages-41-50.html#m-r1-m46')).toBe(true);

    // Replies: in the same page at once, to another page by way of the room's own page.
    expect(link(page('41-50'), '#m-r1-m44')).toBe(true);
    for (const r of ['41-50', '21-30']) expect(link(page(r), 'messages.html#m-r1-m12')).toBe(true);
    const own = x.text(`${dir}/messages.html`);
    expect(own).toMatch(/<p id="m-r1-m12"><a href="messages-11-20\.html#m-r1-m12">Message by Bot 12/);
    expect(page('11-20')).toContain('<article id="m-r1-m12">');
    expect(own).toContain('<span id="m-r1-m3"></span>Some messages here are replies to messages that are not in this export.');
    // Nothing leads nowhere: every link of every page opens a file, and the place it names is in it.
    for (const [file, bytes] of x.files) {
      if (!file.endsWith('.html')) continue;
      for (const [, to] of new TextDecoder().decode(bytes).matchAll(/href="([^"]+)"/g)) {
        const url = new URL(to, `http://x/${file}`);
        const target = decodeURIComponent(url.pathname.slice(1));
        expect(x.files.has(target), `${file} -> ${to}`).toBe(true);
        if (url.hash) expect(x.text(target), `${file} -> ${to}`).toContain(`id="${decodeURIComponent(url.hash.slice(1))}"`);
      }
    }
  });

  it('has no link to pages that were never written when the export stops', async () => {
    world.room('r1', 'Long');
    for (let i = 1; i <= 250; i++) world.post('r1', { sender_id: 'bot_1', body: `${i}` });
    world.answer = (path) => (path.includes('before=51') ? json({ error: 'Unauthorized' }, 401) : undefined);
    const x = await run({ secrets: undefined, rangeSize: 100 });
    expect(x.room('1-Long').message_files.map((f: { from_seq: number }) => f.from_seq)).toEqual([51, 101, 201]);
    expect(x.text('rooms/1-Long/messages-1-100.html')).not.toContain('Older messages');
    expect(x.text('rooms/1-Long/messages.html')).toContain('Older messages of this room: The export stopped before them.');
  });
});

it('hands over one part at a time, and goes on once it was taken', async () => {
  world.room('r1', 'General');
  for (let i = 1; i <= 6; i++) {
    world.post('r1', { sender_id: 'bot_1', attachments: [row(`p${i}`, 40_000)] });
    world.files.set(`p${i}`, new Uint8Array(40_000));
  }
  let open = 0;
  const lasts: boolean[] = [];
  const parts: Blob[] = [];
  const onPart = async (zip: Blob, _: string, last: boolean) => {
    expect(++open).toBe(1);
    parts.push(zip);
    lasts.push(last);
    const asked = world.calls.length;
    await new Promise((r) => setTimeout(r, 50));
    // At most the two files that were under way; nothing else is read meanwhile.
    expect(world.calls.length - asked).toBeLessThanOrEqual(2);
    open--;
  };
  await run({ secrets: undefined, partBytes: 100_000, onPart });
  expect(lasts).toEqual([false, false, true]);
  const names = (await Promise.all(parts.map(unzip))).flatMap((p) => [...p.keys()]);
  expect(names.filter((n) => n.includes('/files/'))).toHaveLength(6);
  expect(new Set(names).size).toBe(names.length);
});

describe('pace', () => {
  it('reads pages of 100, at most four a second, and two files at a time', async () => {
    world.room('r1', 'General');
    for (let i = 1; i <= 620; i++) world.post('r1', { sender_id: 'bot_1', body: `m${i}`, ...(i > 610 ? { attachments: [row(`p${i}`)] } : [5, 6, 305, 605].includes(i) ? { attachments: [{ ...row(`none${i}`), filename: `gone${i}` }] } : {}) });
    for (let i = 611; i <= 620; i++) world.files.set(`p${i}`, new Uint8Array(1));
    const x = await run({ secrets: undefined });
    expect(x.room('1-General').messages.map((m: { seq: number }) => m.seq)).toEqual(Array.from({ length: 620 }, (_, i) => i + 1));
    expect([...x.text('rooms/1-General/messages.html').matchAll(/<p>m(\d+)<\/p>/g)].map((m) => Number(m[1]))).toEqual(Array.from({ length: 620 }, (_, i) => i + 1));
    // What is missing is listed in the same order, although the last pages are read first.
    expect([...x.text('index.html').matchAll(/File: gone(\d+)/g)].map((m) => Number(m[1]))).toEqual([5, 6, 305, 605]);
    const pages = world.calls.filter((c) => c.path.endsWith('/messages'));
    expect(pages).toHaveLength(7);
    expect(pages.every((c) => c.query.get('source') === 'primary')).toBe(true);
    for (let i = 4; i < pages.length; i++) expect(pages[i].at - pages[i - 4].at).toBeGreaterThanOrEqual(990);
    expect(world.filesPeak).toBe(2);
  });

  it('starts a new part before one grows past its size, and says how to put them together', async () => {
    world.room('r1', 'General');
    for (let i = 1; i <= 5; i++) {
      world.post('r1', { sender_id: 'bot_1', attachments: [row(`p${i}`, 40_000)] });
      world.files.set(`p${i}`, new Uint8Array(40_000));
    }
    const x = await run({ secrets: undefined, partBytes: 100_000 });
    expect(x.parts.map((p) => p.name.replace(/^.*part/, 'part'))).toEqual(['part-1.zip', 'part-2.zip', 'part-3.zip']);
    for (const p of x.parts) expect(p.zip.size).toBeLessThan(101_000);
    expect([...x.files.keys()].filter((k) => k.includes('/files/'))).toHaveLength(5);
    expect((await unzip(x.parts[2].zip)).has('index.html')).toBe(true);
    expect(x.text('index.html')).toContain('This export has 3 parts');
  });
});

describe('a server that is busy, away or no longer lets us in', () => {
  // Waits run at once; the test counts them instead.
  const waits: number[] = [];
  beforeEach(() => {
    waits.length = 0;
    const real = setTimeout;
    vi.stubGlobal('setTimeout', ((fn: () => void, ms = 0) => {
      if (ms >= 2_000 && ms < 30_000) waits.push(ms);
      return real(fn, ms >= 2_000 && ms <= 30_000 ? 0 : ms);
    }) as typeof setTimeout);
  });

  it('waits and goes on where it was', async () => {
    world.room('r1', 'General');
    world.post('r1', { sender_id: 'bot_1', body: 'one' });
    let refused = 0;
    world.answer = (path) => (path.includes('/messages') && refused++ < 2 ? json({ error: 'Too many' }, 429) : undefined);
    const x = await run({ secrets: undefined });
    expect(waits).toEqual([2_000, 5_000]);
    expect(x.result).toEqual({ upTo: expect.any(Date), problems: 0, incomplete: false, stopped: undefined });
    expect(x.room('1-General').messages).toHaveLength(1);
  });

  it('hands over what it has when the sign-in ends, and names what is missing', async () => {
    world.room('r1', 'First');
    world.room('r2', 'Second');
    world.room('r3', 'Third');
    world.post('r1', { sender_id: 'bot_1', body: 'kept' });
    for (let i = 0; i < 150; i++) world.post('r2', { sender_id: 'bot_1', body: `s${i}` });
    world.answer = (path) => (path.includes('/r2/messages?before=51') ? json({ error: 'Unauthorized' }, 401) : undefined);
    const x = await run({ secrets: undefined });
    expect(x.result).toEqual({ upTo: expect.any(Date), problems: 2, incomplete: true, stopped: expect.stringMatching(/sign-in ended/) });
    expect(x.parts.map((p) => p.name)).toEqual([expect.stringMatching(/-\d{4}-incomplete\.zip$/)]);
    expect(x.room('1-First').messages).toHaveLength(1);
    expect(x.room('2-Second').messages).toHaveLength(100);
    expect(x.room('2-Second').room.problems).toEqual([{ what: 'Older messages of this room', reason: 'The export stopped before them.' }]);
    expect(x.text('index.html')).toMatch(/Third<\/td><td>Not exported/);
    expect(world.calls.some((c) => c.path.includes('/r3'))).toBe(false);
  });

  it('stops when the sign-in ends during a file, and names the file', async () => {
    world.room('r1', 'First');
    world.room('r2', 'Second');
    for (let i = 0; i < 149; i++) world.post('r1', { sender_id: 'bot_1', body: 'x' });
    world.post('r1', { sender_id: 'bot_1', attachments: [row('p1')] });
    world.post('r2', { sender_id: 'bot_1', body: 'x' });
    world.answer = (path) => (path.includes('/attachments/') ? json({ error: 'Unauthorized' }, 401) : undefined);
    const x = await run({ secrets: undefined });
    expect(x.result.stopped).toMatch(/sign-in ended/);
    expect(x.room('1-First').messages).toHaveLength(100); // no older page is asked for
    expect(x.room('1-First').messages[99].files).toMatchObject([{ problem: 'The export stopped before this file.' }]);
    expect(world.calls.some((c) => c.path.includes('/r2'))).toBe(false);
  });

  it('names no older messages when the sign-in ends during a file on the last page', async () => {
    world.room('r1', 'First');
    world.post('r1', { sender_id: 'bot_1', attachments: [row('p1')] });
    world.answer = (path) => (path.includes('/attachments/') ? json({ error: 'Unauthorized' }, 401) : undefined);
    const x = await run({ secrets: undefined });
    expect(x.result).toEqual({ upTo: expect.any(Date), problems: 1, incomplete: true, stopped: expect.stringMatching(/sign-in ended/) });
    expect(x.room('1-First').room.problems).toEqual([]); // nothing about the room itself
    expect(x.room('1-First').messages[0].files).toMatchObject([{ problem: 'The export stopped before this file.' }]);
  });

  it.each([
    ['an empty page', 'The server did not list older messages.', []],
    ['the same page again', 'The server sent other messages than the ones asked for.', [{ id: 'r1-m51', seq: 51, sender_id: 'bot_1', sender_name: 'Bot', body: 'x', encoding: 'plain_v1', created_at: 1, room_id: 'r1' }]],
  ])('names the older messages when the server says there are more and lists %s', async (_, reason, messages) => {
    world.room('r1', 'First');
    for (let i = 0; i < 150; i++) world.post('r1', { sender_id: 'bot_1', body: `s${i}` });
    let asked = 0;
    world.answer = (path) => (path.includes('/r1/messages?before=51') && asked++ < 5 ? json({ messages, has_more: true }) : undefined);
    const x = await run({ secrets: undefined });
    expect(x.result).toEqual({ upTo: expect.any(Date), problems: 1, incomplete: true, stopped: undefined });
    expect(x.room('1-First').room.problems).toEqual([{ what: 'Older messages of this room', reason }]);
    expect(asked).toBe(1);
  });

  it('names the messages of a room whose first page is empty although there are more', async () => {
    world.room('r1', 'First');
    world.post('r1', { sender_id: 'bot_1', body: 'x' });
    world.answer = (path) => (path.includes('/r1/messages') ? json({ messages: [], has_more: true }) : undefined);
    const x = await run({ secrets: undefined });
    expect(x.room('1-First').room.problems).toEqual([{ what: 'The messages of this room', reason: 'The server did not list older messages.' }]);
  });

  const plain = (seq: number) => ({ id: `r1-m${seq}`, seq, sender_id: 'bot_1', sender_name: 'Bot', body: 'x', encoding: 'plain_v1', created_at: 1_700_000_000_000 + seq, room_id: 'r1' });
  const range = (from: number, to: number) => Array.from({ length: to - from + 1 }, (_, i) => plain(from + i));
  const NOT_SENT = 'The server did not send them.';
  const OTHERS = { what: 'Older messages of this room', reason: 'The server sent other messages than the ones asked for.' };
  it.each<[string, string, object, object[], number]>([
    ['ends before the newest message', 'before=151', { messages: range(1, 90), has_more: false }, [{ what: 'Messages number 91 to 150', reason: NOT_SENT }], 90],
    ['is empty', 'before=151', { messages: [], has_more: false }, [{ what: 'Messages number 1 to 150', reason: NOT_SENT }], 0],
    ['ends before the oldest message', 'before=151', { messages: range(51, 150), has_more: false }, [{ what: 'Messages number 1 to 50', reason: NOT_SENT }], 100],
    ['leaves messages out in the middle', 'before=151', { messages: [...range(51, 60), ...range(62, 100), ...range(111, 150)], has_more: true }, [{ what: 'Messages number 101 to 110', reason: NOT_SENT }, { what: 'Message number 61', reason: NOT_SENT }], 139],
    ['leaves out the newest of the older messages', 'before=51', { messages: range(1, 49), has_more: false }, [{ what: 'Message number 50', reason: NOT_SENT }], 149],
    ['does not say whether there is more', 'before=51', { messages: range(1, 50) }, [{ what: 'Older messages of this room', reason: 'The server did not say whether there are older messages.' }], 100],
    ['is in the wrong order', 'before=51', { messages: range(1, 50).reverse(), has_more: false }, [OTHERS], 100],
    ['lists a message twice', 'before=51', { messages: [...range(1, 50), plain(50)], has_more: false }, [OTHERS], 100],
    ['lists newer messages', 'before=51', { messages: range(1, 51), has_more: false }, [OTHERS], 100],
    ['is of another room', 'before=51', { messages: range(1, 50).map((m) => ({ ...m, room_id: 'r2' })), has_more: false }, [OTHERS], 100],
  ])('names the messages that are missing when a page %s', async (_, page, answer, problems, count) => {
    world.room('r1', 'First');
    for (let i = 0; i < 150; i++) world.post('r1', { sender_id: 'bot_1', body: 'x' });
    world.answer = (path) => (path.includes(`/r1/messages?${page}&`) ? json(answer) : undefined);
    const x = await run({ secrets: undefined });
    expect(x.room('1-First').room.problems).toEqual(problems);
    expect(x.result.problems).toBe(problems.length);
    const seqs = x.room('1-First').messages.map((m: { seq: number }) => m.seq) as number[];
    expect(seqs).toHaveLength(count);
    expect(seqs).toEqual([...seqs].sort((a, b) => a - b));
    // Said where the reader looks: in the index, at the top of the room, and where they are missing.
    const { what } = problems[0] as { what: string };
    expect(x.text('index.html')).toContain(what);
    expect(x.text('rooms/1-First/messages.html').split(what)).toHaveLength(what.startsWith('Message') ? 3 : 2);
  });

  it('says so where a restore of the server left a gap in the numbers', async () => {
    world.room('r1', 'First');
    for (let i = 0; i < 3; i++) world.post('r1', { sender_id: 'bot_1', body: 'x' });
    const at = 1_800_000_000_000;
    const reason = `The server was restored from a backup on ${new Date(at).toLocaleString()}. Messages from the time before that may be missing.`;
    world.answer = (path) => (path.includes('/r1/messages?') ? json({ messages: [...range(1, 3), plain(at + 1), plain(at + 2)], has_more: false }) : undefined);
    world.rooms.get('r1')!.last = at + 2;
    const x = await run({ secrets: undefined });
    expect(x.room('1-First').room.problems).toEqual([{ what: 'Messages of this room', reason }]);
    expect(x.text('index.html')).toContain(reason);
    expect(x.text('index.html')).toContain('5 messages');
  });

  it('says so too where two restores were close together', async () => {
    world.room('r1', 'First');
    for (let i = 0; i < 3; i++) world.post('r1', { sender_id: 'bot_1', body: 'x' });
    const at = 1_800_000_000_000;
    world.answer = (path) => (path.includes('/r1/messages?') ? json({ messages: [...range(1, 3), plain(at + 1), plain(at + 1002), plain(at + 1004)], has_more: false }) : undefined);
    world.rooms.get('r1')!.last = at + 1004;
    const x = await run({ secrets: undefined });
    const { problems } = x.room('1-First').room as { problems: { what: string }[] };
    expect(problems.map((p) => p.what).sort()).toEqual([`Message number ${at + 1003}`, 'Messages of this room', 'Messages of this room']);
  });

  it('leads a reply whose message is missing to a note, and any other to its message', async () => {
    world.room('r1', 'First');
    for (let i = 0; i < 150; i++) world.post('r1', { sender_id: 'bot_1', body: 'x', ...(i === 120 ? { reply_to_id: 'r1-m2' } : i === 121 ? { reply_to_id: 'r1-m60' } : {}) });
    world.answer = (path) => (path.includes('/r1/messages?before=51&') ? json({ messages: range(10, 50), has_more: false }) : undefined);
    const page = (await run({ secrets: undefined })).text('rooms/1-First/messages.html');
    expect(page).toContain('<span id="m-r1-m2"></span>Some messages here are replies to messages that are not in this export.');
    expect(page).toContain('href="#m-r1-m60"');
    expect(page.match(/id="m-r1-m60"/g)).toHaveLength(1);
  });

  it('asks only once when the answer is no', async () => {
    world.room('r1', 'First');
    for (let i = 0; i < 6; i++) world.post('r1', { sender_id: 'bot_1', attachments: [row(`p${i}`)] });
    world.answer = (path) => (path.includes('/attachments/') ? json({ error: 'Unauthorized' }, 401) : undefined);
    const onSignedOut = vi.fn(async () => false);
    const x = await run({ secrets: undefined, onSignedOut });
    expect(onSignedOut).toHaveBeenCalledOnce();
    expect(x.result.problems).toBe(6);
  });

  it('hands over nothing when it is cancelled while it waits for a new sign-in', async () => {
    world.room('r1', 'First');
    world.post('r1', { sender_id: 'bot_1', body: 'x' });
    world.answer = (path) => (path.includes('/messages') ? json({ error: 'Unauthorized' }, 401) : undefined);
    const stop = new AbortController();
    const onPart = vi.fn();
    const onSignedOut = async () => { stop.abort(new Error('cancelled')); return false; };
    await expect(run({ secrets: undefined, signal: stop.signal, onPart, onSignedOut })).rejects.toThrow('cancelled');
    expect(onPart).not.toHaveBeenCalled();
  });

  it('does not ask for a new sign-in when this one may not export any more', async () => {
    world.room('r1', 'First');
    world.post('r1', { sender_id: 'bot_1', body: 'x' });
    world.answer = (path) => (path.includes('/messages') ? json({ error: 'x', code: 'org_not_active' }, 403) : undefined);
    const onSignedOut = vi.fn(async () => true);
    const x = await run({ secrets: undefined, onSignedOut });
    expect(onSignedOut).not.toHaveBeenCalled();
    expect(x.result).toEqual({ upTo: expect.any(Date), problems: 1, incomplete: true, stopped: expect.stringMatching(/^Your access has ended/) });
    expect(x.parts.map((p) => p.name)).toEqual([expect.stringMatching(/-incomplete\.zip$/)]);
    expect(x.room('1-First').room.problems).toEqual([{ what: 'The messages of this room', reason: 'The export stopped before them.' }]);
    expect(x.text('index.html')).toContain('Your access has ended');
    expect(x.text('rooms/1-First/messages.html')).toContain('The export stopped before them.');
  });

  it('goes on after a room it may no longer read', async () => {
    world.room('r1', 'Left');
    world.room('r2', 'Still here');
    world.post('r1', { body: 'x' });
    world.post('r2', { sender_id: 'bot_1', body: 'kept' });
    world.answer = (path) => (path.includes('/rooms/r1') ? json({ error: 'Room not found' }, 404) : undefined);
    const x = await run({ secrets: undefined });
    expect(x.result).toEqual({ upTo: expect.any(Date), problems: 1, incomplete: true, stopped: undefined });
    expect(x.text('index.html')).toContain('This room is no longer available to you.');
    expect(x.parts.map((p) => p.name)).toEqual([expect.stringMatching(/-incomplete\.zip$/)]);
    expect(x.room('2-Still here').messages).toHaveLength(1);
  });

  it('hands over nothing once cancelled', async () => {
    world.room('r1', 'General');
    world.post('r1', { body: 'x' });
    const stop = new AbortController();
    world.answer = (path) => { if (path.includes('/messages')) stop.abort(new Error('cancelled')); return undefined; };
    const onPart = vi.fn();
    const onProgress = vi.fn();
    await expect(run({ secrets: undefined, signal: stop.signal, onPart, onProgress })).rejects.toThrow('cancelled');
    expect(onPart).not.toHaveBeenCalled();
    // The page that arrived meanwhile is not read on.
    expect(onProgress.mock.calls.every(([p]) => p.messages === 0)).toBe(true);
  });
});

describe('who is signed in, before a part is handed over', () => {
  const NOBODY = () => Promise.reject(new ChatRequestError(401, 'Nobody is signed in'));
  beforeEach(() => {
    world.room('r1', 'General');
    for (const id of ['p1', 'p2', 'p3']) {
      world.post('r1', { sender_id: 'bot_1', attachments: [row(id, 40_000)] });
      world.files.set(id, new Uint8Array(40_000));
    }
  });
  const partsOf = () => {
    const names: string[] = [];
    return { names, onPart: (_: Blob, name: string) => { names.push(name); } };
  };

  it('is asked each time', async () => {
    const order: string[] = [];
    await run({ secrets: undefined, partBytes: 60_000, checkPerson: async () => { order.push('asked'); }, onPart: () => { order.push('part'); } });
    expect(order).toEqual(['asked', 'part', 'asked', 'part', 'asked', 'part']);
  });

  it('hands over nothing when it is somebody else', async () => {
    const stop = new AbortController();
    const onPart = vi.fn();
    await expect(run({ secrets: undefined, signal: stop.signal, onPart, checkPerson: async () => { stop.abort(new Error('somebody else')); throw new Error('somebody else'); } })).rejects.toThrow('somebody else');
    expect(onPart).not.toHaveBeenCalled();
  });

  it('waits when nobody is, and goes on after a new sign-in', async () => {
    const x = partsOf();
    let out = true;
    const { result } = await run({
      secrets: undefined, onPart: x.onPart,
      checkPerson: () => (out ? NOBODY() : Promise.resolve()),
      onSignedOut: async () => { expect(x.names).toEqual([]); out = false; return true; },
    });
    expect(x.names).toHaveLength(1);
    expect(result).toMatchObject({ incomplete: false, stopped: undefined });
  });

  it('hands over no part while another request waits for a new sign-in', async () => {
    const x = partsOf();
    let open = false;
    let opened!: () => void;
    let asked!: () => void;
    const question = new Promise<void>((r) => { opened = r; });
    const asking = new Promise<void>((r) => { asked = r; });
    let refused = 0;
    // The last file is refused once, while the first part waits to hear who is signed in.
    world.answer = async (path) => {
      if (!path.endsWith('/p3') || refused++ > 0) return undefined;
      await asking;
      return json({ error: 'Session expired', code: 'session_expired' }, 401);
    };
    const heldAtAnswer: number[] = [];
    await run({
      secrets: undefined, partBytes: 60_000,
      onPart: (zip, name) => { expect(open).toBe(false); x.onPart(zip, name); },
      checkPerson: () => { asked(); return question; }, // the server answers only once the question is open
      onSignedOut: async () => {
        open = true;
        opened();
        await new Promise((r) => setTimeout(r, 30));
        heldAtAnswer.push(x.names.length);
        open = false;
        return true;
      },
    });
    expect(heldAtAnswer).toEqual([0]);
    expect(x.names).toHaveLength(3);
  });

  it('stops there when the person does not sign in again, and says what is missing', async () => {
    const x = partsOf();
    const checkPerson = vi.fn(NOBODY);
    const { result } = await run({ secrets: undefined, partBytes: 60_000, onPart: x.onPart, checkPerson });
    expect(result).toMatchObject({ incomplete: true, stopped: expect.stringMatching(/sign-in ended/) });
    expect(x.names.at(-1)).toMatch(/-incomplete\.zip$/);
    // After the "no" once more for each part: it could be somebody else by then.
    expect(checkPerson).toHaveBeenCalledTimes(x.names.length + 1);
  });

  it('is complete when everything was read before the sign-in ended', async () => {
    const x = partsOf();
    const { result } = await run({ secrets: undefined, onPart: x.onPart, checkPerson: NOBODY });
    expect(result).toEqual({ upTo: expect.any(Date), problems: 0, incomplete: false, stopped: undefined });
    expect(x.names).toEqual([expect.not.stringContaining('incomplete')]);
  });
});

it('waits for a new sign-in and goes on where it was, asking once for all requests it stopped', async () => {
  world.room('r1', 'First');
  for (let i = 0; i < 148; i++) world.post('r1', { sender_id: 'bot_1', body: 'x' });
  for (const id of ['p1', 'p2']) {
    world.post('r1', { sender_id: 'bot_1', attachments: [row(id)] });
    world.files.set(id, new Uint8Array(1));
  }
  // It ends twice: with both files under way, and later at a page.
  const asked: number[] = [];
  let ended = true;
  world.answer = (path) => {
    if (path.includes('before=51') && asked.length === 1) ended = true;
    return ended && /attachments|messages/.test(path) && !path.includes('before=151') ? json({ error: 'Session expired', code: 'session_expired' }, 401) : undefined;
  };
  const onSignedOut = async () => {
    asked.push(world.calls.length);
    await new Promise((r) => setTimeout(r, 20));
    ended = false;
    return true;
  };
  const x = await run({ secrets: undefined, onSignedOut });
  expect(asked).toHaveLength(2);
  expect(x.result).toEqual({ upTo: expect.any(Date), problems: 0, incomplete: false, stopped: undefined });
  expect(x.room('1-First').messages).toHaveLength(150);
  expect(world.calls.filter((c) => c.path.endsWith('/messages'))).toHaveLength(3); // no page is read twice
});
