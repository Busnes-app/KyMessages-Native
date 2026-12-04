// livekit-client plays a received track as it is when the SFU says the track is not encrypted, and
// a local 'enable' message can turn encryption off. The SFU is the server: for a member, every
// frame is encrypted. This wraps LiveKit's worker handlers so nothing can say otherwise.

type Msg = { kind?: string; data?: Record<string, unknown> };
type Transformer = { options: Record<string, unknown>; readable: ReadableStream; writable: WritableStream };

/** The message as LiveKit's worker must see it: encryption on, every received track encrypted. */
export function forceEncrypted(m: Msg): Msg {
  if (!m?.data) return m;
  if (m.kind === 'enable') return { ...m, data: { ...m.data, enabled: true } };
  if (m.kind === 'decode' || m.kind === 'updateCodec') return { ...m, data: { ...m.data, encrypted: true } };
  return m;
}

function wrap(name: 'onmessage' | 'onrtctransform', fix: (e: Event) => Event): void {
  let proto: object | null = self;
  let d: PropertyDescriptor | undefined;
  while (proto && !(d = Object.getOwnPropertyDescriptor(proto, name))) proto = Object.getPrototypeOf(proto);
  if (!d?.set) return;
  const set = d.set;
  Object.defineProperty(self, name, {
    configurable: true,
    get: () => d!.get?.call(self),
    set(h: ((e: Event) => void) | null) { set.call(self, h ? (e: Event) => h(fix(e)) : null); },
  });
}

const scope = self as { RTCTransformEvent?: unknown };
if (typeof (globalThis as { WorkerGlobalScope?: unknown }).WorkerGlobalScope === 'function') {
  wrap('onmessage', (e) => {
    const data = forceEncrypted((e as MessageEvent).data as Msg);
    return new MessageEvent('message', { data, origin: (e as MessageEvent).origin });
  });
  if (scope.RTCTransformEvent) {
    wrap('onrtctransform', (e) => {
      const t = (e as Event & { transformer: Transformer }).transformer;
      const options = t.options?.kind === 'decode' ? { ...t.options, encrypted: true } : t.options;
      return { transformer: { options, readable: t.readable, writable: t.writable } } as unknown as Event;
    });
  }
}
