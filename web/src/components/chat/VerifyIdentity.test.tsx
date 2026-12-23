import { execFileSync } from 'node:child_process';
import { readFileSync } from 'node:fs';
import { join } from 'node:path';
import { afterEach, beforeAll, describe, expect, it, vi } from 'vitest';
import { act, cleanup, fireEvent, render, screen } from '@testing-library/react';
import { loadPQCFrom } from '../../pqc';
import { VerifyIdentity } from './VerifyIdentity';

// The engine is stubbed; the safety number is the real WebAssembly one, checked against the
// pinned ky-primitives vectors, so the panel shows exactly the number every other client shows.
const e2ee = vi.hoisted(() => {
  const listeners = new Set<() => void>();
  const state = { view: undefined as { own: string; theirs: string; verified: boolean } | undefined, refuse: false };
  return {
    state,
    changed: () => listeners.forEach((fn) => fn()),
    colleagueIdentity: vi.fn(async () => state.view && { ...state.view }),
    markColleagueVerified: vi.fn(async (_user: string, fingerprint: string, verified: boolean) => {
      if (state.refuse || !state.view || state.view.theirs !== fingerprint) throw new Error('This key changed; compare it again.');
      state.view.verified = verified;
    }),
    onIdentityChanged: (fn: () => void) => {
      listeners.add(fn);
      return () => listeners.delete(fn);
    },
  };
});
vi.mock('../../chat/e2ee', () => e2ee);

interface Case { note: string; app: string; a: string; b: string; digits: string }
const shared = execFileSync('go', ['list', '-m', '-f', '{{.Dir}}', 'github.com/Busnes-app/ky-primitives'], { cwd: '..', encoding: 'utf8' }).trim();
const cases = (JSON.parse(readFileSync(join(shared, 'kt/testdata/safety-number.json'), 'utf8')) as { numbers: Case[] }).numbers.filter((c) => c.app === 'kymessages');

beforeAll(async () => {
  await loadPQCFrom(readFileSync('src/pqc/pqc.wasm'));
});
afterEach(() => {
  cleanup();
  e2ee.state.view = undefined;
  e2ee.state.refuse = false;
  vi.clearAllMocks();
});

describe('VerifyIdentity (KM-2 H3)', () => {
  it('shows the shared safety number and both fingerprints, then marks and unmarks the exact key', async () => {
    const [c, other] = cases;
    e2ee.state.view = { own: c.a, theirs: c.b, verified: false };
    render(<VerifyIdentity userId="u_bob" label="Bob" />);
    expect((await screen.findByTestId('safety-number')).textContent).toBe(c.digits);
    expect(screen.getByText(/^Not verified\. Compare this number with Bob/)).toBeTruthy();
    expect(screen.getByText(c.b.toUpperCase().slice(0, 4), { exact: false })).toBeTruthy();

    fireEvent.click(screen.getByRole('button', { name: 'Mark as verified' }));
    expect(await screen.findByText("You verified Bob's key.")).toBeTruthy();
    expect(e2ee.markColleagueVerified).toHaveBeenLastCalledWith('u_bob', c.b, true);
    fireEvent.click(screen.getByRole('button', { name: 'Mark as not verified' }));
    expect(await screen.findByText(/^Not verified\./)).toBeTruthy();
    expect(e2ee.markColleagueVerified).toHaveBeenLastCalledWith('u_bob', c.b, false);

    // Marked on another device, or the key changed: an identity notice redraws from the engine.
    e2ee.state.view = { own: other.a, theirs: other.b, verified: true };
    act(() => e2ee.changed());
    expect(await screen.findByText("You verified Bob's key.")).toBeTruthy();
    expect(screen.getByTestId('safety-number').textContent).toBe(other.digits);
    e2ee.state.view = { own: other.a, theirs: c.b, verified: false };
    act(() => e2ee.changed());
    expect(await screen.findByText(/^Not verified\./)).toBeTruthy();
  });

  it('shows a refused mark and stays not verified', async () => {
    const [c] = cases;
    e2ee.state.view = { own: c.a, theirs: c.b, verified: false };
    e2ee.state.refuse = true;
    const { rerender } = render(<VerifyIdentity userId="u_bob" label="Bob" />);
    fireEvent.click(await screen.findByRole('button', { name: 'Mark as verified' }));
    expect((await screen.findByRole('alert')).textContent).toBe('This key changed; compare it again.');
    expect(screen.getByText(/^Not verified\./)).toBeTruthy();
    // It is about Bob only.
    rerender(<VerifyIdentity userId="u_carol" label="Carol" />);
    expect(await screen.findByText(/^Not verified\. Compare this number with Carol/)).toBeTruthy();
    expect(screen.queryByRole('alert')).toBeNull();
  });

  it('drops a refused mark with the next check, a changed key, or another person in between', async () => {
    const [c, other] = cases;
    const refuse = async () => {
      e2ee.state.refuse = true;
      fireEvent.click(await screen.findByRole('button', { name: 'Mark as verified' }));
      expect((await screen.findByRole('alert')).textContent).toBe('This key changed; compare it again.');
      e2ee.state.refuse = false;
    };
    e2ee.state.view = { own: c.a, theirs: c.b, verified: false };
    const { rerender } = render(<VerifyIdentity userId="u_bob" label="Bob" />);
    await refuse();
    act(() => e2ee.changed());
    expect(await screen.findByTestId('safety-number')).toBeTruthy();
    expect(screen.queryByRole('alert')).toBeNull();

    await refuse();
    e2ee.state.view = { own: other.a, theirs: other.b, verified: false };
    act(() => e2ee.changed());
    expect((await screen.findByTestId('safety-number')).textContent).toBe(other.digits);
    expect(screen.queryByRole('alert')).toBeNull();

    await refuse();
    rerender(<VerifyIdentity userId="u_carol" label="Carol" />);
    await screen.findByText(/with Carol/);
    rerender(<VerifyIdentity userId="u_bob" label="Bob" />);
    await screen.findByText(/with Bob/);
    expect(screen.queryByRole('alert')).toBeNull();
  });

  it('keeps a refused mark on screen when the refusal itself announced a change', async () => {
    const [c] = cases;
    e2ee.state.view = { own: c.a, theirs: c.b, verified: false };
    e2ee.markColleagueVerified.mockImplementationOnce(async () => {
      e2ee.changed();
      throw new Error('This key changed; compare it again.');
    });
    render(<VerifyIdentity userId="u_bob" label="Bob" />);
    fireEvent.click(await screen.findByRole('button', { name: 'Mark as verified' }));
    expect((await screen.findByRole('alert')).textContent).toBe('This key changed; compare it again.');
    expect(await screen.findByTestId('safety-number')).toBeTruthy();
    expect(screen.getByRole('alert')).toBeTruthy();
  });

  it('shows nothing of an earlier answer while a check runs or for another person', async () => {
    const [c] = cases;
    e2ee.state.view = { own: c.a, theirs: c.b, verified: true };
    const { rerender } = render(<VerifyIdentity userId="u_bob" label="Bob" />);
    await screen.findByText("You verified Bob's key.");
    let answer: (v: undefined) => void = () => undefined;
    const pending = () => e2ee.colleagueIdentity.mockImplementationOnce(() => new Promise((resolve) => { answer = resolve; }));
    const cleared = () => {
      expect(screen.getByText('Checking keys…')).toBeTruthy();
      expect(screen.queryByTestId('safety-number')).toBeNull();
      expect(screen.queryByText(/verified/)).toBeNull();
    };
    // The same person, checked again.
    pending();
    act(() => e2ee.changed());
    cleared();
    const late = answer;
    // Another person, before that answer came.
    pending();
    rerender(<VerifyIdentity userId="u_carol" label="Carol" />);
    cleared();
    await act(async () => late(undefined));
    cleared();
    await act(async () => answer(undefined));
    expect(screen.getByText(/^No key to compare yet\. Carol/)).toBeTruthy();
  });

  it('has nothing to compare without a pinned key, and says when the key cannot be checked', async () => {
    const { unmount } = render(<VerifyIdentity userId="u_bob" label="Bob" />);
    expect(await screen.findByText(/^No key to compare yet\. Bob needs encryption set up/)).toBeTruthy();
    unmount();
    e2ee.colleagueIdentity.mockRejectedValueOnce(new Error('offline'));
    render(<VerifyIdentity userId="u_bob" label="Bob" />);
    expect((await screen.findByRole('alert')).textContent).toContain("Bob's key could not be checked");
    expect(screen.queryByTestId('safety-number')).toBeNull();
    fireEvent.click(screen.getByRole('button', { name: 'Try again' }));
    expect(await screen.findByText(/^No key to compare yet/)).toBeTruthy();
  });
});
