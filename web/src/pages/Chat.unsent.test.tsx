import { afterEach, beforeEach, describe, expect, it, vi } from 'vitest';
import { act, cleanup, fireEvent, render, waitFor, within } from '@testing-library/react';
import { Chat } from './Chat';
import { fakeEnvelope, fakeUnsent, resetFakeE2EE } from '../chat/e2eeFake';
import { SEND_LIMIT_MS } from '../chat/unsentSends';
import type { UnsentMessage } from '../crypto/unsent';

vi.mock('../chat/e2ee', () => import('../chat/e2eeFake'));

const json = (v: unknown, status = 200) => new Response(JSON.stringify(v), { status, headers: { 'Content-Type': 'application/json' } });

let sockets: FakeSocket[] = [];
class FakeSocket {
  readyState = 1;
  onopen: (() => void) | null = null;
  onmessage: ((ev: { data: string }) => void) | null = null;
  onclose: (() => void) | null = null;
  constructor() {
    sockets.push(this);
    queueMicrotask(() => this.onopen?.());
  }
  send() {}
  close() { this.readyState = 3; }
}

// The browser's locks, shared by the "tabs" of one test. A page that is gone lets go of its own.
function fakeLocks() {
  const held = new Map<string, Promise<unknown>>();
  return {
    held,
    request: async (name: string, fn: () => Promise<unknown>) => {
      while (held.has(name)) await held.get(name)!.catch(() => undefined);
      const run = fn();
      held.set(name, run);
      try { return await run; } finally { if (held.get(name) === run) held.delete(name); }
    },
  };
}

const room = (id: string, name: string, extra = {}) => ({
  id, tenant_id: 'default', kind: 'channel', name, topic: '', is_private: false, last_seq: 1, created_by: 'u_alice',
  created_at: 1_700_000_000_000, role: 'owner', last_read_seq: 1, unread_count: 0, notify_mode: 'all', ...extra,
});

type Stored = { id: string; seq: number; room_id: string; body: string; key: string };
let rooms = [room('rm_gen', 'general')];
let stored: Stored[] = [];
let posts: string[] = [];
let answer: (m: Stored) => Response | Promise<Response>;
let refuse = false;
let offline = false;
let staged: { id: string; filename: string }[] = [];
let locks: ReturnType<typeof fakeLocks>;

const wire = (m: Stored) => ({
  id: m.id, tenant_id: 'default', room_id: m.room_id, seq: m.seq, sender_id: 'u_alice', sender_name: 'Alice',
  encoding: 'e2ee_room_v1', body: m.body, created_at: 1_700_000_000_000 + m.seq, reactions: [],
});
const accept = (m: Stored) => json({ message: wire(m) }, 201);
const never = () => new Promise<Response>(() => undefined);

beforeEach(() => {
  sockets = [];
  rooms = [room('rm_gen', 'general')];
  stored = [];
  posts = [];
  staged = [];
  answer = accept;
  refuse = false;
  offline = false;
  locks = fakeLocks();
  vi.stubGlobal('WebSocket', FakeSocket);
  vi.stubGlobal('navigator', Object.assign(Object.create(navigator), { locks }));
  vi.stubGlobal('fetch', vi.fn(async (input: RequestInfo | URL, init?: RequestInit) => {
    const url = String(input);
    const id = url.match(/\/rooms\/([^/]+)\//)?.[1] ?? '';
    if (url === '/api/v1/bootstrap') return json({ user: { id: 'u_alice', username: 'alice', display_name: 'Alice', role: 'user' }, tenant: { id: 'default', slug: 'default', display_name: 'HQ', plan: 'self_hosted' }, rooms });
    if (url === '/api/v1/users') return json({ users: [{ id: 'u_bob', username: 'bob', display_name: 'Bob' }] });
    if (url.endsWith('/attachments')) return json({ attachments: staged.map((a) => ({ ...a, room_id: id, mime_type: 'application/octet-stream', size_bytes: 3 })) });
    if (init?.method === 'POST' && url.endsWith('/messages')) {
      const b = JSON.parse(String(init.body)) as { body: string; idempotency_key: string };
      posts.push(b.idempotency_key);
      if (offline) throw new TypeError('Failed to fetch');
      if (refuse) return json({ error: 'You cannot post here' }, 403);
      // As the server: one message per send key, whatever the envelope of the repeat.
      let m = stored.find((x) => x.key === b.idempotency_key);
      if (!m) stored.push(m = { id: `msg_${stored.length + 1}`, seq: stored.length + 2, room_id: id, body: b.body, key: b.idempotency_key });
      return answer(m);
    }
    const detail = url.match(/\/rooms\/([^/]+)$/)?.[1];
    if (detail) return json({ room: room(detail, detail), member: { room_id: detail, user_id: 'u_alice' }, members: fakeUnsent.members.map((u) => ({ room_id: detail, user_id: u })) });
    if (url.includes('/messages')) return json({ messages: stored.filter((m) => m.room_id === id).map(wire), has_more: false });
    return json({});
  }));
});

afterEach(() => {
  resetFakeE2EE();
  cleanup();
  vi.unstubAllGlobals();
  vi.restoreAllMocks();
  window.history.replaceState(null, '', '/');
});

const open = async () => {
  const page = render(<Chat appName="KyMessages" appVersion="dev" user={{ username: 'alice', role: 'user' } as never} onOpenSettings={() => undefined} onLogout={() => undefined} />);
  await within(page.container).findByRole('textbox', { name: 'Message input' });
  return { ...page, in: within(page.container) };
};
/** The page goes without a word, and its locks with it. */
const leave = (page: { unmount(): void }) => {
  page.unmount();
  locks.held.clear();
};
const say = (page: Awaited<ReturnType<typeof open>>, text: string) => {
  fireEvent.change(page.in.getByRole('textbox', { name: 'Message input' }), { target: { value: text } });
  fireEvent.click(page.in.getByRole('button', { name: 'Send message' }));
};
const keep = (m: Partial<UnsentMessage> = {}) => {
  const full: UnsentMessage = { key: 'msg_key_0001', room_id: 'rm_gen', room_name: 'general', body: 'hello', files: [], sent_at: Date.now() - 1000, members: ['u_alice'], ...m };
  fakeUnsent.kept.set(full.key, full);
};
const settle = () => act(() => new Promise((r) => setTimeout(r, 60)));
/** Holds back the time limit of every send; the answer runs it out for those begun so far. */
const holdLimits = () => {
  const limits: (() => void)[] = [];
  const real = globalThis.setTimeout;
  vi.spyOn(globalThis, 'setTimeout').mockImplementation(((f: () => void, ms?: number, ...a: unknown[]) =>
    (ms === SEND_LIMIT_MS ? limits.push(f) : real(f, ms, ...a))) as typeof setTimeout);
  return () => act(async () => limits.splice(0).forEach((f) => f()));
};
const asksToStay = () => {
  const e = new Event('beforeunload', { cancelable: true });
  window.dispatchEvent(e);
  return e.defaultPrevented;
};

describe('a message still sending when the page is reloaded', () => {
  it('is sent when the request never went out, in the order written', async () => {
    keep({ key: 'msg_key_0002', body: 'second', sent_at: Date.now() - 500 });
    keep({ key: 'msg_key_0001', body: 'first', sent_at: Date.now() - 1000 });
    let first = () => undefined as void;
    answer = (m) => (m.key === 'msg_key_0001' ? new Promise((r) => { first = () => r(accept(m)); }) : accept(m));
    const page = await open();
    await waitFor(() => expect(posts).toHaveLength(1));
    await settle();
    expect(posts).toEqual(['msg_key_0001']); // the second waits for the first
    act(() => first());
    await waitFor(() => expect(stored.map((m) => m.key)).toEqual(['msg_key_0001', 'msg_key_0002']));
    await waitFor(() => expect(fakeUnsent.kept.size).toBe(0));
    expect(page.in.getAllByText(/^(first|second)$/).map((e) => e.textContent)).toEqual(['first', 'second']);
    expect(page.in.queryByText('Sending…')).toBeNull();
  });

  it('is sent again with the same ID, once, when the answer never came', async () => {
    let keptAtRequest = false;
    answer = (m) => {
      keptAtRequest = fakeUnsent.kept.has(m.key);
      return never();
    };
    const first = await open();
    say(first, 'hello');
    await waitFor(() => expect(posts).toHaveLength(1));
    expect(keptAtRequest).toBe(true);
    expect(asksToStay()).toBe(false); // a copy is kept
    leave(first);

    answer = accept;
    const second = await open();
    await waitFor(() => expect(fakeUnsent.kept.size).toBe(0));
    expect(new Set(posts).size).toBe(1);
    expect(stored).toHaveLength(1);
    expect(second.in.getAllByText('hello')).toHaveLength(1);
    expect(second.in.queryByText('Sending…')).toBeNull();
  });

  it.each(['before', 'after'])('is not shown as unsent when it had arrived after all, %s the history', async (when) => {
    if (when === 'after') fakeUnsent.delay = 50;
    keep({ sent_at: Date.now() - 6 * 60_000 }); // too old to go out by itself
    stored = [{ id: 'msg_1', seq: 2, room_id: 'rm_gen', key: 'msg_key_0001', body: fakeEnvelope({ type: 'text', body: 'hello', room_id: 'rm_gen', files: [], ref: 'msg_key_0001' }) }];
    const page = await open();
    await waitFor(() => expect(fakeUnsent.kept.size).toBe(0));
    expect(page.in.getAllByText('hello')).toHaveLength(1);
    expect(page.in.queryByText(/Failed to send/)).toBeNull();
    expect(posts).toEqual([]);
  });

  it('is sent by one of two tabs', async () => {
    keep();
    const release: (() => void)[] = [];
    answer = (m) => new Promise((r) => release.push(() => r(accept(m))));
    const tabs = await Promise.all([open(), open()]);
    await waitFor(() => expect(posts).toEqual(['msg_key_0001']));
    await settle();
    expect(posts).toEqual(['msg_key_0001']);
    act(() => release.forEach((r) => r()));
    await waitFor(() => expect(fakeUnsent.kept.size).toBe(0));
    await settle();
    expect(posts).toEqual(['msg_key_0001']);
    expect(tabs.flatMap((t) => t.in.queryAllByText(/Failed to send/))).toEqual([]);
  });

  it('goes to another tab when an attempt never ends, with the same ID', async () => {
    const runOut = holdLimits();
    keep();
    answer = never;
    const tabs = await Promise.all([open(), open()]);
    await waitFor(() => expect(posts).toEqual(['msg_key_0001']));
    answer = accept;
    await runOut();
    await waitFor(() => expect(posts).toEqual(['msg_key_0001', 'msg_key_0001']));
    await waitFor(() => expect(fakeUnsent.kept.size).toBe(0));
    expect(stored).toHaveLength(1);
    // Uncertain, not refused: the first tab says so and offers Retry.
    expect(tabs.flatMap((t) => t.in.queryAllByText(/did not answer in time/))).toHaveLength(1);
  });

  it('sends nothing any more once its time is up while it is being encrypted', async () => {
    const runOut = holdLimits();
    let sealed = () => undefined as void;
    fakeUnsent.sealing = new Promise((r) => { sealed = r; });
    const page = await open();
    say(page, 'hello');
    await settle();
    await runOut();
    await page.in.findByText(/did not answer in time/);
    await act(async () => sealed());
    await settle();
    expect(posts).toEqual([]);
    expect([...fakeUnsent.kept.values()].map((m) => m.error)).toEqual([undefined]);
  });

  it('is looked for again when the browser could not read what it kept', async () => {
    keep();
    fakeUnsent.failReads = 1;
    const page = await open();
    const again = await page.in.findByRole('button', { name: 'Try again' });
    await settle();
    expect(posts).toEqual([]);
    expect(fakeUnsent.lists).toBe(1); // it does not try on its own
    fakeUnsent.failReads = 1;
    fireEvent.click(again);
    await waitFor(() => expect(fakeUnsent.lists).toBe(2));
    fireEvent.click(await page.in.findByRole('button', { name: 'Try again' }));
    await waitFor(() => expect(fakeUnsent.kept.size).toBe(0));
    await settle();
    expect(posts).toEqual(['msg_key_0001']);
    expect(fakeUnsent.lists).toBe(3);
    expect(page.in.queryByRole('button', { name: 'Try again' })).toBeNull();
  });

  it('is looked for again when only its own copy could not be read', async () => {
    keep();
    const request = locks.request;
    let failed = false;
    locks.request = async (...a: Parameters<typeof request>) => {
      if (!failed) fakeUnsent.failReads = 1;
      failed = true;
      return request(...a);
    };
    const page = await open();
    fireEvent.click(await page.in.findByRole('button', { name: 'Try again' }));
    await waitFor(() => expect(fakeUnsent.kept.size).toBe(0));
    expect(posts).toEqual(['msg_key_0001']);
  });

  it('is not sent by a tab that read the list before another one finished it', async () => {
    keep();
    const request = locks.request;
    locks.request = async (...a: Parameters<typeof request>) => {
      fakeUnsent.kept.clear();
      return request(...a);
    };
    const page = await open();
    await settle();
    expect(posts).toEqual([]);
    expect(page.in.queryByText('hello')).toBeNull();
  });
});

describe('a kept message waits for the person', () => {
  const waits = async (reason: RegExp) => {
    const page = await open();
    expect((await page.in.findByText(/Failed to send:/)).textContent).toMatch(reason);
    await settle();
    expect(posts).toEqual([]);
    return page;
  };

  it.each([['older than five minutes', -6 * 60_000], ['from a clock ahead of this one', 60_000]])('when it is %s', async (_, by) => {
    keep({ sent_at: Date.now() + by });
    const page = await waits(/page was closed before it was sent/);
    fireEvent.click(page.in.getByRole('button', { name: 'Retry' }));
    await waitFor(() => expect(fakeUnsent.kept.size).toBe(0));
    expect(posts).toEqual(['msg_key_0001']);
  });

  it('when it was refused, with the reason, but not when the server was out of reach', async () => {
    refuse = true;
    const first = await open();
    say(first, 'refused');
    await first.in.findByText(/You cannot post here/);
    leave(first);
    posts = [];
    const second = await waits(/You cannot post here/);
    fireEvent.click(second.in.getByRole('button', { name: 'Dismiss' }));
    expect(second.in.queryByText('refused')).toBeNull();
    await waitFor(() => expect(fakeUnsent.kept.size).toBe(0));

    refuse = false;
    offline = true;
    say(second, 'offline');
    await second.in.findByText(/Failed to fetch/);
    leave(second);
    offline = false;
    await open();
    await waitFor(() => expect(fakeUnsent.kept.size).toBe(0));
    expect(new Set(posts).size).toBe(1);
  });

  it('when someone was added since it was first encrypted, until Retry', async () => {
    answer = never;
    const first = await open();
    say(first, 'hello');
    await waitFor(() => expect(posts).toHaveLength(1));
    leave(first);
    stored = []; // it never arrived
    posts = [];
    answer = accept;
    fakeUnsent.members = ['u_alice', 'u_bob'];
    leave(await waits(/Bob was added to this conversation/));
    const page = await waits(/Bob was added to this conversation/); // still, after another reload
    fireEvent.click(page.in.getByRole('button', { name: 'Retry' }));
    await waitFor(() => expect(fakeUnsent.kept.size).toBe(0));
    expect(posts).toHaveLength(1);
  });

  it('names whose changed identity keeps a message from going, and where to accept it', async () => {
    fakeUnsent.noRecipient = ['changed', 'u_bob'];
    const page = await open();
    say(page, 'hello');
    await page.in.findByText(/identity of Bob changed. Accept the new identity at the top/);
    expect(posts).toEqual([]);
  });

  it('names who has not finished setting up Chat, and keeps the message', async () => {
    fakeUnsent.noRecipient = ['new', 'u_bob'];
    const page = await open();
    say(page, 'hello');
    await page.in.findByText(/can’t reach Bob yet: they haven’t finished setting up KyMessages. It stays here/);
    expect(page.in.queryByText(/identity of Bob changed/)).toBeNull();
    expect(posts).toEqual([]);
  });

  it('when nobody else could read it: nothing is posted, and Retry sends it once someone can', async () => {
    fakeUnsent.noRecipient = ['later'];
    const first = await open();
    say(first, 'hello');
    await first.in.findByText(/Nobody else here has a device that can receive/);
    await waitFor(() => expect([...fakeUnsent.kept.values()].map((m) => m.error)).toEqual([expect.stringMatching(/Nobody else here/)]));
    leave(first);
    const page = await waits(/Nobody else here has a device that can receive/); // kept over a reload
    expect(posts).toEqual([]);
    fakeUnsent.noRecipient = undefined;
    fireEvent.click(page.in.getByRole('button', { name: 'Retry' }));
    await waitFor(() => expect(fakeUnsent.kept.size).toBe(0));
    expect(posts).toHaveLength(1);
  });

  it('when nothing says who it was for', async () => {
    keep({ members: undefined });
    await waits(/closed before it was encrypted/);
  });

  it('when another tab was refused after this one read the list', async () => {
    keep();
    const request = locks.request;
    locks.request = async (...a: Parameters<typeof request>) => {
      keep({ error: 'You cannot post here' });
      return request(...a);
    };
    await waits(/You cannot post here/);
  });

  it("when a member's identity changed", async () => {
    keep();
    fakeUnsent.changed = ['u_bob'];
    await waits(/identity of Bob changed/);
  });

  it('when the conversation is closed', async () => {
    keep();
    rooms = [room('rm_gen', 'general', { closed_at: 5 })];
    await waits(/conversation is closed/);
  });

  it('when the browser has no locks', async () => {
    keep();
    vi.stubGlobal('navigator', Object.assign(Object.create(navigator), { locks: undefined }));
    await waits(/page was closed before it was sent/);
  });

  it('when they left the conversation: shown apart, until dismissed', async () => {
    keep({ room_id: 'rm_left', room_name: 'old team' });
    const page = await open();
    expect(await page.in.findByText(/Not sent to old team, because you are no longer in this conversation: “hello”/)).toBeTruthy();
    expect(posts).toEqual([]);
    expect(fakeUnsent.kept.size).toBe(1);
    fireEvent.click(page.in.getByRole('button', { name: 'Dismiss unsent message' }));
    await waitFor(() => expect(fakeUnsent.kept.size).toBe(0));
    expect(page.in.queryByText(/Not sent to/)).toBeNull();
  });
});

describe('keeping messages', () => {
  it('asks before the page is left only while a message could not be kept', async () => {
    fakeUnsent.full = true;
    let confirm = () => undefined as void;
    answer = (m) => new Promise((r) => { confirm = () => r(accept(m)); });
    const page = await open();
    expect(asksToStay()).toBe(false);
    say(page, 'hello');
    await waitFor(() => expect(posts).toHaveLength(1));
    expect(asksToStay()).toBe(true);
    act(() => confirm());
    await waitFor(() => expect(asksToStay()).toBe(false));

    say(page, 'again');
    await waitFor(() => expect(posts).toHaveLength(2));
    expect(asksToStay()).toBe(true);
    page.unmount();
    expect(asksToStay()).toBe(false);
  });

  it('ends when the message arrives by the socket and the answer never does', async () => {
    answer = never;
    const page = await open();
    say(page, 'hello');
    await waitFor(() => expect(posts).toHaveLength(1));
    expect(fakeUnsent.kept.size).toBe(1);
    act(() => sockets.at(-1)!.onmessage?.({ data: JSON.stringify({ t: 'message.new', room: 'rm_gen', seq: stored[0].seq, d: wire(stored[0]) }) }));
    await waitFor(() => expect(fakeUnsent.kept.size).toBe(0));
    expect(page.in.getAllByText('hello')).toHaveLength(1);
  });

  it("shows in a room not open yet beside that room's history", async () => {
    rooms = [room('rm_gen', 'general'), room('rm_two', 'second')];
    stored = [{ id: 'msg_old', seq: 1, room_id: 'rm_two', key: 'old', body: fakeEnvelope({ type: 'text', body: 'history', room_id: 'rm_two' }) }];
    keep({ room_id: 'rm_two', error: 'You cannot post here' });
    const page = await open();
    await settle();
    fireEvent.click(page.in.getAllByRole('button', { name: /second/ })[0]);
    expect(await page.in.findByText('history')).toBeTruthy();
    expect(await page.in.findByText(/You cannot post here/)).toBeTruthy();
  });

  it.each(['before', 'after'])('keep their files out of the tray, listed %s them, in a tab that does not send them', async (when) => {
    const file = (id: string) => ({ v: 1, attachment_id: id, alg: 'A256GCM', key: 'k', nonce_prefix: 'n', chunk_size: 65536, sha256: 's', ciphertext_size: 19, size: 3, name: 'plan.txt', mime_type: 'text/plain' }) as never;
    staged = [{ id: 'att_1', filename: 'kept.bin' }, { id: 'att_2', filename: 'other.bin' }];
    keep({ files: [file('att_1')] });
    locks.held.set('kymessages-send-u_alice-msg_key_0001', never()); // another tab is at it
    const served = vi.mocked(fetch).getMockImplementation()!;
    let list = () => undefined as void;
    if (when === 'before') fakeUnsent.delay = 50;
    vi.mocked(fetch).mockImplementation((input, init) => (String(input).endsWith('/attachments') && when === 'after'
      ? new Promise((r) => { list = () => r(served(input, init)); }) : served(input, init)));
    const page = await open();
    await settle();
    await act(async () => list());
    expect(await page.in.findByText('other.bin')).toBeTruthy();
    await settle();
    expect(page.in.queryByText('kept.bin')).toBeNull();
    expect(posts).toEqual([]);
  });
});

it('goes out by itself, once and in order, when the key server was busy for a moment', async () => {
  fakeUnsent.busy = 1;
  const page = await open();
  say(page, 'first');
  say(page, 'second');
  await settle();
  expect(posts).toEqual([]);
  expect(page.in.queryByRole('button', { name: 'Retry' })).toBeNull();
  const written = [...fakeUnsent.kept.values()].sort((a, b) => a.body.localeCompare(b.body)).map((m) => m.key);
  await waitFor(() => expect(fakeUnsent.kept.size).toBe(0), { timeout: 4000 });
  expect(posts).toEqual(written);
});
