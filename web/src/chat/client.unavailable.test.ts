import { afterEach, beforeEach, expect, it, vi } from 'vitest';
import { ChatSocket } from './client';
import type { WsStatus } from './types';
import type { SessionAnswer } from '../orgActive';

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

// A refused upgrade does not say why, so the socket asks. While the organization is not active
// it says so and tries again only every 30 to 60 seconds, also when no close said "unavailable"
// (a laptop that slept through the suspension); an answer that comes too late is dropped.
it.each([
  ['after an unavailable close', 1013, 'unavailable'],
  ['after a lost connection', 1006, ''],
])('reports an organization that is not active %s, and retries slowly', async (_name, code, reason) => {
  vi.spyOn(Math, 'random').mockReturnValue(0);
  const statuses: WsStatus[] = [];
  let inactive = false; // the first answer comes from a server that does not know yet
  const sessionState = vi.fn(async (): Promise<SessionAnswer> => ({ state: inactive ? 'org_not_active' : '', mark: null }));
  const sock = new ChatSocket({ onStatus: (s) => statuses.push(s), onEvent: () => undefined, onReconnect: () => undefined, sessionState });
  sock.connect();
  FakeSocket.instances[0].open();
  FakeSocket.instances[0].close(code, reason);
  await vi.advanceTimersByTimeAsync(500);
  expect(FakeSocket.instances).toHaveLength(2);
  expect(statuses).not.toContain('org_not_active');
  expect(sessionState).toHaveBeenCalledTimes(code === 1013 ? 1 : 0); // an ordinary drop asks nothing
  inactive = true;
  FakeSocket.instances[1].close(1006); // refused with 403
  await vi.advanceTimersByTimeAsync(0);
  expect(statuses.at(-1)).toBe('org_not_active');

  await vi.advanceTimersByTimeAsync(29_000);
  expect(FakeSocket.instances).toHaveLength(2);
  await vi.advanceTimersByTimeAsync(1_000);
  expect(FakeSocket.instances).toHaveLength(3);
  expect(statuses.at(-1)).toBe('org_not_active');
  FakeSocket.instances[2].close(1006); // still refused
  await vi.advanceTimersByTimeAsync(29_000);
  expect(FakeSocket.instances).toHaveLength(3);
  await vi.advanceTimersByTimeAsync(1_000);
  FakeSocket.instances[3].open();
  expect(statuses.at(-1)).toBe('live');
  await vi.advanceTimersByTimeAsync(60_000);
  expect(FakeSocket.instances).toHaveLength(4);

  // Unavailable for another reason next time: the ordinary status and backoff.
  inactive = false;
  FakeSocket.instances[3].close(1013, 'unavailable');
  expect(statuses.at(-1)).toBe('unavailable');
  await vi.advanceTimersByTimeAsync(500);
  expect(statuses.at(-1)).toBe('unavailable');
  expect(FakeSocket.instances).toHaveLength(5);
  sock.close();
  await vi.advanceTimersByTimeAsync(120_000);
  expect(FakeSocket.instances).toHaveLength(5);
});

it('drops an answer that comes after the next attempt began or the socket was closed', async () => {
  vi.spyOn(Math, 'random').mockReturnValue(0);
  const statuses: WsStatus[] = [];
  const answers: ((v: SessionAnswer) => void)[] = [];
  const sock = new ChatSocket({ onStatus: (s) => statuses.push(s), onEvent: () => undefined, onReconnect: () => undefined,
    sessionState: () => new Promise((r) => { answers.push(r); }) });
  sock.connect();
  FakeSocket.instances[0].close(1006);
  await vi.advanceTimersByTimeAsync(500);
  FakeSocket.instances[1].open();
  answers[0]({ state: 'org_not_active', mark: null });
  await vi.advanceTimersByTimeAsync(0);
  expect(statuses.at(-1)).toBe('live');
  FakeSocket.instances[1].close(1013, 'unavailable');
  sock.close();
  answers[1]({ state: 'ended', mark: null });
  await vi.advanceTimersByTimeAsync(120_000);
  expect(FakeSocket.instances).toHaveLength(2);
  expect(statuses).not.toContain('org_not_active');
});

// A session that ran out closes the socket without auth.revoked: the refused reconnect asks why, and
// stops for good. Chat then deletes the local data only when something ended the session.
it.each([['ended', true], ['expired', false]] as const)('stops once the session is over: %s', async (state, ended) => {
  const statuses: WsStatus[] = [];
  const onSignedOut = vi.fn();
  const sock = new ChatSocket({ onStatus: (s) => statuses.push(s), onEvent: () => undefined, onReconnect: () => undefined, sessionState: async () => ({ state, mark: '1.a' }), onSignedOut });
  sock.connect();
  FakeSocket.instances[0].open();
  FakeSocket.instances[0].close(1008, 'session expired');
  expect(onSignedOut).not.toHaveBeenCalled(); // it may have a new session by now
  await vi.advanceTimersByTimeAsync(1_000);
  FakeSocket.instances[1].close(1006); // refused with 401
  await vi.advanceTimersByTimeAsync(120_000);
  expect(onSignedOut.mock.calls).toEqual([[ended, '1.a']]);
  expect(statuses.at(-1)).toBe('revoked');
  expect(FakeSocket.instances).toHaveLength(2);
});
