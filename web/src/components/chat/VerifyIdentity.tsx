import React, { useEffect, useState } from 'react';
import { colleagueIdentity, markColleagueVerified, onIdentityChanged } from '../../chat/e2ee';
import { formatFingerprint } from '../../crypto/identity';
import { safetyNumber } from '../../crypto/safetyNumber';

interface Props {
  userId: string;
  label: string;
}

type View = { kind: 'loading' } | { kind: 'none' } | { kind: 'failed' } | { kind: 'ready'; theirs: string; own: string; number: string; verified: boolean };

/**
 * KM-2 H3: compares a colleague's master key out of band, by safety number or fingerprint, and
 * records the answer on this device. A key that changes later reads as not verified again.
 */
export const VerifyIdentity: React.FC<Props> = ({ userId, label }) => {
  const [checked, setChecked] = useState<{ check: string; view: View }>();
  // failed: why the last mark was refused. It belongs to the check that follows it, and goes with
  // the next one: every other new check, and every other person, starts without it.
  const [{ tick, failed }, setRun] = useState<{ tick: number; failed?: { userId: string; text: string } }>({ tick: 0 });
  const recheck = (why?: { userId: string; text: string }) => setRun((r) => ({ tick: r.tick + 1, failed: why }));
  // An answer counts only for the person and the check it was asked for: nothing of an earlier one
  // stays on screen while the next runs.
  const check = `${tick}:${userId}`;
  const view: View = checked?.check === check ? checked.view : { kind: 'loading' };

  useEffect(() => onIdentityChanged(() => recheck()), []);
  useEffect(() => () => setRun((r) => ({ tick: r.tick })), [userId]);
  useEffect(() => {
    let live = true;
    const setView = (v: View) => setChecked({ check, view: v });
    void (async () => {
      try {
        const c = await colleagueIdentity(userId);
        if (!c) return live && setView({ kind: 'none' });
        const number = await safetyNumber(c.own, c.theirs);
        if (live) setView({ kind: 'ready', theirs: c.theirs, own: c.own, number, verified: c.verified });
      } catch {
        if (live) setView({ kind: 'failed' });
      }
    })();
    return () => {
      live = false;
    };
  }, [userId, check]);

  if (view.kind === 'loading') return <p className="chat-drawer-muted">Checking keys…</p>;
  if (view.kind === 'none') {
    return <p className="chat-drawer-muted">No key to compare yet. {label} needs encryption set up, and this device must be verified.</p>;
  }
  if (view.kind === 'failed') {
    return (
      <p className="chat-drawer-muted" role="alert">
        {label}'s key could not be checked, so nothing is shown as verified. <button type="button" className="btn-link" onClick={() => recheck()}>Try again</button>
      </p>
    );
  }
  const mark = async (verified: boolean) => {
    try {
      await markColleagueVerified(userId, view.theirs, verified);
      recheck();
    } catch (e) {
      recheck({ userId, text: e instanceof Error ? e.message : 'Could not save' });
    }
  };
  return (
    <div className="chat-verify" aria-label={`Verify ${label}`}>
      <p>{view.verified ? `You verified ${label}'s key.` : `Not verified. Compare this number with ${label} in person or on a call you trust.`}</p>
      <p>
        Safety number: <code data-testid="safety-number">{view.number}</code>
      </p>
      <details>
        <summary>Fingerprints</summary>
        <p>
          {label}: <code>{formatFingerprint(view.theirs)}</code>
        </p>
        <p>
          You: <code>{formatFingerprint(view.own)}</code>
        </p>
      </details>
      <button type="button" className="btn-secondary" onClick={() => void mark(!view.verified)}>
        {view.verified ? 'Mark as not verified' : 'Mark as verified'}
      </button>
      {failed?.userId === userId && <p role="alert">{failed.text}</p>}
    </div>
  );
};
