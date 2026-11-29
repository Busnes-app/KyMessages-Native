import React, { useEffect, useState } from 'react';
import { colleagueIdentity, markColleagueVerified, onIdentityChanged } from '../../chat/e2ee';
import { formatFingerprint } from '../../crypto/identity';
import { safetyNumber } from '../../crypto/safetyNumber';

interface Props {
  currentUserId: string;
  userId: string;
  label: string;
}

type View = { kind: 'loading' } | { kind: 'none' } | { kind: 'ready'; theirs: string; own: string; number: string; verified: boolean };

/**
 * KM-2 H3: compares a colleague's master key out of band, by safety number or fingerprint, and
 * records the answer on this device. A key that changes later reads as not verified again.
 */
export const VerifyIdentity: React.FC<Props> = ({ currentUserId, userId, label }) => {
  const [view, setView] = useState<View>({ kind: 'loading' });
  const [err, setErr] = useState('');
  const [tick, setTick] = useState(0);

  useEffect(() => onIdentityChanged(() => setTick((t) => t + 1)), []);
  useEffect(() => {
    let live = true;
    void (async () => {
      try {
        const c = await colleagueIdentity(userId);
        if (!c) return live && setView({ kind: 'none' });
        const number = await safetyNumber({ userId: currentUserId, fingerprint: c.own }, { userId, fingerprint: c.theirs });
        if (live) setView({ kind: 'ready', theirs: c.theirs, own: c.own, number, verified: c.verified });
      } catch {
        if (live) setView({ kind: 'none' });
      }
    })();
    return () => {
      live = false;
    };
  }, [currentUserId, userId, tick]);

  if (view.kind === 'loading') return <p className="chat-drawer-muted">Checking keys…</p>;
  if (view.kind === 'none') {
    return <p className="chat-drawer-muted">No key to compare yet. {label} needs encryption set up, and this device must be verified.</p>;
  }
  const mark = async (verified: boolean) => {
    setErr('');
    try {
      await markColleagueVerified(userId, view.theirs, verified);
      setTick((t) => t + 1);
    } catch (e) {
      setErr(e instanceof Error ? e.message : 'Could not save');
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
      {err && <p role="alert">{err}</p>}
    </div>
  );
};
