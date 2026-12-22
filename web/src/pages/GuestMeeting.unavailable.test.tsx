import { afterEach, beforeEach, expect, it, vi } from 'vitest';
import { act, cleanup, fireEvent, render, screen, waitFor } from '@testing-library/react';
import { GuestMeeting } from './GuestMeeting';
import { HybridCallController } from '../rtc/hybridCall';

class FakeWebSocket {
  static instances: FakeWebSocket[] = [];
  readyState = 0;
  onopen: (() => void) | null = null;
  onmessage: ((ev: { data: string }) => void) | null = null;
  onerror: (() => void) | null = null;
  onclose: ((ev: { code: number; reason: string }) => void) | null = null;
  constructor(readonly url: string) { FakeWebSocket.instances.push(this); }
  open() { this.readyState = 1; this.onopen?.(); }
  send() {}
  close(code = 1000, reason = '') { this.readyState = 3; this.onclose?.({ code, reason }); }
}

const json = (v: unknown, status = 200) => new Response(JSON.stringify(v), { status, headers: { 'Content-Type': 'application/json' } });
const joinAnswer = { call_id: 'c1', room_id: 'rm_meet', peer_id: 'p-guest', mode: 'p2p_mesh', epoch: 1, peers: [] };
let holdJoin = false;
let answerJoin: ((r: Response) => void) | null = null;
let leaves = 0;

beforeEach(() => {
  FakeWebSocket.instances = [];
  holdJoin = false;
  answerJoin = null;
  leaves = 0;
  vi.stubGlobal('WebSocket', FakeWebSocket);
  vi.stubGlobal('fetch', vi.fn(async (input: RequestInfo | URL) => {
    const url = String(input);
    if (url === '/api/meet/tok_1') {
      return json({ meeting_title: 'Design sync', closed: false, in_window: true, pow_required: false, sfu_available: false,
        session: { guest_id: 'gst_1', display_name: 'Visitor', status: 'admitted', room_id: 'rm_meet' } });
    }
    if (url === '/api/meet/tok_1/messages') return json({ messages: [], has_more: false });
    if (url === '/api/meet/tok_1/call/join') {
      if (!holdJoin) return json(joinAnswer);
      return new Promise<Response>((resolve) => { answerJoin = resolve; });
    }
    if (url === '/api/meet/tok_1/call/leave') {
      leaves++;
      return json({ code: 'tenancy_stale' }, 503);
    }
    return json({ error: 'not found' }, 404);
  }));
});
afterEach(() => { cleanup(); vi.unstubAllGlobals(); vi.restoreAllMocks(); });

const openMeeting = async () => {
  render(<GuestMeeting token="tok_1" appName="KyMessages" />);
  expect(await screen.findByText("You're in the meeting")).toBeTruthy();
  await waitFor(() => expect(FakeWebSocket.instances).toHaveLength(1));
  act(() => FakeWebSocket.instances[0].open());
};

// A guest's media must not go on behind a page that cannot show the call: when the server cannot
// decide whether the guest may stay (1013 "unavailable") or ends the guest's session (1008), the
// call stops at once, before any answer from the server. On an unavailable socket the guest
// session stays and the page offers to join again. A 1013 for overload is no outage.
it.each([
  ['stops at once', 'an unavailable close', 1013, 'unavailable', /temporarily unavailable\. You can join again/],
  ['stops at once', 'a session-ended close', 1008, 'guest session ended', /your place in this meeting ended/],
  ['keeps', 'an overload close', 1013, 'room dispatch overloaded', null],
] as const)('%s a guest call on %s', async (outcome, _name, code, reason, message) => {
  const start = vi.spyOn(HybridCallController.prototype, 'start').mockResolvedValue(undefined);
  const dispose = vi.spyOn(HybridCallController.prototype, 'dispose');
  await openMeeting();
  fireEvent.click(screen.getByRole('button', { name: 'Join Audio' }));
  await waitFor(() => expect(start).toHaveBeenCalledTimes(1));
  dispose.mockClear();

  act(() => FakeWebSocket.instances[0].close(code, reason));
  if (outcome === 'keeps') {
    expect(dispose).not.toHaveBeenCalled();
    return;
  }
  // Synchronously with the close: no server answer is awaited.
  expect(dispose).toHaveBeenCalledTimes(1);
  expect(await screen.findByText(message!)).toBeTruthy();
  expect(screen.getByRole('button', { name: 'Join Audio' })).toBeTruthy();
});

// A join still waiting for its answer when the socket turns unavailable stops there: no call
// starts, so no microphone is taken, and the seat the answer granted is given back.
it('stops a guest call join in progress when the socket turns unavailable', async () => {
  const start = vi.spyOn(HybridCallController.prototype, 'start').mockResolvedValue(undefined);
  await openMeeting();
  holdJoin = true;
  fireEvent.click(screen.getByRole('button', { name: 'Join Audio' }));
  await waitFor(() => expect(answerJoin).not.toBeNull());

  act(() => FakeWebSocket.instances[0].close(1013, 'unavailable'));
  await act(async () => { answerJoin?.(json(joinAnswer)); });
  expect(start).not.toHaveBeenCalled();
  expect(await screen.findByText(/temporarily unavailable\. You can join again/)).toBeTruthy();
  expect(leaves).toBe(1);
});
