import { names } from '../brand';
import { afterEach, describe, expect, it, vi } from 'vitest';
import { cleanup, fireEvent, render, screen, waitFor, within } from '@testing-library/react';
import { createHash, randomBytes } from 'node:crypto';
import { Backup, recoveryKeyID } from './Backup';
import { ConfirmItsYou } from '../components/ConfirmItsYou';

function mockStatus(body: Record<string, unknown>) {
  vi.stubGlobal(
    'fetch',
    vi.fn(async (input: RequestInfo | URL) => {
      const url = String(input);
      if (!url.endsWith('/api/backup/status')) throw new Error(`unexpected fetch ${url}`);
      return new Response(JSON.stringify(body), { status: 200, headers: { 'Content-Type': 'application/json' } });
    }),
  );
}

// PAIRED is a healthy SQLite instance: the driver decides whether the screen warns that no
// capsule can carry the database.
const PAIRED = {
  key_pinned: true,
  paired: true,
  interval_sec: 86400,
  recovery_url: 'https://recovery.example',
  recovery_key_id: 'k1',
  threshold: 2,
  total_shares: 3,
  database_driver: 'sqlite',
  members: ['data/ky_server.db'],
};

afterEach(() => {
  cleanup();
  vi.unstubAllGlobals();
});

describe('Backup', () => {
  it('shows a failed scheduled attempt even when an older remote receipt exists', async () => {
    mockStatus({ ...PAIRED,
      last_deposit: { capsule_id: 'old', digest: 'abc', size_bytes: 100, deposited_at: '2026-09-26T12:00:00Z' },
      last_run: { outcome: 'failure', trigger: 'scheduled', recorded_at: '2026-09-27T12:00:00Z', capsule_id: '' },
    });
    render(<Backup />);
    expect((await screen.findByRole('alert')).textContent).toContain('Last recorded backup attempt: Failed');
    expect(screen.getByRole('alert').textContent).toContain('scheduled');
    expect(screen.getByText(/Last deposit/)).toBeTruthy();
  });

  it('rejects a malformed attempt instead of showing success', async () => {
    mockStatus({ ...PAIRED, last_run: { outcome: 'success', trigger: 'scheduled', recorded_at: 'bad', capsule_id: '' } });
    render(<Backup />);
    expect((await screen.findByRole('alert')).textContent).toContain('Invalid backup attempt status');
    expect(screen.queryByText(/Last recorded backup attempt: Succeeded/)).toBeNull();
  });

  it('warns when a key is pinned but there is no destination', async () => {
    mockStatus({ key_pinned: true, paired: false, interval_sec: 0, recovery_key_id: 'k1', threshold: 2, total_shares: 3, database_driver: 'sqlite', members: [] });
    render(<Backup />);
    expect(await screen.findByText(/nowhere to go/i)).toBeTruthy();
    expect(screen.getByText(/automatic backups are off/i)).toBeTruthy();
    expect(screen.getByText(/KY_BACKUP_DIR not set/)).toBeTruthy();
  });

  it('never renders the token', async () => {
    mockStatus({
      key_pinned: true,
      paired: true,
      interval_sec: 86400,
      recovery_url: 'https://recovery.example',
      recovery_key_id: 'k1',
      threshold: 2,
      total_shares: 3,
      database_driver: 'sqlite',
      members: ['data/ky_server.db'],
    });
    const { container } = render(<Backup />);
    expect(await screen.findByText('https://recovery.example')).toBeTruthy();
    expect(container.textContent).not.toMatch(/token/i);
    expect(screen.getByText('data/ky_server.db')).toBeTruthy();
    expect(screen.getByRole('button', { name: /unpair/i })).toBeTruthy();
  });

  it('says so on Postgres, where no capsule carries the database', async () => {
    mockStatus({ ...PAIRED, database_driver: 'postgres' });
    render(<Backup />);
    expect(await screen.findByText(/Backups do not include the PostgreSQL database/)).toBeTruthy();
  });

  it('does not warn about the database on SQLite', async () => {
    mockStatus(PAIRED);
    render(<Backup />);
    await screen.findByText('https://recovery.example');
    expect(screen.queryByText(/Backups do not include the PostgreSQL database/)).toBeNull();
  });

  it('asks the admin to confirm it is them, then retries the change', async () => {
    let saves = 0;
    vi.stubGlobal('fetch', vi.fn(async (input: RequestInfo | URL) => {
      if (String(input).endsWith('/api/backup/status')) return new Response(JSON.stringify(PAIRED), { status: 200 });
      if (++saves === 1) {
        return new Response(JSON.stringify({ error: "Confirm it's you: this change needs a sign-in from the last 10 minutes",
          code: 'reauthentication_required', reauth_url: '/api/sso/kyidentity/login?fresh=1' }), { status: 403 });
      }
      return new Response(JSON.stringify({ interval_sec: 0 }), { status: 200 });
    }));
    render(<><ConfirmItsYou /><Backup /></>);
    await screen.findByText('https://recovery.example');
    fireEvent.change(screen.getByLabelText('Back up automatically'), { target: { value: '0' } });
    fireEvent.click(screen.getByRole('button', { name: 'Save' }));
    const dialog = await screen.findByRole('dialog', { name: "Confirm it's you" });
    expect(within(dialog).getByRole('link', { name: `Sign in to ${names.account} again` }).getAttribute('href')).toBe('/api/sso/kyidentity/login?fresh=1');
    fireEvent.click(within(dialog).getByRole('button', { name: 'Retry' }));
    await waitFor(() => expect(saves).toBe(2));
    expect(await screen.findByText('Automatic backups are off.')).toBeTruthy();
  });

  it('shows the capsule size and highlights the 75% warning', async () => {
    mockStatus({ ...PAIRED, capsule_size: { bytes: 220 * 1048576, limit: 256 * 1048576, percent: 85, warning: true } });
    render(<Backup />);
    const alert = await screen.findByText(/Last capsule: 220\.0 MiB of 256\.0 MiB \(85%\)/);
    expect(alert.textContent).toContain('Warning: at 75% or more');
  });

  it('shows a small capsule without a warning', async () => {
    mockStatus({ ...PAIRED, capsule_size: { bytes: 1048576, limit: 268435456, percent: 0, warning: false } });
    render(<Backup />);
    const alert = await screen.findByText(/Last capsule: 1\.0 MiB/);
    expect(alert.textContent).not.toContain('Warning');
  });
});

// A random 1216-byte "key": the server's ID is hex SHA-256 of the decoded bytes (pinned against
// internal/backup/testdata/pairing-v050.json, which the web-only Docker build cannot read).
const keyBytes = randomBytes(1216);
const fixture = { PublicKey: keyBytes.toString('base64'), KeyID: createHash('sha256').update(keyBytes).digest('hex') };
const UNPINNED = { key_pinned: false, paired: false, interval_sec: 86400, database_driver: 'sqlite', members: [], local_dir: '/backups', local_keep: 7, local_copies: [] };

function mockRoutes(status: Record<string, unknown>, writes: { url: string; body: unknown }[], reply: unknown) {
  vi.stubGlobal('fetch', vi.fn(async (input: RequestInfo | URL, init?: RequestInit) => {
    const url = String(input);
    if (url.endsWith('/api/backup/status')) return new Response(JSON.stringify(status), { status: 200 });
    writes.push({ url, body: JSON.parse(String(init?.body)) });
    return new Response(JSON.stringify(reply), { status: 200 });
  }));
}

describe('Backup trust-root changes and malformed answers', () => {
  it('derives the key ID the server uses', async () => {
    expect(await recoveryKeyID(fixture.PublicKey)).toBe(fixture.KeyID);
    expect(await recoveryKeyID('not base64!')).toBeNull();
  });

  it('shows the key ID and split, and pins nothing unless the admin confirms', async () => {
    const writes: { url: string; body: unknown }[] = [];
    mockRoutes(UNPINNED, writes, { recovery_key_id: fixture.KeyID, threshold: 2, total_shares: 3 });
    const confirm = vi.spyOn(window, 'confirm').mockReturnValue(false);
    render(<Backup />);
    fireEvent.change(await screen.findByLabelText('Suite recovery public key'), { target: { value: fixture.PublicKey } });
    fireEvent.click(screen.getByRole('button', { name: 'Pin key' }));
    await waitFor(() => expect(confirm).toHaveBeenCalledOnce());
    expect(confirm.mock.calls[0][0]).toContain(`Key ID: ${fixture.KeyID}`);
    expect(confirm.mock.calls[0][0]).toContain('2 of 3');
    expect(writes).toHaveLength(0);

    confirm.mockReturnValue(true);
    fireEvent.click(screen.getByRole('button', { name: 'Pin key' }));
    await waitFor(() => expect(writes).toHaveLength(1));
    expect(writes[0]).toEqual({ url: '/api/backup/pin-key', body: { public_key: fixture.PublicKey, threshold: 2, total_shares: 3 } });
    confirm.mockRestore();
  });

  it('asks before a first pairing pins the key, then names the pinned key', async () => {
    const writes: { url: string; body: unknown }[] = [];
    mockRoutes(UNPINNED, writes, { recovery_key_id: fixture.KeyID, threshold: 2, total_shares: 3 });
    const confirm = vi.spyOn(window, 'confirm').mockReturnValue(false);
    render(<Backup />);
    fireEvent.change(await screen.findByLabelText('Server URL'), { target: { value: 'https://recovery.example' } });
    fireEvent.change(screen.getByLabelText('Pairing code'), { target: { value: '123456' } });
    fireEvent.click(screen.getByRole('button', { name: 'Pair' }));
    expect(confirm).toHaveBeenCalledOnce();
    expect(confirm.mock.calls[0][0]).toContain('pinned for good');
    expect(writes).toHaveLength(0);

    confirm.mockReturnValue(true);
    fireEvent.click(screen.getByRole('button', { name: 'Pair' }));
    expect(await screen.findByText(new RegExp(`Recovery key ${fixture.KeyID} \\(2 of 3 custodian cards\\) is pinned`))).toBeTruthy();
    expect(writes.map((w) => w.url)).toEqual(['/api/backup/pair-remote']);
    confirm.mockRestore();
  });

  it('shows a malformed status as an error and keeps the page', async () => {
    mockStatus({ ...PAIRED, key_pinned: 'yes' });
    render(<Backup />);
    expect((await screen.findByRole('alert')).textContent).toContain('Invalid response from the server');
    expect(screen.getByRole('heading', { name: 'Backup & recovery' })).toBeTruthy();
  });

  it('shows the scheduler error as a banner', async () => {
    mockStatus({ ...PAIRED, scheduler_error: 'scheduler disabled: no recovery key' });
    render(<Backup />);
    expect((await screen.findByText(/Automatic backups are not running: scheduler disabled: no recovery key/))).toBeTruthy();
  });
});
