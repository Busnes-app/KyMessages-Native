import { holdSends, releaseSends } from '../chat/leaveGuard';
import { afterEach, beforeEach, describe, expect, it, vi } from 'vitest';
import { act, cleanup, fireEvent, render, screen, waitFor, within } from '@testing-library/react';
import { Chat } from './Chat';
import { parseUser } from '../dto';
import { ADDRESS_NOTE, CALL_BLOCKED, CALL_LOST, HybridCallController } from '../rtc/hybridCall';
import * as fakeE2EE from '../chat/e2eeFake';
import * as keyring from '../chat/keyring';
import { deliverKey, fakeEnvelope, heldOpenCount, holdFakeOpens, resetFakeE2EE, setFakeIdentity, setFakeSignedOut, setFakeStarted, setFakeUnavailable, storeKeySilently } from '../chat/e2eeFake';

// Pages run without the WebAssembly core; crypto/engine.test.ts covers the real one.
vi.mock('../chat/e2ee', () => import('../chat/e2eeFake'));

const json = (v: unknown, status = 200) =>
  new Response(JSON.stringify(v), { status, headers: { 'Content-Type': 'application/json' } });

class FakeWebSocket {
  static instances: FakeWebSocket[] = [];
  readyState = 1;
  sent: string[] = [];
  onopen: (() => void) | null = null;
  onmessage: ((ev: { data: string }) => void) | null = null;
  onerror: (() => void) | null = null;
  onclose: ((ev: { code: number; reason: string }) => void) | null = null;

  constructor(public readonly url: string) {
    FakeWebSocket.instances.push(this);
    queueMicrotask(() => this.onopen?.());
  }

  send(data: string) {
    this.sent.push(data);
  }

  close(code = 1000, reason = '') {
    this.readyState = 3;
    this.onclose?.({ code, reason });
  }

  emit(payload: unknown) {
    this.onmessage?.({ data: JSON.stringify(payload) });
  }
}

beforeEach(() => {
  localStorage.setItem('kymessages-call-address-told:u_alice', '1'); // FirstCallModal was read
  FakeWebSocket.instances = [];
  vi.stubGlobal('WebSocket', FakeWebSocket);
  // Calls need encoded-frame transforms (E6); jsdom has none.
  vi.stubGlobal('RTCRtpScriptTransform', class {});
});

afterEach(() => {
  resetFakeE2EE();
  cleanup();
  vi.unstubAllGlobals();
  vi.restoreAllMocks();
  window.history.replaceState(null, '', '/');
});

const roomDetail = { room: { id: 'rm_gen', kind: 'channel' }, member: { room_id: 'rm_gen', user_id: 'u_alice' }, members: [{ room_id: 'rm_gen', user_id: 'u_alice' }] };

describe('Native Chat page', () => {
  it('loads bootstrap rooms, renders messages, sends with Idempotency-Key, and streams live WS events', async () => {
    const sentRequests: { url: string; headers: Headers; body: string }[] = [];
    const onAuthRevoked = vi.fn();

    vi.stubGlobal(
      'fetch',
      vi.fn(async (input: RequestInfo | URL, init?: RequestInit) => {
        const url = String(input);
        const method = init?.method ?? 'GET';
        if (url === '/api/v1/bootstrap') {
          return json({
            user: { id: 'u_alice', username: 'alice', display_name: 'Alice', role: 'user' },
            tenant: { id: 'default', slug: 'default', display_name: 'Busnes HQ', plan: 'self_hosted' },
            rooms: [
              {
                id: 'rm_gen',
                tenant_id: 'default',
                kind: 'channel',
                name: 'general',
                topic: 'Daily updates',
                is_private: false,
                last_seq: 1,
                created_by: 'u_alice',
                created_at: 1_700_000_000_000,
                role: 'owner',
                last_read_seq: 0,
                unread_count: 1,
                notify_mode: 'all',
              },
            ],
          });
        }
        if (url === '/api/v1/users') {
          return json({
            users: [
              { id: 'u_alice', username: 'alice', display_name: 'Alice' },
              { id: 'u_bob', username: 'bob', display_name: 'Bob' },
            ],
          });
        }
        if (url.startsWith('/api/v1/rooms/rm_gen/messages') && method === 'GET') {
          return json({
            messages: [
              {
                id: 'msg_1',
                tenant_id: 'default',
                room_id: 'rm_gen',
                seq: 1,
                sender_id: 'u_bob',
                sender_name: 'Bob',
                encoding: 'plain_v1',
                body: 'Morning team!',
                created_at: 1_700_000_000_000,
                reactions: [],
              },
            ],
            has_more: false,
          });
        }
        if (url === '/api/v1/rooms/rm_gen/messages' && method === 'POST') {
          const headers = new Headers(init?.headers);
          const body = String(init?.body ?? '');
          sentRequests.push({ url, headers, body });
          const sent = JSON.parse(body) as { body: string; encoding: string };
          return json(
            {
              message: {
                id: 'msg_2',
                tenant_id: 'default',
                room_id: 'rm_gen',
                seq: 2,
                sender_id: 'u_alice',
                sender_name: 'Alice',
                encoding: sent.encoding,
                body: sent.body,
                created_at: 1_700_000_010_000,
                reactions: [],
              },
            },
            201,
          );
        }
        if (url === '/api/v1/rooms/rm_gen/read' && method === 'POST') {
          return json({ room_id: 'rm_gen', last_read_seq: 2 });
        }
        if (url === '/api/v1/rooms/rm_gen') return json(roomDetail);
        return json({ error: `unexpected ${method} ${url}` }, 404);
      }),
    );

    render(<Chat onAuthRevoked={onAuthRevoked} />);

    // Renders bootstrap room & history message.
    expect(await screen.findByText('Morning team!')).toBeTruthy();
    expect(screen.getByText('Busnes HQ')).toBeTruthy();
    expect(screen.getByText('Live')).toBeTruthy();

    // Send a message through the composer.
    const input = screen.getByLabelText('Message input');
    fireEvent.change(input, { target: { value: 'Hello from native UI!' } });
    fireEvent.submit(input.closest('form')!);

    expect(await screen.findByText('Hello from native UI!')).toBeTruthy();
    expect(sentRequests).toHaveLength(1);
    expect(sentRequests[0].headers.get('Idempotency-Key')).toBeTruthy();
    // The text leaves sealed; the legacy plaintext history says what it is.
    const posted = JSON.parse(sentRequests[0].body) as { body: string; encoding: string };
    expect(posted.encoding).toBe('e2ee_room_v1');
    expect(sentRequests[0].body).not.toContain('Hello from native UI!');
    expect(screen.getByText('Sent before encryption')).toBeTruthy();

    // Stream a live WebSocket message & typing & reaction event.
    const ws = FakeWebSocket.instances[0];
    expect(ws).toBeDefined();

    act(() => {
      ws.emit({ t: 'typing', room: 'rm_gen', d: { user_id: 'u_bob', active: true } });
    });
    expect(await screen.findByText('Bob is typing…')).toBeTruthy();

    act(() => {
      ws.emit({
        t: 'message.new',
        room: 'rm_gen',
        seq: 3,
        d: {
          id: 'msg_3',
          tenant_id: 'default',
          room_id: 'rm_gen',
          seq: 3,
          sender_id: 'u_bob',
          sender_name: 'Bob',
          encoding: 'e2ee_room_v1',
          body: fakeEnvelope({ room_id: 'rm_gen', type: 'text', body: 'Live over WebSocket!' }, 's_bob'),
          created_at: 1_700_000_020_000,
          reactions: [],
        },
      });
    });

    // Bob's room key has not arrived yet; the message opens when it does.
    expect(await screen.findByText("Waiting for this message's key")).toBeTruthy();
    act(() => deliverKey('s_bob'));
    expect(await screen.findByText('Live over WebSocket!')).toBeTruthy();
    expect(screen.queryByText("Waiting for this message's key")).toBeNull();
    // Typing indicator clears automatically when Bob's message arrives.
    expect(screen.queryByText('Bob is typing…')).toBeNull();

    // Reaction pushed via WebSocket updates pill immediately.
    act(() => {
      ws.emit({
        t: 'reaction.set',
        room: 'rm_gen',
        d: { message_id: 'msg_3', user_id: 'u_bob', emoji: '🎉', added: true },
      });
    });
    expect(await screen.findByLabelText('🎉 1')).toBeTruthy();

    // A message read before the device started says so, then shows its real outcome once it is up.
    setFakeUnavailable(true);
    act(() => {
      ws.emit({
        t: 'message.new',
        room: 'rm_gen',
        seq: 4,
        d: {
          id: 'msg_4', tenant_id: 'default', room_id: 'rm_gen', seq: 4, sender_id: 'u_bob', sender_name: 'Bob',
          encoding: 'e2ee_room_v1', body: fakeEnvelope({ room_id: 'rm_other', type: 'text', body: 'moved here' }, 's_bob'),
          created_at: 1_700_000_030_000, reactions: [],
        },
      });
    });
    expect(await screen.findByText(/Encryption is not available in this browser yet\./)).toBeTruthy();
    setFakeUnavailable(false);
    act(() => deliverKey('s_bob'));
    expect(await screen.findByText(/This message was encrypted for another room\./)).toBeTruthy();
    expect(screen.queryByText(/Encryption is not available in this browser yet\./)).toBeNull();

    // A deletion that lands while a retried open is still running stays deleted.
    act(() => {
      ws.emit({
        t: 'message.new',
        room: 'rm_gen',
        seq: 5,
        d: {
          id: 'msg_5', tenant_id: 'default', room_id: 'rm_gen', seq: 5, sender_id: 'u_bob', sender_name: 'Bob',
          encoding: 'e2ee_room_v1', body: fakeEnvelope({ room_id: 'rm_gen', type: 'text', body: 'removed by a moderator' }, 's_mod'),
          created_at: 1_700_000_040_000, reactions: [],
        },
      });
    });
    expect(await screen.findByText("Waiting for this message's key")).toBeTruthy();
    const release = holdFakeOpens();
    act(() => deliverKey('s_mod'));
    act(() => {
      ws.emit({ t: 'message.delete', room: 'rm_gen', seq: 6, d: { id: 'msg_5', deleted_at: 1_700_000_050_000 } });
    });
    expect(await screen.findByText('Message deleted')).toBeTruthy();
    await act(async () => {
      release();
      await new Promise((r) => setTimeout(r, 0));
    });
    expect(screen.queryByText('removed by a moderator')).toBeNull();
    expect(screen.getByText('Message deleted')).toBeTruthy();

    // A key that lands after a message was opened but before it is shown still opens it.
    const releaseRace = holdFakeOpens();
    act(() => {
      ws.emit({
        t: 'message.new',
        room: 'rm_gen',
        seq: 7,
        d: {
          id: 'msg_7', tenant_id: 'default', room_id: 'rm_gen', seq: 7, sender_id: 'u_bob', sender_name: 'Bob',
          encoding: 'e2ee_room_v1', body: fakeEnvelope({ room_id: 'rm_gen', type: 'text', body: 'raced its key' }, 's_race'),
          created_at: 1_700_000_060_000, reactions: [],
        },
      });
    });
    // The open has read the store (no key yet) and is still in flight: no row exists to retry.
    await waitFor(() => expect(heldOpenCount()).toBe(1));
    await act(async () => {
      storeKeySilently('s_race');
      releaseRace();
      await new Promise((r) => setTimeout(r, 0));
    });
    expect(await screen.findByText('raced its key')).toBeTruthy();

    // Likewise a message opened before the device was up, when the device starts before it shows.
    setFakeUnavailable(true);
    const releaseStart = holdFakeOpens();
    act(() => {
      ws.emit({
        t: 'message.new',
        room: 'rm_gen',
        seq: 8,
        d: {
          id: 'msg_8', tenant_id: 'default', room_id: 'rm_gen', seq: 8, sender_id: 'u_bob', sender_name: 'Bob',
          encoding: 'e2ee_room_v1', body: fakeEnvelope({ room_id: 'rm_gen', type: 'text', body: 'opened once the device was up' }, 's_race'),
          created_at: 1_700_000_070_000, reactions: [],
        },
      });
    });
    await waitFor(() => expect(heldOpenCount()).toBe(1));
    await act(async () => {
      setFakeUnavailable(false);
      storeKeySilently('s_race'); // the device came up, bumping the generation, with no row yet
      releaseStart();
      await new Promise((r) => setTimeout(r, 0));
    });
    expect(await screen.findByText('opened once the device was up')).toBeTruthy();

    // Instant auth revocation notifies parent shell.
    act(() => {
      ws.emit({ t: 'auth.revoked' });
    });
    await waitFor(() => expect(onAuthRevoked).toHaveBeenCalledTimes(1));
  });

  it.each([CALL_LOST, CALL_BLOCKED])('says that a call was lost and joins it again on request: %s', async (why) => {
    let ctrl: { opts: { onLost(video: boolean, why: string): void; onKeyFailure(restart: boolean, message: string): void } } | undefined;
    const start = vi.spyOn(HybridCallController.prototype, 'start').mockImplementation(async function (this: unknown) { ctrl = this as typeof ctrl; });
    const joins: unknown[] = [];
    const leaves: unknown[] = [];
    let left: (() => void) | undefined;
    vi.stubGlobal('fetch', vi.fn(async (input: RequestInfo | URL, init?: RequestInit) => {
      const url = String(input);
      if (url === '/api/v1/bootstrap') {
        return json({
          user: { id: 'u_alice', username: 'alice', display_name: 'Alice', role: 'user' },
          tenant: { id: 'default', slug: 'default', display_name: 'HQ', plan: 'self_hosted' },
          rooms: [{ id: 'rm_gen', tenant_id: 'default', kind: 'channel', name: 'general', topic: '', is_private: false, last_seq: 0,
            created_by: 'u_alice', created_at: Date.now(), role: 'owner', last_read_seq: 0, unread_count: 0, notify_mode: 'all' }],
        });
      }
      if (url.startsWith('/api/v1/rooms/rm_gen/messages')) return json({ messages: [], has_more: false });
      if (url === '/api/v1/rooms/rm_gen/calls/join') {
        joins.push(JSON.parse(String(init?.body)));
        return json({ call_id: 'c1', room_id: 'rm_gen', mode: 'p2p_mesh', epoch: 1, peers: [{ user_id: 'u_alice', display_name: 'Alice' }] });
      }
      if (url === '/api/v1/rooms/rm_gen/calls/leave') {
        leaves.push(JSON.parse(String(init?.body)));
        return new Promise<Response>((resolve) => { left = () => resolve(json({})); });
      }
      return json({ error: 'not found' }, 404);
    }));
    try {
      render(<Chat />);
      await screen.findByRole('heading', { name: 'Welcome to #general' });
      fireEvent.click(screen.getByRole('button', { name: 'Audio call' }));
      await waitFor(() => expect(start).toHaveBeenCalledTimes(1));
      act(() => ctrl!.opts.onLost(true, why));
      expect((await screen.findByText(why)).closest('[role="alert"]')).toBeTruthy();
      const again = screen.getByRole('button', { name: 'Join again' });
      expect(again).toHaveProperty('disabled', true); // the old seat is not given back yet
      left!();
      await waitFor(() => expect(again).toHaveProperty('disabled', false));
      fireEvent.click(again);
      await waitFor(() => expect(start).toHaveBeenCalledTimes(2));
      expect(joins.at(-1)).toMatchObject({ video: true });
      expect(screen.queryByText(why)).toBeNull();
      expect(leaves).toEqual([{ lost: true }]); // a full call keeps the place
      // Leaving to restart the keys keeps it as well; giving up on a broken key does not.
      act(() => ctrl!.opts.onKeyFailure(true, ''));
      left!();
      await waitFor(() => expect(start).toHaveBeenCalledTimes(3));
      act(() => ctrl!.opts.onKeyFailure(false, 'broken'));
      left!();
      expect(await screen.findByText('broken')).toBeTruthy();
      expect(leaves).toEqual([{ lost: true }, { lost: true }, { lost: false }]);
    } finally {
      start.mockRestore();
    }
  });

  it('says before the first call of an account in a browser that the others can see the address', async () => {
    localStorage.clear();
    let me = 'alice';
    const start = vi.spyOn(HybridCallController.prototype, 'start').mockResolvedValue(undefined);
    const joins: unknown[] = [];
    vi.stubGlobal('fetch', vi.fn(async (input: RequestInfo | URL, init?: RequestInit) => {
      const url = String(input);
      if (url === '/api/v1/bootstrap') {
        return json({
          user: { id: `u_${me}`, username: me, display_name: me, role: 'user' },
          tenant: { id: 'default', slug: 'default', display_name: 'HQ', plan: 'self_hosted' },
          rooms: [{ id: 'rm_gen', tenant_id: 'default', kind: 'channel', name: 'general', topic: '', is_private: false, last_seq: 0,
            created_by: 'u_alice', created_at: Date.now(), role: 'owner', last_read_seq: 0, unread_count: 0, notify_mode: 'all' }],
        });
      }
      if (url.startsWith('/api/v1/rooms/rm_gen/messages')) return json({ messages: [], has_more: false });
      if (url === '/api/v1/rooms/rm_gen/calls/join') {
        joins.push(JSON.parse(String(init?.body)));
        return json({ call_id: 'c1', room_id: 'rm_gen', mode: 'p2p_mesh', epoch: 1, peers: [{ user_id: 'u_alice', display_name: 'Alice' }] });
      }
      return json({ error: 'not found' }, 404);
    }));
    try {
      const page = render(<Chat />);
      await screen.findByRole('heading', { name: 'Welcome to #general' });
      const video = () => fireEvent.click(screen.getByRole('button', { name: 'Video call' }));
      video();
      const note = await screen.findByRole('dialog', { name: 'Before your first call' });
      expect(note.textContent).toContain(ADDRESS_NOTE.member);
      fireEvent.click(within(note).getByRole('button', { name: 'Cancel' }));
      await waitFor(() => expect(screen.queryByRole('dialog')).toBeNull());
      expect(joins).toEqual([]); // nothing was joined, and it is said again
      video();
      fireEvent.click(await screen.findByRole('button', { name: 'Join call' }));
      await waitFor(() => expect(start).toHaveBeenCalledTimes(1));
      expect(joins).toMatchObject([{ video: true, direct_rules: 1 }]);
      page.unmount();
      const again = render(<Chat />);
      await screen.findByRole('heading', { name: 'Welcome to #general' });
      video();
      await waitFor(() => expect(start).toHaveBeenCalledTimes(2)); // said once
      again.unmount();
      me = 'bob'; // someone else signs in to the same browser
      render(<Chat />);
      await screen.findByRole('heading', { name: 'Welcome to #general' });
      video();
      expect(await screen.findByRole('dialog', { name: 'Before your first call' })).toBeTruthy();
      expect(joins).toHaveLength(2);
    } finally {
      start.mockRestore();
    }
  });

  // The server closes the socket with 1013 "unavailable" when it cannot serve the session for now
  // (a stale organization directory) and takes the call's seats. The page reports it (App hides every
  // signed-in view), ends a running call saying why, and is not signed out.
  it('ends a running call and reports an unavailable socket without signing out', async () => {
    const start = vi.spyOn(HybridCallController.prototype, 'start').mockResolvedValue(undefined);
    const dispose = vi.spyOn(HybridCallController.prototype, 'dispose');
    const onAuthRevoked = vi.fn();
    const onUnavailableChange = vi.fn();
    vi.stubGlobal('fetch', vi.fn(async (input: RequestInfo | URL) => {
      const url = String(input);
      if (url === '/api/v1/bootstrap') {
        return json({
          user: { id: 'u_alice', username: 'alice', display_name: 'Alice', role: 'user' },
          tenant: { id: 'org_a', slug: 'org-a', display_name: 'Org A', plan: 'hosted' },
          rooms: [{ id: 'rm_gen', tenant_id: 'org_a', kind: 'channel', name: 'general', topic: '', is_private: false, last_seq: 0,
            created_by: 'u_alice', created_at: Date.now(), role: 'owner', last_read_seq: 0, unread_count: 0, notify_mode: 'all' }],
        });
      }
      if (url.startsWith('/api/v1/rooms/rm_gen/messages')) return json({ messages: [], has_more: false });
      if (url === '/api/v1/rooms/rm_gen/calls/join') {
        return json({ call_id: 'c1', room_id: 'rm_gen', mode: 'p2p_mesh', epoch: 1, peers: [{ user_id: 'u_alice', display_name: 'Alice' }] });
      }
      if (url === '/api/v1/rooms/rm_gen/calls/leave') return json({ code: 'tenancy_stale' }, 503);
      return json({ error: 'not found' }, 404);
    }));
    try {
      render(<Chat onAuthRevoked={onAuthRevoked} onUnavailableChange={onUnavailableChange} />);
      await screen.findByRole('heading', { name: 'Welcome to #general' });
      fireEvent.click(screen.getByRole('button', { name: 'Audio call' }));
      await waitFor(() => expect(start).toHaveBeenCalled());
      expect(onUnavailableChange).not.toHaveBeenCalledWith('unavailable');
      expect(onUnavailableChange).not.toHaveBeenCalledWith('org_not_active');

      act(() => FakeWebSocket.instances[0].close(1013, 'unavailable')); // the close alone carries it
      await waitFor(() => expect(onUnavailableChange).toHaveBeenLastCalledWith('unavailable'));
      expect(await screen.findByText('The call ended because the service is temporarily unavailable.')).toBeTruthy();
      expect(dispose).toHaveBeenCalled();
      expect(onAuthRevoked).not.toHaveBeenCalled(); // the reconnect: App.unavailable.test.tsx
    } finally {
      start.mockRestore();
      dispose.mockRestore();
    }
  });

  // Security: hiding the page must never leave media flowing that nobody here can see or stop.
  // On an unavailable socket (the event, or a 1013 "unavailable" close) a running peer-to-peer
  // call stops at once, before any answer from the server: every local track is stopped and
  // every peer connection closed. The session and device stay. A 1013 for overload is no
  // outage: the call goes on.
  it.each([
    ['stops at once', 'the unavailable event', (ws: FakeWebSocket) => { ws.emit({ t: 'unavailable' }); ws.close(1006); }],
    ['stops at once', 'a 1013 unavailable close', (ws: FakeWebSocket) => ws.close(1013, 'unavailable')],
    ['keeps', 'a 1013 overload close', (ws: FakeWebSocket) => ws.close(1013, 'call dispatch overloaded')],
  ])('%s a peer-to-peer call on %s', async (outcome, _, goUnavailable) => {
    const tracks: { kind: string; id: string; readyState: string; enabled: boolean; stop: () => void }[] = [];
    const track = (kind: string) => {
      const t = { kind, id: `${kind}-${tracks.length}`, readyState: 'live', enabled: true, stop: () => { t.readyState = 'ended'; } };
      tracks.push(t);
      return t;
    };
    const stream = (ts: unknown[]) => ({ id: 's', getTracks: () => ts, getAudioTracks: () => ts, getVideoTracks: () => [], addTrack: (t: unknown) => ts.push(t), removeTrack: () => undefined });
    class PeerConnection {
      static instances: PeerConnection[] = [];
      transceivers: unknown[] = [];
      connectionState = 'new';
      signalingState = 'stable';
      localDescription: unknown = null;
      remoteDescription = null;
      onicecandidate: unknown = null;
      ontrack: unknown = null;
      oniceconnectionstatechange: unknown = null;
      close = vi.fn(() => { this.connectionState = 'closed'; });
      constructor() { PeerConnection.instances.push(this); }
      addTrack(t: { kind: string }) {
        const sender = { track: t, replaceTrack: async () => undefined };
        this.transceivers.push({ direction: 'sendrecv', currentDirection: null, sender, receiver: { track: { kind: t.kind, readyState: 'live' } }, setCodecPreferences: () => undefined });
        return sender;
      }
      getTransceivers() { return this.transceivers; }
      getSenders() { return (this.transceivers as { sender: unknown }[]).map((x) => x.sender); }
      createOffer = async () => ({ type: 'offer', sdp: 'offer' });
      setLocalDescription = async (d: unknown) => { this.localDescription = d; };
      setRemoteDescription = async () => undefined;
      addIceCandidate = async () => undefined;
      addEventListener() {}
      removeEventListener() {}
      getStats = async () => new Map();
    }
    vi.stubGlobal('RTCPeerConnection', PeerConnection);
    vi.stubGlobal('RTCSessionDescription', class { constructor(d: object) { Object.assign(this, d); } });
    vi.stubGlobal('RTCRtpScriptTransform', class { constructor(_w: unknown, public options: unknown) {} });
    vi.stubGlobal('Worker', class { postMessage() {} terminate() {} onmessage = null; onerror = null; onmessageerror = null; });
    vi.stubGlobal('MediaStream', class { getTracks() { return []; } getAudioTracks() { return []; } getVideoTracks() { return []; } addTrack() {} removeTrack() {} getTrackById() { return null; } });
    Object.defineProperty(navigator, 'mediaDevices', { value: { getUserMedia: vi.fn(async () => stream([track('audio')])) }, configurable: true });
    const peer = { user_id: 'u_alice', display_name: 'Alice', is_guest: false, audio: true, video: false, screen_share: false, protect_ip: false, joined_at: 1 };
    const me = { ...peer, peer_id: 'a-alice' };
    const bob = { ...peer, peer_id: 'z-bob', user_id: 'u_bob', display_name: 'Bob' };
    const onAuthRevoked = vi.fn();
    vi.stubGlobal('fetch', vi.fn(async (input: RequestInfo | URL) => {
      const url = String(input);
      if (url === '/api/v1/bootstrap') {
        return json({
          user: { id: 'u_alice', username: 'alice', display_name: 'Alice', role: 'user' },
          tenant: { id: 'org_a', slug: 'org-a', display_name: 'Org A', plan: 'hosted' },
          rooms: [{ id: 'rm_gen', tenant_id: 'org_a', kind: 'channel', name: 'general', topic: '', is_private: false, last_seq: 0,
            created_by: 'u_alice', created_at: Date.now(), role: 'owner', last_read_seq: 0, unread_count: 0, notify_mode: 'all' }],
        });
      }
      if (url.startsWith('/api/v1/rooms/rm_gen/messages')) return json({ messages: [], has_more: false });
      if (url === '/api/v1/rooms/rm_gen/calls/join') {
        return json({ call_id: 'c1', room_id: 'rm_gen', peer_id: 'a-alice', mode: 'p2p_mesh', epoch: 1, sfu_sticky: false, ice_servers: [], peers: [me, bob] });
      }
      if (url === '/api/v1/rooms/rm_gen/calls/leave') return json({ code: 'tenancy_stale' }, 503);
      return json({ error: 'not found' }, 404);
    }));
    render(<Chat onAuthRevoked={onAuthRevoked} />);
    await screen.findByRole('heading', { name: 'Welcome to #general' });
    fireEvent.click(screen.getByRole('button', { name: 'Audio call' }));
    await waitFor(() => expect(PeerConnection.instances).toHaveLength(1));
    await waitFor(() => expect(PeerConnection.instances[0].transceivers.length).toBeGreaterThan(0));
    const pc = PeerConnection.instances[0];
    expect(tracks.every((t) => t.readyState === 'live')).toBe(true);
    expect(pc.close).not.toHaveBeenCalled();

    act(() => goUnavailable(FakeWebSocket.instances[0]));
    expect(tracks.length).toBeGreaterThan(0);
    if (outcome === 'keeps') {
      expect(tracks.every((t) => t.readyState === 'live')).toBe(true);
      expect(pc.close).not.toHaveBeenCalled();
      expect(screen.queryByText(/temporarily unavailable/)).toBeNull();
      return;
    }
    // Synchronously with the status: no server answer is awaited.
    expect(tracks.every((t) => t.readyState === 'ended')).toBe(true);
    expect(pc.close).toHaveBeenCalled();
    expect(await screen.findByText('The call ended because the service is temporarily unavailable.')).toBeTruthy();
    expect(onAuthRevoked).not.toHaveBeenCalled();
  });

  // A join still waiting for its answer when the socket turns unavailable stops there: no
  // controller starts, so no camera or microphone is taken behind the hidden page, and the seat
  // the answer granted is given back.
  it('stops a call join in progress when the socket turns unavailable', async () => {
    const start = vi.spyOn(HybridCallController.prototype, 'start').mockResolvedValue(undefined);
    let answerJoin: (r: Response) => void = () => undefined;
    let joinAsked = false;
    const leaves: string[] = [];
    vi.stubGlobal('fetch', vi.fn(async (input: RequestInfo | URL) => {
      const url = String(input);
      if (url === '/api/v1/bootstrap') {
        return json({
          user: { id: 'u_alice', username: 'alice', display_name: 'Alice', role: 'user' },
          tenant: { id: 'org_a', slug: 'org-a', display_name: 'Org A', plan: 'hosted' },
          rooms: [{ id: 'rm_gen', tenant_id: 'org_a', kind: 'channel', name: 'general', topic: '', is_private: false, last_seq: 0,
            created_by: 'u_alice', created_at: Date.now(), role: 'owner', last_read_seq: 0, unread_count: 0, notify_mode: 'all' }],
        });
      }
      if (url.startsWith('/api/v1/rooms/rm_gen/messages')) return json({ messages: [], has_more: false });
      if (url === '/api/v1/rooms/rm_gen/calls/join') {
        joinAsked = true;
        return new Promise<Response>((resolve) => { answerJoin = resolve; });
      }
      if (url === '/api/v1/rooms/rm_gen/calls/leave') {
        leaves.push(url);
        return json({ code: 'tenancy_stale' }, 503);
      }
      return json({ error: 'not found' }, 404);
    }));
    try {
      render(<Chat />);
      await screen.findByRole('heading', { name: 'Welcome to #general' });
      fireEvent.click(screen.getByRole('button', { name: 'Audio call' }));
      await waitFor(() => expect(joinAsked).toBe(true));

      act(() => FakeWebSocket.instances[0].close(1013, 'unavailable'));
      await act(async () => {
        answerJoin(json({ call_id: 'c1', room_id: 'rm_gen', mode: 'p2p_mesh', epoch: 1, peers: [{ user_id: 'u_alice', display_name: 'Alice' }] }));
      });
      expect(start).not.toHaveBeenCalled();
      expect(await screen.findByText('The call ended because the service is temporarily unavailable.')).toBeTruthy();
      expect(leaves).toEqual(['/api/v1/rooms/rm_gen/calls/leave']);
    } finally {
      start.mockRestore();
    }
  });

  it('offers one-click #general creation when workspace has no rooms yet', async () => {
    let created = false;
    vi.stubGlobal(
      'fetch',
      vi.fn(async (input: RequestInfo | URL, init?: RequestInit) => {
        const url = String(input);
        const method = init?.method ?? 'GET';
        if (url === '/api/v1/bootstrap') {
          return json({
            user: { id: 'u_admin', username: 'admin', display_name: 'Admin', role: 'admin' },
            tenant: { id: 'default', slug: 'default', display_name: 'KyMessages', plan: 'self_hosted' },
            rooms: [],
          });
        }
        if (url === '/api/v1/users') return json({ users: [] });
        if (url === '/api/v1/rooms' && method === 'POST') {
          created = true;
          return json(
            {
              room: {
                id: 'rm_new',
                tenant_id: 'default',
                kind: 'channel',
                name: 'general',
                topic: 'Team-wide announcements and everyday conversation',
                is_private: false,
                last_seq: 0,
                created_by: 'u_admin',
                created_at: Date.now(),
              },
            },
            201,
          );
        }
        if (url === '/api/v1/rooms' && method === 'GET') {
          return json({
            rooms: created
              ? [
                  {
                    id: 'rm_new',
                    tenant_id: 'default',
                    kind: 'channel',
                    name: 'general',
                    topic: 'Team-wide announcements and everyday conversation',
                    is_private: false,
                    last_seq: 0,
                    created_by: 'u_admin',
                    created_at: Date.now(),
                    role: 'owner',
                    last_read_seq: 0,
                    unread_count: 0,
                    notify_mode: 'all',
                  },
                ]
              : [],
          });
        }
        if (url.startsWith('/api/v1/rooms/rm_new/messages')) {
          return json({ messages: [], has_more: false });
        }
        return json({ error: 'not found' }, 404);
      }),
    );

    render(<Chat />);
    const btn = await screen.findByRole('button', { name: 'Create #general' });
    fireEvent.click(btn);
    expect(await screen.findByRole('heading', { name: 'Welcome to #general' })).toBeTruthy();
  });

  it('offers encryption setup and device verification with no room at all', async () => {
    vi.stubGlobal(
      'fetch',
      vi.fn(async (input: RequestInfo | URL) => {
        const url = String(input);
        if (url === '/api/v1/bootstrap') {
          return json({
            user: { id: 'u_admin', username: 'admin', display_name: 'Admin', role: 'admin' },
            tenant: { id: 'default', slug: 'default', display_name: 'KyMessages', plan: 'self_hosted' },
            rooms: [],
          });
        }
        if (url === '/api/v1/users') return json({ users: [] });
        if (url === '/api/v1/rooms') return json({ rooms: [] });
        return json({ error: 'not found' }, 404);
      }),
    );
    setFakeIdentity({ state: 'none', quarantined: false });
    const { unmount } = render(<Chat />);
    fireEvent.click(await screen.findByRole('button', { name: /^Yes, set up/ }));
    expect(await screen.findByText('Save your recovery key')).toBeTruthy();
    unmount();
    const now = (state: 'verified' | 'unchecked' | 'unlisted' | 'rollback' | 'fork') => setFakeIdentity({ state, fingerprint: 'f'.repeat(64), restoring: false, backupFull: false });
    now('verified');
    render(<Chat />);
    expect(await screen.findByRole('button', { name: 'Verify a device' })).toBeTruthy();
    // Only a device that is verified, and was checked, offers to vouch for others.
    for (const state of ['unchecked', 'unlisted', 'rollback', 'fork'] as const) {
      act(() => now(state));
      await waitFor(() => expect(screen.queryByRole('button', { name: 'Verify a device' })).toBeNull());
      act(() => now('verified'));
      expect(await screen.findByRole('button', { name: 'Verify a device' })).toBeTruthy();
    }
    cleanup();
    // Signing out one device is something only a KyIdentity account can do.
    const person = { id: 'u_admin', username: 'admin', display_name: 'Admin', role: 'admin', must_change_password: false };
    for (const provider of ['local', 'kyidentity']) {
      render(<Chat user={parseUser({ ...person, sso_provider: provider })} />);
      fireEvent.click(await screen.findByRole('button', { name: 'Verify a device' }));
      await screen.findByRole('dialog', { name: 'Verify a device' });
      expect(screen.queryAllByText(/^Lost a device\?/)).toHaveLength(provider === 'kyidentity' ? 1 : 0);
      cleanup();
    }
  });

  describe('a new person', () => {
    let reads = 0;
    const serve = (setUp?: boolean) => {
      reads = 0;
      vi.stubGlobal('fetch', vi.fn(async (input: RequestInfo | URL) => {
        const url = String(input);
        if (url === '/api/v1/bootstrap') {
          return json({
            user: { id: 'u_alice', username: 'alice', display_name: 'Alice', role: 'user' },
            tenant: { id: 'default', slug: 'default', display_name: 'KyMessages', plan: 'self_hosted' },
            rooms: [{
              id: 'rm_gen', tenant_id: 'default', kind: 'channel', name: 'general', topic: '', is_private: false, last_seq: 1,
              created_by: 'u_alice', created_at: 1_700_000_000_000, role: 'owner', last_read_seq: 0, unread_count: 0, notify_mode: 'all',
            }],
            ...(setUp === undefined ? {} : { encryption_set_up: setUp }),
          });
        }
        if (url === '/api/v1/users') return json({ users: [{ id: 'u_alice', username: 'alice', display_name: 'Alice' }] });
        if (url === '/api/v1/rooms/rm_gen') return json(roomDetail);
        if (url.startsWith('/api/v1/rooms/rm_gen/messages')) {
          return json({
            messages: [{
              id: 'msg_1', tenant_id: 'default', room_id: 'rm_gen', seq: 1, sender_id: 'u_bob', sender_name: 'Bob', encoding: 'plain_v1',
              body: 'Morning team!', created_at: 1_700_000_000_000, reactions: [],
            }],
            has_more: false,
          });
        }
        if (url === '/api/v1/rooms/rm_gen/read') {
          reads++;
          return json({ room_id: 'rm_gen', last_read_seq: 1 });
        }
        return json({ error: 'not found' }, 404);
      }));
    };
    const composer = () => screen.queryByRole('textbox', { name: 'Message input' });
    const yes = () => screen.findByRole('button', { name: /^Yes, set up/ });

    it('is asked before the page can be used, and is never answered for', async () => {
      serve(false);
      setFakeIdentity({ state: 'none', quarantined: false });
      const settings = vi.fn();
      const signOut = vi.fn();
      render(<Chat onOpenSettings={settings} onLogout={signOut} />);
      await yes();
      expect(screen.getAllByText(/Is this your first time using/)).toHaveLength(1);
      await screen.findByText('Morning team!'); // loaded, and out of sight
      expect(composer()).toBeNull();
      expect(screen.queryByRole('heading', { name: /general/ })).toBeNull();
      fireEvent.keyDown(window, { key: 'k', metaKey: true });
      expect(screen.queryByRole('dialog')).toBeNull();
      // What they have not seen is not read, also when the hidden list scrolls. The room is not named as
      // the one on screen either: the service worker would keep its notifications back.
      expect(window.location.hash).toBe('');
      fireEvent.scroll(document.querySelector('.chat-timeline')!);
      await act(() => new Promise((r) => setTimeout(r, 50)));
      window.dispatchEvent(new Event('pagehide')); // sends what waits to be sent
      expect(reads).toBe(0);
      fireEvent.click(screen.getByRole('button', { name: 'Settings' }));
      fireEvent.click(screen.getByRole('button', { name: 'Sign out' }));
      expect([settings.mock.calls.length, signOut.mock.calls.length]).toEqual([1, 1]);
      expect(composer()).toBeNull();

      act(() => setFakeIdentity({ state: 'verified', fingerprint: 'f'.repeat(64), restoring: false, backupFull: false }));
      expect(await screen.findByRole('textbox', { name: 'Message input' })).toBeTruthy();
      expect(screen.queryByText(/Is this your first time using/)).toBeNull();
      // The box is on the page before the address names the room: that follows in an effect.
      await waitFor(() => expect(window.location.hash).toBe('#room=rm_gen'));
      await waitFor(() => {
        window.dispatchEvent(new Event('pagehide'));
        expect(reads).toBe(1);
      });
    });

    it('who used Chat before gets the page with the explanation, and the question again on "Check again"', async () => {
      serve(false);
      setFakeIdentity({ state: 'none', quarantined: false });
      render(<Chat />);
      fireEvent.click(await screen.findByRole('button', { name: /^No, I've used it before/ }));
      expect(await screen.findByRole('textbox', { name: 'Message input' })).toBeTruthy();
      expect(screen.getByRole('alert').textContent).toMatch(/Nothing was changed/);
      // News of the identity by itself does not take the page away again.
      act(() => setFakeIdentity({ state: 'none', quarantined: false }));
      await act(() => new Promise((r) => setTimeout(r, 20)));
      expect(composer()).toBeTruthy();
      fireEvent.click(screen.getByRole('button', { name: 'Check again' }));
      await yes();
      expect(composer()).toBeNull();
    });

    it('waits for the question only when the server lists no identity, and is not stuck when it takes long', async () => {
      const never = vi.spyOn(fakeE2EE, 'identityStatus').mockReturnValue(new Promise(() => undefined));
      serve(true);
      const { unmount } = render(<Chat />);
      expect(await screen.findByRole('textbox', { name: 'Message input' })).toBeTruthy();
      unmount();
      serve(); // an older server does not say
      const older = render(<Chat />);
      expect(await screen.findByRole('textbox', { name: 'Message input' })).toBeTruthy();
      older.unmount();

      vi.useFakeTimers({ shouldAdvanceTime: true });
      try {
        serve(false);
        const settings = vi.fn();
        const signOut = vi.fn();
        render(<Chat onOpenSettings={settings} onLogout={signOut} />);
        await screen.findByText('Morning team!');
        expect(screen.getByText(/^Connecting to/)).toBeTruthy();
        expect(composer()).toBeNull();
        act(() => void vi.advanceTimersByTime(10_000));
        expect(screen.getByText(/taking longer than usual/)).toBeTruthy();
        expect(screen.queryByText(/^Connecting to/)).toBeNull();
        expect(composer()).toBeNull(); // nobody can write to them yet
        expect(screen.getByRole('button', { name: 'Retry' })).toBeTruthy();
        fireEvent.click(screen.getByRole('button', { name: 'Settings' }));
        fireEvent.click(screen.getByRole('button', { name: 'Sign out' }));
        expect([settings.mock.calls.length, signOut.mock.calls.length]).toEqual([1, 1]);
        // It goes on by itself.
        never.mockRestore();
        act(() => setFakeIdentity({ state: 'none', quarantined: false }));
        await yes();
        expect(screen.queryByText(/taking longer than usual/)).toBeNull();
        expect(composer()).toBeNull();
      } finally {
        vi.useRealTimers();
        never.mockRestore();
      }
    });

    it('sees at once that encryption could not start, and is asked once it does', async () => {
      serve(false);
      setFakeIdentity({ state: 'none', quarantined: false });
      setFakeStarted(false);
      render(<Chat onOpenSettings={() => undefined} onLogout={() => undefined} />);
      await screen.findByText('Morning team!');
      expect((await screen.findByRole('alert')).textContent).toMatch(/Encryption could not start in this browser/);
      for (const name of ['Retry', 'Settings', 'Sign out']) expect(screen.getByRole('button', { name })).toBeTruthy();
      expect(composer()).toBeNull();
      act(() => setFakeStarted(true));
      await yes();
      expect(composer()).toBeNull();
    });

    it('sees that the check failed, and is asked after Retry; a check that fails later covers nothing', async () => {
      const status = vi.spyOn(fakeE2EE, 'identityStatus').mockRejectedValue(new Error('No connection'));
      try {
        serve(false);
        render(<Chat />);
        await screen.findByText('Morning team!');
        expect((await screen.findByRole('alert')).textContent).toMatch(/No connection/);
        expect(composer()).toBeNull();
        status.mockResolvedValue({ state: 'none', quarantined: false });
        fireEvent.click(screen.getByRole('button', { name: 'Retry' }));
        await yes();
        // Not answered yet: a failed check does not open the page either.
        status.mockRejectedValue(new Error('No connection'));
        act(() => setFakeIdentity({ state: 'none', quarantined: false }));
        await screen.findByText(/No connection/);
        expect(composer()).toBeNull();
        const verified = { state: 'verified', fingerprint: 'f'.repeat(64), restoring: false, backupFull: false } as const;
        status.mockResolvedValue(verified);
        act(() => setFakeIdentity(verified));
        expect(await screen.findByRole('textbox', { name: 'Message input' })).toBeTruthy();
        status.mockRejectedValue(new Error('No connection'));
        act(() => setFakeIdentity(verified));
        await screen.findByText(/No connection/);
        expect(composer()).toBeTruthy();
      } finally {
        status.mockRestore();
      }
    });

    it('sees how to unlock a locked key before the page, and no question without encryption', async () => {
      const key = vi.spyOn(keyring, 'keyringStatus').mockReturnValue({ kind: 'locked', code: 'no_key' });
      try {
        serve(false);
        setFakeIdentity({ state: 'none', quarantined: false });
        const locked = render(<Chat />);
        await screen.findByText('Morning team!');
        expect(await screen.findByRole('button', { name: /^Unlock with/ })).toBeTruthy();
        expect(composer()).toBeNull();
        locked.unmount();
        key.mockReturnValue({ kind: 'skipped' });
        render(<Chat />);
        expect(await screen.findByRole('textbox', { name: 'Message input' })).toBeTruthy();
      } finally {
        key.mockRestore();
      }
    });

    it('with keys this browser holds is not asked, and keeps the page', async () => {
      serve(false);
      setFakeIdentity({ state: 'none', quarantined: true });
      render(<Chat />);
      expect(await screen.findByText(/server no longer lists the encryption keys/)).toBeTruthy();
      expect(await screen.findByRole('textbox', { name: 'Message input' })).toBeTruthy();
    });
  });

  it('makes a mounted page usable once a failed encryption start-up recovers, clearing only its error', async () => {
    vi.stubGlobal(
      'fetch',
      vi.fn(async (input: RequestInfo | URL) => {
        const url = String(input);
        if (url === '/api/v1/bootstrap') {
          return json({
            user: { id: 'u_admin', username: 'admin', display_name: 'Admin', role: 'admin' },
            tenant: { id: 'default', slug: 'default', display_name: 'KyMessages', plan: 'self_hosted' },
            rooms: [],
          });
        }
        if (url === '/api/v1/users') return json({ users: [] });
        if (url === '/api/v1/rooms') return json({ rooms: [] });
        return json({ error: 'not found' }, 404);
      }),
    );
    setFakeIdentity({ state: 'none', quarantined: false });
    setFakeStarted(false);
    render(<Chat />);
    expect(await screen.findByText(/Encryption could not start in this browser/)).toBeTruthy();
    expect(screen.queryByRole('button', { name: /^Yes, set up/ })).toBeNull();
    // The retry brings the device up without a reload.
    act(() => setFakeStarted(true));
    expect(await screen.findByRole('button', { name: /^Yes, set up/ })).toBeTruthy();
    await waitFor(() => expect(screen.queryByText(/Encryption could not start in this browser/)).toBeNull());
  });

  it.each<[string, unknown, boolean]>([
    ['something ended it', { authenticated: false, reason: 'ended' }, false], ['it ran out', { authenticated: false, reason: 'expired' }, true],
  ])('signs out when the session was over before its device started: %s', async (_, me, keep) => {
    const onAuthRevoked = vi.fn();
    vi.stubGlobal('fetch', vi.fn(async (input: RequestInfo | URL) => (String(input) === '/api/v1/bootstrap'
      ? json({
        user: { id: 'u_admin', username: 'admin', display_name: 'Admin', role: 'admin' },
        tenant: { id: 'default', slug: 'default', display_name: 'KyMessages', plan: 'self_hosted' },
        rooms: [],
      })
      : String(input) === '/api/auth/me' ? json(me) : json({ error: 'not found' }, 404))));
    setFakeSignedOut();
    try {
      render(<Chat onAuthRevoked={onAuthRevoked} />);
      await waitFor(() => expect(onAuthRevoked.mock.calls).toEqual([[keep, null]]));
      expect(screen.queryByText(/Encryption could not start in this browser/)).toBeNull();
    } finally {
      setFakeStarted(true);
    }
  });

  // The answer that its session is over came late: somebody has signed in in another tab since.
  it('does not sign out when the device found no session and nobody says that it is over', async () => {
    const onAuthRevoked = vi.fn();
    vi.stubGlobal('fetch', vi.fn((input: RequestInfo | URL) => Promise.resolve(String(input) === '/api/v1/bootstrap'
      ? json({ user: { id: 'u_alice', username: 'alice', display_name: 'Alice', role: 'user' }, tenant: { id: 'default', slug: 'default', display_name: 'KyMessages', plan: 'self_hosted' }, rooms: [] })
      : String(input) === '/api/auth/me' ? json({ authenticated: true }) : json({ error: 'not found' }, 404))));
    setFakeSignedOut();
    try {
      render(<Chat onAuthRevoked={onAuthRevoked} />);
      expect(await screen.findByText(/Encryption could not start in this browser/)).toBeTruthy();
      expect(onAuthRevoked).not.toHaveBeenCalled();
    } finally {
      setFakeStarted(true);
    }
  });

  it('says why an encrypted send from an unverified device failed, and sends on retry once verified', async () => {
    const posts: string[] = [];
    vi.stubGlobal(
      'fetch',
      vi.fn(async (input: RequestInfo | URL, init?: RequestInit) => {
        const url = String(input);
        const method = init?.method ?? 'GET';
        if (url === '/api/v1/bootstrap') {
          return json({
            user: { id: 'u_alice', username: 'alice', display_name: 'Alice', role: 'user' },
            tenant: { id: 'default', slug: 'default', display_name: 'Busnes HQ', plan: 'self_hosted' },
            rooms: [{ id: 'rm_gen', tenant_id: 'default', kind: 'channel', name: 'general', topic: '', is_private: false, last_seq: 0, created_by: 'u_alice', created_at: 1_700_000_000_000, role: 'owner', last_read_seq: 0, unread_count: 0, notify_mode: 'all' }],
          });
        }
        if (url === '/api/v1/users') return json({ users: [{ id: 'u_alice', username: 'alice', display_name: 'Alice' }] });
        if (url.startsWith('/api/v1/rooms/rm_gen/messages') && method === 'GET') return json({ messages: [], has_more: false });
        if (url === '/api/v1/rooms/rm_gen/messages' && method === 'POST') {
          const sent = JSON.parse(String(init?.body)) as { body: string; encoding: string };
          posts.push(sent.encoding);
          return json({ message: { id: 'msg_1', tenant_id: 'default', room_id: 'rm_gen', seq: 1, sender_id: 'u_alice', sender_name: 'Alice', encoding: sent.encoding, body: sent.body, created_at: 1_700_000_010_000, reactions: [] } }, 201);
        }
        if (url === '/api/v1/rooms/rm_gen/read' && method === 'POST') return json({ room_id: 'rm_gen', last_read_seq: 1 });
        if (url === '/api/v1/rooms/rm_gen') return json(roomDetail);
        return json({ error: `unexpected ${method} ${url}` }, 404);
      }),
    );
    setFakeIdentity({ state: 'unverified', fingerprint: 'ab'.repeat(32), quarantined: false });
    const page = render(<Chat />);
    const input = await screen.findByLabelText('Message input');
    fireEvent.change(input, { target: { value: 'not to no one' } });
    fireEvent.submit(input.closest('form')!);
    expect((await screen.findByText(/Failed to send:/)).textContent).toMatch(/verify this device/i);
    expect(posts).toEqual([]);
    // The gate offers the way out; once verified, Retry sends it.
    expect(screen.getByRole('button', { name: 'Verify this device' })).toBeTruthy();
    act(() => setFakeIdentity({ state: 'verified', fingerprint: 'ab'.repeat(32), restoring: false, backupFull: false }));
    // Nothing goes out while a sign-out is under way: it could be deleted unsent. The draft stays.
    page.rerender(<Chat signingOut />);
    fireEvent.click(screen.getByRole('button', { name: 'Retry' }));
    fireEvent.change(input, { target: { value: 'too late' } });
    fireEvent.submit(input.closest('form')!);
    await act(() => new Promise((r) => setTimeout(r, 50)));
    expect(posts).toEqual([]);
    expect((input as HTMLTextAreaElement).value).toBe('too late');
    fireEvent.change(input, { target: { value: '' } });
    page.rerender(<Chat />); // the person stayed
    await holdSends(); // another tab signs out
    fireEvent.click(screen.getByRole('button', { name: 'Retry' }));
    fireEvent.change(input, { target: { value: 'too late' } });
    fireEvent.submit(input.closest('form')!);
    await act(() => new Promise((r) => setTimeout(r, 50)));
    expect(posts).toEqual([]);
    expect((input as HTMLTextAreaElement).value).toBe('too late');
    fireEvent.change(input, { target: { value: '' } });
    releaseSends();
    fireEvent.click(screen.getByRole('button', { name: 'Retry' }));
    await waitFor(() => expect(posts).toEqual(['e2ee_room_v1']));
    await waitFor(() => expect(screen.queryByText(/Failed to send:/)).toBeNull());
  });

  it('opens the direct message a suite #dm= link names', async () => {
    const dmBodies: string[] = [];
    const dmRoom = {
      id: 'rm_dm',
      tenant_id: 'default',
      kind: 'dm',
      name: 'Bob',
      topic: '',
      is_private: true,
      last_seq: 0,
      created_by: 'u_alice',
      created_at: Date.now(),
    };
    window.history.replaceState(null, '', '/#dm=u_bob');
    vi.stubGlobal(
      'fetch',
      vi.fn(async (input: RequestInfo | URL, init?: RequestInit) => {
        const url = String(input);
        const method = init?.method ?? 'GET';
        if (url === '/api/v1/bootstrap') {
          return json({
            user: { id: 'u_alice', username: 'alice', display_name: 'Alice', role: 'user' },
            tenant: { id: 'default', slug: 'default', display_name: 'KyMessages', plan: 'self_hosted' },
            rooms: [],
          });
        }
        if (url === '/api/v1/users') return json({ users: [] });
        if (url === '/api/v1/rooms' && method === 'POST') {
          dmBodies.push(String(init?.body ?? ''));
          return json({ room: dmRoom, created: true }, 201);
        }
        if (url === '/api/v1/rooms' && method === 'GET') {
          return json({
            rooms: dmBodies.length ? [{ ...dmRoom, role: 'owner', last_read_seq: 0, unread_count: 0, notify_mode: 'all' }] : [],
          });
        }
        if (url.startsWith('/api/v1/rooms/rm_dm')) return json({ messages: [], has_more: false });
        return json({ error: 'not found' }, 404);
      }),
    );

    render(<Chat />);
    await waitFor(() => expect(dmBodies).toEqual([JSON.stringify({ kind: 'dm', dm_user_id: 'u_bob' })]));
    await waitFor(() => expect(window.location.hash).toBe('#room=rm_dm'));
  });

  it('aborts and deletes a staged attachment removed while its upload is still in flight', async () => {
    let resolveUpload!: (res: Response) => void;
    let uploadSignal: AbortSignal | undefined;
    const deletedUrls: string[] = [];

    vi.stubGlobal(
      'fetch',
      vi.fn((input: RequestInfo | URL, init?: RequestInit) => {
        const url = String(input);
        const method = init?.method ?? 'GET';
        if (url === '/api/v1/bootstrap') {
          return Promise.resolve(
            json({
              user: { id: 'u_alice', username: 'alice', display_name: 'Alice', role: 'user' },
              tenant: { id: 'default', slug: 'default', display_name: 'Busnes HQ', plan: 'self_hosted' },
              rooms: [
                {
                  id: 'rm_gen',
                  tenant_id: 'default',
                  kind: 'channel',
                  name: 'general',
                  topic: '',
                  is_private: false,
                  last_seq: 0,
                  created_by: 'u_alice',
                  created_at: Date.now(),
                  role: 'owner',
                  last_read_seq: 0,
                  unread_count: 0,
                  notify_mode: 'all',
                },
              ],
              attachments: { max_upload_bytes: 10 * 1024 * 1024, max_per_message: 10 },
            }),
          );
        }
        if (url.startsWith('/api/v1/rooms/rm_gen/messages')) {
          return Promise.resolve(json({ messages: [], has_more: false }));
        }
        if (url === '/api/v1/rooms/rm_gen/attachments?encrypted=1' && method === 'POST') {
          uploadSignal = init?.signal ?? undefined;
          return new Promise<Response>((resolve) => {
            resolveUpload = resolve;
          });
        }
        if (url.startsWith('/api/v1/attachments/') && method === 'DELETE') {
          deletedUrls.push(url);
          return Promise.resolve(new Response(null, { status: 204 }));
        }
        return Promise.resolve(json({ error: 'not found' }, 404));
      }),
    );

    const { container } = render(<Chat />);
    await screen.findByRole('heading', { name: 'Welcome to #general' });

    const fileInput = container.querySelector('input[type="file"]') as HTMLInputElement;
    expect(fileInput).toBeTruthy();
    const file = new File(['hello world'], 'report.txt', { type: 'text/plain' });
    fireEvent.change(fileInput, { target: { files: [file] } });

    const removeBtn = await screen.findByRole('button', { name: 'Remove report.txt' });
    // The ciphertext upload starts once encryption finishes.
    await waitFor(() => expect(uploadSignal?.aborted).toBe(false));

    // User removes chip while upload is still in flight.
    fireEvent.click(removeBtn);
    expect(uploadSignal?.aborted).toBe(true);

    // Even if the server had already finished and resolves with 201, the client must DELETE it.
    await act(async () => {
      resolveUpload(
        json(
          {
            attachment: {
              id: 'att_late_orphan',
              tenant_id: 'default',
              room_id: 'rm_gen',
              uploader_id: 'u_alice',
              filename: 'report.txt',
              mime_type: 'text/plain',
              size_bytes: 11,
              sha256_hex: 'a'.repeat(64),
              created_at: Date.now(),
            },
          },
          201,
        ),
      );
    });

    await waitFor(() => {
      expect(deletedUrls).toEqual(['/api/v1/attachments/att_late_orphan']);
    });
  });

  it('restores staged uploads after a reload so they can be removed', async () => {
    const deletedUrls: string[] = [];
    vi.stubGlobal(
      'fetch',
      vi.fn((input: RequestInfo | URL, init?: RequestInit) => {
        const url = String(input);
        const method = init?.method ?? 'GET';
        if (url === '/api/v1/bootstrap') {
          return Promise.resolve(
            json({
              user: { id: 'u_alice', username: 'alice', display_name: 'Alice', role: 'user' },
              tenant: { id: 'default', slug: 'default', display_name: 'Busnes HQ', plan: 'self_hosted' },
              rooms: [
                {
                  id: 'rm_gen',
                  tenant_id: 'default',
                  kind: 'channel',
                  name: 'general',
                  topic: '',
                  is_private: false,
                  last_seq: 0,
                  created_by: 'u_alice',
                  created_at: Date.now(),
                  role: 'owner',
                  last_read_seq: 0,
                  unread_count: 0,
                  notify_mode: 'all',
                },
              ],
              attachments: { max_upload_bytes: 10 * 1024 * 1024, max_per_message: 10 },
            }),
          );
        }
        if (url.startsWith('/api/v1/rooms/rm_gen/messages')) {
          return Promise.resolve(json({ messages: [], has_more: false }));
        }
        if (url === '/api/v1/rooms/rm_gen/attachments' && method === 'GET') {
          return Promise.resolve(
            json({
              attachments: [
                {
                  id: 'att_left_staged',
                  tenant_id: 'default',
                  room_id: 'rm_gen',
                  uploader_id: 'u_alice',
                  filename: 'notes.txt',
                  mime_type: 'text/plain',
                  size_bytes: 5,
                  sha256_hex: 'b'.repeat(64),
                  created_at: Date.now(),
                },
              ],
            }),
          );
        }
        if (url.startsWith('/api/v1/attachments/') && method === 'DELETE') {
          deletedUrls.push(url);
          return Promise.resolve(new Response(null, { status: 204 }));
        }
        return Promise.resolve(json({ error: 'not found' }, 404));
      }),
    );

    render(<Chat />);
    fireEvent.click(await screen.findByRole('button', { name: 'Remove notes.txt' }));
    await waitFor(() => {
      expect(deletedUrls).toEqual(['/api/v1/attachments/att_left_staged']);
    });
  });

  it('encrypts files before upload, sends their keys only sealed, and decrypts them on download', async () => {
    const uploads: { url: string; name: string; type: string; bytes: Uint8Array }[] = [];
    const posted: Record<string, unknown>[] = [];
    const patched: Record<string, unknown>[] = [];
    let lateVersion: { body?: string; original_body?: string; edited_at: number } = { edited_at: 0 };
    const saved: Blob[] = [];
    vi.spyOn(URL, 'createObjectURL').mockImplementation((b) => {
      saved.push(b as Blob);
      return `blob:test/${saved.length}`;
    });
    // jsdom cannot navigate to a download.
    vi.spyOn(HTMLAnchorElement.prototype, 'click').mockImplementation(() => undefined);
    let failUploads = false;
    let loseAnswer = false;
    vi.stubGlobal(
      'fetch',
      vi.fn(async (input: RequestInfo | URL, init?: RequestInit) => {
        const url = String(input);
        const method = init?.method ?? 'GET';
        if (url === '/api/v1/bootstrap') {
          return json({
            user: { id: 'u_alice', username: 'alice', display_name: 'Alice', role: 'user' },
            tenant: { id: 'default', slug: 'default', display_name: 'Busnes HQ', plan: 'self_hosted' },
            rooms: [{ id: 'rm_gen', tenant_id: 'default', kind: 'channel', name: 'general', topic: '', is_private: false, last_seq: 0, created_by: 'u_alice', created_at: Date.now(), role: 'owner', last_read_seq: 0, unread_count: 0, notify_mode: 'all' }],
            attachments: { max_upload_bytes: 10 * 1024 * 1024, max_per_message: 10 },
          });
        }
        if (url.startsWith('/api/v1/rooms/rm_gen/attachments') && method === 'POST') {
          const file = (init?.body as FormData).get('file') as File;
          uploads.push({ url, name: file.name, type: file.type, bytes: new Uint8Array(await file.arrayBuffer()) });
          if (failUploads) return json({ error: 'storage full' }, 500);
          return json({ attachment: { id: `att_enc${uploads.length}`, room_id: 'rm_gen', uploader_id: 'u_alice', filename: 'encrypted.bin', mime_type: 'application/octet-stream', size_bytes: file.size, sha256_hex: '', created_at: 1 } }, 201);
        }
        if (url === '/api/v1/rooms/rm_gen/messages' && method === 'POST') {
          const req = JSON.parse(String(init?.body)) as Record<string, unknown>;
          posted.push(req);
          return json({ message: { id: 'm_file', room_id: 'rm_gen', seq: 1, sender_id: 'u_alice', sender_name: 'Alice', encoding: 'e2ee_room_v1', body: req.body, created_at: Date.now(), reactions: [], attachments: [{ id: 'att_enc1', room_id: 'rm_gen', uploader_id: 'u_alice', filename: 'encrypted.bin', mime_type: 'application/octet-stream', size_bytes: uploads[0].bytes.length, sha256_hex: '', created_at: 1 }] } }, 201);
        }
        if (url === '/api/v1/rooms/rm_gen/messages/m_late' && method === 'PATCH') {
          const req = JSON.parse(String(init?.body)) as Record<string, unknown>;
          patched.push(req);
          if (req.expected_edited_at !== lateVersion.edited_at) return json({ error: 'The message was edited meanwhile; reload it' }, 409);
          // As the server does: the edit replaces the body and the first envelope is kept.
          lateVersion = { body: req.body as string, original_body: lateMessage().body, edited_at: lateVersion.edited_at + 10 };
          if (loseAnswer) {
            loseAnswer = false;
            throw new TypeError('network');
          }
          return json({ message: { ...lateMessage(), ...lateVersion } });
        }
        if (url === '/api/v1/rooms/rm_gen/messages/m_late') return json({ message: { ...lateMessage(), ...lateVersion } });
        if (url.startsWith('/api/v1/rooms/rm_gen/messages')) return json({ messages: [], has_more: false });
        if (url === '/api/v1/attachments/att_enc1' && method === 'GET') return new Response(uploads[0].bytes);
        if (url === '/api/v1/rooms/rm_gen') return json(roomDetail);
        return json({ error: 'not found' }, 404);
      }),
    );

    const { container } = render(<Chat />);
    await screen.findByRole('heading', { name: 'Welcome to #general' });
    const fileInput = container.querySelector('input[type="file"]') as HTMLInputElement;
    fireEvent.change(fileInput, { target: { files: [new File(['hello world'], 'report.txt', { type: 'text/plain' })] } });
    await screen.findByText('11 B');

    // The server receives opaque ciphertext under a generic name, never the file's name or type.
    expect(uploads).toHaveLength(1);
    expect(uploads[0]).toMatchObject({ url: '/api/v1/rooms/rm_gen/attachments?encrypted=1', name: 'encrypted.bin', type: 'application/octet-stream' });
    expect(uploads[0].bytes.length).toBe(11 + 16);
    expect(new TextDecoder().decode(uploads[0].bytes)).not.toContain('hello');

    fireEvent.click(screen.getByRole('button', { name: 'Send message' }));
    await screen.findByRole('button', { name: 'Download report.txt' });
    expect(posted).toHaveLength(1);
    expect(posted[0].attachment_ids).toEqual(['att_enc1']);
    // The key, name and type travel only inside the sealed envelope.
    const outside = JSON.stringify({ ...posted[0], body: undefined });
    expect(outside).not.toContain('report.txt');
    expect(outside).not.toContain('"key"');
    const env = JSON.parse(String(posted[0].body)) as { ciphertext: string };
    const inner = JSON.parse(atob(env.ciphertext)) as { type: string; ref: string; files: { name: string; mime_type: string; key: string }[] };
    expect(inner.type).toBe('attachment');
    // The message seals its idempotency key as the ID its edits name.
    expect(inner.ref).toBe(posted[0].idempotency_key);
    expect(inner.files[0]).toMatchObject({ name: 'report.txt', mime_type: 'text/plain' });
    expect(inner.files[0].key).toMatch(/^[A-Za-z0-9+/]{43}$/);
    expect(screen.queryByText('File not encrypted')).toBeNull();

    fireEvent.click(screen.getByRole('button', { name: 'Download report.txt' }));
    await waitFor(() => expect(saved).toHaveLength(1));
    // Saved untyped, so the decrypted copy can never render as this origin.
    expect(saved[0].type).toBe('application/octet-stream');
    expect(new TextDecoder().decode(await saved[0].arrayBuffer())).toBe('hello world');

    // A message whose key arrives late still opens with its files. An edit afterwards seals only
    // its text (never the file keys) and the files still open, from the kept first envelope.
    const lateInner = { room_id: 'rm_gen', type: 'attachment' as const, body: 'late note', ref: 'late-ref-0001', files: inner.files };
    const lateMessage = () => ({
      id: 'm_late', room_id: 'rm_gen', seq: 2, sender_id: 'u_alice', sender_name: 'Alice', encoding: 'e2ee_room_v1',
      body: fakeEnvelope(lateInner, 's_late'), created_at: Date.now(), reactions: [],
      attachments: [{ id: 'att_enc1', room_id: 'rm_gen', uploader_id: 'u_alice', filename: 'encrypted.bin', mime_type: 'application/octet-stream', size_bytes: 27, sha256_hex: '', created_at: 1 }],
    });
    act(() => FakeWebSocket.instances[0].emit({ t: 'message.new', room: 'rm_gen', seq: 2, d: lateMessage() }));
    expect(await screen.findByText("Waiting for this message's key")).toBeTruthy();
    act(() => deliverKey('s_late'));
    expect(await screen.findByText('late note')).toBeTruthy();
    expect(screen.getAllByRole('button', { name: 'Download report.txt' })).toHaveLength(2);
    expect(screen.queryByText('File not encrypted')).toBeNull();
    lateVersion = { ...lateVersion, body: lateMessage().body };
    const lateRow = screen.getByText('late note').closest('article') as HTMLElement;
    fireEvent.click(within(lateRow).getByRole('button', { name: 'Edit message' }));
    const editBox = within(lateRow).getByRole('textbox', { name: 'Edit message' });
    fireEvent.change(editBox, { target: { value: 'late note, edited' } });
    fireEvent.keyDown(editBox, { key: 'Enter' });
    await waitFor(() => expect(patched).toHaveLength(1));
    const editInner = JSON.parse(atob((JSON.parse(String(patched[0].body)) as { ciphertext: string }).ciphertext)) as { type: string; files?: unknown[]; original: unknown };
    expect(editInner.type).toBe('edit');
    expect(editInner.files).toBeUndefined();
    expect(editInner.original).toEqual({ kind: 'e5', ref: 'late-ref-0001', files: 1 });
    expect(String(patched[0].body)).not.toContain(inner.files[0].key);
    expect(await screen.findByText('late note, edited')).toBeTruthy();
    expect(screen.getAllByRole('button', { name: 'Download report.txt' })).toHaveLength(2);
    expect(patched[0].expected_edited_at).toBe(0);
    expect(editInner).toMatchObject({ revision: 1 });

    // Edited on another device while the editor is open, and that notice arrived: nothing is
    // replaced until the person has seen what the message says now and saves again.
    const row = screen.getByText('late note, edited').closest('article') as HTMLElement;
    fireEvent.click(within(row).getByRole('button', { name: 'Edit message' }));
    fireEvent.change(within(row).getByRole('textbox', { name: 'Edit message' }), { target: { value: 'from here' } });
    lateVersion = { ...lateVersion, edited_at: 50, body: fakeEnvelope({ room_id: 'rm_gen', type: 'edit', body: 'from my phone', message_id: 'm_late', revision: 2, original: editInner.original }, 's_late') };
    act(() => FakeWebSocket.instances[0].emit({ t: 'message.edit', room: 'rm_gen', seq: 2, d: { ...lateMessage(), ...lateVersion } }));
    await act(async () => undefined);
    fireEvent.click(within(row).getByRole('button', { name: 'Save' }));
    expect(await within(row).findByText(/changed on another device\. It now says: “from my phone”\. Save again/)).toBeTruthy();
    expect(patched[1].expected_edited_at).toBe(10);
    fireEvent.click(within(row).getByRole('button', { name: 'Save' }));
    expect(await screen.findByText('from here')).toBeTruthy();
    expect(patched[2].expected_edited_at).toBe(50);
    expect(JSON.parse(atob((JSON.parse(String(patched[2].body)) as { ciphertext: string }).ciphertext))).toMatchObject({ body: 'from here', revision: 3 });

    // Saved, but the answer was lost: saving again finds its own text there and is done.
    const mine = screen.getByText('from here').closest('article') as HTMLElement;
    fireEvent.click(within(mine).getByRole('button', { name: 'Edit message' }));
    fireEvent.change(within(mine).getByRole('textbox', { name: 'Edit message' }), { target: { value: 'saved once' } });
    loseAnswer = true;
    fireEvent.click(within(mine).getByRole('button', { name: 'Save' }));
    await waitFor(() => expect(patched).toHaveLength(4));
    expect(await within(mine).findByRole('alert')).toBeTruthy();
    fireEvent.click(within(mine).getByRole('button', { name: 'Save' }));
    await waitFor(() => expect(within(mine).queryByRole('textbox', { name: 'Edit message' })).toBeNull());
    expect(screen.getByText('saved once')).toBeTruthy();
    expect(patched).toHaveLength(5);

    // A refused upload is an error on its chip; there is no plaintext retry.
    failUploads = true;
    fireEvent.change(fileInput, { target: { files: [new File(['again'], 'second.txt', { type: 'text/plain' })] } });
    await screen.findByText('storage full');
    expect(uploads).toHaveLength(2);
    expect(uploads.every((u) => u.url.endsWith('?encrypted=1') && u.name === 'encrypted.bin')).toBe(true);
  });

  // Opened by a late key, a message keeps its version: an older one that comes afterwards, however
  // new the server says it is, does not take its place.
  it('keeps the version of a message that a late key opened', async () => {
    const sealed = (n: number, body: string, session: string, edited: number) => ({
      id: 'm_v', room_id: 'rm_gen', seq: 1, sender_id: 'u_bob', sender_name: 'Bob', encoding: 'e2ee_room_v1', created_at: 1, edited_at: edited, reactions: [], attachments: [],
      body: fakeEnvelope({ room_id: 'rm_gen', type: 'edit', body, message_id: 'm_v', revision: n }, session),
    });
    vi.stubGlobal('fetch', vi.fn(async (input: RequestInfo | URL) => {
      const url = String(input);
      if (url === '/api/v1/bootstrap') {
        return json({
          user: { id: 'u_alice', username: 'alice', display_name: 'Alice', role: 'user' },
          tenant: { id: 'default', slug: 'default', display_name: 'Busnes HQ', plan: 'self_hosted' },
          rooms: [{ id: 'rm_gen', tenant_id: 'default', kind: 'channel', name: 'general', topic: '', is_private: false, last_seq: 1, created_by: 'u_alice', created_at: Date.now(), role: 'owner', last_read_seq: 1, unread_count: 0, notify_mode: 'all' }],
        });
      }
      if (url.startsWith('/api/v1/rooms/rm_gen/messages')) return json({ messages: [sealed(9, 'ninth version', 's_nine', 10)], has_more: false });
      return json({ error: 'not found' }, 404);
    }));
    render(<Chat />);
    expect(await screen.findByText("Waiting for this message's key")).toBeTruthy();
    act(() => { deliverKey('s_nine'); deliverKey('s_two'); });
    expect(await screen.findByText('ninth version')).toBeTruthy();
    const edit = (d: object) => act(async () => FakeWebSocket.instances[0].emit({ t: 'message.edit', room: 'rm_gen', seq: 1, d }));
    await edit(sealed(2, 'second version', 's_two', 20));
    act(() => FakeWebSocket.instances[0].emit({ t: 'message.new', room: 'rm_gen', seq: 2, d: { ...sealed(1, '', 's_two', 0), id: 'm_next', seq: 2, edited_at: undefined, body: fakeEnvelope({ room_id: 'rm_gen', type: 'text', body: 'the next message' }, 's_two') } }));
    expect(await screen.findByText('the next message')).toBeTruthy(); // so the edit before it was applied
    expect(screen.queryByText('second version')).toBeNull();
    expect(screen.getByText('ninth version')).toBeTruthy();
    await edit(sealed(10, 'tenth version', 's_two', 5));
    expect(await screen.findByText('tenth version')).toBeTruthy();
  });

  it.each([false, true])('refetches a slim edit of seq 1 when its history is still in flight: %s', async (early) => {
    const fetched: string[] = [];
    let releaseHistory = () => {};
    const history = new Promise<void>((resolve) => { releaseHistory = resolve; });
    const row = (body: string, edited?: number) => ({ id: 'm_old', room_id: 'rm_gen', seq: 1, sender_id: 'bot_1', sender_name: 'Bot', encoding: 'plain_v1', body, created_at: 1, reactions: [], attachments: [], ...(edited ? { edited_at: edited } : {}) });
    vi.stubGlobal(
      'fetch',
      vi.fn(async (input: RequestInfo | URL) => {
        const url = String(input);
        if (url === '/api/v1/bootstrap') {
          return json({
            user: { id: 'u_alice', username: 'alice', display_name: 'Alice', role: 'user' },
            tenant: { id: 'default', slug: 'default', display_name: 'Busnes HQ', plan: 'self_hosted' },
            rooms: [{ id: 'rm_gen', tenant_id: 'default', kind: 'channel', name: 'general', topic: '', is_private: false, last_seq: 9, created_by: 'u_alice', created_at: Date.now(), role: 'owner', last_read_seq: 9, unread_count: 0, notify_mode: 'all' }],
          });
        }
        if (url === '/api/v1/rooms/rm_gen/messages/m_old') {
          fetched.push(url);
          // The first read fails (a transient error); the retry gets the edited row.
          return fetched.length === 1 ? json({ error: 'busy' }, 503) : json({ message: row('caption, edited', 50) });
        }
        if (url.startsWith('/api/v1/rooms/rm_gen/messages')) {
          if (early) await history;
          return json({ messages: [row('first caption')], has_more: false });
        }
        return json({ error: 'not found' }, 404);
      }),
    );
    render(<Chat />);
    if (early) await waitFor(() => expect(FakeWebSocket.instances).toHaveLength(1));
    else await screen.findByText('first caption');
    act(() => FakeWebSocket.instances[0].emit({ t: 'message.edit', room: 'rm_gen', seq: 1, d: { refetch: true, id: 'm_old' } }));
    releaseHistory();
    expect(await screen.findByText('caption, edited', {}, { timeout: 3000 })).toBeTruthy();
    expect(fetched).toEqual(['/api/v1/rooms/rm_gen/messages/m_old', '/api/v1/rooms/rm_gen/messages/m_old']);
  });

  it.each(['ref', 'sender', 'room'])('rejects send confirmation with a different %s', async (mismatch) => {
    vi.stubGlobal(
      'fetch',
      vi.fn(async (input: RequestInfo | URL, init?: RequestInit) => {
        const url = String(input);
        if (url === '/api/v1/bootstrap') {
          return json({
            user: { id: 'u_alice', username: 'alice', display_name: 'Alice', role: 'user' },
            tenant: { id: 'default', slug: 'default', display_name: 'Busnes HQ', plan: 'self_hosted' },
            rooms: [{ id: 'rm_gen', tenant_id: 'default', kind: 'channel', name: 'general', topic: '', is_private: false, last_seq: 0, created_by: 'u_alice', created_at: Date.now(), role: 'owner', last_read_seq: 0, unread_count: 0, notify_mode: 'all' }],
          });
        }
        if (url === '/api/v1/rooms/rm_gen/messages' && init?.method === 'POST') {
          const ref = mismatch === 'ref' ? 'not-this-send' : new Headers(init.headers).get('Idempotency-Key') ?? '';
          const room_id = mismatch === 'room' ? 'rm_other' : 'rm_gen';
          const sender_id = mismatch === 'sender' ? 'u_other' : 'u_alice';
          return json({ message: { id: 'm_other', room_id, seq: 7, sender_id, sender_name: 'Other', encoding: 'e2ee_room_v1', created_at: 1, reactions: [], attachments: [],
            body: fakeEnvelope({ room_id, type: 'text', body: 'an unrelated message', ref, files: [] }) } }, 201);
        }
        if (url.startsWith('/api/v1/rooms/rm_gen/messages')) return json({ messages: [], has_more: false });
        if (url === '/api/v1/rooms/rm_gen') return json(roomDetail);
        return json({ error: 'not found' }, 404);
      }),
    );
    render(<Chat />);
    await screen.findByRole('heading', { name: 'Welcome to #general' });
    fireEvent.change(screen.getByLabelText('Message input'), { target: { value: 'hello there' } });
    fireEvent.click(screen.getByRole('button', { name: 'Send message' }));
    expect(await screen.findByText(/The server did not confirm this message|Unexpected message/)).toBeTruthy();
    expect(screen.getByText('hello there')).toBeTruthy();
    expect(screen.queryByText('an unrelated message')).toBeNull();
  });

  it('closes an image preview when its message is deleted', async () => {
    vi.stubGlobal(
      'fetch',
      vi.fn(async (input: RequestInfo | URL) => {
        const url = String(input);
        if (url === '/api/v1/bootstrap') {
          return json({
            user: { id: 'u_alice', username: 'alice', display_name: 'Alice', role: 'user' },
            tenant: { id: 'default', slug: 'default', display_name: 'Busnes HQ', plan: 'self_hosted' },
            rooms: [{ id: 'rm_gen', tenant_id: 'default', kind: 'channel', name: 'general', topic: '', is_private: false, last_seq: 1, created_by: 'u_alice', created_at: Date.now(), role: 'owner', last_read_seq: 1, unread_count: 0, notify_mode: 'all' }],
          });
        }
        if (url.startsWith('/api/v1/rooms/rm_gen/messages')) {
          return json({ messages: [{ id: 'm_img', room_id: 'rm_gen', seq: 1, sender_id: 'bot_1', sender_name: 'Bot', encoding: 'plain_v1', body: '', created_at: Date.now(), reactions: [],
            attachments: [{ id: 'att_png', room_id: 'rm_gen', uploader_id: 'bot_1', filename: 'chart.png', mime_type: 'image/png', size_bytes: 10, sha256_hex: '', created_at: 1 }] }], has_more: false });
        }
        return json({ error: 'not found' }, 404);
      }),
    );
    render(<Chat />);
    fireEvent.click(await screen.findByRole('button', { name: 'Preview chart.png' }));
    expect(screen.getByRole('dialog', { name: 'Image preview: chart.png' })).toBeTruthy();
    act(() => FakeWebSocket.instances[0].emit({ t: 'message.delete', room: 'rm_gen', seq: 2, d: { id: 'm_img', deleted_at: Date.now() } }));
    await waitFor(() => expect(screen.queryByRole('dialog', { name: 'Image preview: chart.png' })).toBeNull());
  });

  it('hides the attachment button when bootstrap reports attachments.available=false', async () => {
    vi.stubGlobal(
      'fetch',
      vi.fn((input: RequestInfo | URL) => {
        const url = String(input);
        if (url === '/api/v1/bootstrap') {
          return Promise.resolve(
            json({
              user: { id: 'u_alice', username: 'alice', display_name: 'Alice', role: 'user' },
              tenant: { id: 'default', slug: 'default', display_name: 'Busnes HQ', plan: 'self_hosted' },
              rooms: [
                {
                  id: 'rm_gen',
                  tenant_id: 'default',
                  kind: 'channel',
                  name: 'general',
                  topic: '',
                  is_private: false,
                  last_seq: 0,
                  created_by: 'u_alice',
                  created_at: Date.now(),
                  role: 'owner',
                  last_read_seq: 0,
                  unread_count: 0,
                  notify_mode: 'all',
                },
              ],
              attachments: { available: false, max_upload_bytes: 10 * 1024 * 1024, max_per_message: 10 },
            }),
          );
        }
        if (url.startsWith('/api/v1/rooms/rm_gen/messages')) {
          return Promise.resolve(json({ messages: [], has_more: false }));
        }
        return Promise.resolve(json({ error: 'not found' }, 404));
      }),
    );

    render(<Chat />);
    await screen.findByRole('heading', { name: 'Welcome to #general' });
    expect(screen.queryByRole('button', { name: 'Attach files' })).toBeNull();
  });

  it('falls back to the first room when the #room= hash has a malformed percent-escape', async () => {
    window.history.replaceState(null, '', '/#room=%E0');
    vi.stubGlobal(
      'fetch',
      vi.fn((input: RequestInfo | URL) => {
        const url = String(input);
        if (url === '/api/v1/bootstrap') {
          return Promise.resolve(
            json({
              user: { id: 'u_alice', username: 'alice', display_name: 'Alice', role: 'user' },
              tenant: { id: 'default', slug: 'default', display_name: 'Busnes HQ', plan: 'self_hosted' },
              rooms: [
                {
                  id: 'rm_gen',
                  tenant_id: 'default',
                  kind: 'channel',
                  name: 'general',
                  topic: '',
                  is_private: false,
                  last_seq: 0,
                  created_by: 'u_alice',
                  created_at: Date.now(),
                  role: 'owner',
                  last_read_seq: 0,
                  unread_count: 0,
                  notify_mode: 'all',
                },
                {
                  id: 'rm_rand',
                  tenant_id: 'default',
                  kind: 'channel',
                  name: 'random',
                  topic: '',
                  is_private: false,
                  last_seq: 0,
                  created_by: 'u_alice',
                  created_at: Date.now(),
                  role: 'member',
                  last_read_seq: 0,
                  unread_count: 0,
                  notify_mode: 'all',
                },
              ],
            }),
          );
        }
        if (url.startsWith('/api/v1/rooms/rm_gen/messages')) {
          return Promise.resolve(json({ messages: [], has_more: false }));
        }
        return Promise.resolve(json({ error: 'not found' }, 404));
      }),
    );

    render(<Chat />);
    await screen.findByRole('heading', { name: 'Welcome to #general' });
    // The hash is written by an effect after the room renders.
    await waitFor(() => expect(window.location.hash).toBe('#room=rm_gen'));
  });

  it('refuses a call before taking a seat in a browser without frame transforms (E6)', async () => {
    vi.stubGlobal('RTCRtpScriptTransform', undefined);
    const start = vi.spyOn(HybridCallController.prototype, 'start');
    const calls: string[] = [];
    vi.stubGlobal('fetch', vi.fn((input: RequestInfo | URL) => {
      const url = String(input);
      calls.push(url);
      if (url === '/api/v1/bootstrap') {
        return Promise.resolve(json({
          user: { id: 'u_alice', username: 'alice', display_name: 'Alice', role: 'user' },
          tenant: { id: 'default', slug: 'default', display_name: 'Busnes HQ', plan: 'self_hosted' },
          rooms: [{
            id: 'rm_gen', tenant_id: 'default', kind: 'channel', name: 'general', topic: '',
            is_private: false, last_seq: 0, created_by: 'u_alice', created_at: Date.now(),
            role: 'owner', last_read_seq: 0, unread_count: 0, notify_mode: 'all',
          }],
        }));
      }
      if (url.startsWith('/api/v1/rooms/rm_gen/messages')) return Promise.resolve(json({ messages: [], has_more: false }));
      return Promise.resolve(json({ error: 'not found' }, 404));
    }));

    render(<Chat />);
    await screen.findByRole('heading', { name: 'Welcome to #general' });
    // Loading the room's history clears the error banner when it starts, just after the room shows.
    await waitFor(() => expect(calls.some((u) => u.startsWith('/api/v1/rooms/rm_gen/messages'))).toBe(true));
    fireEvent.click(screen.getByRole('button', { name: 'Audio call' }));
    expect(screen.getByText(/cannot encrypt calls end to end/)).toBeTruthy(); // at once: nothing to wait for
    expect(calls.some((u) => u.includes('/calls/join'))).toBe(false);
    expect(start).not.toHaveBeenCalled();
  });

  it('keeps a call roster received while joining instead of the older join response', async () => {
    let finishStart = () => {};
    const start = vi.spyOn(HybridCallController.prototype, 'start').mockImplementation(
      () => new Promise<void>((resolve) => { finishStart = resolve; }),
    );
    const alice = { user_id: 'u_alice', display_name: 'Alice' };
    vi.stubGlobal(
      'fetch',
      vi.fn((input: RequestInfo | URL) => {
        const url = String(input);
        if (url === '/api/v1/bootstrap') {
          return Promise.resolve(
            json({
              user: { id: 'u_alice', username: 'alice', display_name: 'Alice', role: 'user' },
              tenant: { id: 'default', slug: 'default', display_name: 'Busnes HQ', plan: 'self_hosted' },
              rooms: [
                {
                  id: 'rm_gen', tenant_id: 'default', kind: 'channel', name: 'general', topic: '',
                  is_private: false, last_seq: 0, created_by: 'u_alice', created_at: Date.now(),
                  role: 'owner', last_read_seq: 0, unread_count: 0, notify_mode: 'all',
                },
              ],
            }),
          );
        }
        if (url.startsWith('/api/v1/rooms/rm_gen/messages')) {
          return Promise.resolve(json({ messages: [], has_more: false }));
        }
        if (url === '/api/v1/rooms/rm_gen/calls/join') {
          return Promise.resolve(json({ call_id: 'c1', room_id: 'rm_gen', mode: 'p2p_mesh', epoch: 1, peers: [alice] }));
        }
        return Promise.resolve(json({ error: 'not found' }, 404));
      }),
    );

    try {
      render(<Chat />);
      await screen.findByRole('heading', { name: 'Welcome to #general' });
      fireEvent.click(screen.getByRole('button', { name: 'Audio call' }));
      await waitFor(() => expect(start).toHaveBeenCalled());

      act(() => {
        FakeWebSocket.instances[0].emit({
          t: 'call.state',
          room: 'rm_gen',
          d: {
            call_id: 'c1', room_id: 'rm_gen', active: true, mode: 'p2p_mesh', epoch: 2,
            peers: [alice, { user_id: 'u_bob', display_name: 'Bob' }, { user_id: 'u_carol', display_name: 'Carol' }],
          },
        });
      });
      await screen.findByTitle('3 in active call');

      await act(async () => finishStart());
      expect(screen.getByTitle('3 in active call')).toBeTruthy();
      expect(screen.queryByTitle('1 in active call')).toBeNull();
    } finally {
      start.mockRestore();
    }
  });

  it('never shows a raw tenant UUID in the sidebar or empty-state title bar and renders the ky-ui shell', async () => {
    const uuid = '90c158cc-4789-4227-a4cf-3f87eda5c879';
    vi.stubGlobal(
      'fetch',
      vi.fn(async (input: RequestInfo | URL) => {
        const url = String(input);
        if (url === '/api/v1/bootstrap') {
          return json({
            user: { id: 'u_alice', username: 'alice', display_name: 'Alice Vance', role: 'user' },
            tenant: { id: uuid, slug: uuid, display_name: uuid, plan: 'business' },
            rooms: [],
          });
        }
        if (url === '/api/v1/users') return json({ users: [] });
        return json({ error: 'not stubbed' }, 404);
      }),
    );

    const { container } = render(
      <Chat
        user={{ username: 'alice', display_name: 'Alice Vance', role: 'user', must_change_password: false }}
        suiteApps={[
          { id: 'kynotes', name: 'Notes', url: 'https://notes.example.test/' },
          { id: 'kymessage', name: 'Chat', url: 'https://chat.example.test/' },
        ]}
        appVersion="0.4.3"
      />,
    );

    await screen.findByRole('heading', { name: 'Start your workspace chat' });
    expect(container.textContent).not.toContain(uuid);
    expect(container.querySelector('.ky-app')).not.toBeNull();
    expect(container.querySelector('.ky-sidebar .ky-brand')?.textContent).toBe('KyMessages');
    expect(container.querySelector('h1.chat-header-title')?.textContent).toBe('KyMessages');
    expect(container.querySelector('.ky-app-rail')).not.toBeNull();
    expect(container.querySelector('.ky-user-name')?.textContent).toBe('Alice Vance');
    expect(container.querySelector('.ky-license-link')).not.toBeNull();
    expect(container.querySelector('.ky-app > .ky-content > .ky-legal-footer:last-child')).not.toBeNull();
  });

  it('deduplicates and debounces POST /read across burst messages and own sends', async () => {
    const readSeqs: number[] = [];
    vi.stubGlobal(
      'fetch',
      vi.fn(async (input: RequestInfo | URL, init?: RequestInit) => {
        const url = String(input);
        const method = init?.method ?? 'GET';
        if (url === '/api/v1/bootstrap') {
          return json({
            user: { id: 'u_alice', username: 'alice', display_name: 'Alice', role: 'user' },
            tenant: { id: 'default', slug: 'default', display_name: 'Busnes HQ', plan: 'business' },
            rooms: [
              {
                id: 'rm_gen',
                tenant_id: 'default',
                kind: 'channel',
                name: 'general',
                topic: '',
                is_private: false,
                last_seq: 1,
                created_by: 'u_alice',
                created_at: 1_700_000_000_000,
                role: 'owner',
                last_read_seq: 1,
                unread_count: 0,
                notify_mode: 'all',
              },
            ],
            active_calls: {},
          });
        }
        if (url === '/api/v1/users') return json({ users: [] });
        if (url === '/api/v1/rooms/rm_gen/lobby') return json({ guests: [] });
        if (url.startsWith('/api/v1/rooms/rm_gen/messages') && method === 'GET') {
          return json({
            messages: [
              {
                id: 'msg_1',
                tenant_id: 'default',
                room_id: 'rm_gen',
                seq: 1,
                sender_id: 'u_bob',
                sender_name: 'Bob',
                encoding: 'plain_v1',
                body: 'Initial',
                created_at: 1_700_000_000_000,
                reactions: [],
              },
            ],
            has_more: false,
          });
        }
        if (url === '/api/v1/rooms/rm_gen/messages' && method === 'POST') {
          const sent = JSON.parse(String(init?.body)) as { body: string; encoding: string };
          return json(
            {
              message: {
                id: 'msg_2',
                tenant_id: 'default',
                room_id: 'rm_gen',
                seq: 2,
                sender_id: 'u_alice',
                sender_name: 'Alice',
                encoding: sent.encoding,
                body: sent.body,
                created_at: 1_700_000_010_000,
                reactions: [],
              },
            },
            201,
          );
        }
        if (url === '/api/v1/rooms/rm_gen/read' && method === 'POST') {
          const parsed = JSON.parse(String(init?.body)) as { seq: number };
          readSeqs.push(parsed.seq);
          return json({ room_id: 'rm_gen', last_read_seq: parsed.seq });
        }
        if (url === '/api/v1/rooms/rm_gen') return json(roomDetail);
        return json({ error: `unexpected ${method} ${url}` }, 404);
      }),
    );

    const { unmount } = render(<Chat />);
    expect(await screen.findByText('Initial')).toBeTruthy();

    // Bootstrap already had last_read_seq === 1: zero POST /read on initial load.
    expect(readSeqs).toEqual([]);

    // Own send advances server cursor in CreateMessage: zero redundant POST /read.
    const input = screen.getByLabelText('Message input');
    fireEvent.change(input, { target: { value: 'Own message' } });
    fireEvent.submit(input.closest('form')!);
    expect(await screen.findByText('Own message')).toBeTruthy();
    expect(readSeqs).toEqual([]);

    // Burst of 3 incoming WS messages collapses into a single debounced POST /read at seq 5.
    const ws = FakeWebSocket.instances[0];
    expect(ws).toBeDefined();
    deliverKey('s_bob');
    act(() => {
      for (const seq of [3, 4, 5]) {
        ws.emit({
          t: 'message.new',
          room: 'rm_gen',
          seq,
          d: {
            id: `msg_${seq}`,
            tenant_id: 'default',
            room_id: 'rm_gen',
            seq,
            sender_id: 'u_bob',
            sender_name: 'Bob',
            encoding: 'e2ee_room_v1',
            body: fakeEnvelope({ room_id: 'rm_gen', type: 'text', body: `Burst ${seq}` }, 's_bob'),
            created_at: 1_700_000_020_000 + seq,
            reactions: [],
          },
        });
      }
    });
    expect(await screen.findByText('Burst 5')).toBeTruthy();
    // Still debounced before timer / flush.
    expect(readSeqs).toEqual([]);

    // Unmount flushes the single coalesced read cursor at seq 5.
    unmount();
    await waitFor(() => expect(readSeqs).toEqual([5]));
  });
});
