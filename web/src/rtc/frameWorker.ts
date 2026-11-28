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
  // A new send key starts with a key frame, so peers that just got it can decode at once.
  if (e.data.op === 'send') for (const t of videoSenders) void t.generateKeyFrame?.().catch(() => undefined);
};
scope.onrtctransform = (e) => {
  const t = e.transformer;
  const video = t.options.kind === 'video';
  if (video && t.options.side === 'send') videoSenders.add(t);
  // Frames dropped before a peer's key arrived took its key frame along: ask for another at the
  // first frame that opens after a drop, and at most once a second while frames do not open.
  let asked = 0;
  let dropping = false;
  const onFrame = video && t.options.side === 'recv' ? (passed: boolean) => {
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
  void t.readable.pipeThrough(cipher.stream(t.options, onFrame)).pipeTo(t.writable)
    .catch(() => undefined).finally(() => videoSenders.delete(t));
};
