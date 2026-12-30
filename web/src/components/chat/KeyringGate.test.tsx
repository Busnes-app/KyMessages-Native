import { act, cleanup, render, screen, waitFor, fireEvent } from '@testing-library/react';
import { afterEach, beforeEach, describe, expect, it, vi } from 'vitest';
import * as fake from '../../chat/e2eeFake';
import { NewerIdentity } from '../../crypto/identity';
import { EncryptionIdentityGate, useIdentityStatus } from './EncryptionIdentity';

vi.mock('../../chat/e2ee', () => import('../../chat/e2eeFake'));
vi.mock('qrcode', () => ({ default: { toDataURL: async () => 'data:image/png;base64,AAAA' } }));

// The keyring module's state is the only thing this gate reads; its crypto has its own tests.
const kr = vi.hoisted(() => {
  let status: { kind: string; code?: string } = { kind: 'ready' };
  let restarts = 0;
  let confirmed: string | undefined;
  const listeners = new Set<() => void>();
  return {
    set(s: { kind: string; code?: string }) { status = s; for (const fn of listeners) fn(); },
    keyringStatus: () => status,
    onKeyringStatus: (fn: () => void) => { listeners.add(fn); return () => listeners.delete(fn); },
    keyringActive: () => status.kind === 'ready',
    wrapSecrets: vi.fn(async () => ({ master: 'm', backup: 'b' })),
    restartKeyringSignIn: vi.fn(async () => undefined),
    confirm(removal?: string) { confirmed = removal; },
    confirmedRemoval: () => confirmed,
    resetRestarts() { restarts = 0; },
    takeRestart: () => restarts++ === 0,
  };
});
vi.mock('../../chat/keyring', () => ({ ...kr }));

function Gate() {
  return <EncryptionIdentityGate {...useIdentityStatus(true)} />;
}

beforeEach(() => {
  kr.set({ kind: 'ready' });
  kr.resetRestarts();
  kr.confirm();
  kr.restartKeyringSignIn.mockClear();
  kr.wrapSecrets.mockClear();
});
afterEach(() => {
  cleanup();
  fake.resetFakeE2EE();
  vi.restoreAllMocks();
});

const ASK = /recovery key|Set up encryption|Verify this device|Save your recovery key|I saved/;

describe('hosted gate: the keyring key opens Chat with no prompt (§7 item 1)', () => {
  it('creates the first identity after one question: no modal, checkbox or recovery key', async () => {
    fake.setFakeIdentity({ state: 'none', quarantined: false });
    const create = vi.spyOn(fake, 'createKeyringIdentity');
    const prepare = vi.spyOn(fake, 'prepareIdentity');
    const { container } = render(<Gate />);
    const isNew = await screen.findByRole('button', { name: /^Yes, set up/ });
    expect(create).not.toHaveBeenCalled();
    fireEvent.click(isNew);
    await waitFor(() => expect(create).toHaveBeenCalledWith({ master: 'm', backup: 'b' }));
    await waitFor(() => expect(container.textContent).toBe(''));
    expect(screen.queryByText(ASK)).toBeNull();
    expect(screen.queryByTestId('recovery-key')).toBeNull();
    expect(prepare).not.toHaveBeenCalled(); // the 56-character key flow never starts
    expect(create).toHaveBeenCalledTimes(1);
    // Gone from the server later, the answer given then makes no second one.
    act(() => fake.setFakeIdentity({ state: 'none', quarantined: true }));
    expect((await screen.findByRole('alert')).textContent).toContain('no longer lists the encryption keys');
    expect(create).toHaveBeenCalledTimes(1);
  });

  it('creates nothing for someone who used Chat before, or in a browser that held an identity', async () => {
    const create = vi.spyOn(fake, 'createKeyringIdentity');
    fake.setFakeIdentity({ state: 'none', quarantined: false });
    const { unmount } = render(<Gate />);
    fireEvent.click(await screen.findByRole('button', { name: /^No, I've used/ }));
    expect((await screen.findByRole('alert')).textContent).toContain('Nothing was changed. ');
    unmount();
    fake.setFakeIdentity({ state: 'none', quarantined: true });
    render(<Gate />);
    expect((await screen.findByRole('alert')).textContent).toContain('no longer lists the encryption keys');
    await act(async () => undefined);
    expect(create).not.toHaveBeenCalled();
  });

  it('verifies a new browser silently with the keyring secrets, never asking for a recovery key', async () => {
    fake.setFakeIdentity({ state: 'unverified', fingerprint: 'ab'.repeat(32), quarantined: false });
    const restore = vi.spyOn(fake, 'restoreKeyringIdentity');
    const legacy = vi.spyOn(fake, 'restoreIdentity');
    const { container } = render(<Gate />);
    await waitFor(() => expect(restore).toHaveBeenCalledWith({ master: 'm', backup: 'b' }, undefined));
    await waitFor(() => expect(container.textContent).toBe(''));
    expect(screen.queryByText(ASK)).toBeNull();
    expect(legacy).not.toHaveBeenCalled();
  });

  it('verifies a browser taken off the list only with a sign-in its user starts for that', async () => {
    const gate = { state: 'unverified', fingerprint: 'ab'.repeat(32), quarantined: true, removed: 'removal-2' } as const;
    fake.setFakeIdentity(gate);
    kr.confirm('removal-1'); // an earlier one
    const restore = vi.spyOn(fake, 'restoreKeyringIdentity');
    const { unmount } = render(<Gate />);
    expect((await screen.findByTestId('keyring-locked')).textContent).toContain('took this browser off');
    await act(async () => undefined);
    expect(kr.restartKeyringSignIn).not.toHaveBeenCalled();
    fireEvent.click(screen.getByRole('button', { name: /^Unlock with/ }));
    expect(kr.restartKeyringSignIn).toHaveBeenCalledWith('removal-2');
    expect(restore).not.toHaveBeenCalled();
    unmount();

    // The same where the key is not open either.
    kr.set({ kind: 'locked', code: 'no_key' });
    const second = render(<Gate />);
    // Its status is read after the lock shows.
    await waitFor(() => expect(screen.getByTestId('keyring-locked').textContent).toContain('took this browser off'));
    fireEvent.click(screen.getByRole('button', { name: /^Unlock with/ }));
    expect(kr.restartKeyringSignIn).toHaveBeenLastCalledWith('removal-2');
    second.unmount();

    kr.set({ kind: 'ready' });
    kr.confirm('removal-2'); // signed in with that button
    render(<Gate />);
    await waitFor(() => expect(restore).toHaveBeenCalledWith({ master: 'm', backup: 'b' }, 'removal-2'));
  });

  it('says that the check of the identity failed, and tries again', async () => {
    const status = vi.spyOn(fake, 'identityStatus').mockRejectedValueOnce(new Error('The server did not answer'));
    const { container } = render(<Gate />);
    expect((await screen.findByRole('alert')).textContent).toContain('The server did not answer');
    fireEvent.click(screen.getByRole('button', { name: 'Retry' }));
    await waitFor(() => expect(container.textContent).toBe(''));
    expect(status).toHaveBeenCalledTimes(2);
  });

  it('never overwrites an identity a wrong key could not open: it says so and offers a retry', async () => {
    fake.setFakeIdentity({ state: 'unverified', fingerprint: 'ab'.repeat(32), quarantined: false });
    vi.spyOn(fake, 'restoreKeyringIdentity').mockRejectedValue(new Error('does not unlock'));
    const create = vi.spyOn(fake, 'createKeyringIdentity');
    render(<Gate />);
    expect(await screen.findByRole('alert')).toBeTruthy();
    expect(screen.getByText(/nothing on this device was changed/i)).toBeTruthy();
    expect(create).not.toHaveBeenCalled();
  });

  it.each([{ state: 'none', quarantined: true, putBack: true }, { state: 'unverified', fingerprint: 'ab'.repeat(32), quarantined: true, putBack: true }] as const)(
    'takes on nothing older while this browser holds a newer identity than the server: $state', async (status) => {
      fake.setFakeIdentity(status);
      const restore = vi.spyOn(fake, 'restoreKeyringIdentity');
      const create = vi.spyOn(fake, 'createKeyringIdentity');
      const putBack = vi.spyOn(fake, 'putBackIdentity').mockRejectedValueOnce(new Error('Not signed in again.'));
      const { container } = render(<Gate />);
      const go = await screen.findByRole('button', { name: 'Confirm it\'s you' });
      expect(restore).not.toHaveBeenCalled();
      expect(putBack).not.toHaveBeenCalled();
      fireEvent.click(go);
      expect(await screen.findByText('Not signed in again.')).toBeTruthy();
      fireEvent.click(go);
      await waitFor(() => expect(container.textContent).toBe(''));
      expect(putBack).toHaveBeenCalledTimes(2);
      expect(restore).not.toHaveBeenCalled();
      expect(create).not.toHaveBeenCalled();
    });

  it('says that this browser has a newer identity, not that the key is wrong', async () => {
    fake.setFakeIdentity({ state: 'unverified', fingerprint: 'ab'.repeat(32), quarantined: true });
    vi.spyOn(fake, 'restoreKeyringIdentity').mockRejectedValue(new NewerIdentity());
    render(<Gate />);
    expect((await screen.findByRole('alert')).textContent).toContain('newer encryption keys for your account');
  });

  it('restarts sign-in once when the first write fails, then stops on a retry screen', async () => {
    fake.setFakeIdentity({ state: 'none', quarantined: false });
    vi.spyOn(fake, 'createKeyringIdentity').mockRejectedValue(new Error('403'));
    render(<Gate />);
    fireEvent.click(await screen.findByRole('button', { name: /^Yes, set up/ }));
    await waitFor(() => expect(kr.restartKeyringSignIn).toHaveBeenCalledTimes(1));
    cleanup();
    render(<Gate />);
    fireEvent.click(await screen.findByRole('button', { name: /^Yes, set up/ }));
    expect(await screen.findByRole('alert')).toBeTruthy();
    expect(kr.restartKeyringSignIn).toHaveBeenCalledTimes(1);
    // The answer was for that attempt: Retry asks again and creates nothing by itself.
    const create = vi.mocked(fake.createKeyringIdentity);
    create.mockClear();
    act(() => fake.setFakeIdentity({ state: 'none', quarantined: false }));
    fireEvent.click(await screen.findByRole('button', { name: 'Retry' }));
    const again = await screen.findByRole('button', { name: /^Yes, set up/ });
    await act(async () => undefined);
    expect(create).not.toHaveBeenCalled();
    fireEvent.click(again);
    await waitFor(() => expect(create).toHaveBeenCalledOnce());
  });

  it.each([
    ['no_key', 'Unlock with'],
    ['continued_without_key', 'Unlock with'],
    ['binding_expired', 'Finish unlocking'],
    ['seed_missing', 'Retry sign-in'],
    ['downgrade_refused', 'Restart sign-in'],
    ['decrypt_failed', 'Restart sign-in'],
  ])('locks every encryption surface on %s and offers one way forward', async (code, action) => {
    fake.setFakeIdentity({ state: 'none', quarantined: false });
    const create = vi.spyOn(fake, 'createKeyringIdentity');
    kr.set({ kind: 'locked', code });
    render(<Gate />);
    const locked = await screen.findByTestId('keyring-locked');
    expect(locked.textContent).toContain(action);
    expect(screen.queryByText(ASK)).toBeNull();
    fireEvent.click(screen.getByRole('button'));
    await waitFor(() => expect(kr.restartKeyringSignIn).toHaveBeenCalled());
    expect(create).not.toHaveBeenCalled();
  });

  it('says next to a locked key that keys wait for the backup or do not fit it', async () => {
    fake.setFakeIdentity({ state: 'verified', fingerprint: 'f'.repeat(64), restoring: false, backupFull: true });
    kr.set({ kind: 'locked', code: 'no_key' });
    render(<Gate />);
    await screen.findByTestId('keyring-locked');
    expect(await screen.findByText(/key backup is full/)).toBeTruthy();
    expect(screen.queryByTestId('encryption-pending')).toBeNull();
    act(() => fake.setFakePending(true, true));
    expect(screen.getByTestId('encryption-pending').textContent).toContain('no longer retried by itself');
    expect(screen.getByTestId('keyring-locked')).toBeTruthy();
    fireEvent.click(screen.getByRole('button', { name: 'Retry now' }));
    await waitFor(() => expect(screen.queryByTestId('encryption-pending')).toBeNull());
  });

  it('says that keys wait next to the notice of a browser taken off the list', async () => {
    fake.setFakeIdentity({ state: 'unverified', fingerprint: 'f'.repeat(64), quarantined: false, removed: 'r1' });
    render(<Gate />);
    await screen.findByTestId('keyring-locked');
    act(() => fake.setFakePending(true));
    expect(screen.getByTestId('encryption-pending')).toBeTruthy();
  });

  it('shows nothing, and writes nothing, for a session that owes no key', async () => {
    fake.setFakeIdentity({ state: 'none', quarantined: false });
    const create = vi.spyOn(fake, 'createKeyringIdentity');
    kr.set({ kind: 'skipped' });
    const { container } = render(<Gate />);
    await act(async () => undefined);
    expect(container.textContent).toBe('');
    expect(create).not.toHaveBeenCalled();
  });
});
