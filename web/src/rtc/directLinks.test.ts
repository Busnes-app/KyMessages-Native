import { afterEach, beforeEach, describe, expect, it, vi } from 'vitest';
import type { ChatSocket } from '../chat/client';
import { parseWsEvent, type CallJoinResponse, type CallPeer } from '../chat/types';
import { ASKING_LIMIT_MS, CALL_BLOCKED, CALL_LOST, CALL_NO_ANSWER, HybridCallController, LINK_ANSWER_MS, LINK_GRACE_MS, LINK_LIMIT_MS, OTHER_LEFT, type HybridCallSnapshot } from './hybridCall';

// Direct links that do not connect, or stop working: the call never looks as if it were running.

class Link {
  static all: Link[] = [];
  signalingState = 'stable';
  iceConnectionState = 'new';
  localDescription: RTCSessionDescriptionInit | null = null;
  remoteDescription: RTCSessionDescriptionInit | null = null;
  oniceconnectionstatechange: (() => void) | null = null;
  close = vi.fn();
  constructor() { Link.all.push(this); }
  async createOffer() { return { type: 'offer' as const, sdp: 'o' }; }
  async createAnswer() { return { type: 'answer' as const, sdp: 'a' }; }
  async setLocalDescription(d: RTCSessionDescriptionInit) { this.localDescription = d; this.signalingState = d.type === 'offer' ? 'have-local-offer' : 'stable'; }
  async setRemoteDescription(d: RTCSessionDescriptionInit) { this.remoteDescription = d; this.signalingState = d.type === 'offer' ? 'have-remote-offer' : 'stable'; }
  ice(state: string) { this.iceConnectionState = state; this.oniceconnectionstatechange?.(); }
}
class EmptyStream { getTracks() { return []; } getAudioTracks() { return []; } getVideoTracks() { return []; } }

const person = (id: string): CallPeer => ({ peer_id: id, user_id: `u_${id}`, display_name: id, is_guest: false, audio: false, video: false, screen_share: false, protect_ip: false, joined_at: 1 });

it('reads both words about a link that carries nothing yet', () => {
  for (const kind of ['link_failed', 'asking']) {
    expect(parseWsEvent({ t: 'call.signal', room: 'r', d: { call_id: 'c', from_peer_id: 'b', to_peer_id: 'a', kind, data: {} } })).toMatchObject({ signal: { kind } });
  }
});

describe('direct links', () => {
  let failed = vi.fn<(room: string, call: string) => void>();
  let counted = vi.fn<(room: string, call: string, peer: string) => void>();
  let signals: unknown[][] = [];
  let lost = vi.fn<(video: boolean, why: string) => void>();
  let snap: HybridCallSnapshot;
  let ctrl: HybridCallController;

  const start = async (...others: string[]) => {
    const response: CallJoinResponse = { call_id: 'c', room_id: 'r', peer_id: 'a', mode: 'p2p_mesh', epoch: 1, sfu_sticky: false, ice_servers: [], peers: ['a', ...others].map(person) };
    ctrl = new HybridCallController({
      localUserId: 'u_a', localDisplayName: 'a', isGuest: true, onLost: lost, onChange: (s) => { snap = s; },
      socket: () => ({ sendCallSignal: (...a: unknown[]) => signals.push(a), sendCallMigrated: vi.fn(), sendCallICEFailed: failed, sendCallLinkFailed: counted }) as unknown as ChatSocket,
    });
    await ctrl.start(response, { audio: false, video: false, protectIp: false });
    await vi.advanceTimersByTimeAsync(0);
  };
  const answer = (from: string) => ctrl.handleSignal({ room_id: 'r', call_id: 'c', from, to: 'a', kind: 'answer', payload: { type: 'answer', sdp: 'a' } } as never);
  const state = (...ids: string[]) => ctrl.handleCallState({ call_id: 'c', room_id: 'r', mode: 'p2p_mesh', epoch: 1, sfu_sticky: false, peers: ids.map(person) });
  const wait = (ms: number) => vi.advanceTimersByTimeAsync(ms);
  const links = () => snap.tiles.slice(1).map((t) => t.link);

  beforeEach(() => {
    vi.useFakeTimers();
    Link.all = [];
    signals = [];
    failed = vi.fn();
    counted = vi.fn();
    lost = vi.fn();
    vi.stubGlobal('RTCPeerConnection', Link);
    vi.stubGlobal('RTCSessionDescription', class { constructor(d: object) { Object.assign(this, d); } });
    vi.stubGlobal('MediaStream', EmptyStream);
  });
  afterEach(() => { ctrl.dispose(); vi.unstubAllGlobals(); vi.useRealTimers(); });

  it('ends a call that never connects, and says why', async () => {
    await start('b');
    await answer('b');
    expect(links()).toEqual(['connecting']);
    await wait(LINK_LIMIT_MS - 1);
    expect(failed).not.toHaveBeenCalled();
    await wait(1);
    expect(failed).toHaveBeenCalledExactlyOnceWith('r', 'c'); // the server may have a call server
    await wait(LINK_GRACE_MS - 1);
    expect(lost).not.toHaveBeenCalled();
    expect(counted).not.toHaveBeenCalled();
    await wait(1);
    expect(lost).toHaveBeenCalledExactlyOnceWith(false, CALL_BLOCKED);
    expect(counted).toHaveBeenCalledExactlyOnceWith('r', 'c', 'b');
  });

  it('does the same for the side that answered, and sooner once the browser gave up', async () => {
    for (const soon of [false, true]) {
      failed.mockClear();
      lost.mockClear();
      Link.all = [];
      await start('0'); // it makes the offer
      await ctrl.handleSignal({ room_id: 'r', call_id: 'c', from: '0', to: 'a', kind: 'offer', payload: { type: 'offer', sdp: 'o' } } as never);
      if (soon) Link.all[0].ice('failed');
      else await wait(LINK_LIMIT_MS);
      expect(failed).toHaveBeenCalledOnce();
      await wait(LINK_GRACE_MS);
      expect(lost).toHaveBeenCalledExactlyOnceWith(false, CALL_BLOCKED);
    }
  });

  it('gives up a link nobody answers, and says so', async () => {
    for (const other of ['b', '0']) { // we make the offer, or wait for theirs
      failed.mockClear();
      lost.mockClear();
      signals = [];
      await start(other);
      await wait(LINK_ANSWER_MS - 1);
      expect(failed).not.toHaveBeenCalled();
      await wait(1);
      expect(failed).toHaveBeenCalledOnce();
      await wait(LINK_GRACE_MS);
      expect(lost).toHaveBeenCalledExactlyOnceWith(false, CALL_NO_ANSWER);
      expect(counted).not.toHaveBeenCalled(); // no word about their network
      expect(signals.filter((s) => s[3] === 'link_failed')).toEqual([]);
    }
  });

  it('gives an answer that comes late its own time to connect', async () => {
    await start('b');
    await wait(LINK_ANSWER_MS - 1);
    await answer('b');
    await wait(LINK_LIMIT_MS - 1);
    expect(failed).not.toHaveBeenCalled();
    await wait(1);
    expect(failed).toHaveBeenCalledOnce();
  });

  it('waits while a member says again that they are being asked about us', async () => {
    await start('b');
    const asking = () => ctrl.handleSignal({ room_id: 'r', call_id: 'c', from: 'b', to: 'a', kind: 'asking', payload: {} } as never);
    await wait(LINK_ANSWER_MS - 1);
    for (let i = 0; i < 10; i++) {
      await asking();
      await wait(ASKING_LIMIT_MS - 1);
    }
    expect(failed).not.toHaveBeenCalled();
    expect(lost).not.toHaveBeenCalled();
    await answer('b'); // they agreed: from here the usual time runs, whatever they say
    await asking();
    await wait(LINK_LIMIT_MS);
    expect(failed).toHaveBeenCalledOnce();
  });

  it.each(['falls silent', 'leaves'])('stops waiting when the member who was asked %s', async (how) => {
    await start('b');
    await ctrl.handleSignal({ room_id: 'r', call_id: 'c', from: 'b', to: 'a', kind: 'asking', payload: {} } as never);
    if (how === 'leaves') {
      state('a');
      expect(vi.getTimerCount()).toBe(0);
      expect(snap.notice).toBe(OTHER_LEFT);
      return;
    }
    await wait(ASKING_LIMIT_MS + LINK_GRACE_MS - 1);
    expect(lost).not.toHaveBeenCalled();
    await wait(1);
    expect(lost).toHaveBeenCalledExactlyOnceWith(false, CALL_NO_ANSWER);
  });

  it('leaves a link that connects alone, and ends the call once it fails for good', async () => {
    await start('b');
    await answer('b');
    await wait(LINK_LIMIT_MS);
    Link.all[0].ice('connected'); // within the grace
    expect(links()).toEqual([undefined]);
    await wait(10 * LINK_LIMIT_MS);
    expect(lost).not.toHaveBeenCalled();
    Link.all[0].ice('failed');
    await wait(LINK_GRACE_MS);
    expect(lost).toHaveBeenCalledExactlyOnceWith(false, CALL_LOST);
    expect(counted).not.toHaveBeenCalled(); // it did connect
  });

  it('keeps a call with one link that works and names the one that does not', async () => {
    await start('b', 'd');
    await answer('b');
    await answer('d');
    Link.all[0].ice('connected');
    await wait(LINK_LIMIT_MS + LINK_GRACE_MS);
    expect(lost).not.toHaveBeenCalled();
    expect(links()).toEqual([undefined, 'failed']);
    Link.all[1].ice('connected');
    expect(links()).toEqual([undefined, undefined]);
    Link.all[1].ice('failed');
    await wait(LINK_GRACE_MS);
    expect(links()).toEqual([undefined, 'failed']);
    state('a', 'd'); // the one that worked leaves
    expect(lost).toHaveBeenCalledExactlyOnceWith(false, CALL_LOST);
  });

  it('says so too when the other side gave up first, or our own link had failed', async () => {
    for (const sign of ['theirs', 'ours']) {
      lost.mockClear();
      Link.all = [];
      await start('b');
      await answer('b');
      if (sign === 'theirs') await ctrl.handleSignal({ room_id: 'r', call_id: 'c', from: 'b', to: 'a', kind: 'link_failed', payload: {} } as never);
      else Link.all[0].ice('failed');
      expect(signals.filter((s) => s[3] === 'link_failed')).toEqual(sign === 'ours' ? [['r', 'c', 'b', 'link_failed', {}]] : []);
      await wait(LINK_GRACE_MS - 100);
      expect(lost).not.toHaveBeenCalled();
      state('a');
      expect(lost).toHaveBeenCalledExactlyOnceWith(false, CALL_BLOCKED);
    }
  });

  it('stays in the call and says so when the other person only left, however long the link took', async () => {
    await start('b');
    await answer('b');
    await wait(LINK_LIMIT_MS - 100);
    state('a');
    await wait(10 * LINK_LIMIT_MS);
    expect(lost).not.toHaveBeenCalled();
    expect(counted).not.toHaveBeenCalled();
    expect(snap.notice).toBe(OTHER_LEFT);
    state('a', 'b');
    expect(snap.notice).toBe('');
    await answer('b');
    Link.all[1].ice('connected');
    state('a'); // that call did connect
    expect(snap.notice).toBe('');
    expect(lost).not.toHaveBeenCalled();
  });

  it('does not give up while the call moves to the call server', async () => {
    await start('b');
    await answer('b');
    Link.all[0].ice('failed');
    (ctrl as unknown as { migrating: boolean }).migrating = true;
    await wait(4 * LINK_GRACE_MS);
    expect(lost).not.toHaveBeenCalled();
    (ctrl as unknown as { migrating: boolean }).migrating = false; // it could not
    await wait(LINK_GRACE_MS);
    expect(lost).toHaveBeenCalledExactlyOnceWith(false, CALL_BLOCKED);
  });
});
