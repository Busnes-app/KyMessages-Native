import { afterEach, beforeEach, describe, expect, it, vi } from 'vitest';
import type { ChatSocket } from '../chat/client';
import { parseCallJoinResponse, type CallJoinResponse, type CallPeer } from '../chat/types';
import { HybridCallController, videoFullText, type HybridCallSnapshot } from './hybridCall';

// Hosted: a direct call takes only so many people with video. The server decides; the page follows
// it, and asks for no camera it knows to be refused.

class Track {
  enabled = true;
  readyState = 'live';
  onended: (() => void) | null = null;
  constructor(readonly kind: string) {}
  stop() { this.readyState = 'ended'; }
}
class Stream {
  constructor(private tracks: Track[] = []) {}
  getTracks() { return this.tracks; }
  getAudioTracks() { return this.tracks.filter((t) => t.kind === 'audio'); }
  getVideoTracks() { return this.tracks.filter((t) => t.kind === 'video'); }
  addTrack(t: Track) { this.tracks.push(t); }
  removeTrack(t: Track) { this.tracks = this.tracks.filter((x) => x !== t); }
}
class Link {
  signalingState = 'stable';
  iceConnectionState = 'new';
  localDescription = null;
  remoteDescription = null;
  close() {}
  addTrack(track: Track) { return { track, replaceTrack: async () => undefined }; }
  addTransceiver() { return { sender: { track: null, replaceTrack: async () => undefined }, direction: 'sendrecv' }; }
  removeTrack() {}
  getSenders() { return []; }
  getTransceivers() { return []; }
  async createOffer() { return { type: 'offer', sdp: 'o' }; }
  async setLocalDescription() {}
}

const person = (id: string, more: Partial<CallPeer> = {}): CallPeer => ({ peer_id: id, user_id: `u_${id}`, display_name: id, is_guest: false, audio: true, video: false, screen_share: false, protect_ip: false, joined_at: 1, ...more });
const five = ['a', 'b', 'c', 'd', 'e'];
const answer = (peers: CallPeer[], more: Partial<CallJoinResponse> = {}): CallJoinResponse => ({ call_id: 'c', room_id: 'r', peer_id: 'a', mode: 'p2p_mesh', epoch: 1, sfu_sticky: false, ice_servers: [], peers, direct_max_video: 4, ...more });

describe('a direct call with a limit for video', () => {
  let snap: HybridCallSnapshot;
  let ctrl: HybridCallController;
  let cameras: Track[];
  let screens: Track[];
  const media = vi.fn();
  const rejoin = vi.fn();

  const start = async (response: CallJoinResponse, video = false, isGuest = false) => {
    ctrl = new HybridCallController({
      localUserId: 'u_a', localDisplayName: 'a', isGuest, rejoin, onChange: (s) => { snap = s; },
      socket: () => ({ sendCallSignal: vi.fn(), sendCallMedia: media }) as unknown as ChatSocket,
    });
    await ctrl.start(response, { audio: true, video, protectIp: false });
  };

  beforeEach(() => {
    cameras = [];
    screens = [];
    media.mockClear();
    vi.stubGlobal('RTCPeerConnection', Link);
    vi.stubGlobal('MediaStream', Stream);
    vi.stubGlobal('navigator', { mediaDevices: {
      getUserMedia: async (want: { audio: unknown; video: unknown }) => {
        const tracks = want.audio ? [new Track('audio')] : [];
        if (want.video) { cameras.push(new Track('video')); tracks.push(cameras.at(-1)!); }
        return new Stream(tracks);
      },
      getDisplayMedia: async () => { screens.push(new Track('video')); return new Stream([screens.at(-1)!]); },
    } });
  });
  afterEach(() => { ctrl?.dispose(); vi.unstubAllGlobals(); });

  it('reads the limit from the join answer', () => {
    expect(parseCallJoinResponse({ ...answer([]), sfu_available: true })).toMatchObject({ direct_max_video: 4, sfu_available: true });
    expect(parseCallJoinResponse({ ...answer([]), direct_max_video: undefined }).direct_max_video).toBeUndefined();
  });

  it.each([
    ['five people', five, {}, false, true],
    ['four people', five.slice(0, 4), {}, false, false],
    ['five members with a call server to move to', five, { sfu_available: true }, false, false],
    ['a guest, who keeps the call direct', five, { sfu_available: true }, true, true],
    ['no limit', five, { direct_max_video: undefined }, false, false],
  ])('camera and screen with %s', async (_name, ids, more, isGuest, refused) => {
    await start(answer(ids.map((id) => person(id)), more), false, isGuest);
    await ctrl.toggleVideo();
    expect(cameras).toHaveLength(refused ? 0 : 1);
    expect(snap.notice).toBe(refused ? 'Video works with up to 4 people. Continue with voice, or make the group smaller.' : '');
    await ctrl.toggleScreenShare();
    expect(screens).toHaveLength(refused ? 0 : 1);
    expect(snap).toMatchObject({ video: !refused, screenShare: !refused });
  });

  it('counts another guest in the call as well', async () => {
    await start(answer(five.map((id) => person(id, { is_guest: id === 'e' })), { sfu_available: true }));
    await ctrl.toggleVideo();
    expect(cameras).toHaveLength(0);
  });

  it('turns camera and screen off again when the server refuses them', async () => {
    await start(answer(five.slice(0, 4).map((id) => person(id)))); // the fifth is someone who may come back
    await ctrl.toggleVideo();
    await ctrl.toggleScreenShare();
    media.mockClear();
    await ctrl.handleMigrate({ call_id: 'c', room_id: 'r', epoch: 1, target_mode: 'p2p_mesh', reason: 'video_refused', peers: [] });
    expect([cameras[0].readyState, screens[0].readyState]).toEqual(['ended', 'ended']);
    expect(snap).toMatchObject({ video: false, screenShare: false, audio: true, notice: videoFullText(4), mode: 'p2p_mesh' });
    expect(media).toHaveBeenLastCalledWith('r', 'c', expect.objectContaining({ audio: true, video: false, screenShare: false }));
  });

  it('joins with voice when the server seats the person without the camera', async () => {
    await start(answer(five.map((id) => person(id))), true);
    expect(cameras).toHaveLength(0);
    expect(snap).toMatchObject({ audio: true, video: false, notice: videoFullText(4) });
    ctrl.dispose();
    await start(answer(five.slice(0, 4).map((id) => person(id, { video: id === 'a' }))), true);
    expect(cameras).toHaveLength(1);
    expect(snap).toMatchObject({ video: true, notice: '' });
  });

  it('comes back after a lost connection with voice when the camera no longer fits', async () => {
    await start(answer(five.slice(0, 4).map((id) => person(id, { video: id === 'a' }))), true);
    const recover = () => (ctrl as unknown as { recoverRoom(): Promise<void> }).recoverRoom();
    rejoin.mockResolvedValue(answer(five.slice(0, 4).map((id) => person(id, { video: id === 'a' }))));
    await recover();
    expect(snap).toMatchObject({ video: true, notice: '' });
    rejoin.mockResolvedValue(answer(five.map((id) => person(id))));
    await recover();
    expect(cameras[0].readyState).toBe('ended');
    expect(snap).toMatchObject({ audio: true, video: false, notice: videoFullText(4) });
  });
});
