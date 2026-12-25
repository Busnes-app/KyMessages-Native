import { act, cleanup, fireEvent, render, screen, waitFor } from '@testing-library/react';
import { StrictMode } from 'react';
import { afterEach, describe, expect, it, vi } from 'vitest';
import * as fake from '../../chat/e2eeFake';
import { EncryptionIdentityGate, IdentityChangedBanner, SetUpEncryption, useIdentityStatus, VerifyAnotherDevice, VerifyThisDevice } from './EncryptionIdentity';

function Gate() {
  const [gate, refresh] = useIdentityStatus(true);
  return <EncryptionIdentityGate gate={gate} refresh={refresh} />;
}

vi.mock('../../chat/e2ee', () => import('../../chat/e2eeFake'));
vi.mock('qrcode', () => ({ default: { toDataURL: async () => 'data:image/png;base64,AAAA' } }));

afterEach(() => {
  cleanup();
  fake.resetFakeE2EE();
  vi.restoreAllMocks();
});

describe('identity screens', () => {
  it('uploads the identity only after the user confirms they saved the recovery key', async () => {
    const commit = vi.fn(async () => undefined);
    vi.spyOn(fake, 'prepareIdentity').mockResolvedValue({ recoveryKey: 'K1K1 K2K2', commit });
    const done = vi.fn();
    render(<SetUpEncryption onDone={done} onClose={() => undefined} />);
    expect(await screen.findByTestId('recovery-key')).toHaveProperty('textContent', 'K1K1 K2K2');
    const go = screen.getByRole('button', { name: 'Continue' });
    expect(go).toHaveProperty('disabled', true);
    fireEvent.click(go);
    expect(commit).not.toHaveBeenCalled();
    fireEvent.click(screen.getByRole('checkbox', { name: /I saved my recovery key/ }));
    fireEvent.click(screen.getByRole('button', { name: 'Continue' }));
    await waitFor(() => expect(done).toHaveBeenCalled());
    expect(commit).toHaveBeenCalledTimes(1);
  });

  it('offers a device without an identity the setup, without blocking the page, and a verified device nothing', async () => {
    fake.setFakeIdentity({ state: 'none', quarantined: false });
    const { unmount } = render(<Gate />);
    fireEvent.click(await screen.findByRole('button', { name: /^Yes, set up/ }));
    expect(await screen.findByText('Save your recovery key')).toBeTruthy();
    fireEvent.click(screen.getByRole('button', { name: 'Not now' }));
    expect(screen.queryByText('Save your recovery key')).toBeNull();
    expect(screen.getByRole('button', { name: /^Yes, set up/ })).toBeTruthy();
    unmount();
    fake.setFakeIdentity({ state: 'verified', fingerprint: 'f'.repeat(64), restoring: false, backupFull: false });
    const { container } = render(<Gate />);
    await act(async () => undefined);
    expect(container.textContent).toBe('');
    expect(screen.queryByText('Verify this device')).toBeNull();
  });

  it('sets nothing up for someone who used Chat before, or in a browser that held an identity', async () => {
    const prepare = vi.spyOn(fake, 'prepareIdentity');
    fake.setFakeIdentity({ state: 'none', quarantined: false });
    const { unmount } = render(<Gate />);
    expect(await screen.findByText(/first time using/)).toBeTruthy();
    fireEvent.click(screen.getByRole('button', { name: /^No, I've used/ }));
    expect((await screen.findByRole('alert')).textContent).toContain('Nothing was changed. ');
    expect(screen.queryByRole('button', { name: /^Yes, set up/ })).toBeNull();
    // Checking again asks again: a wrong click is no trap.
    fireEvent.click(screen.getByRole('button', { name: 'Check again' }));
    expect(await screen.findByRole('button', { name: /^Yes, set up/ })).toBeTruthy();
    unmount();

    fake.setFakeIdentity({ state: 'none', quarantined: true });
    render(<Gate />);
    expect((await screen.findByRole('alert')).textContent).toContain('no longer lists the encryption keys');
    expect(screen.queryByRole('button', { name: /^Yes, set up/ })).toBeNull();
    expect(prepare).not.toHaveBeenCalled();
    fireEvent.click(screen.getByRole('button', { name: 'Reset identity' }));
    await waitFor(() => expect(prepare).toHaveBeenCalledWith(true, undefined));
  });

  it('says that a restore of the server took an identity made after the backup', async () => {
    const restoredAt = new Date(2026, 11, 24, 12).getTime();
    const date = new Date(restoredAt).toLocaleDateString(undefined, { dateStyle: 'long' });
    fake.setFakeIdentity({ state: 'none', quarantined: true, restoredAt });
    const { unmount } = render(<Gate />);
    const alert = await screen.findByRole('alert');
    expect(alert.textContent).toContain(`restored from a backup on ${date}`);
    expect(alert.textContent).toContain('no longer on the server');
    expect(screen.getByRole('button', { name: 'Reset identity' })).toBeTruthy();
    unmount();

    fake.setFakeIdentity({ state: 'unverified', fingerprint: 'f'.repeat(64), quarantined: true, restoredAt });
    render(<Gate />);
    const status = await screen.findByRole('status');
    expect(status.textContent).toContain(`restored from a backup on ${date}`);
    expect(status.textContent).toContain('the identity you had before');
    expect(screen.getByRole('button', { name: 'Verify this device' })).toBeTruthy();
  });

  it('says after a restore of the server to open Chat on the other devices, until the note is closed', async () => {
    const restoredAt = new Date(2026, 11, 24, 12).getTime();
    fake.setFakeIdentity({ state: 'verified', fingerprint: 'f'.repeat(64), restoring: false, backupFull: false, restoredAt });
    render(<Gate />);
    const note = await screen.findByRole('status');
    expect(note.textContent).toContain(`restored from a backup on ${new Date(restoredAt).toLocaleDateString(undefined, { dateStyle: 'long' })}`);
    expect(note.textContent).toContain('open it there too');
    expect(note.textContent).toContain('may stay unreadable there');
    fireEvent.click(screen.getByRole('button', { name: 'OK' }));
    await waitFor(() => expect(screen.queryByRole('status')).toBeNull());
  });

  it('asks the user about a server that names too many restores', async () => {
    fake.setFakeIdentity({ state: 'restores', fingerprint: 'f'.repeat(64), restoring: false, backupFull: false });
    render(<Gate />);
    const alert = await screen.findByRole('alert');
    expect(alert.textContent).toContain('more than twice within a day');
    expect(alert.textContent).toContain('Ask your administrator');
    expect(screen.getByRole('button', { name: 'Check again' })).toBeTruthy();
    expect(screen.queryByRole('button', { name: 'Reset identity' })).toBeNull();
  });

  it('says when the server does not show this device as verified', async () => {
    fake.setFakeIdentity({ state: 'unlisted', fingerprint: 'f'.repeat(64), restoring: false, backupFull: false });
    render(<Gate />);
    expect((await screen.findByRole('alert')).textContent).toContain('nothing can be sent from here');
    expect(screen.queryByRole('button', { name: 'Reset identity' })).toBeNull();
    fake.setFakeIdentity({ state: 'verified', fingerprint: 'f'.repeat(64), restoring: false, backupFull: false });
    fireEvent.click(screen.getByRole('button', { name: 'Check again' }));
    await waitFor(() => expect(screen.queryByRole('alert')).toBeNull());
  });

  it('says that the check could not be finished, neither verified nor not', async () => {
    fake.setFakeIdentity({ state: 'unchecked', fingerprint: 'f'.repeat(64), restoring: false, backupFull: false });
    render(<Gate />);
    expect((await screen.findByRole('status')).textContent).toContain('could not be checked just now');
    expect(screen.queryByRole('alert')).toBeNull();
    fake.setFakeIdentity({ state: 'verified', fingerprint: 'f'.repeat(64), restoring: false, backupFull: false });
    fireEvent.click(screen.getByRole('button', { name: 'Check again' }));
    await waitFor(() => expect(screen.queryByRole('status')).toBeNull());
  });

  it('verifies a new device with a recovery key', async () => {
    fake.setFakeIdentity({ state: 'unverified', fingerprint: 'ab'.repeat(32), quarantined: false });
    const restore = vi.spyOn(fake, 'restoreIdentity').mockResolvedValue(3);
    render(<Gate />);
    fireEvent.click(await screen.findByRole('button', { name: 'Verify this device' }));
    fireEvent.click(await screen.findByRole('radio', { name: /recovery key/ }));
    fireEvent.change(screen.getByLabelText('Recovery key'), { target: { value: 'my key' } });
    fireEvent.click(screen.getByRole('button', { name: 'Verify' }));
    await waitFor(() => expect(restore).toHaveBeenCalledWith('my key'));
  });

  it('shows the comparison code and sends keys only when the user says the codes match', async () => {
    const approve = vi.fn(async () => undefined);
    const poll = vi.fn().mockResolvedValueOnce(undefined).mockResolvedValue({ code: '424242', device: 'NEWDEVICE' });
    vi.spyOn(fake, 'offerVerification').mockResolvedValue({ text: 'QRTEXT', expiresInMs: 60_000, poll, approve, cancel: async () => undefined });
    render(<VerifyAnotherDevice onClose={() => undefined} />);
    expect((await screen.findByTestId('verification-code')).textContent).toBe('QRTEXT');
    expect(approve).not.toHaveBeenCalled();
    expect((await screen.findByTestId('comparison-code', {}, { timeout: 3000 })).textContent).toBe('424242');
    fireEvent.click(screen.getByRole('button', { name: 'The codes match' }));
    await waitFor(() => expect(approve).toHaveBeenCalledTimes(1));
    expect(await screen.findByText(/new device is verified/)).toBeTruthy();
  });

  it('warns in a room whose member changed identity until the viewer accepts it', async () => {
    fake.setFakeIdentity({ state: 'verified', fingerprint: 'f'.repeat(64), restoring: false, backupFull: false }, [
      { user_id: 'u_bob', fingerprint: 'cd'.repeat(32), previous: 'ef'.repeat(32) },
      { user_id: 'u_elsewhere', fingerprint: 'cd'.repeat(32), previous: 'ef'.repeat(32) },
    ]);
    render(<IdentityChangedBanner memberIds={['u_carol', 'u_bob']} nameOf={(id) => (id === 'u_bob' ? 'Bob' : id)} />);
    const alert = await screen.findByRole('alert');
    expect(alert.textContent).toContain('Bob’s identity changed. Bob can’t read the messages you send here until you accept the new identity; the others can.');
    expect(screen.queryByText(/u_elsewhere/)).toBeNull();
    fireEvent.click(screen.getByRole('button', { name: 'Accept new identity' }));
    await waitFor(() => expect(screen.queryByRole('alert')).toBeNull());
  });

  it('does not say that the others can read when more than one changed', async () => {
    fake.setFakeIdentity({ state: 'verified', fingerprint: 'f'.repeat(64), restoring: false, backupFull: false }, [
      { user_id: 'u_bob', fingerprint: 'cd'.repeat(32), previous: 'ef'.repeat(32) },
      { user_id: 'u_carol', fingerprint: 'ab'.repeat(32), previous: 'ef'.repeat(32) },
    ]);
    render(<IdentityChangedBanner memberIds={['u_dan', 'u_carol', 'u_bob']} nameOf={(id) => id} />);
    const alerts = await screen.findAllByRole('alert');
    expect(alerts.map((a) => a.textContent?.split(' Check')[0])).toEqual(['u_bob', 'u_carol'].map((id) =>
      `${id}’s identity changed. ${id} can’t read the messages you send here until you accept the new identity.`));
  });

  it('takes keys on a new device only after the user confirms the codes match', async () => {
    const finish = vi.fn(async () => 2);
    vi.spyOn(fake, 'joinVerification').mockResolvedValue({ code: '135790', finish, cancel: async () => undefined });
    const done = vi.fn();
    render(<VerifyThisDevice fingerprint={'ab'.repeat(32)} onDone={done} onClose={() => undefined} onReset={() => undefined} />);
    fireEvent.change(screen.getByLabelText(/Verification code/), { target: { value: 'QRTEXT' } });
    fireEvent.click(screen.getByRole('button', { name: 'Verify' }));
    expect((await screen.findByTestId('comparison-code')).textContent).toBe('135790');
    expect(finish).not.toHaveBeenCalled();
    fireEvent.click(screen.getByRole('button', { name: 'The codes match' }));
    await waitFor(() => expect(done).toHaveBeenCalledWith(2));
  });

  it('says when the identity cannot be checked, and retries', async () => {
    const status = vi.spyOn(fake, 'identityStatus').mockRejectedValueOnce(new Error('offline'));
    render(<Gate />);
    expect((await screen.findByRole('alert')).textContent).toContain('offline');
    fake.setFakeIdentity({ state: 'none', quarantined: false });
    fireEvent.click(screen.getByRole('button', { name: 'Retry' }));
    expect(await screen.findByRole('button', { name: /^Yes, set up/ })).toBeTruthy();
    expect(status).toHaveBeenCalled();
  });

  it('shows the whole new fingerprint and refuses an accept for a change that moved on', async () => {
    fake.setFakeIdentity({ state: 'verified', fingerprint: 'f'.repeat(64), restoring: false, backupFull: false }, [
      { user_id: 'u_bob', fingerprint: '12'.repeat(32), previous: 'ef'.repeat(32) },
    ]);
    render(<IdentityChangedBanner memberIds={['u_bob']} nameOf={() => 'Bob'} />);
    expect((await screen.findByTestId('new-fingerprint')).textContent?.replace(/ /g, '')).toBe('12'.repeat(32));
    // Another tab replaced the candidate after this banner rendered.
    fake.setFakeIdentity({ state: 'verified', fingerprint: 'f'.repeat(64), restoring: false, backupFull: false }, [
      { user_id: 'u_bob', fingerprint: '34'.repeat(32), previous: 'ef'.repeat(32) },
    ]);
    const accept = vi.spyOn(fake, 'acceptIdentity');
    fireEvent.click(screen.getByRole('button', { name: 'Accept new identity' }));
    await waitFor(() => expect(accept).toHaveBeenCalledWith('u_bob', 'ef'.repeat(32), expect.any(String)));
  });

  it('says verified only once the new device has confirmed, not when the keys are sent', async () => {
    const approve = vi.fn(async () => undefined);
    vi.spyOn(fake, 'offerVerification').mockResolvedValue({ text: 'QRTEXT', expiresInMs: 60_000, poll: async () => ({ code: '111222', device: 'NEWDEVICE' }), approve, cancel: async () => undefined });
    const confirmed = vi.spyOn(fake, 'ownDeviceVerified').mockResolvedValueOnce(false).mockResolvedValue(true);
    render(<VerifyAnotherDevice onClose={() => undefined} />);
    fireEvent.click(await screen.findByRole('button', { name: 'The codes match' }));
    expect(await screen.findByText(/Waiting for the new device to confirm/)).toBeTruthy();
    expect(await screen.findByText(/new device is verified/, {}, { timeout: 4000 })).toBeTruthy();
    expect(confirmed).toHaveBeenCalledWith('NEWDEVICE', expect.any(AbortSignal));
  });

  it('says why the keys were not sent, and drops that once they are', async () => {
    const approve = vi.fn(async () => undefined).mockRejectedValueOnce(new Error('This device is not on your list'));
    vi.spyOn(fake, 'offerVerification').mockResolvedValue({ text: 'QRTEXT', expiresInMs: 60_000, poll: async () => ({ code: '111222', device: 'NEWDEVICE' }), approve, cancel: async () => undefined });
    vi.spyOn(fake, 'ownDeviceVerified').mockResolvedValue(false);
    render(<VerifyAnotherDevice onClose={() => undefined} />);
    fireEvent.click(await screen.findByRole('button', { name: 'The codes match' }));
    expect((await screen.findByRole('alert')).textContent).toContain('This device is not on your list');
    expect(screen.queryByText(/Keys sent/)).toBeNull();
    fireEvent.click(screen.getByRole('button', { name: 'The codes match' }));
    expect(await screen.findByText(/Keys sent/)).toBeTruthy();
    expect(screen.queryByText(/not on your list/)).toBeNull();
  });

  it('offers a reset when the server rolled back or forked this identity, and says what it does', async () => {
    fake.setFakeIdentity({ state: 'rollback', fingerprint: 'f'.repeat(64), restoring: false, backupFull: false });
    render(<Gate />);
    const alert = await screen.findByRole('alert');
    expect(alert.textContent).toMatch(/older list of your devices/);
    expect(alert.textContent).toMatch(/everyone you share rooms with will see/);
    fireEvent.click(screen.getByRole('button', { name: 'Reset identity' }));
    expect(await screen.findByText('Reset your encryption identity')).toBeTruthy();
  });

  it('shows waiting encryption work with a retry, and clears once it ran', async () => {
    fake.setFakePending(true);
    render(<Gate />);
    expect(await screen.findByTestId('encryption-pending')).toBeTruthy();
    fireEvent.click(screen.getByRole('button', { name: 'Retry now' }));
    await waitFor(() => expect(screen.queryByTestId('encryption-pending')).toBeNull());
  });

  it('closes while waiting for the new device without cancelling the keys it sent, and stops watching', async () => {
    const cancel = vi.fn(async () => undefined);
    vi.spyOn(fake, 'offerVerification').mockResolvedValue({ text: 'QRTEXT', expiresInMs: 60_000, poll: async () => ({ code: '111222', device: 'NEWDEVICE' }), approve: async () => undefined, cancel });
    const confirmed = vi.spyOn(fake, 'ownDeviceVerified').mockResolvedValue(false);
    const closed = vi.fn();
    render(<VerifyAnotherDevice onClose={closed} />);
    fireEvent.click(await screen.findByRole('button', { name: 'The codes match' }));
    expect(await screen.findByText(/Waiting for the new device to confirm/)).toBeTruthy();
    const close = screen.getAllByRole('button', { name: 'Close' }).find((b) => b.textContent === 'Close')!;
    expect(close).toHaveProperty('disabled', false);
    fireEvent.click(close);
    expect(closed).toHaveBeenCalled();
    expect(cancel).not.toHaveBeenCalled();
    const calls = confirmed.mock.calls.length;
    await new Promise((r) => setTimeout(r, 1700));
    expect(confirmed.mock.calls.length).toBe(calls);
  });

  it('cancels a pairing closed before any keys were sent, and drops its poll', async () => {
    const cancel = vi.fn(async () => undefined);
    let seen: AbortSignal | undefined;
    const poll = vi.fn(async (signal?: AbortSignal) => {
      seen = signal;
      return undefined;
    });
    vi.spyOn(fake, 'offerVerification').mockResolvedValue({ text: 'QRTEXT', expiresInMs: 60_000, poll, approve: async () => undefined, cancel });
    const { unmount } = render(<VerifyAnotherDevice onClose={() => undefined} />);
    await screen.findByTestId('verification-code');
    await waitFor(() => expect(poll).toHaveBeenCalled());
    fireEvent.click(screen.getByRole('button', { name: 'Cancel' }));
    expect(cancel).toHaveBeenCalled();
    expect(seen?.aborted).toBe(true);
    unmount();
  });

  it('keeps polling under StrictMode, whose effects run twice', async () => {
    const poll = vi.fn().mockResolvedValueOnce(undefined).mockResolvedValue({ code: '565656', device: 'NEWDEVICE' });
    vi.spyOn(fake, 'offerVerification').mockResolvedValue({ text: 'QRTEXT', expiresInMs: 60_000, poll, approve: async () => undefined, cancel: async () => undefined });
    render(<StrictMode><VerifyAnotherDevice onClose={() => undefined} /></StrictMode>);
    expect((await screen.findByTestId('comparison-code', {}, { timeout: 3000 })).textContent).toBe('565656');
    for (const [signal] of poll.mock.calls.slice(-1)) expect((signal as AbortSignal).aborted).toBe(false);
  });

  it('says when retries ran out, and a manual retry still runs', async () => {
    fake.setFakePending(true, true);
    render(<Gate />);
    expect((await screen.findByTestId('encryption-pending')).textContent).toMatch(/no longer retried by itself/);
    fireEvent.click(screen.getByRole('button', { name: 'Retry now' }));
    await waitFor(() => expect(screen.queryByTestId('encryption-pending')).toBeNull());
  });

  it('shows the backup as full when the engine says so, without checking the status again', async () => {
    render(<Gate />);
    await act(async () => undefined);
    const status = vi.spyOn(fake, 'identityStatus');
    act(() => fake.setFakeBackupFull(true));
    expect(await screen.findByText(/key backup is full/)).toBeTruthy();
    act(() => fake.setFakeBackupFull(false));
    await waitFor(() => expect(screen.queryByText(/key backup is full/)).toBeNull());
    expect(status).not.toHaveBeenCalled();
  });

  it('drops an in-flight confirmation lookup when the screen closes', async () => {
    vi.spyOn(fake, 'offerVerification').mockResolvedValue({ text: 'QRTEXT', expiresInMs: 60_000, poll: async () => ({ code: '111222', device: 'NEWDEVICE' }), approve: async () => undefined, cancel: async () => undefined });
    let seen: AbortSignal | undefined;
    const lookup = vi.spyOn(fake, 'ownDeviceVerified').mockImplementation((_d: string, signal?: AbortSignal) => {
      seen = signal;
      return new Promise<boolean>(() => undefined); // never answers
    });
    render(<VerifyAnotherDevice onClose={() => undefined} />);
    fireEvent.click(await screen.findByRole('button', { name: 'The codes match' }));
    await waitFor(() => expect(lookup).toHaveBeenCalledTimes(1));
    expect(seen?.aborted).toBe(false);
    fireEvent.click(screen.getAllByRole('button', { name: 'Close' }).find((b) => b.textContent === 'Close')!);
    expect(seen?.aborted).toBe(true);
    await new Promise((r) => setTimeout(r, 1700));
    expect(lookup).toHaveBeenCalledTimes(1);
    expect(screen.queryByText(/has not confirmed/)).toBeNull();
  });

  it('says encryption is waiting, with a retry, while the device could not start', async () => {
    fake.setFakePending(true);
    render(<EncryptionIdentityGate gate={{ state: 'loading' }} refresh={() => undefined} />);
    expect(await screen.findByTestId('encryption-pending')).toBeTruthy();
    expect(screen.getByRole('button', { name: 'Retry now' })).toBeTruthy();
  });

  it('ends a poll in flight when the code expires, and says so', async () => {
    let seen: AbortSignal | undefined;
    const poll = vi.fn((signal?: AbortSignal) => {
      seen = signal;
      return new Promise<undefined>((_, reject) => signal?.addEventListener('abort', () => reject(signal.reason), { once: true }));
    });
    vi.spyOn(fake, 'offerVerification').mockResolvedValue({ text: 'QRTEXT', expiresInMs: 300, poll, approve: async () => undefined, cancel: async () => undefined });
    render(<VerifyAnotherDevice onClose={() => undefined} />);
    expect(await screen.findByText(/The code expired/, {}, { timeout: 2000 })).toBeTruthy();
    expect(poll).toHaveBeenCalledTimes(1);
    expect(seen?.aborted).toBe(true);
  });

  it('ignores a status answer asked of a device since replaced, and shows the next one', async () => {
    fake.setFakeIdentity({ state: 'unverified', fingerprint: 'ab'.repeat(32), quarantined: false });
    vi.spyOn(fake, 'identityStatus').mockRejectedValueOnce(new fake.StaleStatus());
    render(<Gate />);
    await act(async () => undefined);
    expect(screen.queryByRole('alert')).toBeNull();
    act(() => fake.setFakeIdentity({ state: 'unverified', fingerprint: 'ab'.repeat(32), quarantined: false }));
    expect(await screen.findByRole('button', { name: 'Verify this device' })).toBeTruthy();
  });
});
