import { afterEach, beforeEach, expect, it, vi } from 'vitest';
import { act, cleanup, fireEvent, render, screen, waitFor } from '@testing-library/react';
import { GuestMeeting } from './GuestMeeting';
import { ADDRESS_NOTE, CALL_BLOCKED, CALL_LOST, HybridCallController } from '../rtc/hybridCall';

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
let lastLeave: unknown = null;

beforeEach(() => {
  FakeWebSocket.instances = [];
  holdJoin = false;
  answerJoin = null;
  leaves = 0;
  lastLeave = null;
  vi.stubGlobal('WebSocket', FakeWebSocket);
  Element.prototype.scrollIntoView = () => {}; // jsdom has none
  vi.stubGlobal('fetch', vi.fn(async (input: RequestInfo | URL, init?: RequestInit) => {
    const url = String(input);
    if (url === '/api/meet/tok_1') {
      return json({ meeting_title: 'Design sync', closed: false, in_window: true, pow_required: false, sfu_available: false,
        session: { guest_id: 'gst_1', display_name: 'Visitor', status: 'admitted', room_id: 'rm_meet' } });
    }
    if (url === '/api/meet/tok_1/messages') {
      return json({ messages: [{ id: 'msg_1', tenant_id: 'default', room_id: 'rm_meet', seq: 1, sender_id: 'u_host', sender_name: 'Hosting Person',
        encoding: 'plain_v1', body: 'Agenda for today', created_at: 1_700_000_000_000, reactions: [] }], has_more: false });
    }
    if (url === '/api/meet/tok_1/call/join') {
      expect(JSON.parse(String(init?.body))).toMatchObject({ direct_rules: 1 });
      if (!holdJoin) return json(joinAnswer);
      return new Promise<Response>((resolve) => { answerJoin = resolve; });
    }
    if (url === '/api/meet/tok_1/call/leave') {
      leaves++;
      lastLeave = JSON.parse(String(init?.body));
      return json({ code: 'tenancy_stale' }, 503);
    }
    return json({ error: 'not found' }, 404);
  }));
});
afterEach(() => { cleanup(); vi.unstubAllGlobals(); vi.restoreAllMocks(); });

const openMeeting = async () => {
  render(<GuestMeeting token="tok_1" appName="KyMessages" />);
  expect(await screen.findByText("You're in the meeting")).toBeTruthy();
  expect(await screen.findByText('Agenda for today')).toBeTruthy();
  await waitFor(() => expect(FakeWebSocket.instances).toHaveLength(1));
  act(() => FakeWebSocket.instances[0].open());
};

// A guest's media must not go on behind a page that cannot show the call: when the server cannot
// decide whether the guest may stay (1013 "unavailable") or ends the guest's session (1008), the
// call stops at once, before any answer from the server. A 1013 for overload is no outage.
it.each([
  ['stops at once', 'an unavailable close', 1013, 'unavailable'],
  ['stops at once', 'a session-ended close', 1008, 'guest session ended'],
  ['keeps', 'an overload close', 1013, 'room dispatch overloaded'],
] as const)('%s a guest call on %s', async (outcome, _name, code, reason) => {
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
});

it('says above the join buttons that a direct call shows the address', async () => {
  vi.spyOn(HybridCallController.prototype, 'start').mockResolvedValue(undefined);
  await openMeeting();
  const note = screen.getByText(ADDRESS_NOTE.guest);
  const join = screen.getByRole('button', { name: 'Join Audio' });
  expect(note.compareDocumentPosition(join) & Node.DOCUMENT_POSITION_FOLLOWING).toBeTruthy();
});

it.each([CALL_LOST, CALL_BLOCKED])('says that a guest call was lost and joins it again on request: %s', async (why) => {
  let ctrl: { opts: { onLost(video: boolean, why: string): void } } | undefined;
  const start = vi.spyOn(HybridCallController.prototype, 'start').mockImplementation(async function (this: unknown) { ctrl = this as typeof ctrl; });
  await openMeeting();
  fireEvent.click(screen.getByRole('button', { name: 'Join Audio' }));
  await waitFor(() => expect(start).toHaveBeenCalledTimes(1));
  act(() => ctrl!.opts.onLost(true, why));
  expect(await screen.findByText(why)).toBeTruthy();
  const again = screen.getByRole('button', { name: 'Join again' });
  await waitFor(() => expect(again).toHaveProperty('disabled', false));
  fireEvent.click(again);
  await waitFor(() => expect(start).toHaveBeenCalledTimes(2));
  expect(start.mock.lastCall![1]).toMatchObject({ video: true });
  expect(screen.queryByText(why)).toBeNull();
  expect(lastLeave).toEqual({ lost: true }); // a full call keeps the place
});

// Unavailable is no end: the meeting is hidden, not cleared, and comes back as it was, with the
// call to join again, once the server answers.
it('hides the meeting while the server is unavailable and shows it again after', async () => {
  const start = vi.spyOn(HybridCallController.prototype, 'start').mockResolvedValue(undefined);
  vi.spyOn(Math, 'random').mockReturnValue(0);
  await openMeeting();
  fireEvent.click(screen.getByRole('button', { name: 'Join Audio' }));
  await waitFor(() => expect(start).toHaveBeenCalledTimes(1));

  act(() => FakeWebSocket.instances[0].close(1013, 'unavailable'));
  expect(screen.getByRole('status').textContent).toMatch(/temporarily unavailable\. Trying again/);
  for (const name of ['Join Audio', 'Join Video', 'Toggle meeting chat']) {
    expect(screen.queryByRole('button', { name })).toBeNull();
  }
  expect(screen.queryByRole('heading', { name: "You're in the meeting" })).toBeNull();
  const shell = screen.getByText('Agenda for today').closest<HTMLElement>('.ky-guest-shell')!; // kept, only hidden
  expect([shell.style.display, shell.getAttribute('aria-hidden')]).toEqual(['none', 'true']);

  await waitFor(() => expect(FakeWebSocket.instances).toHaveLength(2), { timeout: 2000 });
  act(() => FakeWebSocket.instances[1].open());
  expect(await screen.findByRole('button', { name: 'Join Audio' })).toBeTruthy();
  expect(screen.getByRole('heading', { name: "You're in the meeting" })).toBeTruthy();
  expect(screen.getByText(/temporarily unavailable\. You can join again/)).toBeTruthy();
  expect(screen.getByText('Agenda for today')).toBeTruthy();
  expect([shell.style.display, shell.getAttribute('aria-hidden')]).toEqual(['', null]);
});

// A real end leaves the meeting: the meeting view, messages, names and call controls are gone,
// and no reconnect brings them back.
it.each([
  ['a 1008 close', () => FakeWebSocket.instances[0].close(1008, 'guest session ended')],
  ['auth.revoked', () => FakeWebSocket.instances[0].onmessage?.({ data: JSON.stringify({ t: 'auth.revoked' }) })],
] as const)('leaves the meeting on %s', async (_name, end) => {
  vi.spyOn(HybridCallController.prototype, 'start').mockResolvedValue(undefined);
  await openMeeting();
  act(() => end());
  expect(await screen.findByText('Your access to this meeting has ended.')).toBeTruthy();
  for (const text of ["You're in the meeting", 'Agenda for today', 'Hosting Person', 'Guest · Visitor']) {
    expect(screen.queryByText(text)).toBeNull();
  }
  expect(screen.queryByRole('button', { name: 'Join Audio' })).toBeNull();
  await new Promise((r) => setTimeout(r, 1200)); // past the first reconnect
  expect(FakeWebSocket.instances).toHaveLength(1);
  expect(screen.getByText('Your access to this meeting has ended.')).toBeTruthy();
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

// Nothing of a guest is kept in the browser, so the page asks before it is left mid-send.
it('asks before leaving only while a guest message is being sent', async () => {
  const asks = () => {
    const e = new Event('beforeunload', { cancelable: true });
    window.dispatchEvent(e);
    return e.defaultPrevented;
  };
  await openMeeting();
  const served = vi.mocked(fetch).getMockImplementation()!;
  let answer: (r: Response) => void = () => undefined;
  vi.mocked(fetch).mockImplementation((input, init) =>
    (init?.method === 'POST' && String(input) === '/api/meet/tok_1/messages' ? new Promise((r) => { answer = r; }) : served(input, init)));
  expect(asks()).toBe(false);
  fireEvent.change(screen.getByRole('textbox'), { target: { value: 'hello' } });
  fireEvent.click(screen.getByRole('button', { name: 'Send message' }));
  await waitFor(() => expect(asks()).toBe(true));
  await act(async () => answer(json({ error: 'Try later' }, 503)));
  await waitFor(() => expect(asks()).toBe(false));
});
