import { sfuWorker } from './workers';
import type {
  CallJoinResponse,
  CallMigratePayload,
  CallMode,
  CallPeer,
  CallSignalData,
  CallState,
} from '../chat/types';
import { ChatSocket } from '../chat/client';
import { CallFrames, CallKeys, framesSupported, KeyFanout, UNSUPPORTED_BROWSER, type CallCrypto, type KeyEvent, type KeyTrouble } from './callE2EE';
import { StallWatch, STALL_LIMITS, type TrackSample } from './callStall';
import type { SfuKeys } from './sfuE2EE';

export interface CallParticipantTile {
  id: string;
  displayName: string;
  isLocal: boolean;
  isGuest: boolean;
  audio: boolean;
  video: boolean;
  screenShare: boolean;
  stream: MediaStream | null;
  screenStream: MediaStream | null;
  /** Its direct link to us is still connecting, or gave up; absent while it works. */
  link?: 'connecting' | 'failed';
}

/**
 * What protects this call's media now: `e2ee` frame encryption with every peer, direct or through
 * the SFU; `guests` the same, except guests' links (encrypted in transit only); `relay` the SFU
 * without frame encryption (guests are there), so it can read it; `transit` no frame encryption
 * (a guest's own browser).
 */
export type CallEncryption = 'e2ee' | 'guests' | 'relay' | 'transit';

/**
 * What a member's call is holding back until the user agrees, for this call, to go on without
 * end-to-end encryption (KM-1): `relay` an SFU connection without frame encryption (guests are in
 * the call), `guests` P2P links to peers marked as guests. Nothing of either flows before
 * `allowWithoutE2EE`. A member-only SFU call is end-to-end encrypted and asks nothing.
 */
export type CallConsent = 'relay' | 'guests';

export interface HybridCallSnapshot {
  callId: string;
  roomId: string;
  mode: CallMode;
  sfuSticky: boolean;
  migrating: boolean;
  migrationReason: string;
  audio: boolean;
  video: boolean;
  screenShare: boolean;
  protectIp: boolean;
  protectIpPending?: boolean;
  startedAt?: number;
  notice: string;
  encryption: CallEncryption;
  /**
   * Member peers whose media does not flow, or may not, because of call keys: what this device
   * knows of each. `encryption` still says how the call is protected; the screen must not call it
   * end-to-end encrypted while this is set.
   */
  keyTrouble?: KeyTrouble[];
  /** The relay connection did not take our call keys: nobody may hear or see anyone. */
  relayKeyTrouble?: boolean;
  /**
   * A call key is not in use yet, was dropped, or is not known to work, with no more to say of it:
   * the screen claims neither that media is end-to-end encrypted nor that it is not.
   */
  keysPending?: boolean;
  /** Set while media is held back for the user's per-call choice (`allowWithoutE2EE`). */
  consent?: CallConsent;
  /**
   * SFU participants that are not on the call roster (rotation v2 Q4): a connection the server
   * did not seat, such as a removed participant's kept token. Shown on the call screen.
   */
  unrostered?: string[];
  tiles: CallParticipantTile[];
}

type LiveKitRoom = import('livekit-client').Room;
type LiveKitRemoteParticipant = import('livekit-client').RemoteParticipant;

interface PeerConnEntry {
  pc: RTCPeerConnection;
  remoteStream: MediaStream;
  remoteScreenStream: MediaStream;
  cameraStreamId: string | null;
  cameraSender: RTCRtpSender | null;
  audioSender: RTCRtpSender | null;
  screenSender: RTCRtpSender | null;
  pendingCandidates: RTCIceCandidateInit[];
  negotiation: Promise<void>;
  disconnectTimer: ReturnType<typeof setTimeout> | null;
  /** A member link, made behind the frame cipher; fixed for the link's life. */
  framed: boolean;
  /** Every sender and receiver is behind the cipher now. */
  guarded: boolean;
  /** It has worked at least once. */
  connected: boolean;
  /** Both sides know each other's description, so connecting began. */
  answered: boolean;
  /** Our side or the other's said that this link failed. */
  reported: boolean;
  /** Runs while it connects, then while the call server may still take over. */
  linkTimer: ReturnType<typeof setTimeout> | null;
  failed: boolean;
}

export interface HybridCallControllerOptions {
  localUserId: string;
  localDisplayName: string;
  isGuest: boolean;
  socket: () => ChatSocket | null;
  /** A member's Olm side: its calls are frame-encrypted. Guests (no Olm identity) pass none. */
  e2ee?: CallCrypto;
  rejoin?: (media: { audio: boolean; video: boolean; screenShare: boolean; protectIp: boolean }) => Promise<CallJoinResponse>;
  onChange: (snapshot: HybridCallSnapshot) => void;
 onEnded?: () => void;
  /**
   * Our call key could not be put where frames are encrypted, so the call is over (rotation v2
   * §1.8 rule 4), or (`restart`) our key generation reached its ceiling and the call must be left
   * and joined again for a fresh key state (§1.5). The controller is disposed either way.
   */
  onKeyFailure?: (restart: boolean, message: string) => void;
  /**
   * The call server, our seat in the call or every direct link is gone for good, so the call is
   * over; video says whether the camera was on, for joining again, and why (CALL_LOST,
   * CALL_BLOCKED or CALL_NO_ANSWER) what to show. The controller is disposed.
   */
  onLost?: (video: boolean, why: string) => void;
  /** The call socket closed as unavailable (close code 1013): the caller ends the call. */
  onUnavailable?: () => void;
}

const PROTECT_IP_TIMEOUT_MS = 10_000;
/** How long a camera or shared screen waits for the call to move to its call server. */
export const VIDEO_MOVE_LIMIT_MS = 10_000;
/** After the call server ended our connection: time for the server's word that the call moved. */
export const LOST_GRACE_MS = 3_000;
export const CALL_LOST = 'The connection to the call was lost, so the call ended.';
/** Without an answer for this long, a direct link is given up; the other side may first be asked for its microphone. */
export const LINK_ANSWER_MS = 45_000;
/** How long a guest waits after a member's last `asking`, and how often that is said again. A hidden tab's timers can run only once a minute. */
export const ASKING_LIMIT_MS = 90_000;
export const ASKING_AGAIN_MS = 25_000;
/** Once answered, a direct link that has not connected after this long is reported to the server. */
export const LINK_LIMIT_MS = 15_000;
/** After either: time for the server to move the call to its call server, if it has one. */
export const LINK_GRACE_MS = 5_000;
/** What a direct call shows of its people to each other: to a guest, to a member before their first call, and to a member with guests in the call. */
export const ADDRESS_NOTE = {
  guest: 'In a direct call, the other people in the meeting can see your internet address (IP address), and you can see theirs.',
  member: 'In a direct call, the other people in the call can see your internet address (IP address), and you can see theirs.',
  guests: 'Guests take part in this call. In a direct call, guests and members can see each other\'s internet address (IP address).',
};
export const CALL_BLOCKED = 'The call could not connect. The network of one of you blocks direct calls. Try mobile data or another network, or write a message.';
export const CALL_NO_ANSWER = 'The call could not connect, because the other side did not answer. Try again, or write a message.';
const notSentText = (what: string, err: unknown) => `Could not turn on the ${what}${err instanceof Error ? `: ${err.message}` : ''}`;
export const OTHER_LEFT = 'The other person left before the call was connected.';

export const videoFullText = (max: number) => `Video works with up to ${max} people. Continue with voice, or make the group smaller.`;
export const videoWaitsText = (screen: boolean) => `The call moves to the call server first. Then ${screen ? 'your screen is shared' : 'your camera turns on'}.`;
export const VIDEO_STAYS_OFF = 'The call could not move to the call server, so your camera and screen stay off. The call goes on.';

function peerKey(peer: CallPeer): string {
  return peer.peer_id || peer.user_id;
}

/**
 * Manages a single room's hybrid P2P-first WebRTC call with seamless mid-call
 * make-before-break escalation to LiveKit SFU (lazy-loaded on demand) and
 * automatic step-down back to P2P when the server signals a migration.
 */
export class HybridCallController {
  private callId = '';
  private roomId = '';
  private myPeerId = '';
  private mode: CallMode = 'p2p_mesh';
  private sfuSticky = false;
  private migrating = false;
  private migrationReason = '';
  private notice = '';
  /** Hosted: how many people a direct call takes with video; 0 means no limit. */
  private directMaxVideo = 0;
  private relayAvailable = false;
  /** A camera (no screen) or shared screen that is off until the call has moved to its call server. */
  private waiting: { screen: MediaStream | null; timer: ReturnType<typeof setTimeout> } | null = null;
  private startedAt = Date.now();

  private audioEnabled = true;
  private videoEnabled = false;
  private screenShareEnabled = false;
  private protectIp = false;
  private protectIpPending = false;
  private protectIpTimer: ReturnType<typeof setTimeout> | null = null;

  private iceServers: RTCIceServer[] = [];
  private peersMeta = new Map<string, CallPeer>();
  private peerConns = new Map<string, PeerConnEntry>();

  private localStream: MediaStream | null = null;
  private screenStream: MediaStream | null = null;

  private livekitRoom: LiveKitRoom | null = null;
  private livekitStreams = new Map<string, { cam: MediaStream; screen: MediaStream }>();

  private frames: CallFrames | null = null;
  // Our keys in force go to the P2P frame worker and, while on the SFU, to LiveKit's.
  private keySinks: KeyFanout | null = null;
  private sfuKeys: SfuKeys | null = null;
  // The SFU connection frame-encrypts (no guests when it was made), and how to make it again.
  private relayE2EE = false;
  private relayAccess: { url: string; token: string } | null = null;
  private keys: CallKeys | null = null;
  // Receiver stall recovery (rotation v2 §1.2): polled every POLL_MS while keys are in use.
  private stall: StallWatch | null = null;
  private stallTimer: ReturnType<typeof setInterval> | null = null;
  private stallRoster = '';
  private readonly keyEvents: KeyEvent[] = [];
  private unrostered: string[] = [];
  // The key trouble of the last snapshot, and an SFU sink that did not take our keys at connect.
  private shownKeyTrouble = '{}';
  private relayKeyFailure: { sink: SfuKeys; generation: number; peers: Set<string> } | null = null;
  // KM-1: the call ID the user let go without end-to-end encryption, the relay step held until
  // then, and the guest-marked peers whose links were not made.
  private withoutE2EE = '';
  private heldRelay: (() => Promise<void>) | null = null;
  private relayCall = ''; // the call a relay connection is being made for, or 
  private heldGuests = new Set<string>();
  private askingTimer: ReturnType<typeof setInterval> | null = null;

  private disposed = false;
  private roomSocket: ChatSocket | null = null;
  private recovering = false;
  private cancelSocketStart: (() => void) | null = null;
  private epoch = 0;
  private mediaTransition: Promise<void> = Promise.resolve();
  private pendingSignals = 0;
  // Peer links wait for local media: a link made during capture would carry none of ours.
  private mediaReady = false;
  private pendingCallState: CallState | null = null;

  isRoomRouted(): boolean {
    return this.roomSocket !== null;
  }

  private signalSocket(): ChatSocket | null {
    return this.roomSocket ?? this.opts.socket();
  }

  private async openRoomSocket(path: string): Promise<void> {
    await new Promise<void>((resolve, reject) => {
      const timer = setTimeout(() => {
        this.roomSocket?.close();
        this.roomSocket = null;
        reject(new Error('Call connection unavailable; join again'));
      }, 10_000);
      this.cancelSocketStart = () => {
        clearTimeout(timer);
        reject(new Error('Call ended'));
      };
      let reconnect = false;
      const socket = new ChatSocket({
        onStatus: (status) => {
          if (status === 'revoked') this.dispose();
          // The server cannot serve the session for now and has taken the call's seats.
          if (status === 'unavailable') {
            if (this.opts.onUnavailable) this.opts.onUnavailable();
            else { this.dispose(); this.opts.onEnded?.(); }
          }
        },
        onEvent: (event) => {
          if (event.kind === 'hello') {
            clearTimeout(timer);
            this.cancelSocketStart = null;
            resolve();
            if (reconnect) {
              reconnect = false;
              void this.recoverRoom();
            }
          }
          if (event.kind === 'call.state') this.handleCallState(event.state);
          if (event.kind === 'call.signal') void this.handleSignal(event.signal);
          if (event.kind === 'call.migrate') void this.handleMigrate(event.migrate);
          if (event.kind === 'auth.revoked' || event.kind === 'room.closed') { this.dispose(); this.opts.onEnded?.(); }
        },
        onReconnect: () => { reconnect = true; },
      }, path);
      this.roomSocket = socket;
      socket.connect();
    });
  }

  // One controller owns one media connection and epoch. Start, recovery and migrations
  // share that writer so an older async disconnect cannot replace newer credentials.
  private runMediaTransition(operation: () => Promise<void>): Promise<void> {
    const next = this.mediaTransition.then(async () => {
      if (this.disposed) return;
      try {
        await operation();
      } catch (e) {
        if (!this.relayGone()) throw e;
      }
      if (this.relayGone()) this.lost();
    });
    this.mediaTransition = next.catch(() => undefined);
    return next;
  }

  /** The call runs over the call server, but nothing connects us to it or waits for an answer. */
  private relayGone(): boolean {
    return !this.disposed && this.mode === 'sfu_livekit' && !this.livekitRoom && !this.heldRelay;
  }

  /** Ends the call here: shown as running, it would be silent for good. */
  private lost(why = CALL_LOST): void {
    if (this.disposed) return;
    const video = this.videoEnabled;
    this.dispose();
    if (this.opts.onLost) this.opts.onLost(video, why);
    else this.opts.onEnded?.();
  }

  private recoverRoom(): Promise<void> {
    return this.runMediaTransition(() => this.recoverMedia());
  }

  private async recoverMedia(): Promise<void> {
    if (this.disposed || this.recovering || !this.opts.rejoin) return;
    this.recovering = true;
    const waited = this.dropWaiting();
    try {
      // A signaling-only reconnect must not destroy a still-live P2P answerer's link.
      // Keep it until the authoritative rejoin tells us whether the call/seat changed.
      if (this.mode !== 'p2p_mesh') {
        this.closeAllPeerConnections();
        await this.disconnectLiveKit();
      }
      if (this.disposed) return;
      const response = await this.opts.rejoin({
        audio: this.audioEnabled, video: this.videoEnabled, screenShare: this.screenShareEnabled,
        protectIp: this.protectIp || this.protectIpPending,
      });
      if (this.disposed) return;
      const sameP2PSeat = this.mode === 'p2p_mesh' && response.mode === 'p2p_mesh'
        && response.call_id === this.callId && (response.peer_id || this.opts.localUserId) === this.myPeerId;
      if (!sameP2PSeat) {
        this.closeAllPeerConnections();
        await this.disconnectLiveKit();
        if (this.disposed) return;
      }
      this.callId = response.call_id;
      this.myPeerId = response.peer_id || this.opts.localUserId;
      this.epoch = response.epoch ?? 0;
      this.mode = response.mode;
      this.sfuSticky = response.sfu_sticky;
      this.syncPeersMeta(response.peers);
      if (response.mode === 'sfu_livekit' && response.livekit_url && response.livekit_token) {
        const { livekit_url: url, livekit_token: token } = response;
        await this.relay(() => this.connectLiveKit(url, token));
      } else {
        this.reconcileP2PPeers();
        if (sameP2PSeat) await this.resendUnansweredOffers(response.peers);
      }
      this.notice = waited ? VIDEO_STAYS_OFF : '';
      if (this.videoRefused(response, this.videoEnabled || this.screenShareEnabled)) await this.stopVideo();
    } catch {
      this.lost();
    } finally {
      this.recovering = false;
      if (!this.disposed) this.emit();
    }
  }

  constructor(private readonly opts: HybridCallControllerOptions) {
    this.myPeerId = opts.localUserId;
  }

  private isSelfPeer(peer: CallPeer): boolean {
    return peerKey(peer) === this.myPeerId || peer.user_id === this.opts.localUserId;
  }

  private clearProtectIpTimer(): void {
    if (this.protectIpTimer) {
      clearTimeout(this.protectIpTimer);
      this.protectIpTimer = null;
    }
  }

  start(
    joinResp: CallJoinResponse,
    initialMedia: { audio: boolean; video: boolean; protectIp: boolean },
  ): Promise<void> {
    return this.runMediaTransition(() => this.startMedia(joinResp, initialMedia));
  }

  private async startMedia(
    joinResp: CallJoinResponse,
    initialMedia: { audio: boolean; video: boolean; protectIp: boolean },
  ): Promise<void> {
    this.roomId = joinResp.room_id;
    if (this.opts.e2ee && !this.frames) {
      try {
        if (!framesSupported()) throw new Error(UNSUPPORTED_BROWSER);
        // A failed frame worker takes every key with it: the call ends as when a key cannot be applied.
        this.frames = new CallFrames((peer) => this.stall?.failed(peer, Date.now()), (e) => this.keyFatal(false, e));
        this.keySinks = new KeyFanout(this.frames);
      } catch (error) {
        this.dispose();
        throw error;
      }
    }
    if (joinResp.call_ws_path) {
      if (!this.opts.rejoin) throw new Error('Call reconnect is unavailable');
      try {
        await this.openRoomSocket(joinResp.call_ws_path);
        if (this.disposed) return;
        // A route change between HTTP join and socket registration must refresh the seat.
        joinResp = await this.opts.rejoin({ ...initialMedia, screenShare: false });
      } catch (error) {
        this.dispose();
        throw error;
      }
    }
    if (this.disposed) return;
    this.epoch = joinResp.epoch ?? 0;
    this.callId = joinResp.call_id;
    this.roomId = joinResp.room_id;
    this.myPeerId = joinResp.peer_id || this.opts.localUserId;
    this.mode = joinResp.mode;
    this.sfuSticky = joinResp.sfu_sticky;
    this.iceServers = joinResp.ice_servers;
    this.audioEnabled = initialMedia.audio;
    this.videoEnabled = initialMedia.video;
    this.protectIp = initialMedia.protectIp && joinResp.mode === 'sfu_livekit';
    this.protectIpPending = initialMedia.protectIp && joinResp.mode !== 'sfu_livekit';
    this.startedAt = Date.now();
    this.directMaxVideo = joinResp.direct_max_video ?? 0;
    this.relayAvailable = joinResp.sfu_available ?? false;
    const refused = this.videoRefused(joinResp, initialMedia.video);
    if (refused) this.videoEnabled = false;

    this.syncPeersMeta(joinResp.peers);
    await this.acquireLocalMedia(initialMedia.audio, this.videoEnabled);
    if (this.disposed) return;
    if (refused) this.notice = videoFullText(this.directMaxVideo);
    this.mediaReady = true;
    this.emit();

    if (joinResp.mode === 'sfu_livekit' && joinResp.livekit_url && joinResp.livekit_token) {
      const { livekit_url: url, livekit_token: token } = joinResp;
      await this.relay(() => this.connectLiveKit(url, token));
    } else {
      this.reconcileP2PPeers();
    }
    if (this.disposed) return;
    this.emit();
  }

  /** The relay can read what it carries: a member's call goes there only once its user agrees. */
  private async relay(connect: () => Promise<void>): Promise<void> {
    if (this.mayDropE2EE() || this.sfuE2EE()) {
      this.heldRelay = null;
      await connect();
      return;
    }
    this.heldRelay = connect;
    this.emit();
  }

  private mayDropE2EE(): boolean {
    return !this.frames || (this.callId !== '' && this.withoutE2EE === this.callId);
  }

  // Guests have no call keys yet, and must hear and be heard: with one in the call, the SFU
  // carries everyone's media without frame encryption, so only after the user agrees.
  private hasGuests(): boolean {
    for (const p of this.peersMeta.values()) if (p.is_guest && !this.isSelfPeer(p)) return true;
    return false;
  }

  /** An SFU connection made now would be end-to-end encrypted. */
  private sfuE2EE(): boolean {
    return !!this.frames && !this.hasGuests();
  }

  /**
   * Moves the SFU connection to what the roster needs: frame-encrypted once no guest is in the
   * call (at once), without it while one is (only once the user agrees; until then guests get
   * nothing they can read).
   */
  private syncRelayE2EE(): void {
    // A step held for the user's answer only because of a guest needs none once the guests have
    // gone: it goes ahead, frame-encrypted (or does nothing if the relay already is).
    const held = this.heldRelay;
    if (held && this.sfuE2EE()) {
      this.heldRelay = null;
      void this.runMediaTransition(async () => {
        try { await held(); } catch (err) {
          await this.disconnectLiveKit();
          this.notice = err instanceof Error ? `Relay handoff failed: ${err.message}` : 'Relay handoff failed';
        }
        this.emit();
      });
      return;
    }
    if (!this.livekitRoom || !this.relayAccess || this.relayE2EE === this.sfuE2EE()) return;
    const { url, token } = this.relayAccess;
    const reconnect = async () => {
      if (this.livekitRoom && this.relayE2EE !== this.sfuE2EE()) await this.connectLiveKit(url, token);
    };
    if (!this.sfuE2EE() && !this.mayDropE2EE()) {
      if (!this.heldRelay) this.heldRelay = reconnect;
      return;
    }
    this.heldRelay = null;
    void this.runMediaTransition(async () => {
      await reconnect().catch(() => this.disconnectLiveKit());
      this.emit();
    });
  }

  /**
   * The user agreed to go on without end-to-end encryption for this call (never another one):
   * the held relay step runs, and links to guest-marked peers are made.
   */
  allowWithoutE2EE(): Promise<void> {
    if (this.disposed || !this.callId) return Promise.resolve();
    const approved = this.callId;
    this.withoutE2EE = approved;
    return this.runMediaTransition(async () => {
      // Recovery may have moved to another call meanwhile: this answer is not for that one.
      if (this.callId !== approved) {
        this.emit();
        return;
      }
      const connect = this.heldRelay;
      this.heldRelay = null;
      if (connect) {
        try { await connect(); } catch (err) {
          await this.disconnectLiveKit();
          this.notice = err instanceof Error ? `Relay handoff failed: ${err.message}` : 'Relay handoff failed';
        }
      }
      if (this.mode === 'p2p_mesh' && this.mediaReady) {
        const held = [...this.heldGuests];
        this.heldGuests.clear();
        this.reconcileP2PPeers();
        // Their offers were dropped while held: offer to them whatever the glare order.
        for (const id of held) {
          const entry = this.peerConns.get(id);
          if (entry && this.myPeerId > id) void this.renegotiatePeer(id, entry);
        }
      }
      this.emit();
    });
  }

  /** Called whenever the server broadcasts a `call.state` event for this room. */
  handleCallState(state: CallState): void {
    if (this.disposed || (this.roomId !== '' && state.room_id !== this.roomId)) return;
    if (this.roomSocket && (this.roomId === '' || (!state.ended && state.active !== false))) {
      if (this.pendingCallState?.call_id === state.call_id && (state.epoch ?? 0) < (this.pendingCallState.epoch ?? 0)) return;
      const queued = this.pendingCallState !== null;
      this.pendingCallState = state;
      if (!queued) void this.runMediaTransition(async () => {
        const latest = this.pendingCallState;
        this.pendingCallState = null;
        if (latest) this.applyCallState(latest);
      });
      return;
    }
    this.applyCallState(state);
  }

  private applyCallState(state: CallState): void {
    if (this.disposed || state.room_id !== this.roomId || (this.roomSocket && (state.call_id !== this.callId || (state.epoch !== undefined && state.epoch < this.epoch)))) return;
    // A relay step without frame encryption belongs to its call's answer: another call ID ends
    // this one rather than keep publishing to, or later connect, a relay nobody agreed to for it
    // (join again asks again). An encrypted one takes the new call's keys, as P2P links do.
    const relayed = !!this.frames && this.callId !== '' && state.call_id !== this.callId && ((!!this.livekitRoom && !this.relayE2EE) || !!this.heldRelay || this.relayCall !== '');
    if (state.ended || state.active === false || relayed) {
      this.dispose();
      this.opts.onEnded?.();
      return;
    }
    this.callId = state.call_id;
    this.sfuSticky = state.sfu_sticky;
    this.syncPeersMeta(state.peers);
    this.syncRelayE2EE();

    if (this.mode === 'p2p_mesh' && this.mediaReady) {
      this.reconcileP2PPeers();
    }
    this.emit();
  }

  /** Called when the server relays a P2P WebRTC offer/answer/ICE candidate. */
  async handleSignal(sig: CallSignalData): Promise<void> {
    // Bound signals waiting for authenticated startup/recovery and local media capture: an offer
    // applied before capture would answer with no media of ours (single mode too).
    if (this.pendingSignals >= 128) return;
    this.pendingSignals++;
    try { await this.runMediaTransition(() => this.applySignal(sig)); }
    finally { this.pendingSignals--; }
  }

  private async applySignal(sig: CallSignalData): Promise<void> {
    if (this.disposed || sig.call_id !== this.callId) return;
    if (sig.from === this.myPeerId || sig.from === this.opts.localUserId) return;
    if (sig.kind === 'e2ee_key') {
      if (this.keys?.callId === sig.call_id) await this.keys.onSignal(sig.from, sig.payload).catch((e: unknown) => this.keyFailure(e));
      this.refreshKeyTrouble();
      return;
    }
    if (this.mode !== 'p2p_mesh') return;
    if (sig.kind === 'link_failed') {
      const link = this.peerConns.get(sig.from);
      if (link) link.reported = true;
      return;
    }
    if (sig.kind === 'asking') {
      // A member is being asked about us: their page says so again for as long as that is so.
      const link = this.peerConns.get(sig.from);
      if (this.opts.isGuest && link?.linkTimer && !link.answered) {
        clearTimeout(link.linkTimer);
        link.linkTimer = setTimeout(() => this.linkFailed(sig.from, link), ASKING_LIMIT_MS);
      }
      return;
    }
    if (sig.kind === 'offer' && this.heldGuests.has(sig.from)) this.sayAsking(sig.from);

    const entry = this.ensurePeerConnection(sig.from);
    if (!entry) return;
    const { pc } = entry;

    try {
      if (sig.kind === 'offer') {
        const desc = sig.payload as RTCSessionDescriptionInit;
        if (pc.signalingState !== 'stable') {
          await pc.setLocalDescription({ type: 'rollback' }).catch(() => undefined);
        }
        await pc.setRemoteDescription(new RTCSessionDescription(desc));
        // Before the answer: the offer may have made transceivers (an audio-only answerer's video),
        // and Chromium never runs a transform set once the answer is applied.
        this.guardLink(sig.from, entry);
        await this.flushCandidates(entry);
        const answer = await pc.createAnswer();
        await pc.setLocalDescription(answer);
        this.signalSocket()?.sendCallSignal(this.roomId, this.callId, sig.from, 'answer', pc.localDescription);
        this.watchLink(sig.from, entry);
      } else if (sig.kind === 'answer') {
        if (pc.signalingState === 'have-local-offer') {
          const desc = sig.payload as RTCSessionDescriptionInit;
          await pc.setRemoteDescription(new RTCSessionDescription(desc));
          this.watchLink(sig.from, entry);
          await this.flushCandidates(entry);
        }
      } else if (sig.kind === 'ice') {
        const cand = sig.payload as RTCIceCandidateInit;
        if (cand && cand.candidate) {
          if (pc.remoteDescription && pc.remoteDescription.type) {
            await pc.addIceCandidate(new RTCIceCandidate(cand)).catch(() => undefined);
          } else {
            entry.pendingCandidates.push(cand);
          }
        }
      }
    } catch {
      // Ignore transient signaling races during rapid joins/migrations.
    }
  }

  /** Called when the server instructs this peer to escalate (P2P -> SFU) or step down (SFU -> P2P). */
  handleMigrate(mig: CallMigratePayload): Promise<void> {
    return this.runMediaTransition(() => this.applyMigration(mig));
  }

  private async applyMigration(mig: CallMigratePayload): Promise<void> {
    if (this.disposed || mig.room_id !== this.roomId || (this.roomSocket && (mig.call_id !== this.callId || (mig.epoch !== undefined && mig.epoch < this.epoch)))) return;
    if (mig.reason === 'video_refused') {
      if (this.waiting) this.videoStaysOff();
      else await this.stopVideo();
      return;
    }
    if (mig.ice_servers && mig.ice_servers.length > 0) {
      this.iceServers = mig.ice_servers;
    }

    if (mig.target_mode === 'sfu_livekit' && mig.livekit_url && mig.livekit_token) {
      if (this.mode === 'sfu_livekit' && this.livekitRoom) {
        if (!this.roomSocket || (mig.epoch ?? 0) <= this.epoch) return;
        await this.disconnectLiveKit();
      }
      if (this.disposed) return;
      if (!this.mayDropE2EE() && !this.sfuE2EE()) {
        // Held, not taken: the user decides (allowWithoutE2EE) or leaves.
        this.clearProtectIpTimer();
        this.heldRelay = () => this.applyMigration(mig);
        this.emit();
        return;
      }
      this.epoch = mig.epoch ?? this.epoch;
      this.clearProtectIpTimer();
      this.migrating = true;
      this.migrationReason = mig.reason ?? 'escalating';
      this.emit();
      try {
        // Make-before-break: connect SFU first, then close P2P connections.
        this.heldRelay = null;
        await this.connectLiveKit(mig.livekit_url, mig.livekit_token);
        if (this.disposed) return;
        if (this.heldRelay) {
          // A guest joined while it connected: the links stay up and the step waits for an answer.
          this.heldRelay = () => this.applyMigration(mig);
          return;
        }
        this.mode = 'sfu_livekit';
        this.closeAllPeerConnections();
        if (this.protectIpPending) {
          this.protectIp = true;
          this.protectIpPending = false;
        }
        this.notice = '';
        this.signalSocket()?.sendCallMigrated(this.roomId, this.callId, mig.epoch);
        await this.startWaiting();
      } catch (err) {
        await this.disconnectLiveKit();
        if (this.protectIpPending) {
          this.protectIp = false;
          this.protectIpPending = false;
          this.sendMediaUpdate();
        }
        this.videoStaysOff();
        this.notice = err instanceof Error ? `Relay handoff failed: ${err.message}` : 'Relay handoff failed';
      } finally {
        this.migrating = false;
        this.migrationReason = '';
        this.emit();
      }
      return;
    }

    if (mig.target_mode === 'p2p_mesh') {
      this.heldRelay = null;
      this.epoch = mig.epoch ?? this.epoch;
      if (this.mode === 'p2p_mesh') {
        if (mig.reason === 'peer_signaling_ready') {
          await this.resendUnansweredOffers(mig.peers ?? []);
        }
        return;
      }
      this.clearProtectIpTimer();
      const wasProtectingIp = this.protectIp || this.protectIpPending;
      this.migrating = true;
      this.migrationReason = 'stepping_down_to_p2p';
      this.emit();
      try {
        this.mode = 'p2p_mesh';
        this.protectIp = false;
        this.protectIpPending = false;
        if (wasProtectingIp) {
          this.notice = 'Switched to direct connection — IP protection is off';
        }
        this.reconcileP2PPeers();
        await this.disconnectLiveKit();
        if (this.disposed) return;
        this.signalSocket()?.sendCallMigrated(this.roomId, this.callId, mig.epoch);
      } finally {
        this.migrating = false;
        this.migrationReason = '';
        this.emit();
      }
    }
  }

  async toggleAudio(): Promise<void> {
    if (this.disposed) return;
    const next = !this.audioEnabled;
    if (next) {
      const liveAudio = (this.localStream?.getAudioTracks() ?? []).filter((t) => t.readyState === 'live');
      if (liveAudio.length === 0) {
        const track = await this.enableAudioTrack();
        if (this.disposed) return;
        if (!track) {
          this.emit();
          return;
        }
        this.audioEnabled = true;
        try {
          await this.publishLocalAudioTrack(track);
        } catch (err) {
          if (this.disposed) return;
          await this.livekitRoom?.localParticipant.unpublishTrack(track).catch(() => undefined);
          track.stop();
          this.localStream?.removeTrack(track);
          this.audioEnabled = false;
          this.notice = notSentText('microphone', err);
        }
      } else {
        this.audioEnabled = true;
        for (const track of liveAudio) {
          track.enabled = true;
        }
      }
    } else {
      this.audioEnabled = false;
      if (this.localStream) {
        for (const track of this.localStream.getAudioTracks()) {
          track.enabled = false;
        }
      }
    }
    this.sendMediaUpdate();
    this.emit();
  }

  /**
   * Whether a camera or shared screen more fits this direct call, needs the call moved to its call
   * server first, or has no room at all. The server also counts who lost the connection and may
   * come back, so it can still refuse.
   */
  private videoRoom(): 'here' | 'relay' | 'none' {
    if (this.mode !== 'p2p_mesh' || this.directMaxVideo === 0) return 'here';
    const others = [...this.peersMeta.values()].filter((p) => !this.isSelfPeer(p));
    // Somebody's offer can be here before the roster that names them.
    const count = new Set([...others.map(peerKey), ...this.peerConns.keys()]).size;
    if (count + 1 <= this.directMaxVideo) return 'here';
    // Members alone move to the call server instead.
    return this.relayAvailable && !this.opts.isGuest && !others.some((p) => p.is_guest) ? 'relay' : 'none';
  }

  /**
   * Whether a camera, or this shared screen, may go out now; if not, it waits for the move or says
   * why. Ask again after every wait, for example for the browser's permission question: others may
   * have joined meanwhile.
   */
  private videoMayStart(screen: MediaStream | null): boolean {
    const room = this.videoRoom();
    if (room === 'relay') this.waitForRelay(screen);
    if (room === 'none') {
      for (const t of screen?.getTracks() ?? []) t.stop();
      this.notice = videoFullText(this.directMaxVideo);
      this.emit();
    }
    return room === 'here';
  }

  /** Asks for the move that a camera, or this shared screen, needs. Nothing is sent before it worked. */
  private waitForRelay(screen: MediaStream | null): void {
    this.dropWaiting();
    const limit = () => {
      if (!this.waiting) return;
      if (this.migrating) this.waiting.timer = setTimeout(limit, VIDEO_MOVE_LIMIT_MS);
      else this.videoStaysOff();
    };
    this.waiting = { screen, timer: setTimeout(limit, VIDEO_MOVE_LIMIT_MS) };
    for (const t of screen?.getTracks() ?? []) t.onended = () => this.videoStaysOff('');
    if (!this.sendMediaUpdate()) {
      this.videoStaysOff();
      return;
    }
    this.notice = videoWaitsText(!!screen);
    this.emit();
  }

  private dropWaiting(): boolean {
    const { waiting } = this;
    if (!waiting) return false;
    this.waiting = null;
    clearTimeout(waiting.timer);
    for (const t of waiting.screen?.getTracks() ?? []) {
      t.onended = null;
      t.stop();
    }
    return true;
  }

  private videoStaysOff(notice = VIDEO_STAYS_OFF): void {
    if (!this.dropWaiting() || this.disposed) return;
    this.sendMediaUpdate();
    this.notice = notice;
    this.emit();
  }

  /** The call has moved: what waited for it starts now. */
  private async startWaiting(): Promise<void> {
    const { waiting } = this;
    if (!waiting) return;
    this.waiting = null;
    clearTimeout(waiting.timer);
    if (waiting.screen) await this.shareScreen(waiting.screen);
    else if (!this.videoEnabled) await this.toggleVideo();
    if (!this.videoEnabled && !this.screenShareEnabled) this.sendMediaUpdate(); // it could not start after all
  }

  /** The server seated us without the camera or screen we asked for. */
  private videoRefused(response: CallJoinResponse, asked: boolean): boolean {
    const seat = response.peers.find((p) => p.peer_id === response.peer_id);
    return asked && this.directMaxVideo > 0 && !!seat && !seat.video && !seat.screen_share;
  }

  private async stopVideo(): Promise<void> {
    if (this.videoEnabled) await this.toggleVideo();
    this.stopScreenShare();
    this.notice = videoFullText(this.directMaxVideo);
    this.emit();
  }

  async toggleVideo(): Promise<void> {
    if (this.disposed) return;
    if (this.waiting && !this.waiting.screen) {
      this.videoStaysOff('');
      return;
    }
    const next = !this.videoEnabled;
    if (next) {
      if (!this.videoMayStart(null)) return;
      const track = await this.enableCameraTrack();
      if (this.disposed) {
        track?.stop();
        return;
      }
      if (!track) {
        this.emit();
        return;
      }
      if (!this.videoMayStart(null)) {
        track.stop();
        return;
      }
      this.localStream ??= new MediaStream();
      this.localStream.addTrack(track);
      this.videoEnabled = true;
      try {
        await this.publishLocalCameraTrack(track);
      } catch (err) {
        // Nobody sees it, so it goes off again, unless it already did.
        if (this.disposed || !this.localStream.getVideoTracks().includes(track)) return;
        await this.toggleVideo();
        this.notice = notSentText('camera', err);
        this.emit();
        return;
      }
    } else {
      this.videoEnabled = false;
      const oldTracks = this.localStream?.getVideoTracks() ?? [];
      for (const track of oldTracks) {
        if (this.livekitRoom) {
          await this.livekitRoom.localParticipant.unpublishTrack(track).catch(() => undefined);
        }
        for (const entry of this.peerConns.values()) {
          if (entry.cameraSender && entry.cameraSender.track === track) {
            await entry.cameraSender.replaceTrack(null).catch(() => undefined);
          }
        }
        track.enabled = false;
        track.stop();
        this.localStream?.removeTrack(track);
      }
    }
    this.sendMediaUpdate();
    this.emit();
  }

  async toggleScreenShare(): Promise<void> {
    if (this.disposed) return;
    if (this.screenShareEnabled) {
      this.stopScreenShare();
      return;
    }
    if (this.waiting?.screen) {
      this.videoStaysOff('');
      return;
    }
    if (this.videoRoom() === 'none') {
      this.notice = videoFullText(this.directMaxVideo);
      this.emit();
      return;
    }
    if (typeof navigator === 'undefined' || !navigator.mediaDevices?.getDisplayMedia) {
      this.notice = 'Screen sharing is not supported in this browser';
      this.emit();
      return;
    }
    try {
      const stream = await navigator.mediaDevices.getDisplayMedia({ video: true, audio: false });
      if (this.disposed) {
        for (const t of stream.getTracks()) t.stop();
        return;
      }
      if (this.videoMayStart(stream)) await this.shareScreen(stream);
    } catch {
      // User cancelled screen share prompt.
    }
  }

  private async shareScreen(stream: MediaStream): Promise<void> {
    const track = stream.getVideoTracks()[0];
    if (!track) return;
    try {
      if (this.livekitRoom) {
        const { Track } = await import('livekit-client');
        if (this.disposed) {
          for (const t of stream.getTracks()) t.stop();
          return;
        }
        try {
          await this.livekitRoom.localParticipant.publishTrack(track, {
            source: Track.Source.ScreenShare,
          });
        } catch (err) {
          for (const t of stream.getTracks()) t.stop();
          this.notice =
            err instanceof Error ? `Could not share screen: ${err.message}` : 'Could not share screen';
          this.emit();
          return;
        }
      } else {
        for (const [peerId, entry] of this.peerConns) {
          entry.screenSender = entry.pc.addTrack(track, stream);
          void this.renegotiatePeer(peerId, entry);
        }
      }
      this.screenStream = stream;
      this.screenShareEnabled = true;
      this.notice = '';
      track.onended = () => {
        this.stopScreenShare();
      };
      this.sendMediaUpdate();
      this.emit();
    } catch {
      for (const t of stream.getTracks()) t.stop();
    }
  }

  private stopScreenShare(): void {
    if (!this.screenShareEnabled && !this.screenStream) return;
    const tracks = this.screenStream?.getTracks() ?? [];
    for (const track of tracks) {
      if (this.livekitRoom) {
        void this.livekitRoom.localParticipant.unpublishTrack(track).catch(() => undefined);
      }
      for (const [peerId, entry] of this.peerConns) {
        let removed = false;
        if (entry.screenSender && entry.screenSender.track === track) {
          try {
            entry.pc.removeTrack(entry.screenSender);
            removed = true;
          } catch {
            // Ignore.
          }
          entry.screenSender = null;
        } else {
          for (const sender of entry.pc.getSenders()) {
            if (sender.track === track) {
              try {
                entry.pc.removeTrack(sender);
                removed = true;
              } catch {
                // Ignore.
              }
            }
          }
        }
        if (removed && !this.disposed) {
          void this.renegotiatePeer(peerId, entry);
        }
      }
      track.stop();
    }
    this.screenStream = null;
    this.screenShareEnabled = false;
    if (!this.disposed) {
      this.sendMediaUpdate();
      this.emit();
    }
  }

  setProtectIp(protect: boolean): void {
    if (this.disposed) return;
    if (protect && (this.protectIp || this.protectIpPending)) return;
    if (!protect && !this.protectIp && !this.protectIpPending) return;

    const sock = this.signalSocket();
    if (!sock || !sock.isOpen()) {
      this.notice = 'Reconnect to change relay privacy mode';
      this.emit();
      return;
    }

    this.clearProtectIpTimer();

    if (protect) {
      const alreadySfu = this.mode === 'sfu_livekit';
      if (alreadySfu) {
        this.protectIp = true;
        this.protectIpPending = false;
      } else {
        // Stay pending until the SFU relay actually connects and P2P connections close.
        this.protectIpPending = true;
      }
      if (!this.sendMediaUpdate()) {
        this.protectIp = false;
        this.protectIpPending = false;
        this.notice = 'Could not request relay switch while offline';
      } else if (!alreadySfu) {
        this.protectIpTimer = setTimeout(() => {
          this.protectIpTimer = null;
          if (this.disposed || !this.protectIpPending) return;
          this.protectIpPending = false;
          this.protectIp = false;
          this.notice = 'Relay switch timed out — still using direct connection';
          this.sendMediaUpdate();
          this.emit();
        }, PROTECT_IP_TIMEOUT_MS);
      }
    } else {
      this.protectIp = false;
      this.protectIpPending = false;
      this.sendMediaUpdate();
    }
    this.emit();
  }

  dispose(): void {
    if (this.disposed) return;
    this.disposed = true;
    this.pendingCallState = null;
    this.cancelSocketStart?.();
    this.cancelSocketStart = null;
    this.roomSocket?.close();
    this.roomSocket = null;
    this.clearProtectIpTimer();
    this.dropWaiting();
    this.stopAsking();
    this.stopScreenShare();
    this.closeAllPeerConnections();
    void this.disconnectLiveKit();
    this.keys?.close();
    this.keys = null;
    this.stopStallWatch();
    this.heldRelay = null;
    this.frames?.close();
    this.frames = null;
    this.keySinks = null;
    if (this.localStream) {
      for (const t of this.localStream.getTracks()) {
        t.stop();
      }
      this.localStream = null;
    }
  }

  // -------------------------------------------------------------------
  // Media acquisition & track publication
  // -------------------------------------------------------------------

  private async acquireLocalMedia(wantAudio: boolean, wantVideo: boolean): Promise<void> {
    if (typeof navigator === 'undefined' || !navigator.mediaDevices?.getUserMedia) {
      this.notice = 'Listen-only mode (microphone/camera unavailable in this browser)';
      this.audioEnabled = false;
      this.videoEnabled = false;
      return;
    }
    if (!wantAudio && !wantVideo) return;
    try {
      const stream = await navigator.mediaDevices.getUserMedia({
        audio: wantAudio,
        video: wantVideo ? { width: { ideal: 1280 }, height: { ideal: 720 } } : false,
      });
      if (this.disposed) {
        for (const t of stream.getTracks()) t.stop();
        return;
      }
      this.localStream = stream;
      this.notice = '';
    } catch {
      if (this.disposed) return;
      if (wantVideo && wantAudio) {
        try {
          const audioStream = await navigator.mediaDevices.getUserMedia({ audio: true, video: false });
          if (this.disposed) {
            for (const t of audioStream.getTracks()) t.stop();
            return;
          }
          this.localStream = audioStream;
          this.videoEnabled = false;
          this.notice = 'Camera unavailable — joined with audio only';
          return;
        } catch {
          // Fall through to listen-only.
        }
      }
      this.audioEnabled = false;
      this.videoEnabled = false;
      this.notice = 'Microphone/camera unavailable — joined in listen-only mode';
    }
  }

  private async enableAudioTrack(): Promise<MediaStreamTrack | null> {
    if (typeof navigator === 'undefined' || !navigator.mediaDevices?.getUserMedia) {
      this.notice = 'Microphone is not available in this browser';
      return null;
    }
    try {
      const micStream = await navigator.mediaDevices.getUserMedia({ audio: true, video: false });
      if (this.disposed) {
        for (const t of micStream.getTracks()) t.stop();
        return null;
      }
      const track = micStream.getAudioTracks()[0];
      if (!track) return null;
      if (!this.localStream) {
        this.localStream = new MediaStream();
      }
      this.localStream.addTrack(track);
      this.notice = '';
      return track;
    } catch {
      this.notice = 'Could not access microphone';
      return null;
    }
  }

  /** The camera's track, not sent anywhere yet: only the caller knows whether it still may be. */
  private async enableCameraTrack(): Promise<MediaStreamTrack | null> {
    if (typeof navigator === 'undefined' || !navigator.mediaDevices?.getUserMedia) {
      this.notice = 'Camera is not available in this browser';
      return null;
    }
    try {
      const camStream = await navigator.mediaDevices.getUserMedia({
        video: { width: { ideal: 1280 }, height: { ideal: 720 } },
        audio: false,
      });
      if (this.disposed) {
        for (const t of camStream.getTracks()) t.stop();
        return null;
      }
      const track = camStream.getVideoTracks()[0];
      if (!track) return null;
      this.notice = '';
      return track;
    } catch {
      this.notice = 'Could not access camera';
      return null;
    }
  }

  /** Throws when the track did not get there: the caller turns it off again. */
  private async publishToRelay(track: MediaStreamTrack, source: 'Camera' | 'Microphone'): Promise<void> {
    const { Track } = await import('livekit-client');
    if (this.disposed) return;
    if (!this.livekitRoom) throw new Error('the connection to the call has changed');
    await this.livekitRoom.localParticipant.publishTrack(track, { source: Track.Source[source] });
  }

  private async publishLocalAudioTrack(track: MediaStreamTrack): Promise<void> {
    if (this.livekitRoom) return this.publishToRelay(track, 'Microphone');
    if (this.mode === 'p2p_mesh' && this.localStream) {
      for (const [peerId, entry] of this.peerConns) {
        if (entry.audioSender) {
          await entry.audioSender.replaceTrack(track).catch(() => undefined);
        } else {
          entry.audioSender = entry.pc.addTrack(track, this.localStream);
          await this.renegotiatePeer(peerId, entry);
        }
      }
    }
  }

  private async publishLocalCameraTrack(track: MediaStreamTrack): Promise<void> {
    if (this.livekitRoom) return this.publishToRelay(track, 'Camera');
    if (this.mode === 'p2p_mesh' && this.localStream) {
      for (const [peerId, entry] of this.peerConns) {
        if (this.videoRoom() !== 'here') return; // somebody joined meanwhile
        if (entry.cameraSender) {
          await entry.cameraSender.replaceTrack(track).catch(() => undefined);
        } else {
          entry.cameraSender = entry.pc.addTrack(track, this.localStream);
          await this.renegotiatePeer(peerId, entry);
        }
      }
    }
  }

  // -------------------------------------------------------------------
  // P2P WebRTC Mesh
  // -------------------------------------------------------------------

  private reconcileP2PPeers(): void {
    const activeIds = new Set([...this.peersMeta.values()].filter((p) => !this.isSelfPeer(p)).map(peerKey));
    // First, so that who left does not count for the limit of who came.
    const gone: PeerConnEntry[] = [];
    for (const [pid, entry] of this.peerConns) {
      if (!activeIds.has(pid)) {
        gone.push(entry);
        this.closePeerEntry(pid, entry);
      }
    }
    for (const pid of activeIds) {
      const before = this.peerConns.get(pid);
      const entry = this.ensurePeerConnection(pid);
      // Deterministic impolite peer initiates the WebRTC offer to avoid glare.
      if (entry && entry !== before && this.myPeerId < pid) {
        void this.renegotiatePeer(pid, entry);
      }
    }
    // Links made while there was no room for video get it now.
    for (const [pid, entry] of this.peerConns) if (this.addVideo(entry)) void this.renegotiatePeer(pid, entry);
    for (const pid of this.heldGuests) {
      if (!activeIds.has(pid) || !this.peersMeta.get(pid)?.is_guest) this.heldGuests.delete(pid);
    }
    if (activeIds.size > 0) {
      if (this.notice === OTHER_LEFT) this.notice = '';
    } else if (gone.length > 0 && gone.every((l) => !l.connected)) {
      if (gone.some((l) => l.reported)) { // the other side gave up on this link first
        this.lost(CALL_BLOCKED);
        return;
      }
      this.notice = OTHER_LEFT;
    }
    this.checkLinks();
  }

  /**
   * Gives a direct link its time to connect, once it is answered. Until then LINK_ANSWER_MS runs, or,
   * for a guest whom a member's user is being asked about, ASKING_LIMIT_MS from the last `asking`.
   */
  private watchLink(peerId: string, entry: PeerConnEntry): void {
    if (entry.answered || entry.connected) return;
    entry.answered = true;
    if (entry.linkTimer) clearTimeout(entry.linkTimer);
    entry.linkTimer = setTimeout(() => this.linkFailed(peerId, entry), LINK_LIMIT_MS);
  }

  /** Tells the server, which may move the call to its call server, and the other side; if nothing comes, gives up. */
  private linkFailed(peerId: string, entry: PeerConnEntry): void {
    if (this.disposed || entry.failed) return;
    this.signalSocket()?.sendCallICEFailed(this.roomId, this.callId);
    if (entry.answered) {
      entry.reported = true;
      this.signalSocket()?.sendCallSignal(this.roomId, this.callId, peerId, 'link_failed', {});
    }
    const giveUp = () => {
      if (this.disposed) return;
      if (this.migrating || this.heldRelay) { // it is moving, or waits for the user's answer
        entry.linkTimer = setTimeout(giveUp, LINK_GRACE_MS);
        return;
      }
      entry.linkTimer = null;
      entry.failed = true;
      if (entry.answered && !entry.connected) this.signalSocket()?.sendCallLinkFailed(this.roomId, this.callId, peerId);
      this.checkLinks();
      this.emit();
    };
    if (entry.linkTimer) clearTimeout(entry.linkTimer);
    entry.linkTimer = setTimeout(giveUp, LINK_GRACE_MS);
  }

  /** Ends the call when none of its direct links works; one that works keeps it. */
  private checkLinks(): void {
    const links = [...this.peerConns.values()];
    if (this.mode !== 'p2p_mesh' || links.length === 0 || this.heldGuests.size > 0 || links.some((l) => !l.failed)) return;
    this.lost(links.some((l) => l.connected) ? CALL_LOST : links.some((l) => l.answered) ? CALL_BLOCKED : CALL_NO_ANSWER);
  }

  /** Tells a guest that our user is being asked about them, so that the missing answer is no failure. */
  private sayAsking(peerId: string): void {
    this.signalSocket()?.sendCallSignal(this.roomId, this.callId, peerId, 'asking', {});
  }

  /** Says it again while the question is open: a guest stops waiting ASKING_LIMIT_MS after the last one. */
  private keepAsking(): void {
    this.askingTimer ??= setInterval(() => {
      for (const id of this.heldGuests) this.sayAsking(id);
      if (this.heldGuests.size === 0) this.stopAsking();
    }, ASKING_AGAIN_MS);
  }

  private stopAsking(): void {
    if (this.askingTimer) clearInterval(this.askingTimer);
    this.askingTimer = null;
  }

  /** Puts our camera and shared screen on a link without them, if the direct call has room for them. */
  private addVideo(entry: PeerConnEntry): boolean {
    if (this.videoRoom() !== 'here') return false;
    const camera = entry.cameraSender ? undefined : this.localStream?.getVideoTracks()[0];
    const screen = entry.screenSender ? undefined : this.screenStream?.getVideoTracks()[0];
    if (camera) entry.cameraSender = entry.pc.addTrack(camera, this.localStream!);
    if (screen) entry.screenSender = entry.pc.addTrack(screen, this.screenStream!);
    return !!camera || !!screen;
  }

  private ensurePeerConnection(peerId: string): PeerConnEntry | null {
    const framed = !!this.frames && !this.peersMeta.get(peerId)?.is_guest;
    const existing = this.peerConns.get(peerId);
    // A link outside the cipher is kept only while this call's answer allows it.
    if (existing?.framed === framed && (framed || this.mayDropE2EE())) return existing;
    // A guest made a member (or back): transforms go on only before negotiation, so the link
    // is replaced, never reused.
    if (existing) this.closePeerEntry(peerId, existing);
    // A link outside the cipher in a member's call waits for the user's choice (KM-1): the
    // server alone says who is a guest.
    if (!framed && !this.mayDropE2EE()) {
      if (!this.heldGuests.has(peerId)) {
        this.heldGuests.add(peerId);
        this.sayAsking(peerId);
        this.keepAsking();
        this.emit();
      }
      return null;
    }

    const pc = new RTCPeerConnection({
      iceServers: this.iceServers, // the server's list, which may be empty: no other server is ever asked
      // Legacy encoded streams stall unless drained: only links behind the cipher ask for them.
      ...(framed ? this.frames?.rtcConfig() : {}),
    } as RTCConfiguration);
    const remoteStream = new MediaStream();
    const remoteScreenStream = new MediaStream();
    const entry: PeerConnEntry = {
      pc,
      remoteStream,
      remoteScreenStream,
      cameraStreamId: null,
      cameraSender: null,
      audioSender: null,
      screenSender: null,
      pendingCandidates: [],
      negotiation: Promise.resolve(),
      disconnectTimer: null,
      framed,
      guarded: false,
      connected: false,
      answered: false,
      reported: false,
      linkTimer: null,
      failed: false,
    };
    this.peerConns.set(peerId, entry);

    if (this.localStream) {
      for (const track of this.localStream.getAudioTracks()) entry.audioSender = pc.addTrack(track, this.localStream);
    }
    this.addVideo(entry);
    // Before any description: a transform must be on each transceiver before its answer is
    // applied (Chromium never runs one set later), or its media flows around the cipher.
    // A link that cannot be guarded is still made: every offer and answer guards again and
    // stops there, so it is never negotiated.
    try { this.guardLink(peerId, entry); } catch { /* never negotiated, as above */ }

    pc.ontrack = (ev) => {
      const incomingStream = ev.streams && ev.streams[0] ? ev.streams[0] : null;
      const track = ev.track;
      if (!track) return;
      try {
        this.guardLink(peerId, entry);
      } catch {
        return; // never shown unless it is decrypted
      }

      const peerMeta = this.peersMeta.get(peerId);
      const isSecondStream =
        !!incomingStream &&
        entry.cameraStreamId !== null &&
        incomingStream.id !== entry.cameraStreamId;
      const isScreenTrack =
        track.kind === 'video' &&
        (isSecondStream ||
          remoteStream.getVideoTracks().some((t) => t.id !== track.id && t.readyState === 'live') ||
          Boolean(peerMeta?.screen_share && !peerMeta?.video));

      const targetStream = isScreenTrack ? remoteScreenStream : remoteStream;
      if (!isScreenTrack && incomingStream && entry.cameraStreamId === null) {
        entry.cameraStreamId = incomingStream.id;
      }

      // Drop stale ended video tracks on the target stream before attaching the new one.
      if (track.kind === 'video') {
        for (const existingTrack of targetStream.getVideoTracks()) {
          if (existingTrack.id !== track.id && (isScreenTrack || existingTrack.readyState !== 'live')) {
            targetStream.removeTrack(existingTrack);
          }
        }
      }
      if (!targetStream.getTrackById(track.id)) {
        targetStream.addTrack(track);
      }

      const removeTrack = () => {
        if (targetStream.getTrackById(track.id)) {
          targetStream.removeTrack(track);
          this.emit();
        }
      };
      track.onended = removeTrack;
      if (incomingStream) {
        incomingStream.addEventListener(
          'removetrack',
          (remEv) => {
            if (remEv.track.id === track.id) removeTrack();
          },
          { once: true },
        );
      }
      this.emit();
    };

    pc.onicecandidate = (ev) => {
      if (ev.candidate) {
        this.signalSocket()?.sendCallSignal(this.roomId, this.callId, peerId, 'ice', ev.candidate.toJSON());
      }
    };

    pc.oniceconnectionstatechange = () => {
      const st = pc.iceConnectionState;
      if (st === 'connected' || st === 'completed') {
        if (entry.disconnectTimer) {
          clearTimeout(entry.disconnectTimer);
          entry.disconnectTimer = null;
        }
        if (entry.linkTimer) clearTimeout(entry.linkTimer);
        entry.linkTimer = null;
        entry.connected = true;
        entry.failed = false;
        this.emit();
      } else if (st === 'failed') {
        this.linkFailed(peerId, entry);
      } else if (st === 'disconnected' && !entry.disconnectTimer) {
        entry.disconnectTimer = setTimeout(() => {
          entry.disconnectTimer = null;
          if (!this.disposed && this.mode === 'p2p_mesh' && pc.iceConnectionState === 'disconnected') {
            this.signalSocket()?.sendCallICEFailed(this.roomId, this.callId);
          }
        }, 8000);
      }
    };

    entry.linkTimer = setTimeout(() => this.linkFailed(peerId, entry), LINK_ANSWER_MS);
    return entry;
  }

  private async resendUnansweredOffers(peers: CallPeer[]): Promise<void> {
    for (const peer of peers) {
      const id = peerKey(peer);
      if (this.heldGuests.has(id)) this.sayAsking(id); // the first time, their socket may not have been there
      const entry = !this.isSelfPeer(peer) && this.myPeerId < id && this.peersMeta.has(id) ? this.ensurePeerConnection(id) : null;
      if (entry) await this.renegotiatePeer(id, entry, true);
    }
  }

  private renegotiatePeer(peerId: string, entry: PeerConnEntry, resendUnanswered = false): Promise<void> {
    const next = entry.negotiation.then(async () => {
      if (this.disposed || this.mode !== 'p2p_mesh' || this.peerConns.get(peerId) !== entry) return;
      if (resendUnanswered && entry.pc.remoteDescription) return;
      try {
        this.guardLink(peerId, entry);
        if (!resendUnanswered || entry.pc.localDescription?.type !== 'offer') {
          const offer = await entry.pc.createOffer();
          await entry.pc.setLocalDescription(offer);
        }
        this.signalSocket()?.sendCallSignal(this.roomId, this.callId, peerId, 'offer', entry.pc.localDescription);
      } catch {
        // A later ready notification or media change may retry this negotiation.
      }
    });
    entry.negotiation = next.catch(() => undefined);
    return entry.negotiation;
  }

  /** A member's link carries only frame-encrypted media; throws (so nothing is negotiated) if it cannot. */
  private guardLink(peerId: string, entry: PeerConnEntry): void {
    if (!this.frames || !entry.framed) return;
    entry.guarded = false;
    this.frames.guard(entry.pc, peerId);
    entry.guarded = true;
  }

  private async flushCandidates(entry: PeerConnEntry): Promise<void> {
    const queued = entry.pendingCandidates.splice(0, entry.pendingCandidates.length);
    for (const c of queued) {
      await entry.pc.addIceCandidate(new RTCIceCandidate(c)).catch(() => undefined);
    }
  }

  private closePeerEntry(peerId: string, entry: PeerConnEntry): void {
    if (entry.disconnectTimer) {
      clearTimeout(entry.disconnectTimer);
      entry.disconnectTimer = null;
    }
    if (entry.linkTimer) clearTimeout(entry.linkTimer);
    entry.linkTimer = null;
    try {
      entry.pc.ontrack = null;
      entry.pc.onicecandidate = null;
      entry.pc.oniceconnectionstatechange = null;
      entry.pc.close();
    } catch {
      // Ignore.
    }
    this.frames?.forget(entry.pc); // a pipe broken on it is a normal end now
    this.peerConns.delete(peerId);
  }

  private closeAllPeerConnections(): void {
    for (const [peerId, entry] of Array.from(this.peerConns.entries())) {
      this.closePeerEntry(peerId, entry);
    }
  }

  // -------------------------------------------------------------------
  // Lazy-Loaded LiveKit SFU
  // -------------------------------------------------------------------

  private async connectLiveKit(url: string, token: string): Promise<void> {
    const callId = this.callId;
    this.relayCall = callId;
    try {
      await this.connectLiveKitFor(callId, url, token);
    } catch (e) {
      await this.disconnectLiveKit();
      throw e;
    } finally {
      if (this.relayCall === callId) this.relayCall = '';
    }
  }

  private async connectLiveKitFor(callId: string, url: string, token: string): Promise<void> {
    // Rechecked after every await: a relay is made only for the call it was agreed for.
    const gone = () => this.disposed || this.callId !== callId;
    await this.disconnectLiveKit();
    // Dynamic import keeps livekit-client completely out of the cold chat bundle.
    const { Room, RoomEvent, Track } = await import('livekit-client');
    if (gone()) return;
    // A member-only call is frame-encrypted through the SFU with our call keys (LiveKit identity =
    // peer ID); a guest's browser has none, and with a guest in the call it goes without.
    const e2ee = this.sfuE2EE();
    // The roster can change during any await above (a guest joining after the caller let this
    // step go ahead encrypted): a connection without frame encryption waits for the user's answer.
    if (!e2ee && !this.mayDropE2EE()) {
      this.heldRelay = () => this.connectLiveKitFor(callId, url, token);
      this.emit();
      return;
    }
    const keys = e2ee ? await (await import('./sfuE2EE')).SfuKeys.create(this.myPeerId) : null;
    if (gone()) return;

    // adaptiveStream: false prevents LiveKit from pausing remote video tracks
    // when rendered via MediaStream srcObject instead of RemoteTrack.attach().
    // stopLocalTrackOnUnpublish: false ensures LiveKit never stops our shared
    // localStream / screenStream tracks when stepping down from SFU to P2P.
    const room = new Room({
      adaptiveStream: false,
      dynacast: true,
      stopLocalTrackOnUnpublish: false,
      ...(keys ? { encryption: { keyProvider: keys, worker: sfuWorker() } } : {}),
    });
    this.livekitRoom = room;
    this.relayE2EE = e2ee;
    this.relayAccess = { url, token };
    if (keys) {
      this.sfuKeys = keys;
      keys.videoSenders = () => [...room.localParticipant.videoTrackPublications.values()].flatMap((p) => p.track?.sender ?? []);
      // Encrypting before anything is published: a frame with no key yet is dropped, never sent.
      await room.setE2EEEnabled(true);
      void this.keySinks?.attach(keys).catch((e: unknown) => {
        if (this.sfuKeys !== keys) return;
        this.relayKeyFailure = { sink: keys, generation: this.keys?.sendingGeneration ?? 0, peers: new Set(this.peersMeta.keys()) };
        this.keyFailure(e);
      });
    }
    this.emit(); // without frame encryption, the relay can read what is published from here on
    if (gone()) {
      if (this.livekitRoom === room) await this.disconnectLiveKit();
      return;
    }

    const syncParticipantStreams = (participant: LiveKitRemoteParticipant) => {
      let bucket = this.livekitStreams.get(participant.identity);
      if (!bucket) {
        bucket = { cam: new MediaStream(), screen: new MediaStream() };
        this.livekitStreams.set(participant.identity, bucket);
      }

      const desiredCam = new Map<string, MediaStreamTrack>();
      const desiredScreen = new Map<string, MediaStreamTrack>();
      for (const pub of participant.trackPublications.values()) {
        const track = pub.track?.mediaStreamTrack;
        if (!track) continue;
        if (pub.source === Track.Source.ScreenShare) {
          desiredScreen.set(track.id, track);
        } else {
          desiredCam.set(track.id, track);
        }
      }

      // Mutate streams in place so <audio> playback does not reset when a peer toggles video.
      for (const t of bucket.cam.getTracks()) {
        if (!desiredCam.has(t.id)) bucket.cam.removeTrack(t);
      }
      for (const t of desiredCam.values()) {
        if (!bucket.cam.getTrackById(t.id)) bucket.cam.addTrack(t);
      }
      for (const t of bucket.screen.getTracks()) {
        if (!desiredScreen.has(t.id)) bucket.screen.removeTrack(t);
      }
      for (const t of desiredScreen.values()) {
        if (!bucket.screen.getTrackById(t.id)) bucket.screen.addTrack(t);
      }

      this.emit();
    };

    room.on(RoomEvent.TrackSubscribed, (_track, _pub, participant) => {
      syncParticipantStreams(participant);
    });
    room.on(RoomEvent.TrackUnsubscribed, (_track, _pub, participant) => {
      syncParticipantStreams(participant);
    });
    room.on(RoomEvent.ParticipantDisconnected, (participant) => {
      this.livekitStreams.delete(participant.identity);
      this.checkRoster();
      this.emit();
    });
    room.on(RoomEvent.ParticipantConnected, () => {
      this.checkRoster();
      this.emit();
    });
    // A frame that failed to decrypt or had no key: stall recovery tells a key mismatch from a
    // decoder stall by these (§1.2).
    room.on(RoomEvent.EncryptionError, (error: Error & { participantIdentity?: string }, participant?: { identity: string }) => {
      const id = participant?.identity ?? error.participantIdentity;
      if (id) this.stall?.failed(id, Date.now());
    });

    await room.connect(url, token);
    if (gone()) {
      if (this.livekitRoom === room) this.livekitRoom = null;
      await room.disconnect(false);
      return;
    }

    // LiveKit gave up reconnecting, or the server ended this connection. It does that too when
    // the call moves on, which another step here then carries out.
    room.on(RoomEvent.Disconnected, () => {
      setTimeout(() => void this.runMediaTransition(async () => {
        if (this.livekitRoom === room) await this.disconnectLiveKit();
      }), LOST_GRACE_MS);
    });

    for (const participant of room.remoteParticipants.values()) {
      syncParticipantStreams(participant);
    }
    this.checkRoster();

    // Publish already-captured local tracks directly so we never open duplicate hardware captures.
    // Let failures propagate so handleMigrate rolls back cleanly instead of leaving silent tracks.
    if (this.localStream) {
      for (const audioTrack of this.localStream.getAudioTracks()) {
        if (audioTrack.readyState !== 'live') continue;
        audioTrack.enabled = this.audioEnabled;
        await room.localParticipant.publishTrack(audioTrack, {
          source: Track.Source.Microphone,
          stopMicTrackOnMute: false,
        });
      }
      if (this.videoEnabled) {
        for (const videoTrack of this.localStream.getVideoTracks()) {
          if (videoTrack.readyState !== 'live') continue;
          await room.localParticipant.publishTrack(videoTrack, {
            source: Track.Source.Camera,
          });
        }
      }
    }
    if (this.screenStream) {
      const scrTrack = this.screenStream.getVideoTracks()[0];
      if (scrTrack && scrTrack.readyState === 'live') {
        await room.localParticipant.publishTrack(scrTrack, {
          source: Track.Source.ScreenShare,
        });
      }
    }
    // A guest who came or went while this connected: the connection follows the roster now.
    this.syncRelayE2EE();
  }

  private async disconnectLiveKit(): Promise<void> {
    if (!this.livekitRoom) return;
    const room = this.livekitRoom;
    this.livekitRoom = null;
    this.relayE2EE = false;
    if (this.sfuKeys) this.keySinks?.detach(this.sfuKeys);
    this.sfuKeys = null;
    this.livekitStreams.clear();
    try {
      // Pass stopTracks = false so shared localStream / screenStream tracks survive SFU -> P2P step-down.
      await room.disconnect(false);
    } catch {
      // Ignore.
    }
  }

  // -------------------------------------------------------------------
  // State & Snapshot Projection
  // -------------------------------------------------------------------

  private syncPeersMeta(peers: CallPeer[]): void {
    this.peersMeta.clear();
    for (const p of peers) {
      this.peersMeta.set(peerKey(p), p);
    }
    this.syncKeys();
    this.checkRoster();
  }

  /**
   * Rotation v2 Q4: a LiveKit participant whose identity (our peer ID) is not on the call roster
   * was not seated by the server, for example a removed participant reconnecting with a token it
   * kept. Its media stays unreadable to it after rotation; this makes it visible.
   */
  private checkRoster(): void {
    const room = this.livekitRoom;
    const found = room ? [...room.remoteParticipants.values()].map((p) => p.identity).filter((id) => !this.peersMeta.has(id)).sort() : [];
    if (found.join('\n') === this.unrostered.join('\n')) return;
    for (const id of found) if (!this.unrostered.includes(id)) console.warn('[call] SFU participant not on the call roster', id);
    this.unrostered = found;
  }

  /** What rotation recorded (telemetry; never a key). Newest last, at most 200. */
  keyEventLog(): readonly KeyEvent[] {
    return this.keyEvents;
  }

  private recordKeyEvent(e: KeyEvent): void {
    this.keyEvents.push(e);
    if (this.keyEvents.length > 200) this.keyEvents.shift();
    if (e.kind !== 'call_key_keyframe' && e.kind !== 'call_key_jump') console.info('[call-e2ee]', e.kind, e);
  }

  private startStallWatch(keys: CallKeys): void {
    this.stopStallWatch();
    const stall = new StallWatch({
      hello: (peer) => this.keys === keys && keys.recover(peer),
      event: (e) => this.recordKeyEvent(e),
    });
    keys.answered = (peer) => stall.answered(peer);
    keys.installed = (peer) => {
      stall.installed(peer);
      if (this.keys !== keys) return;
      this.relayKeyFailure?.peers.delete(peer);
      this.refreshKeyTrouble();
    };
    this.stall = stall;
    this.stallRoster = '';
    this.stallTimer = setInterval(() => void this.pollStalls(stall), STALL_LIMITS.pollMs);
  }

  private stopStallWatch(): void {
    if (this.stallTimer) clearInterval(this.stallTimer);
    this.stallTimer = null;
    this.stall = null;
  }

  /** inbound-rtp packets and decoded frames (video) or real samples (audio), per sender track. */
  private async pollStalls(stall: StallWatch): Promise<void> {
    const reports: [string, Promise<RTCStatsReport | undefined>][] = [];
    if (this.livekitRoom && this.relayE2EE) {
      for (const p of this.livekitRoom.remoteParticipants.values()) {
        for (const pub of p.trackPublications.values()) if (pub.track) reports.push([p.identity, pub.track.getRTCStatsReport().catch(() => undefined)]);
      }
    } else {
      for (const [peer, link] of this.peerConns) if (link.framed) reports.push([peer, link.pc.getStats().catch(() => undefined)]);
    }
    const now = Date.now();
    const seen = new Map<string, Set<string>>();
    for (const [peer, pending] of reports) {
      const report = await pending;
      const tracks = seen.get(peer) ?? new Set<string>();
      seen.set(peer, tracks);
      report?.forEach((r: Record<string, unknown>) => {
        if (r.type !== 'inbound-rtp') return;
        const n = (k: string) => (typeof r[k] === 'number' ? (r[k] as number) : 0);
        const video = r.kind === 'video' || r.mediaType === 'video';
        const sample: TrackSample = { packets: n('packetsReceived'), decoded: video ? n('framesDecoded') : n('totalSamplesReceived') - n('concealedSamples') };
        const id = String(r.id);
        tracks.add(id);
        stall.sample(peer, id, sample, now);
      });
    }
    if (this.stall !== stall) return;
    stall.keepOnly(seen);
    stall.tick(now);
    this.refreshKeyTrouble();
  }

  /** The key failed where frames are encrypted, or must start afresh: the call ends here. */
  private keyFatal(restart: boolean, e?: unknown): void {
    if (this.disposed) return;
    const message = restart ? 'Rejoining the call to refresh its encryption keys' : `Encrypted call media stopped: ${e instanceof Error ? e.message : 'the call key could not be applied'}`;
    this.dispose();
    if (this.opts.onKeyFailure) this.opts.onKeyFailure(restart, message);
    else this.opts.onEnded?.();
  }

  // One CallKeys per call: a new call ID starts a new key, and peers that left take theirs along.
  private syncKeys(): void {
    const crypto = this.opts.e2ee;
    if (!crypto || !this.frames || this.disposed || !this.callId) return;
    if (this.keys?.callId !== this.callId) {
      this.keys?.close();
      const callId = this.callId;
      const keys = new CallKeys(callId, this.roomId, crypto, this.keySinks ?? this.frames,
        (peer, data) => this.signalSocket()?.sendCallSignal(this.roomId, callId, peer, 'e2ee_key', data),
        (e) => this.keyFailure(e), {
          onFatal: (e) => this.keyFatal(false, e),
          onRestart: () => this.keyFatal(true),
          onEvent: (e) => this.recordKeyEvent(e),
        });
      this.keys = keys;
      this.startStallWatch(keys);
      void keys.start().then(() => this.refreshKeyTrouble(), (e: unknown) => this.keyFailure(e));
    }
    const members = new Map<string, string>();
    for (const p of this.peersMeta.values()) {
      if (!this.isSelfPeer(p) && !p.is_guest) members.set(peerKey(p), p.user_id);
    }
    const roster = [...members.keys()].sort().join('\n');
    if (this.stall && roster !== this.stallRoster) {
      // A roster update restarts stopped recovery; departed senders stop counting.
      for (const peer of this.stallRoster.split('\n')) if (peer && !members.has(peer)) this.stall.forget(peer);
      this.stall.roster();
    }
    this.stallRoster = roster;
    void this.keys.setMembers(members).then(() => this.refreshKeyTrouble(), (e: unknown) => this.keyFailure(e));
  }

  private keyFailure(e: unknown): void {
    if (this.disposed) return;
    // The screen says what it means for the people in the call (keyTrouble), and only while it lasts.
    console.warn('[call-e2ee]', e instanceof Error ? e.message : 'the call keys could not be exchanged');
    this.refreshKeyTrouble();
  }

  /** What the call screen says about call keys that do not work: display only. */
  private keyTroubles(): Pick<HybridCallSnapshot, 'keyTrouble' | 'relayKeyTrouble' | 'keysPending'> {
    const how = this.encryption();
    // A relay connection without frame encryption uses no call keys.
    if (!this.keys || (how !== 'e2ee' && how !== 'guests')) return {};
    let pending = this.keys.pending;
    for (const p of this.peersMeta.values()) pending ||= this.stall?.untried(peerKey(p)) ?? false;
    const keyTrouble = this.keys.trouble((peer) => this.stall?.closed(peer) ?? false).flatMap((t) => {
      // The relay names a participant once both of us are connected to it.
      const relay = this.livekitRoom;
      if (relay ? relay.state !== 'reconnecting' && relay.remoteParticipants.has(t.peer) : this.peerConns.get(t.peer)?.connected) return [t];
      // No connection yet, or a failed one: a key that is only late or unconfirmed is not the reason.
      pending = true;
      const { peer } = t;
      const from = t.from === 'missing' ? undefined : t.from;
      const to = t.to === 'unsent' ? t.to : undefined;
      return from || to ? [{ peer, ...(from ? { from } : {}), ...(to ? { to } : {}) }] : [];
    });
    const f = this.relayKeyFailure;
    // It lasts until every key it may have missed was replaced: our next key reaches every sink or
    // ends the call, and a member's counts as installed only once every sink has it.
    const relay = !!f && f.sink === this.sfuKeys
      && (this.keys.sendingGeneration <= f.generation || [...this.peersMeta.values()].some((p) => !this.isSelfPeer(p) && f.peers.has(peerKey(p))));
    return { ...(keyTrouble.length > 0 ? { keyTrouble } : {}), ...(relay ? { relayKeyTrouble: true } : {}), ...(pending ? { keysPending: true } : {}) };
  }

  /** Shows key trouble that began or ended since the last snapshot. */
  private refreshKeyTrouble(): void {
    if (!this.disposed && JSON.stringify(this.keyTroubles()) !== this.shownKeyTrouble) this.emit();
  }

  private encryption(): CallEncryption {
    if (!this.frames) return 'transit';
    if (this.livekitRoom) return this.relayE2EE ? 'e2ee' : 'relay';
    if (this.mode === 'sfu_livekit') return 'relay';
    // From the links themselves: any link not behind the cipher means not end to end.
    for (const p of this.peersMeta.values()) if (p.is_guest && !this.isSelfPeer(p)) return 'guests';
    for (const link of this.peerConns.values()) if (!link.guarded) return 'guests';
    return 'e2ee';
  }

  private sendMediaUpdate(): boolean {
    return this.signalSocket()?.sendCallMedia(this.roomId, this.callId, {
      audio: this.audioEnabled,
      video: this.videoEnabled || (!!this.waiting && !this.waiting.screen),
      screenShare: this.screenShareEnabled || !!this.waiting?.screen,
      protectIp: this.protectIp || this.protectIpPending,
    }) ?? false;
  }

  private emit(): void {
    if (this.disposed) return;
    const tiles: CallParticipantTile[] = [];

    // Always place local participant first.
    tiles.push({
      id: this.myPeerId,
      displayName: this.opts.localDisplayName || 'You',
      isLocal: true,
      isGuest: this.opts.isGuest,
      audio: this.audioEnabled,
      video: this.videoEnabled,
      screenShare: this.screenShareEnabled,
      stream: this.localStream,
      screenStream: this.screenStream,
    });

    for (const peer of this.peersMeta.values()) {
      if (this.isSelfPeer(peer)) continue;
      const pid = peerKey(peer);
      let stream: MediaStream | null = null;
      let screenStream: MediaStream | null = null;
      let link: CallParticipantTile['link'];
      if (this.mode === 'sfu_livekit') {
        const lk = this.livekitStreams.get(pid) ?? this.livekitStreams.get(peer.user_id);
        stream = lk && lk.cam.getTracks().length > 0 ? lk.cam : null;
        screenStream = lk && lk.screen.getTracks().length > 0 ? lk.screen : null;
      } else {
        const conn = this.peerConns.get(pid) ?? this.peerConns.get(peer.user_id);
        stream = conn?.remoteStream ?? null;
        if (conn?.failed) link = 'failed';
        else if (conn && !conn.connected) link = 'connecting';
        screenStream =
          conn && conn.remoteScreenStream.getVideoTracks().some((t) => t.readyState === 'live')
            ? conn.remoteScreenStream
            : null;
      }
      tiles.push({
        id: pid,
        displayName: peer.display_name || peer.user_id,
        isLocal: false,
        isGuest: peer.is_guest,
        audio: peer.audio,
        video: peer.video,
        screenShare: peer.screen_share,
        stream,
        screenStream,
        ...(link ? { link } : {}),
      });
    }

    const troubles = this.keyTroubles();
    this.shownKeyTrouble = JSON.stringify(troubles);
    this.opts.onChange({
      ...troubles,
      callId: this.callId,
      roomId: this.roomId,
      mode: this.mode,
      sfuSticky: this.sfuSticky,
      migrating: this.migrating,
      migrationReason: this.migrationReason,
      audio: this.audioEnabled,
      video: this.videoEnabled,
      screenShare: this.screenShareEnabled,
      protectIp: this.protectIp,
      protectIpPending: this.protectIpPending,
      startedAt: this.startedAt,
      notice: this.notice,
      encryption: this.encryption(),
      ...(this.mayDropE2EE() ? {} : this.heldRelay ? { consent: 'relay' as const } : this.heldGuests.size > 0 ? { consent: 'guests' as const } : {}),
      ...(this.unrostered.length > 0 ? { unrostered: [...this.unrostered] } : {}),
      tiles,
    });
  }
}
