import { afterEach, beforeEach, expect, it, vi } from 'vitest';
import { ChatSocket } from './client';
import type { WsStatus } from './types';

class FakeSocket {
  static instances: FakeSocket[] = [];
  readyState = 0;
  onopen: (() => void) | null = null;
  onmessage: ((ev: { data: string }) => void) | null = null;
  onerror: (() => void) | null = null;
  onclose: ((ev: { code: number; reason: string }) => void) | null = null;
  constructor(readonly url: string) { FakeSocket.instances.push(this); }
  open() { this.readyState = 1; this.onopen?.(); }
  emit(v: unknown) { this.onmessage?.({ data: JSON.stringify(v) }); }
  send() {}
  close(code = 1006, reason = '') { this.readyState = 3; this.onclose?.({ code, reason }); }
}

beforeEach(() => {
  FakeSocket.instances = [];
  vi.useFakeTimers();
  vi.stubGlobal('WebSocket', FakeSocket);
});
afterEach(() => { vi.useRealTimers(); vi.unstubAllGlobals(); vi.restoreAllMocks(); });

const start = () => {
  const statuses: WsStatus[] = [];
  const sock = new ChatSocket({ onStatus: (s) => statuses.push(s), onEvent: () => undefined, onReconnect: () => undefined });
  sock.connect();
  FakeSocket.instances[0].open();
  return { sock, statuses, last: () => statuses.at(-1) };
};

// Close code 1013 (try again later) with the reason "unavailable" is the meaning; the
// `unavailable` event before it is only a hint and may be lost behind other frames. The status stays 'unavailable' through reconnect
// attempts that fail, and is 'live' again only once a socket opens. Never 'revoked'.
it('treats a 1013 "unavailable" close as unavailable, with or without the event, until a socket opens', async () => {
  vi.spyOn(Math, 'random').mockReturnValue(0);
  const { sock, statuses, last } = start();
  expect(last()).toBe('live');
  FakeSocket.instances[0].close(1013, 'unavailable'); // the event was lost
  expect(last()).toBe('unavailable');
  await vi.advanceTimersByTimeAsync(500);
  expect(FakeSocket.instances).toHaveLength(2);
  expect(last()).toBe('unavailable'); // reconnecting, still unavailable
  FakeSocket.instances[1].close(1006); // the upgrade is refused (503) while it lasts
  expect(last()).toBe('unavailable');
  await vi.advanceTimersByTimeAsync(1000);
  FakeSocket.instances[2].open();
  expect(last()).toBe('live');
  expect(statuses).not.toContain('revoked');

  // The event alone (then any close) also means unavailable.
  FakeSocket.instances[2].emit({ t: 'unavailable' });
  expect(last()).toBe('unavailable');
  FakeSocket.instances[2].close(1006);
  expect(last()).toBe('unavailable');
  sock.close();
});

// 1013 also closes overloaded and slow sockets: those only reconnect.
it.each([
  ['an abnormal close', 1006, ''],
  ['an overload 1013', 1013, 'call dispatch overloaded'],
  ['a slow consumer 1013', 1013, 'slow consumer'],
])('treats %s as reconnecting', (_name, code, reason) => {
  const { sock, last } = start();
  FakeSocket.instances[0].close(code, reason);
  expect(last()).toBe('reconnecting');
  sock.close();
});

// Half of each backoff is random, so the sockets one outage closed come back spread out.
it('spreads reconnects over half the backoff', async () => {
  const random = vi.spyOn(Math, 'random');
  for (const [r, earliest] of [[0, 500], [0.999, 999]] as const) {
    FakeSocket.instances = [];
    random.mockReturnValue(r);
    const { sock } = start();
    FakeSocket.instances[0].close(1013, 'unavailable');
    await vi.advanceTimersByTimeAsync(earliest - 1);
    expect(FakeSocket.instances).toHaveLength(1);
    await vi.advanceTimersByTimeAsync(1);
    expect(FakeSocket.instances).toHaveLength(2);
    sock.close();
  }
});
