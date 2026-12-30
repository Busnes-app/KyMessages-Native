// Receiver stall recovery (rotation v2 §1.2 receiver step 4 and §5.7): a sender whose packets
// arrive but whose frames neither decode nor open has a key we lack, so we ask it for its key
// again with a hello. Works with old senders too: every sender answers a member's hello with its
// current key. A stall without failed frames is a decoder problem, and only recorded.

export interface StallLimits {
  /** A track is stalled when its packets grew over this window but nothing decoded. */
  stallMs: number;
  pollMs: number;
  /** The first interval between recovery hellos to one sender; doubles while unanswered. */
  helloEvery: number;
  helloMaxInterval: number;
  /** At most this many recovery hellos in any helloWindow, across all senders. */
  helloCallMax: number;
  helloWindow: number;
  /** Stop after this many unanswered hellos to one sender. */
  helloUnanswered: number;
}

export const STALL_LIMITS: StallLimits = {
  stallMs: 2000, pollMs: 500, helloEvery: 5000, helloMaxInterval: 40_000,
  helloCallMax: 4, helloWindow: 5000, helloUnanswered: 6,
};

/** RECOVERY_MAX (§1.2): the target from the first failed frame to the first that opens. */
export const RECOVERY_MAX = STALL_LIMITS.stallMs + STALL_LIMITS.pollMs + 2000;

/** One inbound track's counters: packets received, and frames (or real audio samples) decoded. */
export interface TrackSample { packets: number; decoded: number }

interface Sender {
  tracks: Map<string, { t: number; s: TrackSample }[]>;
  lastFailed: number;
  /** When this sender's current key-mismatch stall began (it orders the call-wide limit). */
  stallSince?: number;
  decodeStall: boolean;
  /** Its frames did not open, and nothing from it has decoded since (closed()). */
  closed: boolean;
  /** A new key came while closed, and nothing has decoded since (untried()). */
  untried: boolean;
  /** A frame did not open since the last new key. */
  failedSince: boolean;
  unanswered: number;
  next: number;
  /** The last recovery hello to this sender: the call-wide limit goes round, longest waiting first. */
  lastHello: number;
  stopped: boolean;
  stalledRecorded: boolean;
}

/**
 * Fed every POLL_MS with each sender's inbound counters and, as they happen, the frames from a
 * sender that did not open. `hello(peer)` sends the recovery hello (CallKeys.recover).
 */
export class StallWatch {
  private readonly senders = new Map<string, Sender>();
  private readonly sentAt: number[] = [];
  private readonly limits: StallLimits;

  constructor(
    private readonly hooks: {
      hello: (peer: string) => boolean;
      event: (e: { kind: 'call_key_stalled' | 'call_media_stalled'; peer: string }) => void;
    },
    limits: Partial<StallLimits> = {},
  ) {
    this.limits = { ...STALL_LIMITS, ...limits };
  }

  private sender(peer: string): Sender {
    let s = this.senders.get(peer);
    if (!s) {
      s = { tracks: new Map(), lastFailed: -Infinity, decodeStall: false, closed: false, untried: false, failedSince: false, unanswered: 0, next: 0, lastHello: -Infinity, stopped: false, stalledRecorded: false };
      this.senders.set(peer, s);
    }
    return s;
  }

  /** A frame from peer failed to open (or had no key), now. */
  failed(peer: string, now: number): void {
    const s = this.sender(peer);
    s.lastFailed = now;
    s.failedSince = true;
  }

  /** A key from peer opened, whether accepted or refused: its hellos are answered. */
  answered(peer: string): void {
    const s = this.senders.get(peer);
    if (!s) return;
    s.unanswered = 0;
    s.stopped = false;
    s.stalledRecorded = false;
  }

  /**
   * For the call screen: peer's frames arrive but do not open. It ends when something from peer
   * decodes, not when packets merely stop (a muted sender). A new key makes it untried().
   */
  closed(peer: string): boolean {
    return this.senders.get(peer)?.closed ?? false;
  }

  /** For the call screen: peer's frames did not open, and nothing shows yet that its new key does better. */
  untried(peer: string): boolean {
    return this.senders.get(peer)?.untried ?? false;
  }

  /** A new key from peer is installed: whether its frames open is not known yet. */
  installed(peer: string): void {
    const s = this.senders.get(peer);
    if (!s) return;
    s.failedSince = false;
    if (s.closed) s.untried = true;
    s.closed = false;
  }

  /** A roster update restarts stopped senders, with the interval reset. */
  roster(): void {
    for (const s of this.senders.values()) {
      s.unanswered = 0;
      s.stopped = false;
      s.stalledRecorded = false;
      s.next = 0;
    }
  }

  forget(peer: string): void {
    this.senders.delete(peer);
  }

  sample(peer: string, track: string, sample: TrackSample, now: number): void {
    const s = this.sender(peer);
    const h = s.tracks.get(track) ?? [];
    h.push({ t: now, s: sample });
    // Keep one sample at or before the window's start, and everything after it.
    while (h.length > 1 && h[1].t <= now - this.limits.stallMs) h.shift();
    s.tracks.set(track, h);
  }

  /** Tracks that are gone (unsubscribed, link closed) stop counting. */
  keepTracks(peer: string, tracks: Set<string>): void {
    const s = this.senders.get(peer);
    if (!s) return;
    for (const id of s.tracks.keys()) if (!tracks.has(id)) s.tracks.delete(id);
  }

  /**
   * One poll's tracks, per sender: every other track goes, including all of a sender the poll
   * did not see at all (its tracks unsubscribed, or the transport changed).
   */
  keepOnly(seen: Map<string, Set<string>>): void {
    for (const peer of this.senders.keys()) this.keepTracks(peer, seen.get(peer) ?? new Set());
  }

  private stalled(s: Sender, now: number): boolean {
    for (const h of s.tracks.values()) {
      const first = h[0];
      const last = h[h.length - 1];
      // A track no longer sampled (gone from the stats) has a frozen history: it says nothing.
      if (h.length < 2 || first.t > now - this.limits.stallMs || last.t < now - this.limits.stallMs) continue;
      if (last.s.packets > first.s.packets && last.s.decoded <= first.s.decoded) return true;
    }
    return false;
  }

  /** Something from the sender decoded between its last two samples. */
  private flows(s: Sender): boolean {
    for (const h of s.tracks.values()) if (h.length > 1 && h[h.length - 1].s.decoded > h[h.length - 2].s.decoded) return true;
    return false;
  }

  /** Runs every POLL_MS after the samples are in. */
  tick(now: number): void {
    const { stallMs, helloEvery, helloMaxInterval, helloCallMax, helloWindow, helloUnanswered } = this.limits;
    while (this.sentAt.length > 0 && this.sentAt[0] <= now - helloWindow) this.sentAt.shift();
    const due: [string, Sender][] = [];
    for (const [peer, s] of this.senders) {
      if (!this.stalled(s, now)) {
        if (this.flows(s)) s.closed = s.untried = false;
        // Frames flow again: a later stall starts afresh.
        if (s.stallSince !== undefined || s.decodeStall) {
          s.stallSince = undefined;
          s.decodeStall = false;
          s.unanswered = 0;
          s.stopped = false;
          s.stalledRecorded = false;
          s.next = 0;
        }
        continue;
      }
      if (s.lastFailed < now - stallMs) {
        // Every frame opens, but nothing decodes (or audio is all concealment): not a key problem.
        if (!s.decodeStall) this.hooks.event({ kind: 'call_media_stalled', peer });
        s.decodeStall = true;
        s.closed = s.untried = false;
        continue;
      }
      s.stallSince ??= now;
      if (s.failedSince) {
        s.closed = true;
        s.untried = false;
      }
      if (s.stopped) continue;
      if (s.unanswered >= helloUnanswered) {
        if (now >= s.next) {
          s.stopped = true;
          if (!s.stalledRecorded) this.hooks.event({ kind: 'call_key_stalled', peer });
          s.stalledRecorded = true;
        }
        continue;
      }
      if (now >= s.next) due.push([peer, s]);
    }
    // The call-wide limit, shared in turn: the sender waiting longest for a hello first, then
    // the oldest stall.
    due.sort((a, b) => a[1].lastHello - b[1].lastHello || a[1].stallSince! - b[1].stallSince!);
    for (const [peer, s] of due) {
      if (this.sentAt.length >= helloCallMax) break;
      if (!this.hooks.hello(peer)) continue;
      this.sentAt.push(now);
      s.lastHello = now;
      s.unanswered++;
      s.next = now + Math.min(helloEvery * 2 ** (s.unanswered - 1), helloMaxInterval);
    }
  }
}
