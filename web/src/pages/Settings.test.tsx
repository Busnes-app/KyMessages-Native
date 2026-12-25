import { afterEach, expect, it, vi } from 'vitest';
import { cleanup, fireEvent, render, screen, waitFor } from '@testing-library/react';
import { Settings } from './Settings';

afterEach(() => { cleanup(); vi.unstubAllGlobals(); });

const mediaPolicyPayload = (overrides: Record<string, unknown> = {}) => ({
  policy: {
    p2p_policy: 'hybrid',
    p2p_max_video: 2,
    p2p_max_audio: 4,
    guest_force_sfu: true,
    allow_meeting_guests: false,
    ...(overrides.policy as Record<string, unknown> | undefined),
  },
  rtc: { sfu_available: false, livekit_url: '', stun_urls: [] },
  stats: { active_calls: 0, p2p_calls: 0, sfu_calls: 0, active_peers: 0, sfu_available: false },
  ...Object.fromEntries(Object.entries(overrides).filter(([k]) => k !== 'policy')),
});

const renderWith = (db_driver?: string, mediaOverrides?: Record<string, unknown>) => {
  const fetchMock = vi.fn(async (input: RequestInfo | URL, init?: RequestInit) => {
    const url = typeof input === 'string' ? input : input.toString();
    if (url.startsWith('/api/admin/media-policy')) {
      if (init?.method === 'PUT') {
        const body = JSON.parse(String(init.body ?? '{}')) as Record<string, unknown>;
        return new Response(JSON.stringify({ policy: body }), {
          status: 200,
          headers: { 'Content-Type': 'application/json' },
        });
      }
      const parsedUrl = new URL(url, 'http://localhost');
      const requestedOrg = parsedUrl.searchParams.get('org_id');
      const overrides = requestedOrg ? { ...mediaOverrides, tenant_id: requestedOrg } : mediaOverrides;
      return new Response(JSON.stringify(mediaPolicyPayload(overrides)), {
        status: 200,
        headers: { 'Content-Type': 'application/json' },
      });
    }
    return new Response(JSON.stringify({
      name: 'KyMessages',
      stored_name: '',
      default_name: 'KyMessages',
      logo: { custom: false, sha256: '', size: 0 },
    }), { status: 200, headers: { 'Content-Type': 'application/json' } });
  });
  vi.stubGlobal('fetch', fetchMock);
  return {
    fetchMock,
    ...render(<Settings settings={{ app_name: 'KyMessages', chat_url: '', db_driver }} onBrandingChanged={vi.fn()} />),
  };
};

it('warns on PostgreSQL instead of claiming support', () => {
  const { container } = renderWith('postgres');
  expect(screen.getByText('postgres')).toBeTruthy();
  expect(screen.getByText(/This server runs on postgres\. Only SQLite is supported/)).toBeTruthy();
  expect(container.textContent).not.toMatch(/clustering|Supported \(PostgreSQL/);
});

it('does not warn on SQLite', () => {
  renderWith('sqlite');
  expect(screen.getByText('sqlite')).toBeTruthy();
  expect(screen.queryByText(/Only SQLite is supported/)).toBeNull();
});

it('does not pretend an unknown driver is SQLite', () => {
  renderWith(undefined);
  expect(screen.getByText('unknown')).toBeTruthy();
  expect(screen.getByText(/The database driver is unknown/)).toBeTruthy();
});

it('shows the outside-meeting-guest switch off by default and saves toggles', async () => {
  const { fetchMock } = renderWith('sqlite');
  const toggle = (await screen.findByLabelText('Let people outside the organisation join meetings')) as HTMLInputElement;
  expect(toggle.checked).toBe(false);

  fireEvent.click(toggle);
  expect(toggle.checked).toBe(true);
  fireEvent.click(screen.getByRole('button', { name: 'Save Media Policy' }));

  await waitFor(() => {
    expect(screen.getByText('Calling media policy saved.')).toBeTruthy();
  });
  const putCall = fetchMock.mock.calls.find(
    ([url, init]) => String(url) === '/api/admin/media-policy' && init?.method === 'PUT',
  );
  expect(putCall).toBeTruthy();
  expect(JSON.parse(String(putCall?.[1]?.body))).toMatchObject({ allow_meeting_guests: true });
});

it('says that guests cannot join a call while they need a call server and there is none', async () => {
  const warning = () => screen.queryByText(/Guests can't join any call while this is on/);
  renderWith('sqlite');
  const guests = await screen.findByLabelText('Let people outside the organisation join meetings');
  expect(warning()).toBeNull(); // no guests, nothing to warn about
  fireEvent.click(guests);
  expect(warning()).toBeTruthy();
  fireEvent.click(screen.getByLabelText(/^Force LiveKit SFU/));
  expect(warning()).toBeNull();
  cleanup();

  renderWith('sqlite', { policy: { allow_meeting_guests: true }, rtc: { sfu_available: true, livekit_url: '', stun_urls: [] } });
  await screen.findByLabelText('Let people outside the organisation join meetings');
  expect(warning()).toBeNull();
});

it('shows an organisation selector in hosted mode and scopes saves to the chosen org', async () => {
  const orgA = '00000000-0000-4000-8000-00000000000a';
  const orgB = '00000000-0000-4000-8000-00000000000b';
  const { fetchMock } = renderWith('postgres', {
    tenant_id: orgA,
    orgs: [
      { id: orgA, display_name: 'Alpha', status: 'active', allow_meeting_guests: false },
      { id: orgB, display_name: 'Beta', status: 'active', allow_meeting_guests: false },
    ],
  });

  const orgSelect = (await screen.findByLabelText('Organisation')) as HTMLSelectElement;
  expect(orgSelect.value).toBe(orgA);

  fireEvent.change(orgSelect, { target: { value: orgB } });
  await waitFor(() => {
    expect(fetchMock.mock.calls.some(([url]) => String(url) === `/api/admin/media-policy?org_id=${orgB}`)).toBe(true);
  });

  const toggle = screen.getByLabelText('Let people outside the organisation join meetings') as HTMLInputElement;
  fireEvent.click(toggle);
  fireEvent.click(screen.getByRole('button', { name: 'Save Media Policy' }));

  await waitFor(() => {
    expect(screen.getByText('Calling media policy saved.')).toBeTruthy();
  });
  const putCall = fetchMock.mock.calls.find(
    ([url, init]) => String(url) === '/api/admin/media-policy' && init?.method === 'PUT',
  );
  expect(JSON.parse(String(putCall?.[1]?.body))).toMatchObject({
    org_id: orgB,
    allow_meeting_guests: true,
  });
});

it('disables organisation switching while saving media policy', async () => {
  const orgA = '00000000-0000-4000-8000-00000000000a';
  const orgB = '00000000-0000-4000-8000-00000000000b';
  let resolvePut!: (res: Response) => void;
  const fetchMock = vi.fn(async (input: RequestInfo | URL, init?: RequestInit) => {
    const url = typeof input === 'string' ? input : input.toString();
    if (url.startsWith('/api/admin/media-policy')) {
      if (init?.method === 'PUT') {
        return await new Promise<Response>((resolve) => {
          resolvePut = resolve;
        });
      }
      return new Response(JSON.stringify(mediaPolicyPayload({
        tenant_id: orgA,
        orgs: [
          { id: orgA, display_name: 'Alpha', status: 'active', allow_meeting_guests: false },
          { id: orgB, display_name: 'Beta', status: 'active', allow_meeting_guests: false },
        ],
      })), { status: 200, headers: { 'Content-Type': 'application/json' } });
    }
    return new Response(JSON.stringify({
      name: 'KyMessages',
      stored_name: '',
      default_name: 'KyMessages',
      logo: { custom: false, sha256: '', size: 0 },
    }), { status: 200, headers: { 'Content-Type': 'application/json' } });
  });
  vi.stubGlobal('fetch', fetchMock);
  render(<Settings settings={{ app_name: 'KyMessages', chat_url: '', db_driver: 'postgres' }} onBrandingChanged={vi.fn()} />);

  const orgSelect = (await screen.findByLabelText('Organisation')) as HTMLSelectElement;
  expect(orgSelect.disabled).toBe(false);
  fireEvent.click(screen.getByRole('button', { name: 'Save Media Policy' }));
  await waitFor(() => {
    expect(orgSelect.disabled).toBe(true);
  });
  resolvePut(new Response(JSON.stringify({ policy: mediaPolicyPayload().policy }), {
    status: 200,
    headers: { 'Content-Type': 'application/json' },
  }));
  await waitFor(() => {
    expect(orgSelect.disabled).toBe(false);
  });
});
