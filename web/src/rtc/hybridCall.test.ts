import { afterEach, beforeEach, describe, expect, it, vi } from 'vitest';
import type { ChatSocket } from '../chat/client';
import { parseCallJoinResponse, parseWsEvent, type CallJoinResponse } from '../chat/types';
import { ASKING_AGAIN_MS, ASKING_LIMIT_MS, HybridCallController, CALL_LOST, LOST_GRACE_MS, type HybridCallSnapshot } from './hybridCall';

const { mockRoomInstances, mockDisconnect, mockPublishTrack, mockConnect, mockSetE2EE } = vi.hoisted(() => ({
  mockRoomInstances: [] as Array<{ on: ReturnType<typeof vi.fn>; localParticipant: { videoTrackPublications: Map<string, unknown> }; opts: { encryption?: { keyProvider: { set: Array<[unknown, string, number]>; videoSenders(): unknown[] } } } }>,
  mockDisconnect: vi.fn(),
  mockPublishTrack: vi.fn(),
  mockConnect: vi.fn(),
  mockSetE2EE: vi.fn(),
}));

vi.mock('livekit-client', () => {
  class MockRoom {
    remoteParticipants = new Map();
    localParticipant = {
      publishTrack: mockPublishTrack,
      unpublishTrack: vi.fn().mockResolvedValue(undefined),
      trackPublications: new Map(),
      videoTrackPublications: new Map<string, unknown>(),
    };
    constructor(opts: (typeof mockRoomInstances)[number]['opts']) {
      mockRoomInstances.push({ opts, on: this.on, localParticipant: this.localParticipant });
    }
    on = vi.fn();
    connect = mockConnect;
    disconnect = mockDisconnect;
    setE2EEEnabled = mockSetE2EE;
  }
  // The keys our provider hands LiveKit, by identity and index.
  class BaseKeyProvider {
    set: Array<[unknown, string, number]> = [];
    constructor(public options: unknown) {}
    protected onSetEncryptionKey(key: unknown, id: string, index: number) { this.set.push([key, id, index]); }
    getKeys(): unknown[] { return ['stored']; }
  }
  return {
    BaseKeyProvider,
    Room: MockRoom,
    RoomEvent: {
      TrackSubscribed: 'trackSubscribed',
      TrackUnsubscribed: 'trackUnsubscribed',
      ParticipantDisconnected: 'participantDisconnected',
      Disconnected: 'disconnected',
    },
    Track: {
      Source: {
        Microphone: 'microphone',
        Camera: 'camera',
        ScreenShare: 'screen_share',
      },
    },
  };
});

function makeFakeTrack(kind: 'audio' | 'video'): MediaStreamTrack {
  const track = {
    id: `${kind}_${Math.random().toString(36).slice(2)}`,
    kind,
    enabled: true,
    readyState: 'live' as MediaStreamTrackState,
    stop: vi.fn(() => {
      track.readyState = 'ended';
    }),
    onended: null as (() => void) | null,
  };
  return track as unknown as MediaStreamTrack;
}

function makeFakeStream(tracks: MediaStreamTrack[]): MediaStream {
  const list = [...tracks];
  return {
    id: `stream_${Math.random().toString(36).slice(2)}`,
    getTracks: () => [...list],
    getAudioTracks: () => list.filter((t) => t.kind === 'audio'),
    getVideoTracks: () => list.filter((t) => t.kind === 'video'),
    getTrackById: (id: string) => list.find((t) => t.id === id) ?? null,
    addTrack: (t: MediaStreamTrack) => {
      list.push(t);
    },
    removeTrack: (t: MediaStreamTrack) => {
      const idx = list.indexOf(t);
      if (idx >= 0) list.splice(idx, 1);
    },
    addEventListener: vi.fn(),
  } as unknown as MediaStream;
}

describe('HybridCallController SFU/P2P handoff', () => {
  const origMediaDevices = navigator.mediaDevices;

  beforeEach(() => {
    mockRoomInstances.length = 0;
    mockDisconnect.mockReset().mockResolvedValue(undefined);
    mockPublishTrack.mockReset().mockResolvedValue(undefined);
    mockConnect.mockReset().mockResolvedValue(undefined);
  });

  afterEach(() => {
    Object.defineProperty(navigator, 'mediaDevices', {
      value: origMediaDevices,
      configurable: true,
    });
    vi.restoreAllMocks();
    vi.unstubAllGlobals();
    vi.useRealTimers();
  });

  describe('a call server that is gone', () => {
    const relayed: CallJoinResponse = { call_id: 'c', room_id: 'r', peer_id: 'p1', mode: 'sfu_livekit', epoch: 1, sfu_sticky: false,
      ice_servers: [], livekit_url: 'wss://lk.example.test', livekit_token: 'tok', peers: [] };
    const call = () => {
      Object.defineProperty(navigator, 'mediaDevices', { value: { getUserMedia: vi.fn().mockResolvedValue(makeFakeStream([makeFakeTrack('audio'), makeFakeTrack('video')])) }, configurable: true });
      const lost = vi.fn();
      const onChange = vi.fn();
      const ctrl = new HybridCallController({ localUserId: 'u1', localDisplayName: 'Alice', isGuest: true, socket: () => null, onLost: lost, onChange });
      return { ctrl, lost, onChange, started: ctrl.start(relayed, { audio: true, video: true, protectIp: false }) };
    };
    const dropped = () => (mockRoomInstances.at(-1)!.on.mock.calls.find(([e]) => e === 'disconnected')![1] as () => void)();

    it('ends the call once LiveKit gives up on the connection', async () => {
      const { lost, onChange, started } = call();
      await started;
      vi.useFakeTimers();
      dropped();
      await vi.advanceTimersByTimeAsync(LOST_GRACE_MS - 1);
      expect(lost).not.toHaveBeenCalled();
      await vi.advanceTimersByTimeAsync(1);
      expect(lost).toHaveBeenCalledExactlyOnceWith(true, CALL_LOST); // the camera was on
      onChange.mockClear();
      await vi.advanceTimersByTimeAsync(60_000);
      expect(onChange).not.toHaveBeenCalled();
    });

    it('keeps a call that moves on to direct links or a new connection', async () => {
      const direct = call();
      await direct.started;
      vi.useFakeTimers();
      dropped();
      await direct.ctrl.handleMigrate({ call_id: 'c', room_id: 'r', epoch: 2, target_mode: 'p2p_mesh' });
      await vi.advanceTimersByTimeAsync(LOST_GRACE_MS);
      expect(direct.lost).not.toHaveBeenCalled();
      direct.ctrl.dispose();
      vi.useRealTimers();
      const again = call();
      await again.started;
      // A hosted call takes a new connection from its room socket's migration.
      (again.ctrl as unknown as { roomSocket: unknown }).roomSocket = { sendCallMigrated: vi.fn(), sendCallMedia: vi.fn(), close: vi.fn() };
      vi.useFakeTimers();
      dropped();
      await again.ctrl.handleMigrate({ call_id: 'c', room_id: 'r', epoch: 2, target_mode: 'sfu_livekit', livekit_url: 'wss://lk.example.test', livekit_token: 'tok2' });
      expect(mockConnect).toHaveBeenLastCalledWith('wss://lk.example.test', 'tok2');
      await vi.advanceTimersByTimeAsync(LOST_GRACE_MS);
      expect(again.lost).not.toHaveBeenCalled();
      expect(again.onChange.mock.lastCall![0]).toMatchObject({ mode: 'sfu_livekit' });
      again.ctrl.dispose();
    });

    it('ends a call whose first connection fails, instead of showing it as running', async () => {
      mockConnect.mockRejectedValueOnce(new Error('could not establish signal connection'));
      const { lost, started } = call();
      await started;
      expect(lost).toHaveBeenCalledOnce();
    });

    it('keeps the direct links when moving to the call server fails', async () => {
      const { ctrl, lost, onChange, started } = call();
      await started;
      await ctrl.handleMigrate({ call_id: 'c', room_id: 'r', epoch: 2, target_mode: 'p2p_mesh' });
      mockConnect.mockRejectedValueOnce(new Error('no route'));
      await ctrl.handleMigrate({ call_id: 'c', room_id: 'r', epoch: 3, target_mode: 'sfu_livekit', livekit_url: 'wss://lk.example.test', livekit_token: 'tok' });
      expect(lost).not.toHaveBeenCalled();
      expect(onChange.mock.lastCall![0]).toMatchObject({ mode: 'p2p_mesh', notice: 'Relay handoff failed: no route' });
      ctrl.dispose();
    });
  });

  it('keeps local mic/camera tracks live when stepping down from LiveKit SFU to P2P', async () => {
    const audioTrack = makeFakeTrack('audio');
    const videoTrack = makeFakeTrack('video');
    const stream = makeFakeStream([audioTrack, videoTrack]);

    Object.defineProperty(navigator, 'mediaDevices', {
      value: { getUserMedia: vi.fn().mockResolvedValue(stream) },
      configurable: true,
    });

    const sendCallMigrated = vi.fn();
    const socket = {
      sendCallMigrated,
      sendCallMedia: vi.fn(),
      sendCallSignal: vi.fn(),
      sendCallICEFailed: vi.fn(),
      sendCallLinkFailed: vi.fn(),
    } as unknown as ChatSocket;

    const ctrl = new HybridCallController({
      localUserId: 'u1',
      localDisplayName: 'Alice',
      isGuest: false,
      socket: () => socket,
      onChange: () => undefined,
    });

    await ctrl.start(
      {
        call_id: 'call_1',
        room_id: 'room_1',
        peer_id: 'peer_1',
        mode: 'sfu_livekit',
        epoch: 1,
        sfu_sticky: false,
        ice_servers: [],
        livekit_url: 'wss://lk.example.test',
        livekit_token: 'tok_1',
        peers: [
          {
            peer_id: 'peer_1',
            user_id: 'u1',
            display_name: 'Alice',
            is_guest: false,
            audio: true,
            video: true,
            screen_share: false,
            protect_ip: false,
            joined_at: 1,
          },
        ],
      },
      { audio: true, video: true, protectIp: false },
    );

    expect(mockRoomInstances).toHaveLength(1);
    expect(mockRoomInstances[0].opts).toMatchObject({
      adaptiveStream: false,
      stopLocalTrackOnUnpublish: false,
    });
    expect(mockPublishTrack).toHaveBeenCalledTimes(2);

    // Step down SFU -> P2P
    await ctrl.handleMigrate({
      call_id: 'call_1',
      room_id: 'room_1',
      epoch: 2,
      target_mode: 'p2p_mesh',
      reason: 'step_down',
    });

    // LiveKit disconnect MUST pass stopTracks = false so shared tracks stay live for P2P.
    expect(mockDisconnect).toHaveBeenCalledWith(false);
    expect(audioTrack.readyState).toBe('live');
    expect(videoTrack.readyState).toBe('live');
    expect(sendCallMigrated).toHaveBeenCalledWith('room_1', 'call_1', 2);

    ctrl.dispose();
  });

  it('rolls back SFU migration and disconnects room if active track publication fails', async () => {
    const audioTrack = makeFakeTrack('audio');
    const stream = makeFakeStream([audioTrack]);

    Object.defineProperty(navigator, 'mediaDevices', {
      value: { getUserMedia: vi.fn().mockResolvedValue(stream) },
      configurable: true,
    });
    mockPublishTrack.mockRejectedValueOnce(new Error('publish rejected'));

    const sendCallMigrated = vi.fn();
    const socket = {
      sendCallMigrated,
      sendCallMedia: vi.fn(),
      sendCallSignal: vi.fn(),
      sendCallICEFailed: vi.fn(),
      sendCallLinkFailed: vi.fn(),
    } as unknown as ChatSocket;

    const snapshots: Array<{ mode: string; notice: string }> = [];
    const ctrl = new HybridCallController({
      localUserId: 'u1',
      localDisplayName: 'Alice',
      isGuest: false,
      socket: () => socket,
      onChange: (snap) => snapshots.push({ mode: snap.mode, notice: snap.notice }),
    });

    await ctrl.start(
      {
        call_id: 'call_2',
        room_id: 'room_2',
        peer_id: 'peer_1',
        mode: 'p2p_mesh',
        epoch: 0,
        sfu_sticky: false,
        ice_servers: [],
        peers: [
          {
            peer_id: 'peer_1',
            user_id: 'u1',
            display_name: 'Alice',
            is_guest: false,
            audio: true,
            video: false,
            screen_share: false,
            protect_ip: false,
            joined_at: 1,
          },
        ],
      },
      { audio: true, video: false, protectIp: false },
    );

    await ctrl.handleMigrate({
      call_id: 'call_2',
      room_id: 'room_2',
      epoch: 1,
      target_mode: 'sfu_livekit',
      livekit_url: 'wss://lk.example.test',
      livekit_token: 'tok_2',
    });

    // Must remain on P2P, disconnect the half-built LiveKit room with stopTracks=false, and NOT ack migration.
    const latest = snapshots[snapshots.length - 1];
    expect(latest.mode).toBe('p2p_mesh');
    expect(latest.notice).toContain('publish rejected');
    expect(mockDisconnect).toHaveBeenCalledWith(false);
    expect(sendCallMigrated).not.toHaveBeenCalled();
    expect(audioTrack.readyState).toBe('live');

    ctrl.dispose();
  });
  it.each(['normal', 'step-down', 'overlap', 'recovery-overlap', 'dispose'])('keeps room signaling ordered and rebinds media after owner recovery (%s)', async (scenario) => {
    const stepDown = scenario === 'step-down';
    vi.useFakeTimers();
    class WireSocket {
      static OPEN = 1;
      static instances: WireSocket[] = [];
      readyState = 0;
      onopen: (() => void) | null = null;
      onclose: (() => void) | null = null;
      onerror: (() => void) | null = null;
      onmessage: ((event: { data: string }) => void) | null = null;
      sent: string[] = [];
      constructor(readonly url: string) { WireSocket.instances.push(this); }
      open() { this.readyState = 1; this.onopen?.(); }
      emit(value: unknown) { this.onmessage?.({ data: JSON.stringify(value) }); }
      send(value: string) { this.sent.push(value); }
      close() { this.readyState = 3; this.onclose?.(); }
    }
    vi.stubGlobal('WebSocket', WireSocket);
    const audio = makeFakeTrack('audio');
    Object.defineProperty(navigator, 'mediaDevices', {
      value: { getUserMedia: vi.fn().mockResolvedValue(makeFakeStream([audio])) }, configurable: true,
    });
    const response: CallJoinResponse = {
      call_id: 'call_owned', room_id: 'room_owned', peer_id: 'peer_old',
      call_ws_path: '/api/v1/rooms/room_owned/calls/ws', mode: 'sfu_livekit', epoch: 1,
      sfu_sticky: true, ice_servers: [], livekit_url: 'wss://lk.example.test', livekit_token: 'initial', peers: [],
    };
    const rejoin = vi.fn().mockResolvedValue(response);
    const globalMedia = vi.fn();
    const onEnded = vi.fn();
    const global = { sendCallMedia: globalMedia } as unknown as ChatSocket;
    const controller = new HybridCallController({ localUserId: 'alice', localDisplayName: 'Alice', isGuest: false,
      socket: () => global, rejoin, onEnded, onChange: () => undefined });
    const started = controller.start(response, { audio: true, video: false, protectIp: true });
    await Promise.resolve(); // Initial media setup starts on the controller's transition queue.
    const wire = WireSocket.instances[0];
    expect(wire.url).toContain(response.call_ws_path);
    wire.open();
    expect(rejoin).not.toHaveBeenCalled(); // Wait for authenticated hello, not only TCP open.
    wire.emit({ t: 'hello' });
    await started;
    expect(controller.isRoomRouted()).toBe(true);
    await controller.toggleAudio();
    expect(globalMedia).not.toHaveBeenCalled();
    expect(wire.sent.map((raw) => JSON.parse(raw))).toContainEqual(expect.objectContaining({ t: 'call.media', room: 'room_owned', audio: false }));
    if (scenario === 'overlap' || scenario === 'recovery-overlap' || scenario === 'dispose') {
      let releaseDisconnect: () => void = () => undefined;
      let markEntered: () => void = () => undefined;
      const disconnect = new Promise<void>((resolve) => { releaseDisconnect = resolve; });
      const entered = new Promise<void>((resolve) => { markEntered = resolve; });
      mockDisconnect.mockImplementationOnce(() => { markEntered(); return disconnect; });
      const older = controller.handleMigrate({ call_id: response.call_id, room_id: response.room_id, epoch: 2,
        target_mode: 'sfu_livekit', livekit_url: response.livekit_url, livekit_token: 'replacement' });
      await entered;
      if (scenario === 'recovery-overlap') {
        rejoin.mockResolvedValue({ ...response, epoch: 4, livekit_token: 'recovered' });
        wire.close();
        await vi.advanceTimersByTimeAsync(1400);
        const recovered = WireSocket.instances[1];
        recovered.open(); recovered.emit({ t: 'hello' });
        await vi.advanceTimersByTimeAsync(0);
        releaseDisconnect();
        await older;
        await vi.advanceTimersByTimeAsync(0);
        expect(mockConnect).toHaveBeenLastCalledWith(response.livekit_url, 'recovered');
        expect(audio.readyState).toBe('live');
        controller.dispose();
        return;
      }
      const newer = controller.handleMigrate({ call_id: response.call_id, room_id: response.room_id, epoch: 3,
        target_mode: 'sfu_livekit', livekit_url: response.livekit_url, livekit_token: 'newest' });
      if (scenario === 'dispose') controller.dispose();
      // Let a competing handler finish while the older disconnect remains explicitly paused.
      await vi.advanceTimersByTimeAsync(0);
      releaseDisconnect();
      await Promise.all([older, newer]);
      if (scenario === 'dispose') {
        expect(mockConnect).toHaveBeenCalledTimes(1);
        expect(audio.readyState).toBe('ended');
        return;
      }
      expect(mockConnect).toHaveBeenLastCalledWith(response.livekit_url, 'newest');
    } else {
      await controller.handleMigrate({ call_id: response.call_id, room_id: response.room_id, epoch: 2,
        target_mode: 'sfu_livekit', livekit_url: response.livekit_url, livekit_token: 'replacement' });
      expect(mockConnect).toHaveBeenLastCalledWith(response.livekit_url, 'replacement');
    }
    const calls = mockConnect.mock.calls.length;
    await controller.handleMigrate({ call_id: response.call_id, room_id: response.room_id, epoch: 1,
      target_mode: 'sfu_livekit', livekit_url: response.livekit_url, livekit_token: 'stale' });
    expect(mockConnect).toHaveBeenCalledTimes(calls);
    if (stepDown) {
      await controller.handleMigrate({ call_id: response.call_id, room_id: response.room_id,
        epoch: 3, target_mode: 'p2p_mesh' });
      // A newer P2P epoch remains authoritative even when no media transition is needed.
      await controller.handleMigrate({ call_id: response.call_id, room_id: response.room_id,
        epoch: 4, target_mode: 'p2p_mesh' });
      for (const epoch of [2, 3]) {
        await controller.handleMigrate({ call_id: response.call_id, room_id: response.room_id, epoch,
          target_mode: 'sfu_livekit', livekit_url: response.livekit_url, livekit_token: 'retired' });
        expect(mockConnect).toHaveBeenCalledTimes(calls);
      }
    }
    rejoin.mockResolvedValue({ ...response, epoch: 5, peer_id: 'peer_recovered', livekit_token: 'recovered' });
    wire.close();
    await vi.advanceTimersByTimeAsync(1400);
    const recovered = WireSocket.instances[1];
    recovered.open(); recovered.emit({ t: 'hello' });
    await vi.advanceTimersByTimeAsync(0);
    expect(rejoin).toHaveBeenLastCalledWith({ audio: false, video: false, screenShare: false, protectIp: !stepDown });
    expect(mockConnect).toHaveBeenLastCalledWith(response.livekit_url, 'recovered');
    expect(audio.readyState).toBe('live');
    recovered.emit({ t: 'room.closed', room: 'room_owned', d: {} });
    await vi.advanceTimersByTimeAsync(0);
    expect(onEnded).toHaveBeenCalledTimes(1);
    controller.dispose();
    expect(recovered.readyState).toBe(3);
    expect(audio.readyState).toBe('ended');
  });

  // The server closes a call socket with 1013 "unavailable" when it cannot serve the session for
  // now (and takes the call's seats): the call ends through onUnavailable, or as ended without
  // it. A 1013 for overload only reconnects the socket: the call and its media stay.
  it.each([
    [true, 'unavailable'], [false, 'unavailable'], [true, 'call dispatch overloaded'],
  ])('ends the call only when its socket closes as unavailable (onUnavailable %s, reason %s)', async (withHandler, reason) => {
    vi.useFakeTimers();
    class WireSocket {
      static instances: WireSocket[] = [];
      readyState = 0;
      onopen: (() => void) | null = null;
      onclose: ((ev: { code: number; reason: string }) => void) | null = null;
      onerror: (() => void) | null = null;
      onmessage: ((event: { data: string }) => void) | null = null;
      constructor(readonly url: string) { WireSocket.instances.push(this); }
      open() { this.readyState = 1; this.onopen?.(); }
      emit(value: unknown) { this.onmessage?.({ data: JSON.stringify(value) }); }
      send() {}
      close(code = 1000, reason = '') { this.readyState = 3; this.onclose?.({ code, reason }); }
    }
    vi.stubGlobal('WebSocket', WireSocket);
    const audio = makeFakeTrack('audio');
    Object.defineProperty(navigator, 'mediaDevices', {
      value: { getUserMedia: vi.fn().mockResolvedValue(makeFakeStream([audio])) }, configurable: true,
    });
    const response: CallJoinResponse = {
      call_id: 'call_owned', room_id: 'room_owned', peer_id: 'peer_old',
      call_ws_path: '/api/v1/rooms/room_owned/calls/ws', mode: 'sfu_livekit', epoch: 1,
      sfu_sticky: true, ice_servers: [], livekit_url: 'wss://lk.example.test', livekit_token: 'initial', peers: [],
    };
    const onEnded = vi.fn();
    const onUnavailable = vi.fn();
    const onKeyFailure = vi.fn();
    const controller = new HybridCallController({ localUserId: 'alice', localDisplayName: 'Alice', isGuest: false,
      socket: () => ({ sendCallMedia: vi.fn() }) as unknown as ChatSocket, rejoin: vi.fn().mockResolvedValue(response),
      onEnded, onKeyFailure, ...(withHandler ? { onUnavailable } : {}), onChange: () => undefined });
    const started = controller.start(response, { audio: true, video: false, protectIp: true });
    await Promise.resolve();
    const wire = WireSocket.instances[0];
    wire.open();
    wire.emit({ t: 'hello' });
    await started;
    wire.close(1013, reason); // no `unavailable` event: the close alone carries it
    await vi.advanceTimersByTimeAsync(0);
    if (reason !== 'unavailable') {
      expect(onUnavailable).not.toHaveBeenCalled();
      expect(onEnded).not.toHaveBeenCalled();
      expect(audio.readyState).toBe('live');
      await vi.advanceTimersByTimeAsync(20_000);
      expect(WireSocket.instances.length).toBeGreaterThan(1); // it reconnects
      expect(onEnded).not.toHaveBeenCalled();
      controller.dispose();
      return;
    }
    if (withHandler) {
      expect(onUnavailable).toHaveBeenCalledTimes(1);
      expect(onEnded).not.toHaveBeenCalled();
      controller.dispose();
    } else {
      expect(onEnded).toHaveBeenCalledTimes(1);
      expect(audio.readyState).toBe('ended');
    }
    expect(onKeyFailure).not.toHaveBeenCalled();
    await vi.advanceTimersByTimeAsync(20_000);
    expect(WireSocket.instances).toHaveLength(1); // the ended call does not reconnect its socket
  });

  it.each(['same-seat', 'replacement-seat', 'refused', 'unanswered-offerer', 'healthy-offerer'])('recovers P2P signaling without silently dropping media (%s)', async (scenario) => {
    vi.useFakeTimers();
    const isOfferer = scenario.endsWith('offerer');
    class WireSocket {
      static OPEN = 1;
      static instances: WireSocket[] = [];
      readyState = 0;
      onopen: (() => void) | null = null;
      onclose: (() => void) | null = null;
      onmessage: ((event: { data: string }) => void) | null = null;
      constructor() { WireSocket.instances.push(this); }
      open() { this.readyState = 1; this.onopen?.(); }
      emit(value: unknown) { this.onmessage?.({ data: JSON.stringify(value) }); }
      sent: string[] = [];
      send(value: string) { this.sent.push(value); }
      close() { this.readyState = 3; this.onclose?.(); }
    }
    class PeerConnection {
      static instances: PeerConnection[] = [];
      connectionState = 'connected';
      remoteDescription: RTCSessionDescriptionInit | null = null;
      localDescription: RTCSessionDescriptionInit | null = null;
      createOffer = vi.fn(async () => ({ type: 'offer' as const, sdp: 'unanswered offer' }));
      setLocalDescription = vi.fn(async (description: RTCSessionDescriptionInit) => { this.localDescription = description; });
      close = vi.fn();
      constructor() { PeerConnection.instances.push(this); }
    }
    class EmptyStream {
      getTracks() { return []; }
      getAudioTracks() { return []; }
      getVideoTracks() { return []; }
    }
    vi.stubGlobal('WebSocket', WireSocket);
    vi.stubGlobal('RTCPeerConnection', PeerConnection);
    vi.stubGlobal('MediaStream', EmptyStream);
    const self = { peer_id: isOfferer ? 'a-offerer' : 'z-answerer', user_id: 'local', display_name: 'Local', is_guest: false,
      audio: false, video: false, screen_share: false, protect_ip: false, joined_at: 1 };
    const remote = { ...self, peer_id: isOfferer ? 'z-answerer' : 'a-offerer', user_id: 'remote' };
    const response: CallJoinResponse = { call_id: 'c', room_id: 'r', peer_id: self.peer_id, mode: 'p2p_mesh',
      call_ws_path: '/api/v1/rooms/r/calls/ws', epoch: 1, sfu_sticky: false, ice_servers: [], peers: [self, remote] };
    const rejoin = vi.fn().mockResolvedValue(response);
    const snapshots: Array<{ notice: string }> = [];
    const lost = vi.fn();
    const controller = new HybridCallController({ localUserId: 'local', localDisplayName: 'Local', isGuest: false,
      socket: () => null, rejoin, onLost: lost, onChange: (snapshot) => snapshots.push(snapshot) });
    const started = controller.start(response, { audio: false, video: false, protectIp: false });
    await Promise.resolve();
    const first = WireSocket.instances[0];
    first.open(); first.emit({ t: 'hello' });
    await started;
    await vi.advanceTimersByTimeAsync(0);
    const connection = PeerConnection.instances[0];
    if (scenario === 'healthy-offerer') connection.remoteDescription = { type: 'answer', sdp: 'already connected' };
    expect(PeerConnection.instances).toHaveLength(1);
    if (scenario === 'replacement-seat') rejoin.mockResolvedValue({ ...response, peer_id: 'zz-replacement' });
    if (scenario === 'refused') rejoin.mockRejectedValue(new Error('seat refused'));
    first.close();
    await vi.advanceTimersByTimeAsync(1400);
    const recovered = WireSocket.instances[1];
    recovered.open(); recovered.emit({ t: 'hello' });
    await vi.advanceTimersByTimeAsync(0);
    expect(rejoin).toHaveBeenCalledTimes(2);
    if (scenario === 'same-seat' || isOfferer) {
      expect(connection.close).not.toHaveBeenCalled();
      expect(PeerConnection.instances).toHaveLength(1);
      expect(snapshots.at(-1)?.notice).toBe('');
      if (scenario === 'healthy-offerer') expect(recovered.sent.map((raw) => JSON.parse(raw)).filter((frame) => frame.kind === 'offer')).toHaveLength(0);
      if (scenario === 'unanswered-offerer') expect(recovered.sent.map((raw) => JSON.parse(raw))).toContainEqual(expect.objectContaining({ t: 'call.signal', kind: 'offer' }));
    } else {
      expect(connection.close).toHaveBeenCalledTimes(1);
      if (scenario === 'refused') expect(lost).toHaveBeenCalledExactlyOnceWith(false, CALL_LOST); // not shown as running
      else expect(PeerConnection.instances).toHaveLength(2);
    }
    controller.dispose();
  });

  it('resends an unanswered offer when the new participant signaling socket becomes ready', async () => {
    vi.useFakeTimers();
    class PeerConnection {
      localDescription: RTCSessionDescriptionInit | null = null;
      remoteDescription = null;
      createOffer = vi.fn(async () => ({ type: 'offer' as const, sdp: 'gathered offer' }));
      setLocalDescription = vi.fn(async (description: RTCSessionDescriptionInit) => { this.localDescription = description; });
      close = vi.fn();
      static instances: PeerConnection[] = [];
      constructor() { PeerConnection.instances.push(this); }
    }
    class EmptyStream { getTracks() { return []; } getAudioTracks() { return []; } getVideoTracks() { return []; } }
    vi.stubGlobal('RTCPeerConnection', PeerConnection);
    vi.stubGlobal('MediaStream', EmptyStream);
    const sendCallSignal = vi.fn();
    const socket = { sendCallSignal, sendCallMigrated: vi.fn() } as unknown as ChatSocket;
    const self = { peer_id: 'a-offerer', user_id: 'local', display_name: 'Local', is_guest: false,
      audio: false, video: false, screen_share: false, protect_ip: false, joined_at: 1 };
    const remote = { ...self, peer_id: 'z-answerer', user_id: 'remote' };
    const controller = new HybridCallController({ localUserId: 'local', localDisplayName: 'Local', isGuest: false,
      socket: () => socket, onChange: () => undefined });
    await controller.start({ call_id: 'c', room_id: 'r', peer_id: self.peer_id, mode: 'p2p_mesh',
      epoch: 1, sfu_sticky: false, ice_servers: [], peers: [self, remote] }, { audio: false, video: false, protectIp: false });
    await vi.advanceTimersByTimeAsync(0);
    expect(sendCallSignal).toHaveBeenCalledTimes(1); // Lost before the answerer socket existed.
    const event = parseWsEvent({ t: 'call.migrate', room: 'r', d: { call_id: 'c', room_id: 'r', target_mode: 'p2p_mesh', epoch: 1,
      reason: 'peer_signaling_ready', peers: [remote] } });
    if (event?.kind !== 'call.migrate') throw new Error('readiness event rejected');
    await controller.handleMigrate(event.migrate);
    expect(sendCallSignal).toHaveBeenCalledTimes(2);
    expect(sendCallSignal).toHaveBeenLastCalledWith('r', 'c', remote.peer_id, 'offer', expect.objectContaining({ sdp: 'gathered offer' }));
    expect(PeerConnection.instances).toHaveLength(1);
    controller.handleCallState({ call_id: 'c', room_id: 'r', mode: 'p2p_mesh', epoch: 1, sfu_sticky: false, peers: [self] });
    await controller.handleMigrate(event.migrate);
    expect(sendCallSignal).toHaveBeenCalledTimes(2);
    expect(PeerConnection.instances).toHaveLength(1); // A stale ready notice cannot recreate the removed peer.
    controller.dispose();
  });

  it('queues early offers and rosters until initial identity and microphone are ready', async () => {
    vi.useFakeTimers();
    class WireSocket {
      static OPEN = 1;
      static instances: WireSocket[] = [];
      readyState = 0;
      onopen: (() => void) | null = null;
      onclose: (() => void) | null = null;
      onmessage: ((event: { data: string }) => void) | null = null;
      sent: string[] = [];
      constructor() { WireSocket.instances.push(this); }
      open() { this.readyState = 1; this.onopen?.(); }
      emit(value: unknown) { this.onmessage?.({ data: JSON.stringify(value) }); }
      send(value: string) { this.sent.push(value); }
      close() { this.readyState = 3; this.onclose?.(); }
    }
    class PeerConnection {
      static instances: PeerConnection[] = [];
      signalingState = 'stable';
      remoteDescription: RTCSessionDescriptionInit | null = null;
      localDescription: RTCSessionDescriptionInit | null = null;
      tracks: MediaStreamTrack[] = [];
      addTrack(track: MediaStreamTrack) { this.tracks.push(track); return { track }; }
      setRemoteDescription = vi.fn(async (description: RTCSessionDescriptionInit) => { this.remoteDescription = description; });
      setLocalDescription = vi.fn(async (description: RTCSessionDescriptionInit) => { this.localDescription = description; });
      createAnswer = vi.fn(async () => ({ type: 'answer' as const, sdp: 'answer with microphone' }));
      close = vi.fn();
      constructor() { PeerConnection.instances.push(this); }
    }
    vi.stubGlobal('WebSocket', WireSocket);
    vi.stubGlobal('RTCPeerConnection', PeerConnection);
    vi.stubGlobal('MediaStream', class { getTracks() { return []; } getVideoTracks() { return []; } getAudioTracks() { return []; } });
    vi.stubGlobal('RTCSessionDescription', class {
      type: RTCSdpType; sdp?: string;
      constructor(value: RTCSessionDescriptionInit) { this.type = value.type; this.sdp = value.sdp; }
    });
    let releaseMicrophone: (stream: MediaStream) => void = () => undefined;
    const microphone = new Promise<MediaStream>((resolve) => { releaseMicrophone = resolve; });
    Object.defineProperty(navigator, 'mediaDevices', { value: { getUserMedia: vi.fn(() => microphone) }, configurable: true });
    const self = { peer_id: 'z-answerer', user_id: 'local', display_name: 'Local', is_guest: false,
      audio: true, video: false, screen_share: false, protect_ip: false, joined_at: 1 };
    const remote = { ...self, peer_id: 'a-offerer', user_id: 'remote' };
    const response: CallJoinResponse = { call_id: 'c', room_id: 'r', peer_id: self.peer_id, mode: 'p2p_mesh',
      call_ws_path: '/api/v1/rooms/r/calls/ws', epoch: 1, sfu_sticky: false, ice_servers: [], peers: [self, remote] };
    const controller = new HybridCallController({ localUserId: 'local', localDisplayName: 'Local', isGuest: false,
      socket: () => null, rejoin: async () => response, onChange: () => undefined });
    const started = controller.start(response, { audio: true, video: false, protectIp: false });
    await Promise.resolve();
    const wire = WireSocket.instances[0]; wire.open(); wire.emit({ t: 'hello' });
    await vi.advanceTimersByTimeAsync(0);
    wire.emit({ t: 'call.state', room: 'r', d: { ...response, active: true } });
    wire.emit({ t: 'call.signal', room: 'r', d: { call_id: 'c', from_peer_id: remote.peer_id, to_peer_id: self.peer_id,
      kind: 'offer', data: { type: 'offer', sdp: 'early offer' } } });
    await vi.advanceTimersByTimeAsync(0);
    expect(PeerConnection.instances).toHaveLength(0);
    const audio = makeFakeTrack('audio'); releaseMicrophone(makeFakeStream([audio]));
    await started; await vi.advanceTimersByTimeAsync(0);
    expect(PeerConnection.instances).toHaveLength(1);
    expect(PeerConnection.instances[0].tracks).toEqual([audio]);
    expect(wire.sent.map((raw) => JSON.parse(raw))).toContainEqual(expect.objectContaining({ t: 'call.signal', kind: 'answer' }));
    controller.dispose();
  });

  it('answers an offer that arrives during capture with its media, in single mode too', async () => {
    class PeerConnection {
      static instances: PeerConnection[] = [];
      signalingState = 'stable';
      remoteDescription: RTCSessionDescriptionInit | null = null;
      localDescription: RTCSessionDescriptionInit | null = null;
      tracks: MediaStreamTrack[] = [];
      addTrack(track: MediaStreamTrack) { this.tracks.push(track); return { track }; }
      setRemoteDescription = vi.fn(async (d: RTCSessionDescriptionInit) => { this.remoteDescription = d; });
      setLocalDescription = vi.fn(async (d: RTCSessionDescriptionInit) => { this.localDescription = d; });
      createAnswer = vi.fn(async () => ({ type: 'answer' as const, sdp: 'answer' }));
      close = vi.fn();
      constructor() { PeerConnection.instances.push(this); }
    }
    vi.stubGlobal('RTCPeerConnection', PeerConnection);
    vi.stubGlobal('MediaStream', class { getTracks() { return []; } getVideoTracks() { return []; } getAudioTracks() { return []; } });
    vi.stubGlobal('RTCSessionDescription', class { constructor(public value: RTCSessionDescriptionInit) {} });
    let release: (stream: MediaStream) => void = () => undefined;
    const microphone = new Promise<MediaStream>((resolve) => { release = resolve; });
    Object.defineProperty(navigator, 'mediaDevices', { value: { getUserMedia: vi.fn(() => microphone) }, configurable: true });
    const sendCallSignal = vi.fn();
    const self = { peer_id: 'z-answerer', user_id: 'local', display_name: 'Local', is_guest: false,
      audio: true, video: false, screen_share: false, protect_ip: false, joined_at: 1 };
    const remote = { ...self, peer_id: 'a-offerer', user_id: 'remote' };
    const controller = new HybridCallController({ localUserId: 'local', localDisplayName: 'Local', isGuest: false,
      socket: () => ({ sendCallSignal } as unknown as ChatSocket), onChange: () => undefined });
    const started = controller.start({ call_id: 'c', room_id: 'r', peer_id: self.peer_id, mode: 'p2p_mesh',
      epoch: 1, sfu_sticky: false, ice_servers: [], peers: [self, remote] }, { audio: true, video: false, protectIp: false });
    const offer = controller.handleSignal({ call_id: 'c', from: remote.peer_id, to: self.peer_id, kind: 'offer', payload: { type: 'offer', sdp: 'early' } });
    await Promise.resolve();
    expect(PeerConnection.instances).toHaveLength(0);
    const audio = makeFakeTrack('audio'); release(makeFakeStream([audio]));
    await started; await offer;
    expect(PeerConnection.instances).toHaveLength(1);
    expect(PeerConnection.instances[0].tracks).toEqual([audio]);
    expect(sendCallSignal).toHaveBeenCalledWith('r', 'c', remote.peer_id, 'answer', expect.anything());
    controller.dispose();
  });

  it('makes no link from a roster that arrives during capture, so the link carries its media', async () => {
    class PeerConnection {
      static instances: PeerConnection[] = [];
      tracks: MediaStreamTrack[] = [];
      addTrack(track: MediaStreamTrack) { this.tracks.push(track); return { track }; }
      createOffer = vi.fn(async () => ({ type: 'offer' as const, sdp: 'offer' }));
      setLocalDescription = vi.fn(async () => undefined);
      close = vi.fn();
      constructor() { PeerConnection.instances.push(this); }
    }
    vi.stubGlobal('RTCPeerConnection', PeerConnection);
    vi.stubGlobal('MediaStream', class { getTracks() { return []; } getVideoTracks() { return []; } getAudioTracks() { return []; } });
    let release: (stream: MediaStream) => void = () => undefined;
    const microphone = new Promise<MediaStream>((resolve) => { release = resolve; });
    Object.defineProperty(navigator, 'mediaDevices', { value: { getUserMedia: vi.fn(() => microphone) }, configurable: true });
    const self = { peer_id: 'z-local', user_id: 'local', display_name: 'Local', is_guest: false,
      audio: true, video: false, screen_share: false, protect_ip: false, joined_at: 1 };
    const remote = { ...self, peer_id: 'a-remote', user_id: 'remote' };
    const controller = new HybridCallController({ localUserId: 'local', localDisplayName: 'Local', isGuest: false,
      socket: () => null, onChange: () => undefined });
    const started = controller.start({ call_id: 'c', room_id: 'r', peer_id: self.peer_id, mode: 'p2p_mesh',
      epoch: 1, sfu_sticky: false, ice_servers: [], peers: [self] }, { audio: true, video: false, protectIp: false });
    await Promise.resolve();
    controller.handleCallState({ call_id: 'c', room_id: 'r', mode: 'p2p_mesh', epoch: 1, sfu_sticky: false, active: true, peers: [self, remote] });
    expect(PeerConnection.instances).toHaveLength(0);
    const audio = makeFakeTrack('audio'); release(makeFakeStream([audio]));
    await started;
    expect(PeerConnection.instances).toHaveLength(1);
    expect(PeerConnection.instances[0].tracks).toEqual([audio]);
    controller.dispose();
  });

  it('closes an existing P2P connection when the authoritative roster removes that peer', async () => {
    class PeerConnection {
      static instances: PeerConnection[] = [];
      close = vi.fn();
      constructor() { PeerConnection.instances.push(this); }
    }
    class EmptyStream {
      getTracks() { return []; }
      getAudioTracks() { return []; }
      getVideoTracks() { return []; }
    }
    vi.stubGlobal('RTCPeerConnection', PeerConnection);
    vi.stubGlobal('MediaStream', EmptyStream);
    const self = { peer_id: 'z-local', user_id: 'local', display_name: 'Local', is_guest: false,
      audio: false, video: false, screen_share: false, protect_ip: false, joined_at: 1 };
    const remote = { ...self, peer_id: 'a-remote', user_id: 'remote' };
    const controller = new HybridCallController({ localUserId: 'local', localDisplayName: 'Local',
      isGuest: false, socket: () => null, onChange: () => undefined });
    await controller.start({ call_id: 'c', room_id: 'r', peer_id: self.peer_id, mode: 'p2p_mesh',
      epoch: 1, sfu_sticky: false, ice_servers: [], peers: [self, remote] },
      { audio: false, video: false, protectIp: false });
    expect(PeerConnection.instances).toHaveLength(1);
    controller.handleCallState({ call_id: 'c', room_id: 'r', mode: 'p2p_mesh', epoch: 1,
      sfu_sticky: false, active: true, peers: [self] });
    expect(PeerConnection.instances[0].close).toHaveBeenCalledTimes(1);
    controller.dispose();
  });

  it('refuses a socket path outside the joined room', () => {
    const reply = { call_id: 'c', room_id: 'one', mode: 'p2p_mesh', peers: [], ice_servers: [] };
    expect(() => parseCallJoinResponse({ ...reply, call_ws_path: '/api/v1/rooms/two/calls/ws' })).toThrow('Invalid call socket path');
    expect(() => parseCallJoinResponse({ ...reply, call_ws_path: '//outside.example/steal' })).toThrow('Invalid call socket path');
    expect(parseCallJoinResponse({ ...reply, call_ws_path: '/api/v1/rooms/one/calls/ws' }).call_ws_path).toBe('/api/v1/rooms/one/calls/ws');
  });

});

describe('HybridCallController call encryption (E6)', () => {
  beforeEach(() => {
    mockRoomInstances.length = 0;
    mockDisconnect.mockReset().mockResolvedValue(undefined);
    mockPublishTrack.mockReset().mockResolvedValue(undefined);
    mockConnect.mockReset().mockResolvedValue(undefined);
    mockSetE2EE.mockReset().mockResolvedValue(undefined);
  });

  afterEach(() => {
    vi.unstubAllGlobals();
    vi.useRealTimers();
  });

  function setup(transformThrows = false, answerer = false, legacy = false, onKeyFailure?: (restart: boolean, message: string) => void) {
    const transforms: Array<{ options: unknown }> = [];
    class ScriptTransform {
      constructor(_worker: unknown, public options: unknown) {
        if (transformThrows) throw new Error('no transform');
        transforms.push(this);
      }
    }
    const workers: FakeWorker[] = [];
    class FakeWorker {
      postMessage = vi.fn();
      terminate = vi.fn();
      onerror: ((e: Event) => void) | null = null;
      onmessageerror: ((e: Event) => void) | null = null;
      constructor() { workers.push(this); }
    }
    class PeerConnection {
      static instances: PeerConnection[] = [];
      localDescription: RTCSessionDescriptionInit | null = null;
      remoteDescription = null;
      // A link carrying audio both ways (CallFrames' pipe rule reads these).
      connectionState = 'connected';
      transceiver = { direction: 'sendrecv', currentDirection: 'sendrecv' as string | null,
        sender: { track: { readyState: 'live' }, ...streams('send') } as { transform?: unknown; track: { readyState: string } | null },
        receiver: { track: { kind: 'audio', readyState: 'live' }, ...streams('recv') } as { transform?: { options: { link: number } }; track: { kind: string; readyState: string } },
        setCodecPreferences: vi.fn() };
      getTransceivers() { return [this.transceiver]; }
      createOffer = vi.fn(async () => ({ type: 'offer' as const, sdp: 'offer' }));
      setLocalDescription = vi.fn(async (d: RTCSessionDescriptionInit) => { this.localDescription = d; });
      signalingState = 'stable';
      /** Whether the cipher was on this link when the remote description was applied. */
      guardedAtRemote: boolean[] = [];
      setRemoteDescription = vi.fn(async () => { this.guardedAtRemote.push(!!this.transceiver.sender.transform && !!this.transceiver.receiver.transform); });
      createAnswer = vi.fn(async () => ({ type: 'answer' as const, sdp: 'answer' }));
      close = vi.fn();
      getStats = vi.fn(async () => new Map());
      private readonly listeners = new Set<() => void>();
      addEventListener(type: string, fn: () => void) { if (type === 'connectionstatechange') this.listeners.add(fn); }
      removeEventListener(type: string, fn: () => void) { if (type === 'connectionstatechange') this.listeners.delete(fn); }
      /** Moves the connection to st and tells the listeners, as the browser does. */
      setState(st: string) { this.connectionState = st; for (const fn of [...this.listeners]) fn(); }
      constructor(public config: Record<string, unknown>) { PeerConnection.instances.push(this); }
    }
    // Chromium's older createEncodedStreams, when the browser has no RTCRtpScriptTransform.
    const pipes: { side: string; c: ReadableStreamDefaultController }[] = [];
    const streams = (side: string) => legacy ? { createEncodedStreams: () => ({ readable: new ReadableStream({ start: (c) => { pipes.push({ side, c }); } }), writable: new WritableStream() }) } : {};
    vi.stubGlobal('RTCRtpScriptTransform', legacy ? undefined : ScriptTransform);
    if (legacy) vi.stubGlobal('RTCRtpSender', { prototype: { createEncodedStreams() {} } });
    vi.stubGlobal('Worker', FakeWorker);
    vi.stubGlobal('RTCPeerConnection', PeerConnection);
    vi.stubGlobal('RTCSessionDescription', class { constructor(d: RTCSessionDescriptionInit) { Object.assign(this, d); } });
    vi.stubGlobal('MediaStream', class { getTracks() { return []; } getAudioTracks() { return []; } getVideoTracks() { return []; } });
    const sendCallSignal = vi.fn();
    const socket = { sendCallSignal, sendCallMigrated: vi.fn() } as unknown as ChatSocket;
    const peer = { user_id: 'local', display_name: 'Local', is_guest: false, audio: false, video: false, screen_share: false, protect_ip: false, joined_at: 1 };
    const self = { ...peer, peer_id: 'a-self' };
    const bob = { ...peer, peer_id: 'z-bob', user_id: 'u_bob' };
    const guest = { ...peer, peer_id: 'z-guest', user_id: 'guest_1', is_guest: true };
    const e2ee = { deviceId: 'DEV_LOCAL_1', seal: vi.fn(async () => 'sealed'), open: vi.fn() };
    const snapshots: HybridCallSnapshot[] = [];
    const ended = vi.fn();
    const controller = new HybridCallController({ localUserId: 'local', localDisplayName: 'Local', isGuest: false, e2ee,
      socket: () => socket, onChange: (s) => snapshots.push(s), onEnded: ended, onKeyFailure });
    const response: CallJoinResponse = { call_id: 'c', room_id: 'r', peer_id: 'a-self', mode: 'p2p_mesh',
      epoch: 1, sfu_sticky: false, ice_servers: [], peers: answerer ? [self, { ...peer, peer_id: '0-carol', user_id: 'u_carol' }] : [self, bob, guest] };
    return { controller, response, PeerConnection, transforms, sendCallSignal, snapshots, ended, workers, pipes };
  }

  it('puts every member link behind the frame cipher and asks only members for keys', async () => {
    const t = setup();
    await t.controller.start(t.response, { audio: false, video: false, protectIp: false });
    await new Promise((r) => setTimeout(r, 0));
    // KM-1: no link outside the cipher until the user agrees for this call.
    expect(t.PeerConnection.instances).toHaveLength(1);
    expect(t.snapshots.at(-1)).toMatchObject({ encryption: 'guests', consent: 'guests' });
    expect(t.sendCallSignal.mock.calls.filter((c) => c[3] === 'offer').map((c) => c[2])).toEqual(['z-bob']);
    await t.controller.allowWithoutE2EE();
    expect(t.snapshots.at(-1)?.consent).toBeUndefined();
    const [toBob, toGuest] = t.PeerConnection.instances;
    expect(toBob.transceiver.sender.transform).toMatchObject({ options: { side: 'send', peer: 'z-bob', kind: 'audio' } });
    expect(toBob.transceiver.receiver.transform).toMatchObject({ options: { side: 'recv', peer: 'z-bob', kind: 'audio' } });
    // Guests have no Olm identity yet (E6 PR 2): their link is in transit only, and says so.
    expect(toGuest.transceiver.sender.transform).toBeUndefined();
    expect(t.snapshots.at(-1)?.encryption).toBe('guests');
    const keySignals = t.sendCallSignal.mock.calls.filter((c) => c[3] === 'e2ee_key');
    expect(keySignals).toEqual([['r', 'c', 'z-bob', 'e2ee_key', { v: 1, t: 'device', device_id: 'DEV_LOCAL_1', caps: ['rot2'] }]]);
    expect(t.sendCallSignal.mock.calls.filter((c) => c[3] === 'offer').map((c) => c[2]).sort()).toEqual(['z-bob', 'z-guest']);
    t.controller.dispose();
  });

  // Rotation v2 §1.8 rule 4, §5.1 test 8: if our new key cannot be written where frames are
  // encrypted, the call ends; it never carries on under the old or junk key.
  it('ends the call when the overwrite of our send key fails', async () => {
    const t = setup();
    await t.controller.start(t.response, { audio: false, video: false, protectIp: false });
    await new Promise((r) => setTimeout(r, 20));
    expect(t.ended).not.toHaveBeenCalled();
    const spy = vi.spyOn(crypto.subtle, 'importKey').mockRejectedValue(new Error('provider disposed'));
    try {
      // Bob leaves: the rotation's switch fails.
      t.controller.handleCallState({ call_id: 'c', room_id: 'r', mode: 'p2p_mesh', epoch: 1, sfu_sticky: false, active: true, peers: t.response.peers.filter((p) => p.peer_id !== 'z-bob') });
      await new Promise((r) => setTimeout(r, 20));
      expect(t.ended).toHaveBeenCalledTimes(1);
      const calls = t.sendCallSignal.mock.calls.length;
      t.controller.handleCallState({ call_id: 'c', room_id: 'r', mode: 'p2p_mesh', epoch: 1, sfu_sticky: false, active: true, peers: t.response.peers });
      await new Promise((r) => setTimeout(r, 20));
      expect(t.sendCallSignal.mock.calls.length).toBe(calls);
    } finally {
      spy.mockRestore();
    }
  });

  // A failed frame worker has taken every key with it: the call ends with a message rather than
  // carrying on as end to end with no media. Ending the call normally is no such failure.
  it('ends the call with a message when the frame worker fails, and not after a normal end', async () => {
    const failed = vi.fn();
    const t = setup(false, false, false, failed);
    await t.controller.start(t.response, { audio: false, video: false, protectIp: false });
    const [worker] = t.workers;
    worker.onmessageerror!(new Event('messageerror'));
    expect(failed).toHaveBeenCalledExactlyOnceWith(false, 'Encrypted call media stopped: the call encryption worker failed');
    expect(worker.terminate).toHaveBeenCalled();
    expect(worker.onerror).toBeNull();

    const u = setup(false, false, false, failed);
    await u.controller.start(u.response, { audio: false, video: false, protectIp: false });
    const [w] = u.workers;
    const onerror = w.onerror!;
    u.controller.dispose();
    expect(w.onerror).toBeNull();
    expect(w.onmessageerror).toBeNull();
    onerror(new Event('error'));
    expect(failed).toHaveBeenCalledTimes(1);
  });

  // One rule for both frame paths: a pipe that breaks (the worker reports it with its link) ends
  // the call only if, 2 s later, its sender or receiver is still meant to carry media: the link
  // is connected, the transceiver is wanted and negotiated in that direction, and its track is
  // live. A hang-up, a transceiver turned inactive or an ended track is a normal end, whether
  // before the break or within the grace. A connection that is down then stays pending (below).
  for (const legacy of [false, true]) {
    it(`ends the call when a frame pipe breaks on a link still carrying media, and only then (${legacy ? 'encoded streams' : 'worker'})`, async () => {
      const tick = () => new Promise((r) => setTimeout(r, 0));
      const failed = vi.fn();
      const make = async () => {
        const t = setup(false, false, legacy, failed);
        await t.controller.start(t.response, { audio: false, video: false, protectIp: false });
        await tick();
        const pc = t.PeerConnection.instances[0];
        const worker = t.workers[0] as unknown as { onmessage: ((e: { data: unknown }) => void) | null } | undefined;
        const post = worker?.onmessage;
        const breakRecv = () => legacy
          ? t.pipes.find((p) => p.side === 'recv')!.c.error(new Error('pipe broke'))
          : post!({ data: { pipe: { peer: 'z-bob', kind: 'audio', side: 'recv', link: pc.transceiver.receiver.transform!.options.link } } });
        return { t, pc, breakRecv };
      };
      const inactive = await make();
      inactive.pc.transceiver.currentDirection = 'inactive';
      inactive.breakRecv();
      const down = await make();
      down.pc.connectionState = 'disconnected';
      down.breakRecv();
      const trackEnded = await make();
      trackEnded.pc.transceiver.receiver.track.readyState = 'ended';
      trackEnded.breakRecv();
      const hungUp = await make();
      hungUp.t.controller.dispose();
      hungUp.breakRecv();
      const settling = await make();
      settling.breakRecv();
      const live = await make();
      live.breakRecv();
      await new Promise((r) => setTimeout(r, 1000));
      expect(failed).not.toHaveBeenCalled(); // not at once: the grace first
      settling.pc.transceiver.direction = 'inactive'; // a renegotiation stopped it meanwhile
      await vi.waitFor(() => expect(failed).toHaveBeenCalledExactlyOnceWith(false, 'Encrypted call media stopped: the call encryption failed'), { timeout: 3000 });
      await new Promise((r) => setTimeout(r, 1500));
      expect(failed).toHaveBeenCalledTimes(1);
      for (const c of [inactive, down, trackEnded, settling, live]) c.t.controller.dispose();
    }, 10_000);
  }

  // A link down at the 2 s check (an ICE restart) keeps the failure pending: when it is connected
  // again and still meant to carry media, the call ends with the reason; when it was retired in
  // between (here: turned inactive, or the peer left and its connection closed), nothing happens.
  for (const legacy of [false, true]) {
    it(`keeps a broken pipe pending across a short disconnect (${legacy ? 'encoded streams' : 'worker'})`, async () => {
      const tick = () => new Promise((r) => setTimeout(r, 0));
      const failed = vi.fn();
      const make = async () => {
        const t = setup(false, false, legacy, failed);
        await t.controller.start(t.response, { audio: false, video: false, protectIp: false });
        await tick();
        const pc = t.PeerConnection.instances[0];
        const post = (t.workers[0] as unknown as { onmessage: ((e: { data: unknown }) => void) | null } | undefined)?.onmessage;
        const breakRecv = () => legacy
          ? t.pipes.find((p) => p.side === 'recv')!.c.error(new Error('pipe broke'))
          : post!({ data: { pipe: { peer: 'z-bob', kind: 'audio', side: 'recv', link: pc.transceiver.receiver.transform!.options.link } } });
        return { t, pc, breakRecv };
      };
      const back = await make();
      const turnedOff = await make();
      const left = await make();
      for (const c of [back, turnedOff, left]) {
        c.pc.setState('disconnected');
        c.breakRecv();
      }
      await new Promise((r) => setTimeout(r, 2300)); // past the grace, still disconnected
      expect(failed).not.toHaveBeenCalled();
      turnedOff.pc.transceiver.currentDirection = 'inactive';
      turnedOff.pc.setState('connected');
      left.t.controller.handleCallState({ call_id: 'c', room_id: 'r', mode: 'p2p_mesh', epoch: 1, sfu_sticky: false, active: true,
        peers: left.t.response.peers.filter((p) => p.peer_id !== 'z-bob') });
      expect(left.pc.close).toHaveBeenCalled();
      left.pc.setState('connected'); // nothing listens any more
      expect(failed).not.toHaveBeenCalled();
      back.pc.setState('connected');
      expect(failed).toHaveBeenCalledExactlyOnceWith(false, 'Encrypted call media stopped: the call encryption failed');
      for (const c of [back, turnedOff, left]) c.t.controller.dispose();
    }, 10_000);
  }

  // A link that never comes back nor is retired ends the call at the limit (not for ever pending).
  it('ends the call when the link of a broken pipe stays down past the limit', async () => {
    const failed = vi.fn();
    const t = setup(false, false, false, failed);
    await t.controller.start(t.response, { audio: false, video: false, protectIp: false });
    await new Promise((r) => setTimeout(r, 0));
    const pc = t.PeerConnection.instances[0];
    const post = (t.workers[0] as unknown as { onmessage: (e: { data: unknown }) => void }).onmessage;
    vi.useFakeTimers();
    try {
      pc.setState('failed');
      post({ data: { pipe: { peer: 'z-bob', kind: 'audio', side: 'recv', link: pc.transceiver.receiver.transform!.options.link } } });
      vi.advanceTimersByTime(59_000);
      expect(failed).not.toHaveBeenCalled();
      vi.advanceTimersByTime(1_000);
      expect(failed).toHaveBeenCalledExactlyOnceWith(false, 'Encrypted call media stopped: the call encryption failed');
    } finally {
      vi.useRealTimers();
      t.controller.dispose();
    }
  });

  // A pipe that broke while its end was not meant to carry media (a camera turned off: no track;
  // a transceiver negotiated inactive) is not forgotten: the same sender or receiver can be used
  // again, and its frames would go nowhere. The call ends when it carries media again, and stays
  // up while it does not; a link whose connection closed (the peer left) is forgotten.
  for (const legacy of [false, true]) {
    it(`ends the call when an end whose pipe broke while unused is used again (${legacy ? 'encoded streams' : 'worker'})`, async () => {
      const make = async () => {
        const failed = vi.fn();
        const t = setup(false, false, legacy, failed);
        await t.controller.start(t.response, { audio: false, video: false, protectIp: false });
        await new Promise((r) => setTimeout(r, 0));
        const pc = t.PeerConnection.instances[0];
        const post = (t.workers[0] as unknown as { onmessage: ((e: { data: unknown }) => void) | null } | undefined)?.onmessage;
        const end = (side: 'send' | 'recv') => side === 'send' ? pc.transceiver.sender : pc.transceiver.receiver;
        const breakPipe = (side: 'send' | 'recv') => legacy
          ? t.pipes.find((p) => p.side === side)!.c.error(new Error('pipe broke'))
          : post!({ data: { pipe: { peer: 'z-bob', kind: 'audio', side, link: (end(side).transform as { options: { link: number } }).options.link } } });
        return { t, pc, failed, breakPipe };
      };
      const cameraBack = await make();
      const turnedActive = await make();
      const stillOff = await make();
      const left = await make();
      const linksBefore = (left.t.controller as unknown as { frames: { linkCount: number } }).frames.linkCount;
      vi.useFakeTimers();
      try {
        for (const c of [cameraBack, stillOff, left]) {
          c.pc.transceiver.sender.track = null;
          c.breakPipe('send');
        }
        turnedActive.pc.transceiver.currentDirection = 'inactive';
        turnedActive.breakPipe('recv');
        await vi.advanceTimersByTimeAsync(10_000); // past the grace: each is retired, none ends the call
        for (const c of [cameraBack, turnedActive, stillOff, left]) expect(c.failed).not.toHaveBeenCalled();

        left.t.controller.handleCallState({ call_id: 'c', room_id: 'r', mode: 'p2p_mesh', epoch: 1, sfu_sticky: false, active: true,
          peers: left.t.response.peers.filter((p) => p.peer_id !== 'z-bob') });
        expect(left.pc.close).toHaveBeenCalled();
        expect((left.t.controller as unknown as { frames: { linkCount: number } }).frames.linkCount).toBeLessThan(linksBefore);
        left.pc.transceiver.sender.track = { readyState: 'live' };
        cameraBack.pc.transceiver.sender.track = { readyState: 'live' }; // replaceTrack on the same sender
        turnedActive.pc.transceiver.currentDirection = 'sendrecv'; // a renegotiation made it active again
        await vi.advanceTimersByTimeAsync(1_000);
        expect(cameraBack.failed).toHaveBeenCalledExactlyOnceWith(false, 'Encrypted call media stopped: the call encryption failed');
        expect(turnedActive.failed).toHaveBeenCalledExactlyOnceWith(false, 'Encrypted call media stopped: the call encryption failed');
        await vi.advanceTimersByTimeAsync(10_000);
        expect(stillOff.failed).not.toHaveBeenCalled();
        expect(left.failed).not.toHaveBeenCalled();
        expect(cameraBack.failed).toHaveBeenCalledTimes(1);
      } finally {
        vi.useRealTimers();
        for (const c of [cameraBack, turnedActive, stillOff, left]) c.t.controller.dispose();
      }
    });
  }

  // The frame cipher keeps no link of a connection that closed: many joins and leaves bring the
  // link count back to where it started.
  it('forgets the links of people who left', async () => {
    const t = setup();
    await t.controller.start(t.response, { audio: false, video: false, protectIp: false });
    await new Promise((r) => setTimeout(r, 0));
    const frames = (t.controller as unknown as { frames: { linkCount: number } }).frames;
    const start = frames.linkCount;
    expect(start).toBeGreaterThan(0);
    const without = t.response.peers.filter((p) => p.peer_id !== 'z-bob');
    for (let i = 0; i < 20; i++) {
      const dan = { ...t.response.peers[0], peer_id: `z-dan-${i}`, user_id: `u_dan_${i}` };
      t.controller.handleCallState({ call_id: 'c', room_id: 'r', mode: 'p2p_mesh', epoch: 1, sfu_sticky: false, active: true, peers: [...t.response.peers, dan] });
      await new Promise((r) => setTimeout(r, 0));
      t.controller.handleCallState({ call_id: 'c', room_id: 'r', mode: 'p2p_mesh', epoch: 1, sfu_sticky: false, active: true, peers: without });
      await new Promise((r) => setTimeout(r, 0));
      t.controller.handleCallState({ call_id: 'c', room_id: 'r', mode: 'p2p_mesh', epoch: 1, sfu_sticky: false, active: true, peers: t.response.peers });
      await new Promise((r) => setTimeout(r, 0));
    }
    expect(t.PeerConnection.instances.length).toBeGreaterThan(20);
    expect(frames.linkCount).toBe(start);
    t.controller.dispose();
  });

  it('puts an answered member link behind the cipher before the remote offer is applied', async () => {
    // Chromium runs no transform set on an answerer's transceiver after setRemoteDescription.
    const t = setup(false, true);
    await t.controller.start(t.response, { audio: false, video: false, protectIp: false });
    await t.controller.handleSignal({ call_id: 'c', from: '0-carol', to: 'a-self', kind: 'offer', payload: { type: 'offer', sdp: 'offer' } });
    const [toCarol] = t.PeerConnection.instances;
    expect(toCarol.guardedAtRemote).toEqual([true]);
    expect(t.sendCallSignal.mock.calls.filter((c) => c[3] === 'answer').map((c) => c[2])).toEqual(['0-carol']);
    t.controller.dispose();
  });

  it('replaces a guest link reclassified as a member, guarded, before it says end to end', async () => {
    const t = setup();
    await t.controller.start(t.response, { audio: false, video: false, protectIp: false });
    await t.controller.allowWithoutE2EE();
    await new Promise((r) => setTimeout(r, 0));
    const toGuest = t.PeerConnection.instances[1];
    expect(t.snapshots.at(-1)?.encryption).toBe('guests');
    const peers = t.response.peers.map((p) => p.peer_id === 'z-guest' ? { ...p, is_guest: false, user_id: 'u_dan' } : p);
    t.controller.handleCallState({ call_id: 'c', room_id: 'r', mode: 'p2p_mesh', epoch: 1, sfu_sticky: false, active: true, peers });
    await new Promise((r) => setTimeout(r, 0));
    expect(toGuest.close).toHaveBeenCalled();
    const replaced = t.PeerConnection.instances.at(-1)!;
    expect(replaced).not.toBe(toGuest);
    expect(replaced.transceiver.sender.transform).toMatchObject({ options: { side: 'send', peer: 'z-guest' } });
    expect(t.sendCallSignal.mock.calls.filter((c) => c[3] === 'offer').map((c) => c[2]).sort()).toEqual(['z-bob', 'z-guest', 'z-guest']);
    expect(t.snapshots.at(-1)?.encryption).toBe('e2ee');
    t.controller.dispose();
  });

  it('never offers a member link it cannot encrypt', async () => {
    const t = setup(true);
    await t.controller.start(t.response, { audio: false, video: false, protectIp: false });
    await t.controller.allowWithoutE2EE();
    await new Promise((r) => setTimeout(r, 0));
    expect(t.sendCallSignal.mock.calls.filter((c) => c[3] === 'offer').map((c) => c[2])).toEqual(['z-guest']);
    // Every peer a member now, but no link behind the cipher: never "end to end".
    const peers = t.response.peers.map((p) => ({ ...p, is_guest: false }));
    t.controller.handleCallState({ call_id: 'c', room_id: 'r', mode: 'p2p_mesh', epoch: 1, sfu_sticky: false, active: true, peers });
    expect(t.snapshots.at(-1)?.encryption).toBe('guests');
    t.controller.dispose();
  });

  it('asks for legacy encoded streams on member links only, so guest media flows', async () => {
    const t = setup(false, false, true);
    await t.controller.start(t.response, { audio: false, video: false, protectIp: false });
    await t.controller.allowWithoutE2EE();
    await new Promise((r) => setTimeout(r, 0));
    const [toBob, toGuest] = t.PeerConnection.instances;
    expect(toBob.config.encodedInsertableStreams).toBe(true);
    expect([toBob, toGuest].map((c) => c.config.iceServers)).toEqual([[], []]); // the server named none: no other is asked
    expect(toGuest.config.encodedInsertableStreams).toBeUndefined();
    expect(t.sendCallSignal.mock.calls.filter((c) => c[3] === 'offer').map((c) => c[2]).sort()).toEqual(['z-bob', 'z-guest']);
    t.controller.dispose();
  });

  // E6 PR 2: a member-only call goes to the SFU end to end encrypted, with our call keys, and asks nothing.
  it('takes a member-only call to the relay frame-encrypted, without asking', async () => {
    const t = setup();
    const peers = t.response.peers.filter((p) => !p.is_guest);
    await t.controller.start({ ...t.response, peers }, { audio: false, video: false, protectIp: false });
    await new Promise((r) => setTimeout(r, 0));
    expect(t.snapshots.at(-1)?.encryption).toBe('e2ee');
    await t.controller.handleMigrate({ call_id: 'c', room_id: 'r', epoch: 2, target_mode: 'sfu_livekit', reason: 'video_limit', livekit_url: 'wss://lk.example.test', livekit_token: 'tok' });
    await new Promise((r) => setTimeout(r, 0));
    expect(mockConnect).toHaveBeenCalledWith('wss://lk.example.test', 'tok');
    const provider = mockRoomInstances[0].opts.encryption!.keyProvider;
    // Encryption is on before the connection (and so before anything is published).
    expect(mockSetE2EE).toHaveBeenCalledWith(true);
    expect(mockSetE2EE.mock.invocationCallOrder[0]).toBeLessThan(mockConnect.mock.invocationCallOrder[0]);
    // Our own send key, under our peer ID, at generation mod 16; and no stored key is ever replayed.
    expect(provider.set.some(([, id]) => id === 'a-self')).toBe(true);
    expect((provider as unknown as { getKeys(): unknown[] }).getKeys()).toEqual([]);
    // It asks what LiveKit sends video with; a publication without a track has no sender.
    const published = mockRoomInstances[0].localParticipant.videoTrackPublications;
    published.set('muted', {}).set('camera', { track: { sender: 'camera sender' } });
    expect(provider.videoSenders()).toEqual(['camera sender']);
    expect(t.snapshots.at(-1)).toMatchObject({ mode: 'sfu_livekit', encryption: 'e2ee' });
    expect(t.snapshots.at(-1)?.consent).toBeUndefined();
    t.controller.dispose();
  });

  it('reports call keys that do not work beside the encryption, and leaves the notice alone', async () => {
    const t = setup();
    const peers = t.response.peers.filter((p) => !p.is_guest);
    const sfu = { ...t.response, peers, mode: 'sfu_livekit' as const, livekit_url: 'wss://lk.example.test', livekit_token: 'tok' };
    const warn = vi.spyOn(console, 'warn').mockImplementation(() => undefined);
    await t.controller.start(sfu, { audio: false, video: false, protectIp: false });
    const notice = t.snapshots.at(-1)!.notice;
    expect(t.snapshots.at(-1)?.keyTrouble).toBeUndefined();
    const keys = (t.controller as unknown as { keys: { trouble: () => unknown[]; onSignal: () => Promise<void> } }).keys;
    const signal = () => t.controller.handleSignal({ call_id: 'c', from: 'z-bob', kind: 'e2ee_key', payload: {} } as unknown as Parameters<typeof t.controller.handleSignal>[0]);
    const works = keys.trouble;
    keys.trouble = () => [{ peer: 'z-bob', from: 'refused' }];
    keys.onSignal = () => Promise.reject(new Error('Call key from an unverified device'));
    await signal();
    expect(t.snapshots.at(-1)).toMatchObject({ encryption: 'e2ee', notice, keyTrouble: [{ peer: 'z-bob', from: 'refused' }] });
    // Nothing new to say: no further snapshot.
    const n = t.snapshots.length;
    await signal();
    expect(t.snapshots).toHaveLength(n);
    keys.trouble = works;
    keys.onSignal = () => Promise.resolve();
    await signal();
    expect(t.snapshots.at(-1)?.keyTrouble).toBeUndefined();
    expect(t.snapshots.at(-1)?.notice).toBe(notice);
    warn.mockRestore();
    t.controller.dispose();
  });

  it('does not blame keys that are only late for a direct link that is not up', async () => {
    const t = setup();
    const peers = t.response.peers.filter((p) => !p.is_guest);
    await t.controller.start({ ...t.response, peers }, { audio: false, video: false, protectIp: false });
    const ctl = t.controller as unknown as { keys: { trouble: () => unknown[] }; peerConns: Map<string, { connected: boolean }>; refreshKeyTrouble(): void };
    const link = ctl.peerConns.get('z-bob')!;
    link.connected = false;
    ctl.keys.trouble = () => [{ peer: 'z-bob', from: 'missing', to: 'unconfirmed' }];
    ctl.refreshKeyTrouble();
    expect(t.snapshots.at(-1)?.keyTrouble).toBeUndefined();
    ctl.keys.trouble = () => [{ peer: 'z-bob', from: 'refused', to: 'unconfirmed' }];
    ctl.refreshKeyTrouble();
    expect(t.snapshots.at(-1)?.keyTrouble).toEqual([{ peer: 'z-bob', from: 'refused' }]);
    link.connected = true;
    ctl.keys.trouble = () => [{ peer: 'z-bob', from: 'missing', to: 'unconfirmed' }];
    ctl.refreshKeyTrouble();
    expect(t.snapshots.at(-1)?.keyTrouble).toEqual([{ peer: 'z-bob', from: 'missing', to: 'unconfirmed' }]);
    t.controller.dispose();
  });

  it('says keys are pending while none is in use, one is untried, or a late one is not blamed', async () => {
    const t = setup();
    const peers = t.response.peers.filter((p) => !p.is_guest);
    await t.controller.start({ ...t.response, peers }, { audio: false, video: false, protectIp: false });
    const pending = () => t.snapshots.at(-1)?.keysPending;
    // z-bob has not sent a key.
    expect([t.snapshots.at(-1)?.encryption, pending()]).toEqual(['e2ee', true]);
    const ctl = t.controller as unknown as {
      keys: { trouble: () => unknown[]; installed: (peer: string) => void };
      stall: { untried: (peer: string) => boolean }; peerConns: Map<string, { connected: boolean }>; refreshKeyTrouble(): void;
    };
    Object.defineProperty(ctl.keys, 'pending', { value: false });
    ctl.refreshKeyTrouble();
    expect(pending()).toBeUndefined();
    // A new key after a failure, shown at once.
    ctl.stall.untried = (peer) => peer === 'z-bob';
    ctl.keys.installed('z-bob');
    expect(pending()).toBe(true);
    ctl.stall.untried = () => false;
    ctl.refreshKeyTrouble();
    expect(pending()).toBeUndefined();
    ctl.peerConns.get('z-bob')!.connected = false;
    ctl.keys.trouble = () => [{ peer: 'z-bob', to: 'unconfirmed' }];
    ctl.refreshKeyTrouble();
    expect([t.snapshots.at(-1)?.keyTrouble, pending()]).toEqual([undefined, true]);
    t.controller.dispose();
  });

  it('does not blame keys that are only late for somebody the relay has not connected', async () => {
    const t = setup();
    const peers = t.response.peers.filter((p) => !p.is_guest);
    let connected = () => undefined as void;
    mockConnect.mockImplementationOnce(() => new Promise<void>((r) => { connected = r; }));
    const started = t.controller.start({ ...t.response, peers, mode: 'sfu_livekit' as const, livekit_url: 'wss://lk.example.test', livekit_token: 'tok' }, { audio: false, video: false, protectIp: false });
    await vi.waitFor(() => expect(mockConnect).toHaveBeenCalled());
    const ctl = t.controller as unknown as { keys: { trouble: () => unknown[] }; livekitRoom: { state?: string; remoteParticipants: Map<string, unknown> }; refreshKeyTrouble(): void };
    const shown = (trouble: unknown) => {
      ctl.keys.trouble = () => [trouble];
      ctl.refreshKeyTrouble();
      return t.snapshots.at(-1)?.keyTrouble;
    };
    const late = { peer: 'z-bob', from: 'missing', to: 'unheard' };
    expect(shown(late)).toBeUndefined();
    expect(shown({ peer: 'z-bob', from: 'refused', to: 'unconfirmed' })).toEqual([{ peer: 'z-bob', from: 'refused' }]);
    connected();
    await started;
    expect(shown(late)).toBeUndefined();
    ctl.livekitRoom.remoteParticipants.set('z-bob', { identity: 'z-bob', trackPublications: new Map() });
    expect(shown(late)).toEqual([late]);
    ctl.livekitRoom.state = 'reconnecting';
    expect(shown(late)).toBeUndefined();
    t.controller.dispose();
  });

  it('says so when the relay connection does not take the call keys, until our next key and every member\'s are in use', async () => {
    const t = setup();
    const peers = t.response.peers.filter((p) => !p.is_guest);
    const warn = vi.spyOn(console, 'warn').mockImplementation(() => undefined);
    await t.controller.start({ ...t.response, peers }, { audio: false, video: false, protectIp: false });
    await new Promise((r) => setTimeout(r, 0));
    const ctl = t.controller as unknown as { keySinks: { attach: () => Promise<void> }; keys: { installed: (peer: string) => void }; refreshKeyTrouble(): void };
    ctl.keySinks.attach = () => Promise.reject(new Error('no'));
    await t.controller.handleMigrate({ call_id: 'c', room_id: 'r', epoch: 2, target_mode: 'sfu_livekit', livekit_url: 'wss://lk.example.test', livekit_token: 'tok' });
    await new Promise((r) => setTimeout(r, 0));
    expect(t.snapshots.at(-1)).toMatchObject({ mode: 'sfu_livekit', encryption: 'e2ee', relayKeyTrouble: true });
    Object.defineProperty(ctl.keys, 'sendingGeneration', { value: 1000 });
    ctl.refreshKeyTrouble();
    // The relay may still lack z-bob's key: ours says nothing about that.
    expect(t.snapshots.at(-1)?.relayKeyTrouble).toBe(true);
    ctl.keys.installed('z-bob');
    expect(t.snapshots.at(-1)?.relayKeyTrouble).toBeUndefined();
    warn.mockRestore();
    t.controller.dispose();
  });

  // KM-1: with a guest (no call keys yet), the relay carries everyone's media without frame
  // encryption, so it is held until the user agrees for this call.
  it('holds a call with a guest that starts on the relay, then connects without frame encryption', async () => {
    const t = setup();
    const sfu = { ...t.response, mode: 'sfu_livekit' as const, livekit_url: 'wss://lk.example.test', livekit_token: 'tok' };
    await t.controller.start(sfu, { audio: false, video: false, protectIp: false });
    expect(mockConnect).not.toHaveBeenCalled();
    expect(t.snapshots.at(-1)?.consent).toBe('relay');
    await t.controller.allowWithoutE2EE();
    expect(mockConnect).toHaveBeenCalledTimes(1);
    expect(mockRoomInstances[0].opts.encryption).toBeUndefined();
    expect(t.snapshots.at(-1)).toMatchObject({ encryption: 'relay' });
    expect(t.snapshots.at(-1)?.consent).toBeUndefined();
    t.controller.dispose();
  });

  it('asks before dropping frame encryption when a guest joins, and takes it back when they leave', async () => {
    const t = setup();
    const members = t.response.peers.filter((p) => !p.is_guest);
    const sfu = { ...t.response, peers: members, mode: 'sfu_livekit' as const, livekit_url: 'wss://lk.example.test', livekit_token: 'tok' };
    await t.controller.start(sfu, { audio: false, video: false, protectIp: false });
    expect(mockRoomInstances).toHaveLength(1);
    const state = (peers: typeof members) => ({ call_id: 'c', room_id: 'r', mode: 'sfu_livekit' as const, epoch: 1, sfu_sticky: false, active: true, peers });
    t.controller.handleCallState(state(t.response.peers));
    await new Promise((r) => setTimeout(r, 0));
    // Still encrypted: the guest gets nothing it can read until the user agrees.
    expect(mockRoomInstances).toHaveLength(1);
    expect(t.snapshots.at(-1)).toMatchObject({ encryption: 'e2ee', consent: 'relay' });
    await t.controller.allowWithoutE2EE();
    expect(mockRoomInstances).toHaveLength(2);
    expect(mockRoomInstances[1].opts.encryption).toBeUndefined();
    expect(t.snapshots.at(-1)).toMatchObject({ encryption: 'relay' });
    t.controller.handleCallState(state(members));
    await new Promise((r) => setTimeout(r, 0));
    await new Promise((r) => setTimeout(r, 0));
    expect(mockRoomInstances).toHaveLength(3);
    expect(mockRoomInstances[2].opts.encryption).toBeDefined();
    expect(t.snapshots.at(-1)?.encryption).toBe('e2ee');
    t.controller.dispose();
  });

  it('never connects without frame encryption when a guest joins while the relay step is under way', async () => {
    const t = setup();
    const members = t.response.peers.filter((p) => !p.is_guest);
    await t.controller.start({ ...t.response, peers: members }, { audio: false, video: false, protectIp: false });
    await new Promise((r) => setTimeout(r, 0));
    const [toBob] = t.PeerConnection.instances;
    // The member-only step was allowed encrypted; a guest arrives before the connection is chosen.
    const ctl = t.controller as unknown as { connectLiveKitFor: (...a: unknown[]) => Promise<void> };
    const real = ctl.connectLiveKitFor.bind(ctl);
    let raced = false;
    ctl.connectLiveKitFor = (...a: unknown[]) => {
      if (!raced) t.controller.handleCallState({ call_id: 'c', room_id: 'r', mode: 'p2p_mesh', epoch: 1, sfu_sticky: false, active: true, peers: t.response.peers });
      raced = true;
      return real(...a);
    };
    await t.controller.handleMigrate({ call_id: 'c', room_id: 'r', epoch: 2, target_mode: 'sfu_livekit', livekit_url: 'wss://lk.example.test', livekit_token: 'tok' });
    await new Promise((r) => setTimeout(r, 0));
    expect(mockRoomInstances).toHaveLength(0);
    expect(mockConnect).not.toHaveBeenCalled();
    // The direct links stay up while the user decides.
    expect(toBob.close).not.toHaveBeenCalled();
    expect(t.snapshots.at(-1)).toMatchObject({ mode: 'p2p_mesh', consent: 'relay' });
    await t.controller.allowWithoutE2EE();
    expect(mockRoomInstances).toHaveLength(1);
    expect(mockRoomInstances[0].opts.encryption).toBeUndefined();
    expect(t.snapshots.at(-1)).toMatchObject({ mode: 'sfu_livekit', encryption: 'relay' });
    t.controller.dispose();
  });

  it('stops asking when the guest leaves before the user answers, and keeps the encrypted relay', async () => {
    const t = setup();
    const members = t.response.peers.filter((p) => !p.is_guest);
    const sfu = { ...t.response, peers: members, mode: 'sfu_livekit' as const, livekit_url: 'wss://lk.example.test', livekit_token: 'tok' };
    await t.controller.start(sfu, { audio: false, video: false, protectIp: false });
    const state = (peers: typeof members) => ({ call_id: 'c', room_id: 'r', mode: 'sfu_livekit' as const, epoch: 1, sfu_sticky: false, active: true, peers });
    t.controller.handleCallState(state(t.response.peers));
    await new Promise((r) => setTimeout(r, 0));
    expect(t.snapshots.at(-1)?.consent).toBe('relay');
    t.controller.handleCallState(state(members));
    await new Promise((r) => setTimeout(r, 0));
    expect(t.snapshots.at(-1)).toMatchObject({ encryption: 'e2ee' });
    expect(t.snapshots.at(-1)?.consent).toBeUndefined();
    expect(mockRoomInstances).toHaveLength(1);
    // A late answer changes nothing either.
    await t.controller.allowWithoutE2EE();
    expect(mockRoomInstances).toHaveLength(1);
    t.controller.dispose();
  });

  it('takes a relay step held for a guest frame-encrypted, without asking, once the guest leaves', async () => {
    const t = setup();
    await t.controller.start(t.response, { audio: false, video: false, protectIp: false });
    await t.controller.handleMigrate({ call_id: 'c', room_id: 'r', epoch: 2, target_mode: 'sfu_livekit', livekit_url: 'wss://lk.example.test', livekit_token: 'tok' });
    expect(mockConnect).not.toHaveBeenCalled();
    expect(t.snapshots.at(-1)?.consent).toBeDefined();
    const members = t.response.peers.filter((p) => !p.is_guest);
    t.controller.handleCallState({ call_id: 'c', room_id: 'r', mode: 'p2p_mesh', epoch: 1, sfu_sticky: false, active: true, peers: members });
    await new Promise((r) => setTimeout(r, 0));
    await new Promise((r) => setTimeout(r, 0));
    expect(mockConnect).toHaveBeenCalledTimes(1);
    expect(mockRoomInstances[0].opts.encryption).toBeDefined();
    expect(t.snapshots.at(-1)).toMatchObject({ mode: 'sfu_livekit', encryption: 'e2ee' });
    expect(t.snapshots.at(-1)?.consent).toBeUndefined();
    t.controller.dispose();
  });

  it('ends a relayed call without frame encryption when the server replaces its call ID', async () => {
    const t = setup();
    const sfu = { ...t.response, mode: 'sfu_livekit' as const, livekit_url: 'wss://lk.example.test', livekit_token: 'tok' };
    await t.controller.start(sfu, { audio: false, video: false, protectIp: false });
    await t.controller.allowWithoutE2EE();
    expect(mockConnect).toHaveBeenCalledTimes(1);
    t.controller.handleCallState({ call_id: 'c2', room_id: 'r', mode: 'sfu_livekit', epoch: 1, sfu_sticky: false, active: true, peers: t.response.peers });
    await new Promise((r) => setTimeout(r, 0));
    expect(mockDisconnect).toHaveBeenCalled();
    // Ended: the new call's answer can never come from the old one.
    await t.controller.allowWithoutE2EE();
    expect(mockConnect).toHaveBeenCalledTimes(1);
    expect(t.ended).toHaveBeenCalledTimes(1);
  });

  it('keeps a frame-encrypted relay across a new call ID, under the new call\'s keys', async () => {
    const t = setup();
    const peers = t.response.peers.filter((p) => !p.is_guest);
    const sfu = { ...t.response, peers, mode: 'sfu_livekit' as const, livekit_url: 'wss://lk.example.test', livekit_token: 'tok' };
    await t.controller.start(sfu, { audio: false, video: false, protectIp: false });
    const provider = mockRoomInstances[0].opts.encryption!.keyProvider;
    const before = provider.set.length;
    t.controller.handleCallState({ call_id: 'c2', room_id: 'r', mode: 'sfu_livekit', epoch: 1, sfu_sticky: false, active: true, peers });
    await new Promise((r) => setTimeout(r, 0));
    expect(t.ended).not.toHaveBeenCalled();
    expect(mockDisconnect).not.toHaveBeenCalled();
    // The old call's keys are cut (our sending and bob's slots) and the new call's go in.
    expect(provider.set.length).toBeGreaterThan(before);
    expect(t.sendCallSignal.mock.calls.filter((c) => c[3] === 'e2ee_key').map((c) => c[1])).toContain('c2');
    t.controller.dispose();
  });

  it('publishes nothing when the call ID changes while the relay connects', async () => {
    const t = setup();
    const sfu = { ...t.response, mode: 'sfu_livekit' as const, livekit_url: 'wss://lk.example.test', livekit_token: 'tok' };
    const stream = makeFakeStream([makeFakeTrack('audio')]);
    const devices = navigator.mediaDevices;
    Object.defineProperty(navigator, 'mediaDevices', { value: { getUserMedia: vi.fn(async () => stream) }, configurable: true });
    await t.controller.start(sfu, { audio: true, video: false, protectIp: false });
    // The server replaces the call once the connection has started: nothing held, no room yet.
    const ctl = t.controller as unknown as { connectLiveKitFor: (...a: unknown[]) => Promise<void> };
    const real = ctl.connectLiveKitFor.bind(ctl);
    ctl.connectLiveKitFor = (...a: unknown[]) => {
      t.controller.handleCallState({ call_id: 'c2', room_id: 'r', mode: 'sfu_livekit', epoch: 1, sfu_sticky: false, active: true, peers: t.response.peers });
      return real(...a);
    };
    await t.controller.allowWithoutE2EE();
    await new Promise((r) => setTimeout(r, 0));
    expect(mockPublishTrack).not.toHaveBeenCalled();
    expect(t.ended).toHaveBeenCalledTimes(1);
    Object.defineProperty(navigator, 'mediaDevices', { value: devices, configurable: true });
  });

  it('never carries a choice to another call', async () => {
    const t = setup();
    await t.controller.start(t.response, { audio: false, video: false, protectIp: false });
    await t.controller.allowWithoutE2EE();
    const guest2 = { ...t.response.peers[2], peer_id: 'z-guest2', user_id: 'guest_2' };
    t.controller.handleCallState({ call_id: 'c2', room_id: 'r', mode: 'p2p_mesh', epoch: 1, sfu_sticky: false, active: true, peers: [...t.response.peers, guest2] });
    expect(t.snapshots.at(-1)?.consent).toBe('guests');
    expect(t.sendCallSignal.mock.calls.filter((c) => c[3] === 'offer').map((c) => c[2])).not.toContain('z-guest2');
    // The guest allowed in the earlier call keeps its peer ID: its link closes and stays unmade.
    const toGuest = t.PeerConnection.instances[1];
    expect(toGuest.close).toHaveBeenCalled();
    expect(t.PeerConnection.instances).toHaveLength(2);
    t.controller.dispose();
  });

  it('never runs an answer for a call that has since been replaced', async () => {
    const t = setup();
    const sfu = { ...t.response, mode: 'sfu_livekit' as const, livekit_url: 'wss://lk.example.test', livekit_token: 'tok' };
    await t.controller.start(sfu, { audio: false, video: false, protectIp: false });
    const allowed = t.controller.allowWithoutE2EE();
    // The server replaces the call before the queued answer runs.
    t.controller.handleCallState({ call_id: 'c2', room_id: 'r', mode: 'sfu_livekit', epoch: 1, sfu_sticky: false, active: true, peers: t.response.peers });
    await allowed;
    expect(mockConnect).not.toHaveBeenCalled();
    expect(t.snapshots.at(-1)?.consent).toBe('relay');
    t.controller.dispose();
  });

  it('drops a guest-marked peer\'s offer until the user agrees, then offers to it', async () => {
    const t = setup(false, true);
    const guest = { ...t.response.peers[1], is_guest: true };
    await t.controller.start({ ...t.response, peers: [t.response.peers[0], guest] }, { audio: false, video: false, protectIp: false });
    await t.controller.handleSignal({ call_id: 'c', from: '0-carol', to: 'a-self', kind: 'offer', payload: { type: 'offer', sdp: 'offer' } });
    expect(t.PeerConnection.instances).toHaveLength(0);
    expect(t.sendCallSignal.mock.calls.filter((c) => c[3] === 'answer' || c[3] === 'offer')).toEqual([]);
    expect(t.snapshots.at(-1)?.consent).toBe('guests');
    // The guest hears that we are being asked: at first, for each offer, and once their socket is there.
    const asking = () => t.sendCallSignal.mock.calls.filter((c) => c[3] === 'asking');
    expect(asking()).toEqual([['r', 'c', '0-carol', 'asking', {}], ['r', 'c', '0-carol', 'asking', {}]]);
    await t.controller.handleMigrate({ call_id: 'c', room_id: 'r', epoch: 1, target_mode: 'p2p_mesh', reason: 'peer_signaling_ready', peers: [guest] });
    expect(asking()).toHaveLength(3);
    await t.controller.allowWithoutE2EE();
    await new Promise((r) => setTimeout(r, 0));
    // Its offer was dropped, so this side offers although glare order says it answers.
    expect(t.sendCallSignal.mock.calls.filter((c) => c[3] === 'offer').map((c) => c[2])).toEqual(['0-carol']);
    expect(t.PeerConnection.instances[0].config.encodedInsertableStreams).toBeUndefined();
    await t.controller.handleSignal({ call_id: 'c', from: '0-carol', to: 'a-self', kind: 'offer', payload: { type: 'offer', sdp: 'offer' } });
    expect(asking()).toHaveLength(3);
    t.controller.dispose();
  });

  it.each(['the user agrees', 'the guest leaves', 'the call ends'])('says again that the user is being asked, until %s', async (how) => {
    vi.useFakeTimers();
    try {
      const t = setup(false, true);
      const [self, carol] = t.response.peers;
      const peers = [self, { ...carol, is_guest: true }];
      await t.controller.start({ ...t.response, peers }, { audio: false, video: false, protectIp: false });
      const asking = () => t.sendCallSignal.mock.calls.filter((c) => c[3] === 'asking' && c[2] === '0-carol').length;
      expect(asking()).toBe(1);
      await vi.advanceTimersByTimeAsync(ASKING_LIMIT_MS);
      expect(asking()).toBe(1 + Math.floor(ASKING_LIMIT_MS / ASKING_AGAIN_MS));
      const before = asking();
      if (how === 'the user agrees') await t.controller.allowWithoutE2EE();
      else if (how === 'the guest leaves') t.controller.handleCallState({ call_id: 'c', room_id: 'r', mode: 'p2p_mesh', epoch: 1, sfu_sticky: false, peers: [self] });
      else t.controller.dispose();
      await vi.advanceTimersByTimeAsync(ASKING_AGAIN_MS);
      expect(asking()).toBe(before);
      expect((t.controller as unknown as { askingTimer: unknown }).askingTimer).toBeNull();
      t.controller.dispose();
    } finally {
      vi.useRealTimers();
    }
  });

  it('refuses to start in a browser without encoded transforms', async () => {
    const t = setup();
    vi.stubGlobal('RTCRtpScriptTransform', undefined);
    await expect(t.controller.start(t.response, { audio: false, video: false, protectIp: false })).rejects.toThrow(/cannot encrypt calls/);
    expect(t.PeerConnection.instances).toHaveLength(0);
  });
});
