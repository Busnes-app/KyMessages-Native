import { afterEach, beforeEach, expect, it, vi } from 'vitest';
import { act, cleanup, fireEvent, render, screen, waitFor } from '@testing-library/react';
import { App } from './App';
import { closeShownNotifications } from './chat/push';
import { clearKeyring } from './chat/keyring';

vi.mock('./chat/e2ee', async () => ({
  ...await import('./chat/e2eeFake'),
  retireDevice: vi.fn(() => ({ wait: Promise.resolve(true), replaceIfRetired: async () => undefined })),
}));
vi.mock('./chat/push', async (importOriginal) => ({
  ...(await importOriginal<typeof import('./chat/push')>()),
  closeShownNotifications: vi.fn(async () => {}),
}));
vi.mock('./chat/keyring', async (original) => {
  const real = await original<typeof import('./chat/keyring')>();
  return { ...real, clearKeyring: vi.fn(real.clearKeyring) };
});

class FakeWebSocket {
  static instances: FakeWebSocket[] = [];
  readyState = 0;
  onopen: (() => void) | null = null;
  onmessage: ((ev: { data: string }) => void) | null = null;
  onerror: (() => void) | null = null;
  onclose: ((ev: { code: number }) => void) | null = null;
  constructor(readonly url: string) { FakeWebSocket.instances.push(this); }
  open() { this.readyState = 1; this.onopen?.(); }
  send() {}
  close(code = 1000) { this.readyState = 3; this.onclose?.({ code }); }
}

const json = (v: unknown, status = 200) => new Response(JSON.stringify(v), { status, headers: { 'Content-Type': 'application/json' } });
const calls: string[] = [];

beforeEach(() => {
  FakeWebSocket.instances = [];
  calls.length = 0;
  vi.stubGlobal('WebSocket', FakeWebSocket);
  vi.stubGlobal('fetch', vi.fn(async (input: RequestInfo | URL) => {
    const url = String(input);
    calls.push(url);
    if (url === '/api/auth/me') return json({ authenticated: true, user: { username: 'alice', display_name: 'Alice', role: 'user', must_change_password: false } });
    if (url === '/api/settings') return json({ app_name: 'KyMessages', chat_url: '' });
    if (url === '/api/v1/bootstrap') {
      return json({
        user: { id: 'u_alice', username: 'alice', display_name: 'Alice', role: 'user' },
        tenant: { id: 'org_a', slug: 'org-a', display_name: 'Org A', plan: 'hosted' },
        rooms: [{ id: 'rm_gen', tenant_id: 'org_a', kind: 'channel', name: 'general', topic: '', is_private: false, last_seq: 1,
          created_by: 'u_alice', created_at: 1_700_000_000_000, role: 'owner', last_read_seq: 1, unread_count: 0, notify_mode: 'all' }],
      });
    }
    if (url === '/api/v1/users') return json({ users: [{ id: 'u_alice', username: 'alice', display_name: 'Alice' }] });
    if (url.startsWith('/api/v1/rooms/rm_gen/messages')) {
      return json({ messages: [{ id: 'msg_1', tenant_id: 'org_a', room_id: 'rm_gen', seq: 1, sender_id: 'u_alice', sender_name: 'Alice',
        encoding: 'plain_v1', body: 'Room content', created_at: 1_700_000_000_000, reactions: [] }], has_more: false });
    }
    if (url === '/api/v1/suite/apps') return json({ apps: [] });
    return json({});
  }));
});
afterEach(() => { cleanup(); vi.useRealTimers(); vi.unstubAllGlobals(); vi.restoreAllMocks(); });

// The server closes the chat socket with 1013 when it cannot serve the session for now (a stale
// organization directory). The close code alone is enough. Every signed-in view is hidden (not
// only the chat page), shown notifications are closed, and nothing is dropped: the views stay
// mounted (a draft survives), the session and keys stay, and the socket reconnects by itself.
it('hides every signed-in view on a 1013 close, keeps the draft, and comes back on reconnect', async () => {
  vi.useFakeTimers({ shouldAdvanceTime: true });
  vi.spyOn(Math, 'random').mockReturnValue(0); // the shortest reconnect delay
  vi.mocked(clearKeyring).mockClear();
  render(<App />);
  expect(await screen.findByText('Room content')).toBeTruthy();
  await waitFor(() => expect(FakeWebSocket.instances).toHaveLength(1));
  act(() => FakeWebSocket.instances[0].open());
  fireEvent.change(screen.getByLabelText('Message input'), { target: { value: 'half-written reply' } });
  const views = screen.getByTestId('signed-in-views');

  act(() => FakeWebSocket.instances[0].close(1013)); // no `unavailable` event: it may be lost
  expect(await screen.findByText('KyMessages is temporarily unavailable. Trying again…')).toBeTruthy();
  expect(views.style.display).toBe('none');
  expect(views.getAttribute('aria-hidden')).toBe('true');
  expect(closeShownNotifications).toHaveBeenCalled();

  // The reconnect while it lasts is refused; then the server serves again.
  await act(() => vi.advanceTimersByTimeAsync(500));
  expect(FakeWebSocket.instances).toHaveLength(2);
  act(() => FakeWebSocket.instances[1].close(1006));
  expect(views.style.display).toBe('none');
  await act(() => vi.advanceTimersByTimeAsync(1000));
  expect(FakeWebSocket.instances).toHaveLength(3);
  act(() => FakeWebSocket.instances[2].open());
  await waitFor(() => expect(screen.queryByText(/temporarily unavailable/)).toBeNull());
  expect(views.style.display).toBe('contents');
  expect((screen.getByLabelText('Message input') as HTMLTextAreaElement).value).toBe('half-written reply');
  expect(clearKeyring).not.toHaveBeenCalled();
  expect(calls).not.toContain('/api/auth/logout');
});
