import { cleanup, render, screen, waitFor } from '@testing-library/react';
import { afterEach, describe, expect, it, vi } from 'vitest';
import { PQCUnavailable } from '../pqc/index';
import { KeyringUnavailable } from '../chat/keyring';

const start = vi.fn();
vi.mock('../chat/keyring', async (orig) => ({ ...(await orig<typeof import('../chat/keyring')>()), startKeyringSignIn: (...a: unknown[]) => start(...a) }));
const { HostedSignIn } = await import('./Login');

const keyring = { issuer: 'https://id.example.test', client_id: 'c', redirect_uri: 'https://chat.example.test/cb' };
afterEach(() => { cleanup(); start.mockReset(); vi.restoreAllMocks(); });

describe('HostedSignIn start failure', () => {
  it('blames the network only for a network failure', async () => {
    start.mockRejectedValue(new KeyringUnavailable());
    render(<HostedSignIn manual={false} keyring={keyring} />);
    expect((await screen.findByRole('alert')).textContent).toMatch(/could not be reached/);
  });

  it('does not hide a local module failure behind the network message, and logs only its message', async () => {
    const log = vi.spyOn(console, 'error').mockImplementation(() => undefined);
    start.mockRejectedValue(new PQCUnavailable('The post-quantum module did not load: boom'));
    render(<HostedSignIn manual={false} keyring={keyring} />);
    await waitFor(() => expect(screen.getByRole('alert').textContent).toMatch(/could not start in this browser/));
    expect(screen.getByRole('alert').textContent).not.toMatch(/reached/);
    expect(log).toHaveBeenCalledWith('sign-in module failed:', 'The post-quantum module did not load: boom');
  });
});
