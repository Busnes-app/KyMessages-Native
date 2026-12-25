import { afterEach, beforeEach, describe, expect, it, vi } from 'vitest';
import type { ChatSocket } from '../chat/client';
import { parseCallJoinResponse, type CallJoinResponse, type CallPeer } from '../chat/types';
import { HybridCallController, VIDEO_MOVE_LIMIT_MS, VIDEO_STAYS_OFF, videoFullText, videoWaitsText, type HybridCallSnapshot } from './hybridCall';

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

  const start = async (response: CallJoinResponse, video = false, isGuest = false, audio = true) => {
    ctrl = new HybridCallController({
      localUserId: 'u_a', localDisplayName: 'a', isGuest, rejoin, onChange: (s) => { snap = s; },
      socket: () => ({ sendCallSignal: vi.fn(), sendCallMigrated: vi.fn(), sendCallMedia: media }) as unknown as ChatSocket,
    });
    await ctrl.start(response, { audio, video, protectIp: false });
  };

  beforeEach(() => {
    cameras = [];
    screens = [];
    media.mockReset().mockReturnValue(true);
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
  afterEach(() => { ctrl?.dispose(); vi.unstubAllGlobals(); vi.useRealTimers(); });

  it('reads the limit from the join answer', () => {
    expect(parseCallJoinResponse({ ...answer([]), sfu_available: true })).toMatchObject({ direct_max_video: 4, sfu_available: true });
    expect(parseCallJoinResponse({ ...answer([]), direct_max_video: undefined }).direct_max_video).toBeUndefined();
  });

  it.each([
    ['five people', five, {}, false, true],
    ['four people', five.slice(0, 4), {}, false, false],
    ['four members with a call server to move to', five.slice(0, 4), { sfu_available: true }, false, false],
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

  // The browser asks for the camera or a screen, and links are made one after the other: a fifth
  // person can join meanwhile. Then no video goes out over the direct links.
  describe.each([['with a call server', true], ['without one', false]])('a fifth person who joins meanwhile, %s', (_name, relay) => {
    const state = (...ids: string[]) => ctrl.handleCallState({ call_id: 'c', room_id: 'r', mode: 'p2p_mesh', epoch: 1, sfu_sticky: false, peers: ids.map((id) => person(id)) });
    const four = five.slice(0, 4);
    const wait = () => new Promise((done) => setTimeout(done, 0));
    let onLinks: Track[];
    let meanwhile: () => void;
    let firstSent: () => void;
    const joins = () => state(...five);
    const early = () => { void ctrl.handleSignal({ room_id: 'r', call_id: 'c', from: 'e', to: 'a', kind: 'ice', payload: {} } as never); };

    beforeEach(async () => {
      onLinks = [];
      meanwhile = firstSent = () => undefined;
      vi.stubGlobal('RTCPeerConnection', class extends Link { addTrack(track: Track) { if (track.kind === 'video' && onLinks.push(track) === 1) queueMicrotask(firstSent); return super.addTrack(track); } });
      const { getUserMedia, getDisplayMedia } = navigator.mediaDevices as unknown as Record<string, (want: unknown) => Promise<unknown>>;
      const during = (ask: (want: unknown) => Promise<unknown>) => async (want: unknown) => { meanwhile(); await wait(); return ask(want); };
      vi.stubGlobal('navigator', { mediaDevices: { getUserMedia: during(getUserMedia), getDisplayMedia: during(getDisplayMedia) } });
    });
    const begin = (video = false) => start(answer(four.map((id) => person(id, { video: video && id === 'a' })), { sfu_available: relay }), video);

    it.each([['roster', joins], ['offer, before the roster names them', early]])('holds back the camera (%s)', async (_how, come) => {
      await begin();
      meanwhile = come;
      await ctrl.toggleVideo();
      expect(cameras.map((t) => t.readyState)).toEqual(['ended']);
      expect(onLinks).toEqual([]);
      expect(snap).toMatchObject({ video: false, notice: relay ? videoWaitsText(false) : videoFullText(4) });
      if (relay) expect(media).toHaveBeenLastCalledWith('r', 'c', expect.objectContaining({ video: true }));
      else expect(media).not.toHaveBeenCalled();
    });

    it('holds back the shared screen', async () => {
      await begin();
      meanwhile = joins;
      await ctrl.toggleScreenShare();
      expect(screens.map((t) => t.readyState)).toEqual([relay ? 'live' : 'ended']); // it waits, or it is over
      expect(onLinks).toEqual([]);
      expect(snap).toMatchObject({ screenShare: false, notice: relay ? videoWaitsText(true) : videoFullText(4) });
    });

    it('stops between two links, and goes on when there is room again', async () => {
      await begin();
      firstSent = joins;
      await ctrl.toggleVideo();
      expect(onLinks).toHaveLength(1);
      expect(media).toHaveBeenLastCalledWith('r', 'c', expect.objectContaining({ video: true })); // the server decides
      state('a', 'b', 'c', 'e');
      expect(onLinks).toHaveLength(3);
      state('a', 'b', 'c', 'e');
      expect(onLinks).toHaveLength(3);
      state('a', 'b', 'c', 'f'); // who left does not count for who came
      expect(onLinks).toHaveLength(4);
    });

    it('gets no camera that was asked for with the join, nor a screen shared before', async () => {
      meanwhile = joins;
      await begin(true);
      expect(cameras).toHaveLength(1);
      expect(onLinks).toEqual([]);
      state(...four);
      expect(onLinks).toEqual([cameras[0], cameras[0], cameras[0]]);
      meanwhile = () => undefined;
      await ctrl.toggleScreenShare();
      expect(onLinks).toHaveLength(6);
      joins();
      expect(onLinks).toHaveLength(6);
      state('a', 'b', 'c', 'e');
      expect(onLinks.slice(6)).toEqual([cameras[0], screens[0]]);
    });
  });

  it('stops a camera that starts just as the call ends', async () => {
    await start(answer(five.slice(0, 2).map((id) => person(id))));
    const camera = new Track('video');
    vi.stubGlobal('navigator', { mediaDevices: { getUserMedia: async () => ({ getTracks: () => [camera], getVideoTracks: () => { ctrl.dispose(); return [camera]; } }) } });
    await ctrl.toggleVideo();
    expect(camera.readyState).toBe('ended');
  });

  // What the others cannot see or hear is never shown as on.
  describe.each(['camera', 'microphone'])('a %s that does not get to the call server', (what) => {
    const publish = vi.fn(async (_track: Track, _opts: { source: string }) => undefined);
    const unpublish = vi.fn(async (_track: Track) => undefined);
    const relay = () => ({ remoteParticipants: new Map(), localParticipant: { publishTrack: publish, unpublishTrack: unpublish }, disconnect: async () => undefined });
    const press = () => (what === 'camera' ? ctrl.toggleVideo() : ctrl.toggleAudio());
    const on = () => (what === 'camera' ? snap.video : snap.audio);
    const told = (is: boolean) => expect(media).toHaveBeenLastCalledWith('r', 'c', expect.objectContaining(what === 'camera' ? { video: is } : { audio: is }));
    let mine: Track[];

    beforeEach(async () => {
      mine = [];
      publish.mockReset();
      unpublish.mockClear();
      await start(answer(five.slice(0, 2).map((id) => person(id))), false, false, false);
      Object.assign(ctrl, { mode: 'sfu_livekit', livekitRoom: relay() });
      vi.stubGlobal('navigator', { mediaDevices: { getUserMedia: async (want: { audio: unknown }) => { mine.push(new Track(want.audio ? 'audio' : 'video')); return new Stream([mine.at(-1)!]); } } });
    });

    it.each(['LiveKit refuses it', 'the connection goes meanwhile'])('goes off again when %s', async (how) => {
      const own = ctrl as unknown as { publishToRelay(...a: unknown[]): Promise<void>; localStream: Stream };
      const real = own.publishToRelay.bind(ctrl);
      if (how === 'LiveKit refuses it') publish.mockRejectedValueOnce(new Error('no permission'));
      else own.publishToRelay = (...a) => { const done = real(...a); Object.assign(ctrl, { livekitRoom: null }); return done; };
      await press();
      expect(mine.map((t) => t.readyState)).toEqual(['ended']);
      expect(own.localStream.getTracks()).toEqual([]);
      expect(on()).toBe(false);
      expect(snap.notice).toBe(`Could not turn on the ${what}: ${how === 'LiveKit refuses it' ? 'no permission' : 'the connection to the call has changed'}`);
      told(false);
      if (how === 'LiveKit refuses it') expect(unpublish).toHaveBeenCalledWith(mine[0]);
      own.publishToRelay = real;
      Object.assign(ctrl, { livekitRoom: relay() });
      await press(); // it can be tried again
      expect(publish).toHaveBeenLastCalledWith(mine[1], { source: what });
      expect(on()).toBe(true);
      expect(snap.notice).toBe('');
      told(true);
    });

    it('follows what happened before the refusal: turned off, on again, or the call over', async () => {
      publish.mockImplementationOnce(async () => {
        await press();
        if (what === 'camera') await press();
        throw new Error('no permission');
      });
      await press();
      if (what === 'camera') { // turned on again meanwhile: the new one stays
        expect(mine.map((t) => t.readyState)).toEqual(['ended', 'live']);
        expect(snap).toMatchObject({ video: true, notice: '' });
      } else {
        expect(mine.map((t) => t.readyState)).toEqual(['ended']); // unheard, so the next press asks again
        expect(snap.audio).toBe(false);
      }
      publish.mockImplementationOnce(async () => { ctrl.dispose(); media.mockClear(); throw new Error('gone'); });
      if (what === 'camera') await press();
      await press();
      expect(mine.at(-1)!.readyState).toBe('ended');
      expect(media).not.toHaveBeenCalled(); // nothing is said about a call that is over
    });
  });

  // Five members with a call server: the camera or screen waits, off, for the move.
  describe.each(['camera', 'screen'])('a %s that needs the call server', (what) => {
    const published = vi.fn(async (_track: Track, _opts: { source: string }) => undefined);
    let connects: boolean;
    const press = () => (what === 'camera' ? ctrl.toggleVideo() : ctrl.toggleScreenShare());
    const move = () => ctrl.handleMigrate({ call_id: 'c', room_id: 'r', epoch: 2, target_mode: 'sfu_livekit', reason: 'video_limit', livekit_url: 'wss://lk.example.test', livekit_token: 't', peers: [] });
    const wanted = (on: boolean) => ['r', 'c', expect.objectContaining({ audio: true, video: on && what === 'camera', screenShare: on && what === 'screen' })];
    const off = () => {
      expect(snap).toMatchObject({ video: false, screenShare: false, audio: true });
      expect([...cameras, ...screens].filter((t) => t.readyState === 'live')).toEqual([]);
      expect(media).toHaveBeenLastCalledWith(...wanted(false));
      expect(sent).toEqual([]);
    };
    let sent: Track[];

    beforeEach(async () => {
      vi.useFakeTimers();
      published.mockClear();
      connects = true;
      sent = [];
      vi.stubGlobal('RTCPeerConnection', class extends Link { addTrack(track: Track) { if (track.kind === 'video') sent.push(track); return super.addTrack(track); } });
      await start(answer(five.map((id) => person(id)), { sfu_available: true }));
      Object.assign(ctrl, { connectLiveKitFor: async () => {
        if (!connects) throw new Error('no');
        Object.assign(ctrl, { livekitRoom: { remoteParticipants: new Map(), localParticipant: { publishTrack: published, unpublishTrack: async () => undefined }, disconnect: async () => undefined } });
      } });
      await press();
    });

    it('turns on once the call has moved', async () => {
      expect(snap).toMatchObject({ video: false, screenShare: false, notice: videoWaitsText(what === 'screen') });
      expect(cameras).toEqual([]);
      expect(sent).toEqual([]);
      expect(media).toHaveBeenLastCalledWith(...wanted(true));
      await ctrl.toggleAudio(); // another change while it waits asks for the same
      expect(media).toHaveBeenLastCalledWith('r', 'c', expect.objectContaining({ audio: false, video: what === 'camera', screenShare: what === 'screen' }));
      await move();
      expect(published).toHaveBeenCalledExactlyOnceWith((what === 'camera' ? cameras : screens)[0], { source: what === 'camera' ? 'camera' : 'screen_share' });
      expect(snap).toMatchObject({ mode: 'sfu_livekit', video: what === 'camera', screenShare: what === 'screen', notice: '' });
      expect(sent).toEqual([]);
      await vi.advanceTimersByTimeAsync(2 * VIDEO_MOVE_LIMIT_MS);
      expect(snap).toMatchObject({ video: what === 'camera', screenShare: what === 'screen', notice: '' });
    });

    it.each(['the server says no', 'nothing comes', 'the connection fails', 'the connection was lost meanwhile'])('stays off when %s', async (how) => {
      if (how === 'the server says no') {
        await ctrl.handleMigrate({ call_id: 'c', room_id: 'r', epoch: 3, target_mode: 'p2p_mesh', reason: 'video_refused', peers: [] });
      } else if (how === 'nothing comes') {
        await vi.advanceTimersByTimeAsync(VIDEO_MOVE_LIMIT_MS);
      } else if (how === 'the connection fails') {
        connects = false;
        await move();
      } else {
        rejoin.mockResolvedValue(answer(five.map((id) => person(id)), { sfu_available: true }));
        await (ctrl as unknown as { recoverRoom(): Promise<void> }).recoverRoom();
        expect(rejoin).toHaveBeenLastCalledWith(expect.objectContaining({ video: false, screenShare: false }));
        media(...wanted(false)); // the join said it
      }
      expect(snap.notice).toBe(how === 'the connection fails' ? 'Relay handoff failed: no' : VIDEO_STAYS_OFF);
      off();
      await press(); // it can be tried again
      expect(media).toHaveBeenLastCalledWith(...wanted(true));
    });

    it('is taken back with a second press, or by ending the share', async () => {
      if (what === 'screen') screens[0].onended!();
      else await press();
      expect(snap.notice).toBe('');
      off();
      await press();
      await press();
      off();
    });

    it('stays off when the request cannot be sent, and ends with the call', async () => {
      await press();
      media.mockReturnValue(false);
      await press();
      expect(snap.notice).toBe(VIDEO_STAYS_OFF);
      off();
      media.mockReturnValue(true);
      await press();
      ctrl.dispose();
      expect([...cameras, ...screens].filter((t) => t.readyState === 'live')).toEqual([]);
    });
  });
});
