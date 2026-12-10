import FrameWorker from './frameWorker?worker&inline';
import SfuWorker from './sfuWorker?worker&inline';

// These workers handle call media keys. The hosted build embeds them in its entry script so that
// script's SRI hash covers them: Integrity-Policy does not cover a worker file.
export const frameWorker = (): Worker => new FrameWorker();
export const sfuWorker = (): Worker => new SfuWorker();
