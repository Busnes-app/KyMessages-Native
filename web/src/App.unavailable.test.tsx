import { afterEach, beforeEach, expect, it, vi } from 'vitest';
import { act, cleanup, fireEvent, render, screen, waitFor } from '@testing-library/react';
import { App } from './App';
import { closeShownNotifications } from './chat/push';
import { closeKeyring, forgetKey } from './chat/keyring';

vi.mock('./chat/e2ee', async () => ({
  ...await import('./chat/e2eeFake'),
  retireDevice: vi.fn(() => ({ wait: Promise.resolve(true), unsaved: () => false, replaceIfRetired: async () => undefined })),
}));
vi.mock('./chat/push', async (importOriginal) => ({
  ...(await importOriginal<typeof import('./chat/push')>()),
  closeShownNotifications: vi.fn(async () => {}),
}));
vi.mock('./chat/keyring', async (original) => {
  const real = await original<typeof import('./chat/keyring')>();
  return { ...real, closeKeyring: vi.fn(real.closeKeyring), forgetKey: vi.fn(real.forgetKey) };
});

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
const calls: string[] = [];
let orgActive = true;

beforeEach(() => {
  FakeWebSocket.instances = [];
  calls.length = 0;
  orgActive = true;
  vi.stubGlobal('WebSocket', FakeWebSocket);
  vi.stubGlobal('fetch', vi.fn(async (input: RequestInfo | URL) => {
    const url = String(input);
    calls.push(url);
    if (url === '/api/auth/me' && !orgActive) return json({ error: 'Organization is suspended or inactive', code: 'org_not_active' }, 403);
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

// The server closes the chat socket with 1013 "unavailable" when it cannot serve the session for
// now (a stale organization directory); that close alone is enough. Every signed-in view is
// hidden (not only the chat page), an open dialog with them, shown notifications are closed, and
// nothing is dropped: the views and the dialog stay mounted (drafts survive), the session and
// keys stay, and the socket reconnects by itself. A 1013 for overload only reconnects.
it('hides every signed-in view and open dialog on an unavailable close, keeps drafts, and comes back on reconnect', async () => {
  vi.useFakeTimers({ shouldAdvanceTime: true });
  vi.spyOn(Math, 'random').mockReturnValue(0); // the shortest reconnect delay
  vi.mocked(closeKeyring).mockClear();
  vi.mocked(forgetKey).mockClear();
  render(<App />);
  expect(await screen.findByText('Room content')).toBeTruthy();
  await waitFor(() => expect(FakeWebSocket.instances).toHaveLength(1));
  act(() => FakeWebSocket.instances[0].open());
  fireEvent.change(screen.getByLabelText('Message input'), { target: { value: 'half-written reply' } });
  const views = screen.getByTestId('signed-in-views');

  // An overloaded server closes with 1013 too: that is no outage, so nothing is hidden.
  act(() => FakeWebSocket.instances[0].close(1013, 'room dispatch overloaded'));
  expect(screen.queryByText(/temporarily unavailable/)).toBeNull();
  expect(views.style.display).toBe('contents');
  await act(() => vi.advanceTimersByTimeAsync(500));
  expect(FakeWebSocket.instances).toHaveLength(2);
  act(() => FakeWebSocket.instances[1].open());

  fireEvent.click(screen.getByRole('button', { name: /Search messages/ }));
  const dialog = await screen.findByRole('dialog');
  const search = screen.getByLabelText('Search messages', { selector: 'input' }) as HTMLInputElement;
  fireEvent.change(search, { target: { value: 'half-typed query' } });

  act(() => FakeWebSocket.instances[1].close(1013, 'unavailable')); // no `unavailable` event: it may be lost
  const notice = await screen.findByText('KyMessages is temporarily unavailable. Trying again…');
  expect(views.style.display).toBe('none');
  expect(views.getAttribute('aria-hidden')).toBe('true');
  // The dialog hides with the views (display: none takes it out of view and of the tab order),
  // and, no longer modal, leaves the notice readable and the page unlocked.
  expect(views.contains(dialog)).toBe(true);
  expect(notice.closest('[aria-hidden="true"], [inert]')).toBeNull();
  expect(document.body.style.overflow).not.toBe('hidden');
  expect(closeShownNotifications).toHaveBeenCalled();

  // The reconnect while it lasts is refused; then the server serves again.
  await act(() => vi.advanceTimersByTimeAsync(1000));
  expect(FakeWebSocket.instances).toHaveLength(3);
  act(() => FakeWebSocket.instances[2].close(1006));
  expect(views.style.display).toBe('none');
  await act(() => vi.advanceTimersByTimeAsync(2000));
  expect(FakeWebSocket.instances).toHaveLength(4);
  act(() => FakeWebSocket.instances[3].open());
  await waitFor(() => expect(screen.queryByText(/temporarily unavailable/)).toBeNull());
  expect(views.style.display).toBe('contents');
  expect(views.contains(screen.getByRole('dialog'))).toBe(true);
  expect((screen.getByLabelText('Search messages', { selector: 'input' }) as HTMLInputElement).value).toBe('half-typed query');
  expect((screen.getByLabelText('Message input') as HTMLTextAreaElement).value).toBe('half-written reply');
  expect(closeKeyring).not.toHaveBeenCalled();
  expect(forgetKey).not.toHaveBeenCalled();
  expect(calls).not.toContain('/api/auth/logout');
});

// An organization suspended while the app is open: the same hidden, still mounted views, with the
// reason instead of "temporarily unavailable".
it('says that the organization is not active over the hidden views, and comes back', async () => {
  vi.useFakeTimers({ shouldAdvanceTime: true });
  vi.spyOn(Math, 'random').mockReturnValue(0);
  vi.mocked(closeKeyring).mockClear();
  vi.mocked(forgetKey).mockClear();
  render(<App />);
  expect(await screen.findByText('Room content')).toBeTruthy();
  await waitFor(() => expect(FakeWebSocket.instances).toHaveLength(1));
  act(() => FakeWebSocket.instances[0].open());
  fireEvent.change(screen.getByLabelText('Message input'), { target: { value: 'half-written reply' } });
  const views = screen.getByTestId('signed-in-views');

  orgActive = false;
  act(() => FakeWebSocket.instances[0].close(1013, 'unavailable'));
  expect(await screen.findByText('Your organization isn’t active in KyMessages')).toBeTruthy();
  expect(screen.queryByText(/temporarily unavailable/)).toBeNull();
  expect(views.style.display).toBe('none');
  expect(views.getAttribute('aria-hidden')).toBe('true');

  orgActive = true;
  await act(() => vi.advanceTimersByTimeAsync(31_000));
  expect(FakeWebSocket.instances).toHaveLength(2);
  act(() => FakeWebSocket.instances[1].open());
  await waitFor(() => expect(screen.queryByText(/isn’t active/)).toBeNull());
  expect(views.style.display).toBe('contents');
  expect((screen.getByLabelText('Message input') as HTMLTextAreaElement).value).toBe('half-written reply');
  expect(closeKeyring).not.toHaveBeenCalled();
  expect(forgetKey).not.toHaveBeenCalled();
  expect(calls).not.toContain('/api/auth/logout');
});
