import { afterEach, beforeEach, describe, expect, it, vi } from 'vitest';
import { cleanup, fireEvent, render, waitFor, within } from '@testing-library/react';
import { Chat } from './Chat';
import { deliverKey, fakeEnvelope, fakeUnsent, resetFakeE2EE, setFakeIdentity } from '../chat/e2eeFake';

vi.mock('../chat/e2ee', () => import('../chat/e2eeFake'));
// Search has its own tests; here it only names a message to go to.
const hit = { roomId: 'rm_a', seq: 0 };
vi.mock('../components/chat/ChatModals', async (real) => ({
  ...(await real<object>()),
  SearchModal: ({ onSelectHit, onClose }: { onSelectHit: (roomId: string, seq?: number) => void; onClose: () => void }) => (
    <button type="button" onClick={() => { onSelectHit(hit.roomId, hit.seq); onClose(); }}>First hit</button>
  ),
}));

const json = (v: unknown, status = 200) => new Response(JSON.stringify(v), { status, headers: { 'Content-Type': 'application/json' } });

let sockets: FakeSocket[] = [];
let greeting: Promise<void> | undefined; // a socket that opened says hello only after this
class FakeSocket {
  static OPEN = 1;
  readyState = 1;
  onopen: (() => void) | null = null;
  onmessage: ((ev: { data: string }) => void) | null = null;
  onclose: ((ev: { code: number; reason: string }) => void) | null = null;
  constructor() {
    sockets.push(this);
    queueMicrotask(() => {
      this.onopen?.();
      const hello = () => this.emit({ t: 'hello', d: { user_id: 'u_alice' } });
      if (greeting) void greeting.then(hello);
      else hello();
    });
  }
  send() {}
  close() { this.readyState = 3; }
  emit(v: unknown) { this.onmessage?.({ data: JSON.stringify(v) }); }
}

interface Stored { id: string; seq: number; room_id: string; sender_id: string; body: string; edited_at?: number; deleted_at?: number }
interface Room { id: string; kind: string; name: string; read: number; messages: Stored[]; members: string[] }
// The server: what it stores, what it was asked, and answers a test holds back.
let rooms: Map<string, Room>;
let asked: string[];
let reads: string[];
let hold: ((url: string) => Promise<void> | undefined) | undefined;
let failing: ((url: string) => boolean) | undefined;
let outside: string | undefined; // a room the user is not in for now
let lagging: number | undefined; // a first page knows nothing after this message

const ROOMS = { rm_a: 'alpha', rm_b: 'beta' };
const store = (roomId: string, text: string, sender = 'u_bob', replyTo?: string): Stored => {
  const r = rooms.get(roomId)!;
  const seq = r.messages.length + 1;
  const m = { id: `${roomId}_m${seq}`, seq, room_id: roomId, sender_id: sender, body: fakeEnvelope({ room_id: roomId, type: 'text', body: text, ...(replyTo ? { reply_to_id: replyTo } : {}) }, 's_bob') };
  r.messages.push(m);
  return m;
};
const wire = (m: Stored) => ({
  ...m, tenant_id: 'default', sender_name: m.sender_id === 'u_alice' ? 'Alice' : 'Bob', encoding: 'e2ee_room_v1', created_at: 1_700_000_000_000 + m.seq, reactions: [],
});
const summary = (r: Room) => ({
  id: r.id, tenant_id: 'default', kind: r.kind, name: r.name, topic: '', is_private: false, last_seq: r.messages.length, created_by: 'u_alice',
  created_at: 1_700_000_000_000, role: 'owner', last_read_seq: r.read, unread_count: r.messages.length - r.read, notify_mode: 'all',
});
const addRoom = (id: string, name: string, kind = 'channel') => rooms.set(id, { id, kind, name, read: 0, messages: [], members: ['u_alice', 'u_bob'] });

async function answer(url: string, init?: RequestInit): Promise<Response> {
  if (url === '/api/v1/bootstrap') {
    return json({ user: { id: 'u_alice', username: 'alice', display_name: 'Alice', role: 'user' }, tenant: { id: 'default', slug: 'default', display_name: 'HQ', plan: 'self_hosted', allow_meeting_guests: true }, rooms: [...rooms.values()].map(summary) });
  }
  if (url === '/api/v1/rooms') return json({ rooms: [...rooms.values()].map(summary) });
  if (url === '/api/v1/users') return json({ users: [{ id: 'u_bob', username: 'bob', display_name: 'Bob' }, { id: 'u_carol', username: 'carol', display_name: 'Carol' }] });
  if (url === '/api/v1/messages/state') {
    if (failing?.(url)) return json({ error: 'busy' }, 503);
    const { ids } = JSON.parse(String(init?.body)) as { ids: string[] };
    if (ids.length > 50) return json({ error: 'too many' }, 400);
    const all = [...rooms.values()].flatMap((r) => r.messages);
    return json({ messages: ids.flatMap((i) => all.filter((m) => m.id === i && m.room_id !== outside).map((m) => ({ id: i, room_id: m.room_id, deleted: !!m.deleted_at, edited_at: m.edited_at ?? 0 }))) });
  }
  const [, id, rest = ''] = url.match(/^\/api\/v1\/rooms\/([^/?]+)(.*)$/) ?? [];
  const r = id ? rooms.get(id) : undefined;
  if (!r) return json({});
  if (rest === '') return json({ room: summary(r), member: { room_id: id, user_id: 'u_alice' }, members: r.members.map((u) => ({ room_id: id, user_id: u })) });
  if (rest === '/read') {
    r.read = Math.max(r.read, (JSON.parse(String(init?.body)) as { seq: number }).seq);
    reads.push(`${id}:${r.read}`);
    return json({ room_id: id, last_read_seq: r.read });
  }
  if (rest === '/meeting/guest-link') {
    addRoom('rm_guests', 'Guest meeting', 'meeting');
    return json({ guest_url: 'https://chat.test/meet/tok', guest_path: '/meet/tok', guest_key: 'g', meeting_id: 'm', room_id: 'rm_guests', expires_at: 1 }, 201);
  }
  if (rest === '/messages' && init?.method === 'POST') {
    if (failing?.(url)) return json({ error: 'You cannot post here' }, 403);
    const m = store(id, '', 'u_alice');
    m.body = (JSON.parse(String(init.body)) as { body: string }).body;
    r.read = m.seq;
    return json({ message: wire(m) }, 201);
  }
  const one = rest.match(/^\/messages\/(.+)$/)?.[1];
  if (one) {
    const m = r.messages.find((x) => x.id === one);
    return m ? json({ message: wire(m) }) : json({ error: 'Message not found' }, 404);
  }
  if (rest.startsWith('/messages')) {
    const q = new URLSearchParams(rest.split('?')[1]);
    const [after, before, limit] = ['after', 'before', 'limit'].map((k) => Number(q.get(k) ?? 0));
    const copy = !after && lagging !== undefined ? lagging : Infinity;
    const all = r.messages.filter((m) => m.seq > after && m.seq <= copy && (!before || m.seq < before));
    const list = after ? all.slice(0, limit) : all.slice(-limit);
    return json({ messages: list.map(wire), has_more: all.length > list.length });
  }
  return json({});
}

beforeEach(() => {
  sockets = [];
  greeting = undefined;
  rooms = new Map();
  asked = [];
  reads = [];
  hold = undefined;
  failing = undefined;
  outside = undefined;
  lagging = undefined;
  for (const [id, name] of Object.entries(ROOMS)) addRoom(id, name);
  deliverKey('s_bob');
  vi.stubGlobal('WebSocket', FakeSocket);
  window.HTMLElement.prototype.scrollIntoView = () => undefined;
  vi.spyOn(Math, 'random').mockReturnValue(0);
  vi.stubGlobal('fetch', vi.fn(async (input: RequestInfo | URL, init?: RequestInit) => {
    const url = String(input);
    asked.push(`${init?.method ?? 'GET'} ${url}`);
    if (!init?.method && failing?.(url)) throw new TypeError('Failed to fetch');
    const res = await answer(url, init); // as the server had it when it was asked
    await hold?.(url);
    return res;
  }));
});

afterEach(() => {
  resetFakeE2EE();
  cleanup();
  vi.unstubAllGlobals();
  vi.restoreAllMocks();
  window.history.replaceState(null, '', '/');
});

/** Time passes as in a browser: outside act, so that state is drawn before the next frame. On a busy machine it is as many frames. */
const settle = (ms = 80) => {
  const end = Date.now() + ms;
  let frames = Math.ceil(ms / 16);
  const next = () => { if (--frames > 0) requestAnimationFrame(next); };
  requestAnimationFrame(next);
  return waitFor(() => {
    expect(frames).toBeLessThanOrEqual(0);
    expect(Date.now()).toBeGreaterThanOrEqual(end);
  }, { interval: 5, timeout: ms + 5000 });
};
const open = async () => {
  const page = render(<Chat appName="KyMessages" appVersion="dev" user={{ username: 'alice', role: 'user' } as never} onOpenSettings={() => undefined} onLogout={() => undefined} />);
  await within(page.container).findByRole('textbox', { name: 'Message input' });
  await settle();
  return { ...page, in: within(page.container), timeline: page.container.querySelector<HTMLElement>('.chat-timeline')! };
};
type Page = Awaited<ReturnType<typeof open>>;
const go = async (page: Page, name: string) => {
  fireEvent.click([...page.container.querySelectorAll<HTMLElement>('.chat-room-btn')].find((b) => b.textContent?.includes(name))!);
  await settle();
};
const badge = (page: Page, name: string) =>
  [...page.container.querySelectorAll('.chat-room-btn')].find((b) => b.textContent?.includes(name))?.querySelector('.chat-unread-pill')?.firstChild?.textContent;
const texts = (page: Page) => [...page.container.querySelectorAll('.chat-msg-body')].map((e) => e.textContent);
const emit = async (v: unknown) => {
  sockets.at(-1)!.emit(v);
  await settle(20);
};
const live = (m: Stored) => emit({ t: 'message.new', room: m.room_id, seq: m.seq, d: wire(m) });
const long = (m: Stored) => emit({ t: 'message.new', room: m.room_id, seq: m.seq, d: { refetch: true, id: m.id } });
/** The connection goes, `meanwhile` happens unseen, however long it takes, and it comes back. */
const lose = async (meanwhile: () => void | Promise<void>) => {
  const held = greeting;
  let hello = () => undefined as void;
  greeting ??= new Promise<void>((r) => { hello = r; });
  const gone = sockets.length;
  sockets.at(-1)!.readyState = 3;
  sockets.at(-1)!.onclose?.({ code: 1006, reason: '' });
  await meanwhile();
  hello();
  greeting = held;
  await waitFor(() => expect(sockets.length).toBeGreaterThan(gone), { timeout: 3000 });
  await settle();
};
/** Sends every read mark that waits. */
const flush = async () => {
  window.dispatchEvent(new Event('pagehide'));
  await settle();
};
/** Sends a message; the socket says nothing of it. */
const sendMine = async (page: Page, roomId: string) => {
  const n = rooms.get(roomId)!.messages.length;
  fireEvent.change(page.in.getByRole('textbox', { name: 'Message input' }), { target: { value: 'mine' } });
  fireEvent.click(page.in.getByRole('button', { name: 'Send message' }));
  await waitFor(() => expect(rooms.get(roomId)!.messages).toHaveLength(n + 1));
  await settle(20);
};
/** A list longer than its window, at its end; going to an element of it takes the list up to there. */
const tall = (page: Page) => {
  Object.defineProperty(page.timeline, 'scrollHeight', { value: 5000, configurable: true });
  page.timeline.scrollTop = 5000;
  window.HTMLElement.prototype.scrollIntoView = () => { page.timeline.scrollTop = 1000; };
};
/** The reader has scrolled up; scrollHeight is 0 in jsdom otherwise. */
const scrollUp = (page: Page) => {
  Object.defineProperty(page.timeline, 'scrollHeight', { value: 5000, configurable: true });
  page.timeline.scrollTop = 0;
  fireEvent.scroll(page.timeline);
};
const jumpTo = async (page: Page, seq: number) => {
  hit.seq = seq;
  fireEvent.keyDown(window, { key: 'k', ctrlKey: true });
  fireEvent.click(await page.in.findByRole('button', { name: 'First hit' }));
  await settle();
};
const gate = (match: (url: string) => boolean) => {
  let release = () => undefined as void;
  const wait = new Promise<void>((r) => { release = r; });
  hold = (url) => (match(url) ? wait : undefined);
  return async () => { hold = undefined; release(); await settle(); };
};

describe('after a lost connection', () => {
  it('catches up the open room at once and every other visited room when it is opened', async () => {
    store('rm_a', 'a one');
    store('rm_b', 'b one');
    const page = await open();
    await go(page, 'beta');
    await go(page, 'alpha');
    await lose(() => { store('rm_a', 'a two'); store('rm_b', 'b two'); store('rm_b', 'b three'); });
    expect(texts(page)).toEqual(['a one', 'a two']);
    // A live message lands in the other room before it was caught up.
    await live(store('rm_b', 'b four'));
    expect(badge(page, 'beta')).toBe('3');
    await flush();
    expect(rooms.get('rm_b')!.read).toBe(1);
    await go(page, 'beta');
    expect(texts(page)).toEqual(['b one', 'b two', 'b three', 'b four']);
    await flush();
    expect(rooms.get('rm_b')!.read).toBe(4);
    // Once only: the next visit asks for nothing.
    asked = [];
    await go(page, 'alpha');
    await go(page, 'beta');
    expect(asked.filter((u) => u.includes('/messages'))).toEqual([]);
  });

  describe('what was edited or deleted meanwhile', () => {
    const edit = (m: Stored, text: string) => {
      m.body = fakeEnvelope({ room_id: m.room_id, type: 'text', body: text }, 's_bob');
      m.edited_at = 1_800_000_000_000;
    };
    const checks = () => asked.filter((a) => a.endsWith('/messages/state')).length;

    it('shows in the open room at once and in every other visited room when it is opened', async () => {
      const [a1, a2, a3] = ['one', 'two', 'three'].map((x) => store('rm_a', x));
      const [b1, b2] = ['uno', 'dos'].map((x) => store('rm_b', x));
      const page = await open();
      await go(page, 'beta');
      await go(page, 'alpha');
      const before = checks();
      await lose(() => {
        edit(a1, 'one, edited');
        a2.deleted_at = 5;
        edit(b1, 'uno, edited');
        b2.deleted_at = 5;
        store('rm_a', 'four');
      });
      await waitFor(() => expect(texts(page).filter((x) => !x?.includes('deleted'))).toEqual(['one, edited', 'three', 'four']));
      expect(page.container.textContent).not.toContain('two');
      expect(a3.edited_at).toBeUndefined();
      expect(checks()).toBe(before + 1);
      await go(page, 'beta');
      await waitFor(() => expect(texts(page).filter((x) => !x?.includes('deleted'))).toEqual(['uno, edited']));
      expect(checks()).toBe(before + 2);
      await go(page, 'alpha'); // checked, and nothing was missed since
      expect(checks()).toBe(before + 2);
    });

    it('asks for a long list in parts, and keeps a message the server says nothing about', async () => {
      for (let i = 1; i <= 50; i++) store('rm_a', `text ${i}`);
      const page = await open();
      for (let i = 51; i <= 60; i++) await live(store('rm_a', `text ${i}`));
      const lost = rooms.get('rm_a')!.messages[29];
      const before = checks();
      await lose(() => {
        lost.id = 'other';
        rooms.get('rm_a')!.messages[0].deleted_at = 5;
      });
      await waitFor(() => expect(checks()).toBe(before + 2));
      await waitFor(() => expect(texts(page)).not.toContain('text 1'));
      expect(texts(page)).toContain('text 30');
      expect(texts(page)).toContain('text 60');
    });

    it('asks again with the next connection when it failed', async () => {
      const m = store('rm_a', 'one');
      const page = await open();
      failing = (url) => url.endsWith('/messages/state');
      await lose(() => { m.deleted_at = 5; });
      expect(texts(page)).toContain('one');
      failing = undefined;
      await lose(() => undefined);
      await waitFor(() => expect(texts(page)).not.toContain('one'));
    });

    it('shows in a first page that was read before the connection was there', async () => {
      const m = store('rm_a', 'one');
      store('rm_a', 'two');
      let hello = () => undefined as void;
      greeting = new Promise<void>((r) => { hello = r; });
      const release = gate((url) => url.includes('/messages?'));
      const page = await open();
      m.deleted_at = 5;
      hello();
      await settle();
      expect(checks()).toBe(0);
      await release();
      await waitFor(() => expect(texts(page)).toEqual(['two']));
      expect(checks()).toBe(1);
    });

    it('shows in an older page that was read before the connection went', async () => {
      for (let i = 1; i <= 60; i++) store('rm_a', `text ${i}`);
      const page = await open();
      const release = gate((url) => url.includes('before='));
      fireEvent.click(page.in.getByRole('button', { name: /older/i }));
      await settle();
      await lose(() => { rooms.get('rm_a')!.messages[4].deleted_at = 5; });
      await release();
      await waitFor(() => expect(texts(page)).toContain('text 4'));
      await waitFor(() => expect(texts(page)).not.toContain('text 5'));
    });

    it('is asked for again on the next visit when an edited message could not be read', async () => {
      const other = store('rm_a', 'uno');
      const m = store('rm_a', 'one');
      const page = await open();
      failing = (url) => url.endsWith(`/messages/${m.id}`);
      await lose(() => { edit(m, 'one, edited'); edit(other, 'uno, edited'); });
      await waitFor(() => expect(texts(page)).toEqual(['uno, edited', 'one']), { timeout: 8000 }); // the other one all the same
      const tries = () => asked.filter((a) => a.endsWith(`/messages/${m.id}`)).length;
      expect(tries()).toBeGreaterThanOrEqual(3);
      failing = undefined;
      await go(page, 'beta');
      await go(page, 'alpha');
      await waitFor(() => expect(texts(page)).toEqual(['uno, edited', 'one, edited (edited)']), { timeout: 8000 });
    });

    it('shows although the missed messages cannot be loaded', async () => {
      const m = store('rm_a', 'one');
      store('rm_a', 'two');
      const page = await open();
      failing = (url) => url.includes('after=');
      await lose(() => { m.deleted_at = 5; });
      expect(texts(page)).toEqual(['two']);
    });

    it('is asked for again when the server knew nothing of the room', async () => {
      const m = store('rm_a', 'one');
      store('rm_a', 'two');
      const page = await open();
      await lose(() => { outside = 'rm_a'; }); // and no word that the user was removed
      const before = checks();
      m.deleted_at = 5;
      outside = undefined;
      await go(page, 'beta');
      await go(page, 'alpha');
      await waitFor(() => expect(texts(page)).toEqual(['two']));
      expect(checks()).toBe(before + 1);
    });

    it('shows when the user is added to the room again', async () => {
      const m = store('rm_b', 'uno');
      const page = await open();
      await go(page, 'beta');
      await go(page, 'alpha');
      await emit({ t: 'room.member', room: 'rm_b', d: { action: 'removed', user_id: 'u_alice', role: 'member' } });
      edit(m, 'uno, edited');
      await emit({ t: 'room.member', room: 'rm_b', d: { action: 'added', user_id: 'u_alice', role: 'member' } });
      await settle();
      await go(page, 'beta');
      await waitFor(() => expect(texts(page)).toEqual(['uno, edited']));
    });
  });

  it('moves the read mark of a loaded room when it is opened, without a scroll', async () => {
    store('rm_a', 'a one');
    store('rm_b', 'b one');
    const page = await open();
    await go(page, 'beta');
    await go(page, 'alpha');
    await live(store('rm_b', 'b two'));
    await flush();
    reads = [];
    await go(page, 'beta');
    await flush();
    expect(reads).toContain('rm_b:2');
  });

  it('moves no read mark past what is still missing in the open room', async () => {
    store('rm_a', 'a one');
    const page = await open();
    await flush();
    let release = async () => undefined as void;
    await lose(() => { store('rm_a', 'a two'); release = gate((u) => u.includes('after=')); });
    await live(store('rm_a', 'a three'));
    fireEvent.scroll(page.timeline);
    await flush();
    expect(rooms.get('rm_a')!.read).toBe(1);
    await release();
    expect(texts(page)).toEqual(['a one', 'a two', 'a three']);
    await flush();
    expect(rooms.get('rm_a')!.read).toBe(3);
  });

  it('finds what came before a message sent while the connection was gone', async () => {
    store('rm_a', 'a one');
    const page = await open();
    await lose(async () => {
      store('rm_a', 'a two');
      await sendMine(page, 'rm_a');
    });
    expect(texts(page)).toEqual(['a one', 'a two', 'mine']);
  });

  it('finds what came before an own message when the connection goes right after it', async () => {
    store('rm_a', 'a one');
    const page = await open();
    store('rm_a', 'a two'); // stored, but the socket never gets to say so
    const release = gate((u) => u.includes('after='));
    await sendMine(page, 'rm_a');
    expect(texts(page)).toEqual(['a one', 'mine']);
    await lose(() => undefined);
    await release();
    expect(texts(page)).toEqual(['a one', 'a two', 'mine']);
  });

  it('finds what came before an own message sent while the first page is on its way', async () => {
    store('rm_b', 'b one');
    const page = await open();
    const release = gate((u) => u.includes('/rm_b/messages?'));
    await go(page, 'beta');
    store('rm_b', 'b two');
    await sendMine(page, 'rm_b');
    await release();
    expect(texts(page)).toEqual(['b one', 'b two', 'mine']);
  });

  it('asks again for what was stored before the new connection said hello', async () => {
    store('rm_a', 'a one');
    const page = await open();
    await go(page, 'beta');
    let hello = () => undefined as void;
    greeting = new Promise<void>((r) => { hello = r; });
    await lose(() => { store('rm_a', 'a two'); });
    const release = gate((u) => u.includes('after='));
    await go(page, 'alpha');
    store('rm_a', 'a three'); // the answer on its way was made before it, and no event will tell
    hello();
    await settle();
    await release();
    expect(texts(page)).toEqual(['a one', 'a two', 'a three']);
  });

  it('stays at a message the reader went to while it was catching up', async () => {
    for (let i = 1; i <= 40; i++) store('rm_a', `a ${i}`);
    rooms.get('rm_a')!.read = 40;
    const page = await open();
    tall(page);
    let release = async () => undefined as void;
    await lose(() => { store('rm_a', 'a 41'); release = gate((u) => u.includes('after=')); });
    await jumpTo(page, 20); // smoothly: the list may still be near its end when the answer comes
    await release();
    expect(texts(page).at(-1)).toBe('a 41');
    expect(page.timeline.scrollTop).toBe(1000);
    expect(page.in.getByRole('button', { name: 'Jump to latest' })).toBeTruthy();
    await flush();
    expect(rooms.get('rm_a')!.read).toBe(40);
  });

  it('keeps counting new messages for a reader who went to an old page while it was catching up', async () => {
    for (let i = 1; i <= 200; i++) store('rm_a', `a ${i}`);
    rooms.get('rm_a')!.read = 200;
    const page = await open();
    let release = async () => undefined as void;
    await lose(() => { store('rm_a', 'a 201'); release = gate((u) => u.includes('after=')); });
    await jumpTo(page, 50);
    await live(store('rm_a', 'a 202'));
    expect(page.in.getByRole('button', { name: 'Jump to latest (1 new)' })).toBeTruthy();
    await release();
    expect(page.in.getByRole('button', { name: 'Jump to latest (1 new)' })).toBeTruthy();
  });

  it('shows the first unread message when only catching up brings it', async () => {
    store('rm_b', 'b one');
    rooms.get('rm_b')!.read = 1;
    const page = await open();
    tall(page);
    await live(store('rm_b', 'b two'));
    lagging = 1;
    await lose(async () => {
      await go(page, 'beta');
      await settle(100);
    });
    expect(texts(page)).toEqual(['b one', 'b two']);
    expect(page.timeline.scrollTop).toBe(1000); // at the line above it, not past it
    await flush();
    expect(rooms.get('rm_b')!.read).toBe(1);
  });

  it('keeps a message that was not sent', async () => {
    store('rm_b', 'b one');
    const page = await open();
    await go(page, 'beta');
    failing = (u) => u.endsWith('/rm_b/messages');
    fireEvent.change(page.in.getByRole('textbox', { name: 'Message input' }), { target: { value: 'refused' } });
    fireEvent.click(page.in.getByRole('button', { name: 'Send message' }));
    await page.in.findByRole('button', { name: 'Retry' });
    failing = undefined;
    await go(page, 'alpha');
    await lose(() => { for (let i = 2; i <= 700; i++) store('rm_b', `b ${i}`); });
    await go(page, 'beta');
    // Far behind: the list starts again at the newest page, with the way to the older ones.
    await waitFor(() => expect(texts(page).slice(-2)).toEqual(['b 700', 'refused']));
    expect(texts(page)).toHaveLength(51);
    expect(page.in.getByRole('button', { name: 'Load older messages' })).toBeTruthy();
  });

  it('tries again with the next message when catching up failed', async () => {
    store('rm_a', 'a one');
    const page = await open();
    await lose(() => { store('rm_a', 'a two'); failing = (u) => u.includes('after='); });
    expect(await page.in.findByText('Could not load the newest messages', {}, { timeout: 5000 })).toBeTruthy();
    failing = undefined;
    await live(store('rm_a', 'a three'));
    await settle();
    expect(texts(page)).toEqual(['a one', 'a two', 'a three']);
  }, 15_000);

  it('goes on from the start of the second loss when the connection goes again while catching up', async () => {
    store('rm_a', 'a one');
    const page = await open();
    let release = async () => undefined as void;
    await lose(() => { store('rm_a', 'a two'); release = gate((u) => u.includes('after=')); });
    // The answer under way knows nothing of the next one.
    await lose(() => { store('rm_a', 'a three'); });
    await release();
    expect(texts(page)).toEqual(['a one', 'a two', 'a three']);
  });

  it('does not call a room current that was read while the connection is gone', async () => {
    store('rm_a', 'a one');
    store('rm_b', 'b one');
    const page = await open();
    await go(page, 'beta');
    await go(page, 'alpha');
    for (const [name, id] of [['beta', 'rm_b'], ['alpha', 'rm_a']] as const) {
      await lose(async () => {
        store(id, 'seen');
        await go(page, name); // read over HTTP
        await flush();
        store(id, 'not seen');
        await settle(100);
      });
      await go(page, name);
      expect(texts(page).slice(-2)).toEqual(['seen', 'not seen']);
    }
  });

  it('misses nothing after a first page that was read while the connection was gone', async () => {
    const page = await open();
    store('rm_b', 'b one');
    await lose(async () => {
      await go(page, 'beta');
      expect(texts(page)).toEqual(['b one']);
      await flush();
      expect(rooms.get('rm_b')!.read).toBe(0); // nobody knows yet what follows it
    });
    await flush();
    expect(rooms.get('rm_b')!.read).toBe(1);
  });

  it('misses nothing when the connection goes while a first page is on its way', async () => {
    store('rm_b', 'b one');
    const page = await open();
    const release = gate((u) => u.includes('/rm_b/messages'));
    await go(page, 'beta');
    await lose(() => { store('rm_b', 'b two'); });
    await release();
    expect(texts(page)).toEqual(['b one', 'b two']);
  });

  it('keeps what arrives while the newest page of a room far behind is on its way', async () => {
    store('rm_a', 'a 1');
    const page = await open();
    let release = async () => undefined as void;
    await lose(() => {
      for (let i = 2; i <= 700; i++) store('rm_a', `a ${i}`);
      release = gate((u) => u.includes('source=primary'));
    });
    await waitFor(() => expect(asked.some((u) => u.includes('source=primary'))).toBe(true), { timeout: 10_000 });
    await live(store('rm_a', 'a 701'));
    await release();
    expect(texts(page)).toHaveLength(51);
    expect(texts(page).slice(-2)).toEqual(['a 700', 'a 701']);
  });

  it('shows a reader further up that there is more', async () => {
    store('rm_a', 'a one');
    const page = await open();
    scrollUp(page);
    await lose(() => { store('rm_a', 'a two'); });
    expect(page.in.getByRole('button', { name: 'Jump to latest' })).toBeTruthy();
    await flush();
    expect(rooms.get('rm_a')!.read).toBe(1);
  });

  it('catches up a room the user was removed from and added to again', async () => {
    store('rm_a', 'a one');
    store('rm_b', 'b one');
    const page = await open();
    await go(page, 'beta');
    await go(page, 'alpha');
    const b = rooms.get('rm_b')!;
    rooms.delete('rm_b');
    await emit({ t: 'room.member', room: 'rm_b', d: { action: 'removed', user_id: 'u_alice', role: 'member' } });
    rooms.set('rm_b', b);
    store('rm_b', 'b two');
    await emit({ t: 'room.member', room: 'rm_b', d: { action: 'added', user_id: 'u_alice', role: 'member' } });
    await settle();
    await go(page, 'beta');
    expect(texts(page)).toEqual(['b one', 'b two']);
  });

  it('misses nothing that comes while a first page is on its way', async () => {
    store('rm_b', 'b one');
    const page = await open();
    const release = gate((u) => u.includes('/rm_b/messages'));
    await go(page, 'beta');
    await go(page, 'alpha');
    await live(store('rm_b', 'b two'));
    await release();
    await go(page, 'beta');
    expect(texts(page)).toEqual(['b one', 'b two']);
  });
});

describe('a message too long for the socket', () => {
  it('counts as unread in a room that is not open', async () => {
    store('rm_a', 'a one');
    const page = await open();
    await long(store('rm_b', 'b long'));
    await settle();
    expect(badge(page, 'beta')).toBe('1');
    expect(asked.filter((u) => u === 'GET /api/v1/rooms')).toEqual([]);
    await go(page, 'beta');
    expect(texts(page)).toEqual(['b long']);
  });

  it('shows in the open room, is read there, and is counted for a reader further up', async () => {
    store('rm_a', 'a one');
    const page = await open();
    await long(store('rm_a', 'a long'));
    await settle();
    expect(texts(page)).toEqual(['a one', 'a long']);
    expect(asked.filter((u) => u.endsWith('/messages/rm_a_m2'))).toEqual([]); // catching up brought it
    await flush();
    expect(rooms.get('rm_a')!.read).toBe(2);
    scrollUp(page);
    await long(store('rm_a', 'a longer'));
    await settle();
    expect(page.in.getByRole('button', { name: 'Jump to latest (1 new)' })).toBeTruthy();
    await flush();
    expect(rooms.get('rm_a')!.read).toBe(2);
  });

  it.each([['long', long], ['ordinary', live]])('leaves the way back after a jump to an old message: %s', async (_, arrive) => {
    for (let i = 1; i <= 200; i++) store('rm_a', `a ${i}`);
    rooms.get('rm_a')!.read = 200;
    const page = await open();
    await jumpTo(page, 100); // its page ends long before the newest messages
    expect(texts(page)).toContain('a 100');
    expect(texts(page)).not.toContain('a 200');
    await arrive(store('rm_a', 'a new'));
    await settle();
    fireEvent.scroll(page.timeline);
    fireEvent.click(page.in.getByRole('button', { name: 'Load older messages' }));
    await settle();
    expect(texts(page)).not.toContain('a new'); // not beside messages it does not follow
    await flush();
    expect(rooms.get('rm_a')!.read).toBe(200);
    fireEvent.click(page.in.getByRole('button', { name: /^Jump to latest/ }));
    await settle();
    expect(texts(page).slice(-2)).toEqual(['a 200', 'a new']);
    expect(page.in.queryByRole('button', { name: /^Jump to latest/ })).toBeNull();
  });
});

describe('a jump to a message', () => {
  it('shows no list with a hole: neither for a later message nor while catching up', async () => {
    for (let i = 1; i <= 300; i++) store('rm_a', `a ${i}`);
    rooms.get('rm_a')!.read = 300;
    const page = await open();
    const hole = () => {
      const n = texts(page).map((t) => Number(t!.slice(2)));
      return n.some((v, i) => i > 0 && v !== n[i - 1] + 1);
    };
    await jumpTo(page, 50);
    await jumpTo(page, 150); // later than the first, before the newest
    expect(texts(page)).toContain('a 150');
    expect(hole()).toBe(false);
    // Back at the newest messages; then the page of a catch-up lands after a jump and the way back.
    fireEvent.click(page.in.getByRole('button', { name: /^Jump to latest/ }));
    await settle();
    let release = async () => undefined as void;
    await lose(() => { for (let i = 301; i <= 500; i++) store('rm_a', `a ${i}`); release = gate((u) => u.includes('after=')); });
    await jumpTo(page, 50);
    fireEvent.click(page.in.getByRole('button', { name: /^Jump to latest/ }));
    await settle();
    await release();
    expect(texts(page).at(-1)).toBe('a 500');
    expect(hole()).toBe(false);
  });
});

describe('a member whose encryption identity changed', () => {
  const verified = { state: 'verified', fingerprint: 'f'.repeat(64), restoring: false, backupFull: false } as const;
  const changed = (user: string) => ({ user_id: user, fingerprint: 'cd'.repeat(32), previous: 'ef'.repeat(32) });

  it('is named above the messages of every room they are in, without the details panel', async () => {
    rooms.get('rm_a')!.members.push('u_carol');
    rooms.get('rm_b')!.members = ['u_alice', 'u_carol'];
    addRoom('rm_dm', 'Bob', 'dm');
    setFakeIdentity(verified, [changed('u_bob')]);
    const page = await open();
    expect(page.in.queryByRole('complementary', { name: 'Room details' })).toBeNull();
    expect((await page.in.findByRole('alert')).textContent).toContain('Bob can’t read the messages you send here until you accept the new identity; the others can.');
    await go(page, 'beta');
    expect(page.in.queryByRole('alert')).toBeNull();
    await go(page, 'Bob');
    expect(page.in.getByRole('alert').textContent).toContain('Messages you send here are not shared with their devices');
    fireEvent.click(page.in.getByRole('button', { name: 'Accept new identity' }));
    await settle();
    expect(page.in.queryByRole('alert')).toBeNull();
  });

  it('is named once they join the open room, and a burst of joins asks once', async () => {
    setFakeIdentity(verified, [changed('u_carol')]);
    const page = await open();
    expect(page.in.queryByRole('alert')).toBeNull();
    await settle(600);
    asked = [];
    rooms.get('rm_a')!.members.push('u_carol');
    for (let i = 0; i < 20; i++) sockets.at(-1)!.emit({ t: 'room.member', room: 'rm_a', d: { action: 'added', user_id: i ? `u_${i}` : 'u_carol', role: 'member' } });
    expect((await page.in.findByRole('alert')).textContent).toContain('Carol’s identity changed');
    await settle(600);
    expect(asked.filter((u) => u === 'GET /api/v1/rooms/rm_a')).toHaveLength(1);
  });

  it('is asked for again when a send is refused for it, and a member list that fails to load is no error', async () => {
    failing = (u) => u === '/api/v1/rooms/rm_a';
    setFakeIdentity(verified, [changed('u_bob')]);
    const page = await open();
    await settle(600);
    expect(page.in.queryByRole('alert')).toBeNull();
    failing = undefined;
    fakeUnsent.noRecipient = ['changed', 'u_bob'];
    fireEvent.change(page.in.getByRole('textbox', { name: 'Message input' }), { target: { value: 'hello' } });
    fireEvent.click(page.in.getByRole('button', { name: 'Send message' }));
    expect(await page.in.findByRole('button', { name: 'Accept new identity' }, { timeout: 3000 })).toBeTruthy();
  });
});

describe('a guest link made in a channel', () => {
  it('opens the room its guests knock in, with the link', async () => {
    const page = await open();
    fireEvent.click(page.in.getByRole('button', { name: 'Room details' }));
    fireEvent.click(await page.in.findByRole('button', { name: 'Guest link' }));
    await settle();
    expect(page.in.getByRole('heading', { level: 1 }).textContent).toContain('Guest meeting');
    expect(page.container.querySelector('.ky-guest-banner')!.textContent).toContain('https://chat.test/meet/tok');
    await emit({ t: 'lobby.knock', room: 'rm_guests', d: { guest_id: 'g1', display_name: 'Visitor', status: 'waiting' } });
    expect(page.container.querySelector('.ky-lobby-banner')!.textContent).toContain('Visitor');
  });
});
