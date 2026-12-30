// The E3 identity screens (docs/superpowers/specs/2026-11-22-e2ee-design.md §3): the first
// device's recovery key, verifying a new device (another device's code or the recovery key),
// showing a code to verify another device, and the blocking warning when a member's identity
// changed. All crypto runs in chat/e2ee.ts; nothing here sees a key.
import React, { useCallback, useEffect, useRef, useState } from 'react';
import QRCode from 'qrcode';
import { ShieldAlert, ShieldCheck } from 'lucide-react';
import {
  acceptIdentity, encryptionRetry, identityChanges, identityStatus, joinVerification, offerVerification, onBackupStateChanged, onEncryptionPending, onIdentityChanged,
  createKeyringIdentity, ownDeviceVerified, prepareIdentity, putBackIdentity, restoreIdentity, restoreKeyringIdentity, retryEncryptionNow, StaleStatus,
} from '../../chat/e2ee';

const POLL_MS = 1500;
/** Consecutive failed polls (the network, the server) a screen rides out before giving up. */
const POLL_RETRIES = 5;
import { formatFingerprint, NewerIdentity, type IdentityChange, type IdentityStatus, type PairingJoin, type PairingOffer } from '../../crypto/identity';
import { sleep } from '../../crypto/records';
import { ChatDialog } from './ChatModals';
import { names } from '../../brand';
import { confirmedRemoval, keyringActive, keyringStatus, onKeyringStatus, restartKeyringSignIn, takeRestart, wrapSecrets, type KeyringLock, type KeyringStatus } from '../../chat/keyring';

const errText = (e: unknown, fallback: string) => (e instanceof Error && e.message ? e.message : fallback);

function Alert({ text }: { text: string }) {
  return text ? <div className="dr-alert dr-alert-error" role="alert" style={{ padding: '0.5rem 0.65rem', fontSize: '0.82rem' }}>{text}</div> : null;
}

/** A copy button that says so when the browser refuses. */
function CopyButton({ text, label = 'Copy' }: { text: string; label?: string }) {
  const [state, setState] = useState<'idle' | 'copied' | 'failed'>('idle');
  const copy = async () => {
    try {
      if (!navigator.clipboard) throw new Error('no clipboard');
      await navigator.clipboard.writeText(text);
      setState('copied');
    } catch {
      setState('failed');
    }
  };
  return (
    <>
      <button type="button" className="btn-secondary" onClick={() => void copy()}>{state === 'copied' ? 'Copied' : label}</button>
      {state === 'failed' && <span role="alert">Copying failed. Select the text and copy it, or write it down.</span>}
    </>
  );
}

/** Shown wherever a person sets up encryption, until an outside review was done. */
const NOT_AUDITED = `${names.chat}'s encryption has not been independently audited.`;

/** The first device: shows the recovery key once and uploads the identity only after "saved it". */
export function SetUpEncryption({ reset = false, onDone, onClose }: { reset?: boolean; onDone: () => void; onClose: () => void }) {
  const [prepared, setPrepared] = useState<{ recoveryKey: string; commit(): Promise<void> }>();
  // Hosted: the keyring key wraps the seeds, so there is no recovery key to save.
  const hosted = useRef(keyringActive()).current;
  const [saved, setSaved] = useState(hosted);
  const [busy, setBusy] = useState(false);
  const [err, setErr] = useState('');
  useEffect(() => {
    let live = true;
    (hosted ? wrapSecrets() : Promise.resolve(undefined)).then((secrets) => prepareIdentity(reset, secrets))
      .then((p) => live && setPrepared(p), (e: unknown) => live && setErr(errText(e, 'Encryption could not start.')));
    // The key leaves memory with the screen.
    return () => { live = false; setPrepared(undefined); };
  }, [reset, hosted]);
  const submit = async (e: React.FormEvent<HTMLFormElement>) => {
    e.preventDefault();
    if (!prepared || !saved) return;
    setBusy(true);
    setErr('');
    try {
      // A step-up refusal opens "Confirm it's you" and retries this same identity.
      await prepared.commit();
      onDone();
    } catch (x) {
      setErr(errText(x, 'The encryption identity could not be saved.'));
      setBusy(false);
    }
  };
  return (
    <ChatDialog title={reset ? 'Reset your encryption identity' : 'Save your recovery key'} onClose={onClose} busy={busy} onSubmit={submit}>
      <div className="chat-modal-body chat-scroll">
        <Alert text={err} />
        <p>
          {reset
            ? 'A new identity replaces the old one. Everyone you share rooms with will see that your identity changed, and history you cannot restore stays unreadable.'
            : `Your messages are end-to-end encrypted. This recovery key is the only way to read them on a new device if you have no other signed-in device. ${names.chat} cannot recover it for you.`}
        </p>
        <p>{NOT_AUDITED}</p>
        {prepared && !hosted ? (
          <>
            <code className="e2ee-recovery-key" aria-label="Recovery key" data-testid="recovery-key">{prepared.recoveryKey}</code>
            <CopyButton text={prepared.recoveryKey} />
          </>
        ) : !prepared && !err && <p>Generating keys…</p>}
        {!hosted && (
          <label className="chat-checkbox-row">
            <input type="checkbox" checked={saved} onChange={(e) => setSaved(e.target.checked)} disabled={!prepared || busy} />
            I saved my recovery key somewhere safe
          </label>
        )}
      </div>
      <div className="chat-modal-foot">
        <button type="button" className="btn-secondary" onClick={onClose} disabled={busy}>Not now</button>
        <button type="submit" disabled={!prepared || !saved || busy}>{busy ? 'Saving…' : 'Continue'}</button>
      </div>
    </ChatDialog>
  );
}

/**
 * A new device: verify with another device's code, or with the recovery key. With a code, the
 * user confirms the six digits match the other screen before this device takes any keys.
 */
export function VerifyThisDevice({ fingerprint, onDone, onClose, onReset }: { fingerprint: string; onDone: (restored: number) => void; onClose: () => void; onReset: () => void }) {
  const [mode, setMode] = useState<'device' | 'recovery'>('device');
  const [text, setText] = useState('');
  const [busy, setBusy] = useState(false);
  const [err, setErr] = useState('');
  const [join, setJoin] = useState<PairingJoin>();
  const [waiting, setWaiting] = useState(false);
  const abort = useRef<AbortController | undefined>(undefined);
  useEffect(() => () => abort.current?.abort(), []);
  const switchMode = (m: 'device' | 'recovery') => {
    setMode(m);
    setText(''); // a pasted recovery key never lingers in the other field
    setErr('');
  };

  const submit = async (e: React.FormEvent<HTMLFormElement>) => {
    e.preventDefault();
    setErr('');
    setBusy(true);
    try {
      if (mode === 'recovery') {
        const n = await restoreIdentity(text);
        setText('');
        onDone(n);
        return;
      }
      setJoin(await joinVerification(text));
      setText('');
    } catch (x) {
      setErr(errText(x, 'This device could not be verified.'));
    } finally {
      setBusy(false);
    }
  };
  const confirm = async () => {
    if (!join) return;
    setWaiting(true);
    abort.current = new AbortController();
    try {
      onDone(await join.finish(abort.current.signal));
    } catch (x) {
      if (abort.current?.signal.aborted) return;
      setErr(errText(x, 'This device could not be verified.'));
      setJoin(undefined);
      setWaiting(false);
    }
  };
  const close = () => {
    abort.current?.abort();
    void join?.cancel().catch(() => undefined);
    setText('');
    onClose();
  };
  return (
    <ChatDialog title="Verify this device" onClose={close} busy={busy || waiting} onSubmit={join ? undefined : submit}>
      <div className="chat-modal-body chat-scroll">
        <Alert text={err} />
        <p>Until this device is verified, it receives nothing sent to you and shares its own messages with no one. Your identity: <code>{formatFingerprint(fingerprint)}</code></p>
        {join ? (
          <div role="status">
            <p>Your other device shows a code. Does it match this one exactly?</p>
            <p className="e2ee-code" data-testid="comparison-code">{join.code}</p>
            {waiting && <p>Waiting for your other device to approve…</p>}
          </div>
        ) : (
          <>
            <div className="chat-field" role="radiogroup" aria-label="How to verify">
              <label className="chat-checkbox-row"><input type="radio" checked={mode === 'device'} onChange={() => switchMode('device')} /> Use a code from my other device</label>
              <label className="chat-checkbox-row"><input type="radio" checked={mode === 'recovery'} onChange={() => switchMode('recovery')} /> Use my recovery key</label>
            </div>
            <div className="chat-field">
              <label htmlFor="e2ee-verify-text">{mode === 'device' ? 'Verification code (the shield button, “Verify a device”, on a signed-in device)' : 'Recovery key'}</label>
              <textarea id="e2ee-verify-text" value={text} onChange={(e) => setText(e.target.value)} rows={3} autoFocus spellCheck={false} autoComplete="off" />
            </div>
            <button type="button" className="btn-link" onClick={onReset} disabled={busy}>I lost my recovery key and every other device</button>
          </>
        )}
      </div>
      <div className="chat-modal-foot">
        <button type="button" className="btn-secondary" onClick={close}>{join ? 'They do not match' : 'Not now'}</button>
        {join
          ? <button type="button" onClick={() => void confirm()} disabled={waiting}>{waiting ? 'Waiting…' : 'The codes match'}</button>
          : <button type="submit" disabled={busy || !text.trim()}>{busy ? 'Checking…' : 'Verify'}</button>}
      </div>
    </ChatDialog>
  );
}

/** On a verified device: the code to verify a new one, then its comparison code to approve. */
export function VerifyAnotherDevice({ onClose, ssoAccount = false }: {
  onClose: () => void;
  /** The person signs in with KyIdentity: only there can they sign out a single device. */
  ssoAccount?: boolean;
}) {
  const [offer, setOffer] = useState<PairingOffer>();
  const [qr, setQr] = useState('');
  const [joined, setJoined] = useState<{ code: string; device: string }>();
  // sent: the keys went up; done: the new device then verified itself (signed and listed).
  const [sent, setSent] = useState(false);
  const [done, setDone] = useState(false);
  const deadlineRef = useRef(0);
  const [busy, setBusy] = useState(false);
  const [err, setErr] = useState('');
  const offerRef = useRef<PairingOffer | undefined>(undefined);
  // Aborted on close or unmount: in-flight requests are dropped and every wait below ends. Made
  // per effect run, so a remount (StrictMode runs effects twice) does not start out aborted.
  const stop = useRef(new AbortController());
  useEffect(() => {
    let live = true;
    let timer: ReturnType<typeof setTimeout> | undefined;
    const controller = new AbortController();
    stop.current = controller;
    const signal = controller.signal;
    void (async () => {
      try {
        const o = await offerVerification();
        if (!live) return void o.cancel().catch(() => undefined);
        // The server's lifetime, counted on this clock: the two clocks may disagree.
        const deadline = Date.now() + o.expiresInMs;
        deadlineRef.current = deadline;
        offerRef.current = o;
        setOffer(o);
        // The copyable code works without the picture.
        setQr(await QRCode.toDataURL(o.text, { margin: 1, width: 220 }).catch(() => ''));
        let failures = 0;
        // The code's lifetime ends a poll in flight too, not only the waits between polls.
        const expiry = new AbortController();
        const expire = setTimeout(() => expiry.abort(new DOMException('The code expired', 'TimeoutError')), o.expiresInMs);
        controller.signal.addEventListener('abort', () => clearTimeout(expire), { once: true });
        const watch = AbortSignal.any([signal, expiry.signal]);
        const expired = () => setErr('The code expired. Close this and start again.');
        const poll = async () => {
          if (!live) return;
          if (expiry.signal.aborted || Date.now() >= deadline) return expired();
          try {
            const j = await o.poll(watch);
            failures = 0;
            if (j) {
              clearTimeout(expire);
              return live && setJoined(j);
            }
          } catch (e) {
            if (!live || signal.aborted) return;
            if (expiry.signal.aborted) return expired();
            if ((e as { status?: number }).status === 404 || ++failures > POLL_RETRIES) {
              return live && setErr('The code expired or was used. Close this and start again.');
            }
          }
          timer = setTimeout(() => void poll(), POLL_MS);
        };
        void poll();
      } catch (e) {
        if (live) setErr(errText(e, 'Verification could not start.'));
      }
    })();
    return () => {
      live = false;
      clearTimeout(timer);
      controller.abort();
    };
  }, []);
  // Keys already sent stay with the pairing: the new device may still be fetching them, so
  // closing then only stops watching.
  const close = () => {
    stop.current.abort();
    if (!sent && !done) void offerRef.current?.cancel().catch(() => undefined);
    onClose();
  };
  const approve = async () => {
    const signal = stop.current.signal;
    setBusy(true);
    setErr('');
    try {
      await offer!.approve(signal);
      setSent(true);
    } catch (e) {
      if (signal.aborted) return;
      setErr(errText(e, 'The keys could not be sent.'));
      setBusy(false);
      return;
    }
    setBusy(false);
    // Verified only once the new device has signed itself on and is listed, not on upload. Each
    // lookup, and every wait, ends at the deadline or when this screen closes.
    let failures = 0;
    const until = Math.max(deadlineRef.current, Date.now()) + 60_000;
    const watch = AbortSignal.any([signal, AbortSignal.timeout(until - Date.now())]);
    while (!watch.aborted) {
      try {
        if (await ownDeviceVerified(joined!.device, watch)) {
          if (!signal.aborted) setDone(true);
          return;
        }
        failures = 0;
      } catch {
        if (watch.aborted || ++failures > POLL_RETRIES) break;
      }
      // One listener per wait, removed when it ends: none pile up on watch.
      await sleep(POLL_MS, watch).catch(() => undefined);
    }
    if (!signal.aborted) setErr('The keys were sent, but the new device has not confirmed. Check it, or start again.');
  };
  return (
    <ChatDialog title="Verify a device" onClose={close} busy={busy}>
      <div className="chat-modal-body chat-scroll">
        <Alert text={err} />
        {done ? (
          <p role="status"><ShieldCheck size={16} aria-hidden="true" /> The new device is verified.</p>
        ) : sent ? (
          <p role="status">Keys sent. Waiting for the new device to confirm… You can close this; the new device still gets them.</p>
        ) : joined ? (
          <div role="status">
            <p>Does the new device show this code?</p>
            <p className="e2ee-code" data-testid="comparison-code">{joined.code}</p>
            <p>Approve only if it matches exactly. Approving gives that device your encryption keys.</p>
          </div>
        ) : offer ? (
          <>
            <p>On the new device, choose “Use a code from my other device” and scan or paste this code. It works once, for a few minutes.</p>
            {qr && <img src={qr} alt="Verification QR code" width={220} height={220} />}
            <code className="e2ee-recovery-key" data-testid="verification-code">{offer.text}</code>
            <CopyButton text={offer.text} label="Copy code" />
          </>
        ) : !err && <p>Starting…</p>}
        {ssoAccount && !joined && (
          <p><small>Lost a device? Sign it out in your {names.account} under “Where you are signed in”. It can then no longer read or send
            anything new in {names.chat}. Signing out that one device is enough.</small></p>
        )}
      </div>
      <div className="chat-modal-foot">
        <button type="button" className="btn-secondary" onClick={close} disabled={busy}>{done || sent ? 'Close' : joined ? 'It does not match' : 'Cancel'}</button>
        {joined && !sent && <button type="button" onClick={() => void approve()} disabled={busy}>{busy ? 'Sending…' : 'The codes match'}</button>}
      </div>
    </ChatDialog>
  );
}

export type GateState = { state: 'loading' } | { state: 'error'; message: string } | IdentityStatus;

/** This device holds the identity, whatever the server shows of it now. */
const holds = (g: GateState): g is Extract<GateState, { backupFull: boolean }> => 'backupFull' in g;

export interface IdentityGate {
  gate: GateState;
  refresh: () => void;
  /** The person said that they have used Chat before, so the question whether they are new is not
   * asked again until they press "Check again". */
  usedBefore: boolean;
  setUsedBefore: (v: boolean) => void;
}

/** This device's identity status, kept current once encryption is ready. */
export function useIdentityStatus(ready: boolean): IdentityGate {
  const [gate, setGate] = useState<GateState>({ state: 'loading' });
  const [usedBefore, setUsedBefore] = useState(false);
  const refresh = useCallback(() => {
    identityStatus().then(setGate, (e: unknown) => {
      // Asked of a device since replaced: not this page's answer (the new one announces itself).
      if (e instanceof StaleStatus) return;
      setGate({ state: 'error', message: errText(e, 'The encryption identity could not be checked.') });
    });
  }, []);
  useEffect(() => {
    if (!ready) return;
    refresh();
    const offIdentity = onIdentityChanged(refresh);
    // A change in what the backup refused updates the notice alone: no status check, which
    // would start the backup and restore work again.
    const offBackup = onBackupStateChanged((full) => setGate((g) => (holds(g) && g.backupFull !== full ? { ...g, backupFull: full } : g)));
    return () => { offIdentity(); offBackup(); };
  }, [ready, refresh]);
  return { gate, refresh, usedBefore, setUsedBefore };
}

/**
 * What takes the page's place until a new person said whether this is their first time (or while
 * Chat is set up on their yes): nobody can write to them before that. 'gate': the gate asks, or says
 * what is in the question's way (a failed check, a locked key). 'waiting': it is not known yet
 * whether to ask. newcomer: the server lists no identity for them; without it only the question itself
 * covers the page. Once it is settled, a later failed check covers nothing.
 */
export function useFirstTimeCover({ gate, usedBefore }: IdentityGate, newcomer: boolean): 'gate' | 'waiting' | null {
  const kr = useKeyringStatus();
  const [settled, setSettled] = useState(false);
  const unanswered = gate.state === 'none' && !gate.quarantined && !gate.putBack && !usedBefore;
  const unknown = gate.state === 'loading' || gate.state === 'error';
  useEffect(() => {
    if (!unanswered && !unknown) setSettled(true);
  }, [unanswered, unknown]);
  if (kr.kind === 'skipped') return null; // an account without encryption
  if (unanswered && (kr.kind === 'ready' || kr.kind === 'off')) return 'gate';
  if (!newcomer || settled || !(unanswered || unknown)) return null;
  return kr.kind === 'locked' || gate.state === 'error' ? 'gate' : 'waiting';
}

/**
 * While this account has no identity or this device is unverified, a banner offers the setup or
 * verification screen. Only the question to a new person takes the page's place
 * (useFirstTimeCover). An unverified device receives no room keys, so the banner stays until
 * it is verified. A failed check says so, with Retry.
 */
export function EncryptionIdentityGate(props: IdentityGate) {
  const kr = useKeyringStatus();
  if (kr.kind !== 'off') return <KeyringGate keyring={kr} {...props} />;
  return <RecoveryKeyGate {...props} />;
}

const LOCK_TEXT: Record<string, string> = {
  no_key: `Encryption is locked in this browser. Unlock it with your ${names.account} to read and send messages.`,
  continued_without_key: `Encryption is locked. Unlock it with your ${names.account} to read and send messages.`,
  downgrade_refused: 'The sign-in could not be verified, so encryption stays locked. Restart sign-in.',
  binding_expired: 'Unlocking took too long. Finish unlocking to continue.',
  seed_missing: 'Unlocking was interrupted. Retry sign-in to continue.',
  decrypt_failed: 'Encryption could not be unlocked with this sign-in. Sign in again; nothing on this device was changed.',
  rate_limited: 'Too many attempts. Wait a moment, then retry sign-in.',
  storage_unavailable: 'This browser is blocking site storage, which unlocking needs. Allow it for this site, then retry.',
  unavailable: `${names.account} could not be reached. Nothing was changed; retry in a moment.`,
  removed: `Another of your devices took this browser off your list of verified devices. Unlock it with your ${names.account} to read new messages and send. Messages already here stay readable.`,
};
const LOCK_ACTION: Record<string, string> = {
  no_key: `Unlock with ${names.account}`, continued_without_key: `Unlock with ${names.account}`, binding_expired: 'Finish unlocking', removed: `Unlock with ${names.account}`,
  seed_missing: 'Retry sign-in', rate_limited: 'Retry sign-in', storage_unavailable: 'Retry', unavailable: 'Retry',
};

/**
 * The server says this account has no identity. That is true of a new account only, and the
 * server's word is all there is for it: a browser that held an identity (known) makes no other,
 * and one that never did asks once. onNew makes the first identity.
 */
function NoIdentity({ known, onNew, refresh, usedBefore, setUsedBefore }: Omit<IdentityGate, 'gate'> & { known: boolean; onNew: () => void }) {
  const [reset, setReset] = useState(false);
  if (!known && !usedBefore) {
    return (
      <div className="chat-banner chat-banner-info" role="status">
        <ShieldAlert size={16} aria-hidden="true" />
        <span>
          <strong>Is this your first time using {names.chat}?</strong> If it is, {names.chat} will create the key that keeps your messages
          private. If you've used {names.chat} before, don't set it up again: a new key can't open your earlier messages. {NOT_AUDITED}
        </span>
        <button type="button" className="btn-secondary" onClick={onNew}>Yes, set up {names.chat}</button>
        <button type="button" className="btn-secondary" onClick={() => setUsedBefore(true)}>No, I've used it before</button>
      </div>
    );
  }
  return (
    <>
      <div className="chat-banner chat-banner-error" role="alert">
        <ShieldAlert size={16} aria-hidden="true" />
        <span>
          {known
            ? 'The server no longer lists the encryption keys this browser has for your account. Nothing was changed here. Try again later, or ask your administrator.'
            : `Nothing was changed. ${names.chat} couldn't find the key for your earlier messages. Open ${names.chat} in another browser or on a phone where it still works, then try again here. If it doesn't work anywhere, ask your administrator or support.`}
        </span>
        <button type="button" className="btn-secondary" onClick={() => { setUsedBefore(false); refresh(); }}>Check again</button>
        <button type="button" className="btn-secondary" onClick={() => setReset(true)}>Reset identity</button>
      </div>
      {reset && <SetUpEncryption reset onClose={() => setReset(false)} onDone={() => { setReset(false); refresh(); }} />}
    </>
  );
}

/** This browser holds the account's newest keys and the server shows older ones or none: the server
 * takes them back once the user signed in again. Nothing older is taken on meanwhile. */
function PutBack({ refresh }: { refresh: () => void }) {
  const [busy, setBusy] = useState(false);
  const [err, setErr] = useState('');
  const run = () => {
    setBusy(true);
    setErr('');
    putBackIdentity().then(refresh, (e: unknown) => setErr(errText(e, 'Your keys could not be sent to the server.'))).finally(() => setBusy(false));
  };
  return (
    <div className="chat-banner chat-banner-info" role="status">
      <ShieldAlert size={16} aria-hidden="true" />
      <span>{err || 'This browser has your newest encryption keys, and the server needs them back. Confirm it\'s you to go on.'}</span>
      <button type="button" className="btn-secondary" onClick={run} disabled={busy}>{'Confirm it\'s you'}</button>
    </div>
  );
}

/**
 * Hosted: the keyring key opens the identity with no prompt and no recovery key. A first
 * device creates it once its user said the account is new, a new browser verifies with it;
 * nothing here writes without that key.
 */
// One unlock at a time: a remounted gate (or a second effect run) joins it, never writes twice.
let unlocking: Promise<void> | undefined;
function unlock(needs: 'none' | 'unverified', removed?: string): Promise<void> {
  unlocking ??= (async () => {
    const secrets = await wrapSecrets();
    if (needs === 'none') await createKeyringIdentity(secrets);
    else await restoreKeyringIdentity(secrets, removed);
  })().finally(() => { unlocking = undefined; });
  return unlocking;
}

/** Why this sign-in's encryption key is not open, with the way to open it. removed: the removal from
 * the device list (IdentityStatus removed) that pressing the button is for. */
export function KeyringLocked({ code, removed }: { code: KeyringLock | 'removed'; removed?: string }) {
  const [failure, setFailure] = useState('');
  const [busy, setBusy] = useState(false);
  const restart = () => {
    setBusy(true);
    void restartKeyringSignIn(removed).catch(() => { setFailure(LOCK_TEXT.unavailable); setBusy(false); });
  };
  return (
    <div className="chat-banner chat-banner-info" role="status" data-testid="keyring-locked">
      <ShieldAlert size={16} aria-hidden="true" />
      <span>{failure || LOCK_TEXT[code] || LOCK_TEXT.decrypt_failed}</span>
      <button type="button" className="btn-secondary" onClick={restart} disabled={busy}>{LOCK_ACTION[code] ?? 'Restart sign-in'}</button>
    </div>
  );
}

function KeyringGate({ keyring, ...props }: IdentityGate & { keyring: Exclude<KeyringStatus, { kind: 'off' }> }) {
  const { gate, refresh } = props;
  const retry = useEncryptionRetry();
  const [failure, setFailure] = useState('');
  const [busy, setBusy] = useState(false);
  const [attempt, setAttempt] = useState(0);
  const [reset, setReset] = useState(false);
  const [isNew, setIsNew] = useState(false);
  const putBack = (gate.state === 'none' || gate.state === 'unverified') && gate.putBack;
  const removed = gate.state === 'unverified' ? gate.removed : undefined;
  // The key alone does not bring back a browser another device took off the list: its user asks for it.
  const locked = removed !== undefined && removed !== confirmedRemoval();
  const none = keyring.kind === 'ready' && gate.state === 'none' ? gate : null;
  const ask = none !== null && (none.quarantined || !isNew);
  const needs = keyring.kind === 'ready' && !ask && !putBack && !locked && (gate.state === 'none' || gate.state === 'unverified') ? gate.state : null;
  useEffect(() => {
    if (!needs) return;
    let live = true;
    setBusy(true);
    setFailure('');
    unlock(needs, removed).then(() => live && refresh(), (e: unknown) => {
      if (!live) return;
      // A first write the server refused (an old session) restarts sign-in once; a key that
      // does not open the identity never overwrites it.
      if (needs === 'none' && takeRestart()) {
        void restartKeyringSignIn().catch(() => setFailure(LOCK_TEXT.unavailable));
        return;
      }
      setFailure(needs === 'none' ? errText(e, 'Encryption could not be set up.') : e instanceof NewerIdentity ? e.message : LOCK_TEXT.decrypt_failed);
      // The answer was for this attempt: another one asks again.
      setIsNew(false);
      setBusy(false);
    }).finally(() => live && setBusy(false));
    return () => { live = false; };
  }, [needs, removed, attempt, refresh]);

  if (keyring.kind === 'locked' || (keyring.kind === 'ready' && locked)) {
    const code = keyring.kind === 'ready' || (locked && keyring.code === 'no_key') ? 'removed' : keyring.code;
    return (
      <>
        <KeyringLocked code={code} removed={removed} />
        {/* Keys that wait for the backup, or do not fit it, are said here too: they may be only in this browser. */}
        {holds(gate) && gate.backupFull && <BackupFullBanner />}
        {retry.pending && <PendingBanner exhausted={retry.exhausted} />}
      </>
    );
  }
  if (putBack) return <PutBack refresh={refresh} />;
  if (ask && (none.quarantined || !failure)) return <NoIdentity {...props} known={none.quarantined} onNew={() => setIsNew(true)} />;
  if (failure) {
    return (
      <>
        <div className="chat-banner chat-banner-error" role="alert">
          <ShieldAlert size={16} aria-hidden="true" />
          <span>{failure}</span>
          <button type="button" className="btn-secondary" onClick={() => { setFailure(''); refresh(); setAttempt((n) => n + 1); }} disabled={busy}>Retry</button>
          {gate.state === 'unverified' && <button type="button" className="btn-secondary" onClick={() => setReset(true)}>Reset identity</button>}
        </div>
        {reset && <SetUpEncryption reset onClose={() => setReset(false)} onDone={() => { setReset(false); refresh(); }} />}
      </>
    );
  }
  if (needs && busy) return <div className="chat-banner chat-banner-info" role="status"><ShieldAlert size={16} aria-hidden="true" /><span>Unlocking encryption…</span></div>;
  // Nothing to unlock: the usual notices, also of a check that failed or has not started yet.
  return keyring.kind === 'ready' && gate.state !== 'none' && gate.state !== 'unverified' ? <RecoveryKeyGate {...props} /> : null;
}

export function useKeyringStatus(): KeyringStatus {
  const [s, setS] = useState(keyringStatus);
  useEffect(() => {
    setS(keyringStatus());
    return onKeyringStatus(() => setS(keyringStatus()));
  }, []);
  return s;
}

function RecoveryKeyGate(props: IdentityGate) {
  const { gate, refresh } = props;
  const [open, setOpen] = useState(false);
  const [reset, setReset] = useState(false);
  const retry = useEncryptionRetry();
  // Encryption could not start yet (the module or the server unavailable): say so, with a retry.
  if (gate.state === 'loading') return retry.pending ? <PendingBanner exhausted={retry.exhausted} /> : null;
  if (holds(gate)) {
    const done = () => { setOpen(false); refresh(); };
    return (
      <>
        {gate.state === 'unchecked' && (
          <div className="chat-banner chat-banner-info" role="status">
            <ShieldAlert size={16} aria-hidden="true" />
            <span>Whether this device is still verified could not be checked just now. Nothing was changed.</span>
            <button type="button" className="btn-secondary" onClick={refresh}>Check again</button>
          </div>
        )}
        {gate.state === 'unlisted' && (
          <div className="chat-banner chat-banner-error" role="alert">
            <ShieldAlert size={16} aria-hidden="true" />
            <span>The server does not show this device as verified, so nothing can be sent from here. Try again later, or ask your administrator.</span>
            <button type="button" className="btn-secondary" onClick={refresh}>Check again</button>
          </div>
        )}
        {(gate.state === 'rollback' || gate.state === 'fork') && (
          <div className="chat-banner chat-banner-error" role="alert">
            <ShieldAlert size={16} aria-hidden="true" />
            <span>
              {gate.state === 'fork'
                ? 'The server showed two different lists of your devices. '
                : 'The server showed an older list of your devices, or older pinned identities, than this device has seen. '}
              Nothing is shared or signed over it. Resetting your identity starts a new one: messages on this device stay readable, and everyone you share rooms with will see that your identity changed.
            </span>
            <button type="button" className="btn-secondary" onClick={() => setOpen(true)}>Reset identity</button>
          </div>
        )}
        {gate.backupFull && <BackupFullBanner />}
        {retry.pending && gate.state !== 'unchecked' && <PendingBanner exhausted={retry.exhausted} />}
        {open && <SetUpEncryption reset onClose={() => setOpen(false)} onDone={done} />}
      </>
    );
  }
  if (gate.state === 'error') {
    return (
      <div className="chat-banner chat-banner-error" role="alert">
        <ShieldAlert size={16} aria-hidden="true" />
        <span>{gate.message}</span>
        <button type="button" className="btn-secondary" onClick={refresh}>Retry</button>
      </div>
    );
  }
  const close = () => { setOpen(false); setReset(false); };
  const done = () => { close(); refresh(); };
  if (gate.putBack) return <PutBack refresh={refresh} />;
  if (gate.state === 'none') {
    return (
      <>
        <NoIdentity {...props} known={gate.quarantined} onNew={() => setOpen(true)} />
        {open && <SetUpEncryption onClose={close} onDone={done} />}
      </>
    );
  }
  return (
    <>
      <div className="chat-banner chat-banner-info" role="status">
        <ShieldAlert size={16} aria-hidden="true" />
        <span>
          {gate.removed
            ? 'Another of your devices took this browser off your list of verified devices. Verify it again to read new messages and send. Messages already here stay readable.'
            : 'Verify this device to read messages sent to you. Until then nothing you send here can be read.'}
          {gate.quarantined && !gate.removed && ' This browser set aside the keys of an identity the server no longer lists; they are kept, not deleted.'}
        </span>
        <button type="button" className="btn-secondary" onClick={() => setOpen(true)}>Verify this device</button>
      </div>
      {open && (reset
        ? <SetUpEncryption reset onClose={close} onDone={done} />
        : <VerifyThisDevice fingerprint={gate.fingerprint} onClose={close} onReset={() => setReset(true)} onDone={done} />)}
    </>
  );
}

function useEncryptionRetry(): { pending: boolean; exhausted: boolean } {
  const [retry, setRetry] = useState(encryptionRetry);
  useEffect(() => {
    setRetry(encryptionRetry());
    return onEncryptionPending(() => setRetry(encryptionRetry()));
  }, []);
  return retry;
}

function BackupFullBanner() {
  return (
    <div className="chat-banner chat-banner-info" role="status">
      <ShieldAlert size={16} aria-hidden="true" />
      <span>Your key backup is full. Some messages can only be read where you already use {names.chat}, and may not be readable in a new browser or app. If you sign out here, this session ends or this browser’s data is cleared, you may not be able to read them again.</span>
    </div>
  );
}

/** Encryption work (reading keys, the key backup, a restore) waits for a retry, or was refused. */
function PendingBanner({ exhausted }: { exhausted: boolean }) {
  const [busy, setBusy] = useState(false);
  const retry = () => {
    setBusy(true);
    void retryEncryptionNow().finally(() => setBusy(false));
  };
  return (
    <div className={`chat-banner ${exhausted ? 'chat-banner-error' : 'chat-banner-info'}`} role="status" data-testid="encryption-pending">
      <ShieldAlert size={16} aria-hidden="true" />
      <span>
        {exhausted
          ? 'Some encryption work keeps failing: messages or the key backup are behind, and it is no longer retried by itself.'
          : 'Some encryption work is waiting: messages or the key backup may be behind. It is retried by itself.'}
      </span>
      <button type="button" className="btn-secondary" onClick={retry} disabled={busy}>{busy ? 'Retrying…' : 'Retry now'}</button>
    </div>
  );
}

/** The blocking warning for members of a room whose identity changed since this device pinned it. */
/** memberIds: the others in the room. Where some of them still get what is sent, it says who does not. */
export function IdentityChangedBanner({ memberIds, nameOf }: { memberIds: string[]; nameOf: (userId: string) => string }) {
  const [changes, setChanges] = useState<IdentityChange[]>([]);
  const [err, setErr] = useState('');
  useEffect(() => {
    let live = true;
    const load = () => void identityChanges().then((c) => live && setChanges(c), () => undefined);
    load();
    const off = onIdentityChanged(load);
    return () => { live = false; off(); };
  }, []);
  const here = changes.filter((c) => memberIds.includes(c.user_id));
  if (here.length === 0) return null;
  const someRead = here.length < memberIds.length;
  return (
    <>
      {here.map((c) => (
        <div key={c.user_id} className="chat-banner chat-banner-error" role="alert">
          <ShieldAlert size={16} aria-hidden="true" />
          <span>
            {nameOf(c.user_id)}’s identity changed. {someRead
              ? `${nameOf(c.user_id)} can’t read the messages you send here until you accept the new identity${here.length === 1 ? '; the others can' : ''}.`
              : 'Messages you send here are not shared with their devices until you accept the new identity.'}
            {' '}Check the whole fingerprint with them first: <code data-testid="new-fingerprint">{formatFingerprint(c.fingerprint)}</code>
          </span>
          <CopyButton text={formatFingerprint(c.fingerprint)} label="Copy fingerprint" />
          {/* Accepts exactly the fingerprint shown; if it changed meanwhile, nothing is accepted. */}
          <button type="button" className="btn-secondary" onClick={() => acceptIdentity(c.user_id, c.previous, c.fingerprint).catch((e: unknown) => setErr(errText(e, 'Could not accept the identity.')))}>
            Accept new identity
          </button>
        </div>
      ))}
      {err && <div className="chat-banner chat-banner-error" role="alert"><span>{err}</span></div>}
    </>
  );
}
