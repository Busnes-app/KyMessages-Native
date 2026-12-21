// The RTCRtpScriptTransform worker: runs FrameCipher on each encoded frame (frameCrypto.ts).
import { applyMessage, FrameCipher, type FrameOptions, type WorkerMessage } from './frameCrypto';

interface Transformer {
  readable: ReadableStream;
  writable: WritableStream;
  options: FrameOptions;
  generateKeyFrame?: () => Promise<unknown>;
  sendKeyFrameRequest?: () => Promise<unknown>;
}
interface TransformEvent extends Event { transformer: Transformer }

const cipher = new FrameCipher();
const videoSenders = new Set<Transformer>();
const scope = self as unknown as {
  onmessage: ((e: MessageEvent<WorkerMessage>) => void) | null;
  onrtctransform: ((e: TransformEvent) => void) | null;
};

scope.onmessage = (e) => {
  // Only the page that made this dedicated worker can post to it; refuse anything else anyway.
  if (e.origin && e.origin !== self.location.origin) return;
  applyMessage(cipher, e.data);
  // A new send key starts with a key frame, so peers that just got it can decode at once; the
  // page asks for more once receivers acknowledge the key (rotation v2 §1.4).
  if (e.data.op === 'send' || e.data.op === 'keyframe') for (const t of videoSenders) void t.generateKeyFrame?.().catch(() => undefined);
};

// Tells the page which peer's frames did not open, at most every 250 ms per peer: a stall with
// failed frames is a key mismatch, and the page asks that peer for its key (rotation v2 §1.2).
const reported = new Map<string, number>();
function failed(peer: string): void {
  const now = Date.now();
  if (now - (reported.get(peer) ?? 0) < 250) return;
  reported.set(peer, now);
  (self as unknown as { postMessage(m: unknown): void }).postMessage({ failed: peer });
}
// Tells the page once that the cipher failed: the call cannot go on encrypted (CallFrames ends it).
let faulted = false;
function broken(): void {
  if (faulted) return;
  faulted = true;
  (self as unknown as { postMessage(m: unknown): void }).postMessage({ broken: true });
}
scope.onrtctransform = (e) => {
  const t = e.transformer;
  const video = t.options.kind === 'video';
  if (video && t.options.side === 'send') videoSenders.add(t);
  // Frames dropped before a peer's key arrived took its key frame along: ask for another at the
  // first frame that opens after a drop, and at most once a second while frames do not open.
  let asked = 0;
  let dropping = false;
  const recv = t.options.side === 'recv';
  const onFrame = recv ? (passed: boolean) => {
    if (!passed) failed(t.options.peer);
    if (!video) return;
    if (passed) {
      if (!dropping) return;
      dropping = false;
    } else {
      dropping = true;
      if (Date.now() - asked < 1000) return;
    }
    asked = Date.now();
    void t.sendKeyFrameRequest?.().catch(() => undefined);
  } : undefined;
  // A pipe that ends with an error when its link closes is normal and the worker cannot tell it
  // from any other, so only the cipher throwing (never part of a normal end) is reported.
  void t.readable.pipeThrough(cipher.stream(t.options, onFrame, broken)).pipeTo(t.writable)
    .catch(() => undefined).finally(() => videoSenders.delete(t));
};
