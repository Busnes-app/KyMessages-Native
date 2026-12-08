import { afterEach, describe, expect, it, vi } from 'vitest';
import { cleanup, fireEvent, render, screen } from '@testing-library/react';
import { ChatSidebar } from './ChatSidebar';
import { names } from '../../brand';

afterEach(cleanup);

const baseProps = {
  rooms: [
    {
      id: 'rm_general',
      tenant_id: '90c158cc-4789-4227-a4cf-3f87eda5c879',
      kind: 'channel' as const,
      name: 'general',
      topic: '',
      is_private: false,
      last_seq: 1,
      last_read_seq: 1,
      unread_count: 0,
      role: 'member' as const,
      notify_mode: 'all' as const,
      created_by: 'u_alice',
      created_at: 1_700_000_000_000,
    },
    {
      id: 'rm_dm',
      tenant_id: '90c158cc-4789-4227-a4cf-3f87eda5c879',
      kind: 'dm' as const,
      name: 'Bob Chen',
      topic: '',
      is_private: true,
      last_seq: 2,
      last_read_seq: 0,
      unread_count: 2,
      role: 'member' as const,
      notify_mode: 'all' as const,
      created_by: 'u_alice',
      created_at: 1_700_000_000_000,
    },
  ],
  activeRoomId: 'rm_general',
  wsStatus: 'live' as const,
  mobileOpen: false,
  user: { username: 'alice', display_name: 'Alice Vance', role: 'user', must_change_password: false },
  suiteApps: [
    { id: 'kynotes', name: 'Notes', url: 'https://notes.example.test/' },
    { id: 'kymessage', name: names.chat, url: 'https://chat.example.test/' },
  ],
  appVersion: '0.4.3',
  onCloseMobile: vi.fn(),
  onSelectRoom: vi.fn(),
  onOpenNewChannel: vi.fn(),
  onOpenNewDM: vi.fn(),
  onOpenSearch: vi.fn(),
  onStartInstantMeeting: vi.fn(),
  onOpenSettings: vi.fn(),
  onLogout: vi.fn(),
};

describe('ChatSidebar ky-ui shell and workspace title', () => {
  it('falls back to the product name when tenantName is a raw UUID and renders the ky-ui shell', () => {
    const uuid = '90c158cc-4789-4227-a4cf-3f87eda5c879';
    const { container } = render(
      <ChatSidebar {...baseProps} tenantId={uuid} tenantName={uuid} />,
    );

    expect(container.textContent).not.toContain(uuid);
    expect(container.querySelector('aside.ky-sidebar')).not.toBeNull();
    expect(container.querySelector('.ky-brand')?.textContent).toBe(names.chat);

    // Channels and DMs stay in the sidebar nav using ky-ui nav item styling.
    const generalBtn = screen.getByRole('button', { name: /general/ });
    expect(generalBtn.classList.contains('ky-nav-item')).toBe(true);
    expect(generalBtn.getAttribute('aria-current')).toBe('page');
    expect(screen.getByRole('button', { name: /Bob Chen/ })).toBeTruthy();

    // ky-ui Apps rail marks Chat as the current app.
    const rail = screen.getByRole('navigation', { name: 'Apps' });
    expect(rail.classList.contains('ky-app-rail')).toBe(true);
    const links = rail.querySelectorAll('a');
    expect(links).toHaveLength(2);
    expect(links[1].getAttribute('aria-current')).toBe('page');

    // ky-ui account footer: name, human role, icon buttons, and MIT License About dialog trigger.
    expect(container.querySelector('.ky-user-name')?.textContent).toBe('Alice Vance');
    expect(container.querySelector('.ky-user-role')?.textContent).toBe('Everyday account');
    expect(container.querySelectorAll('.ky-sidebar-foot .ky-icon-button')).toHaveLength(2);
    const licenseBtn = screen.getByRole('button', { name: /MIT License/ });
    expect(licenseBtn.classList.contains('ky-license-link')).toBe(true);
    fireEvent.click(licenseBtn);
    expect(container.querySelector('dialog.ky-about')).not.toBeNull();
  });

  it('shows a human org display name when provided instead of falling back', () => {
    const uuid = '90c158cc-4789-4227-a4cf-3f87eda5c879';
    const { container } = render(
      <ChatSidebar {...baseProps} tenantId={uuid} tenantName="Acme Studio" />,
    );
    expect(container.querySelector('.ky-brand')?.textContent).toBe('Acme Studio');
  });

  it('keeps the Connection: Live indicator visible in the header and push controls inside the mobile drawer body', () => {
    const { container } = render(
      <ChatSidebar
        {...baseProps}
        tenantName="Acme Studio"
        pushState={{ kind: 'enabled', endpoint: 'https://push.example.test/sub' }}
        onTogglePush={vi.fn()}
        roomTitles={true}
        onToggleRoomTitles={vi.fn()}
      />,
    );

    const conn = screen.getByTitle('Connection: Live');
    expect(conn.classList.contains('chat-conn')).toBe(true);
    expect(conn.classList.contains('sr-only')).toBe(false);
    expect(conn.querySelector('.chat-conn-dot')).not.toBeNull();

    const body = container.querySelector('.chat-rail-body');
    const foot = container.querySelector('.ky-sidebar-foot');
    expect(body?.querySelector('.chat-push-row')).not.toBeNull();
    expect(foot?.querySelector('.chat-push-row')).toBeNull();
    expect(body?.querySelector('button[aria-label="Disable desktop notifications"]')).not.toBeNull();
    expect(body?.querySelector('button[aria-label="Show room names in notifications"]')).not.toBeNull();
  });
});
