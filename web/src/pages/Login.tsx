import { LoginLoader } from '../LoginLoader';
import React, { useEffect, useRef, useState } from 'react';
import { Key, AlertCircle, LogIn } from 'lucide-react';
import { CaptchaWidget } from '../components/CaptchaWidget';
import { LegalFooter } from '../components/LegalFooter';
import { ThemeSwitcher } from '../components/ThemeSwitcher';
import { obj, parseSignIn, parseUser, str, type SessionUser } from '../dto';
import { dataMark, type SignedIn } from '../localData';
import { names, profile } from '../brand';
import { startKeyringSignIn, type KeyringSettings } from '../chat/keyring';
import { PQCUnavailable } from '../pqc/index';

const ssoStart = '/api/sso/kyidentity/login';

function returnPath() {
  const { pathname, search, hash } = window.location;
  if (pathname === '/login' || pathname === '/login/') {
    return new URLSearchParams(search).get('return_to') || '/';
  }
  return pathname + search + hash;
}

/** With `keyring` (hosted settings), sign-in starts by POST with a fresh keyring_pk; without, the plain GET start. */
export function HostedSignIn({ manual, keyring }: { manual: boolean; keyring?: KeyringSettings }) {
  const started = useRef(false);
  const [err, setErr] = useState('');
  const start = `${ssoStart}?${new URLSearchParams({ web: '1', return_to: returnPath() })}`;
  const begin = (retry: boolean) => {
    setErr('');
    if (!keyring) {
      location.replace(retry ? `${start}&retry=1&fresh=1` : start);
      return;
    }
    startKeyringSignIn(returnPath(), keyring, retry).catch((e: unknown) => {
      // A local module failure is not a network error: say so, and log only its message.
      if (e instanceof PQCUnavailable) {
        console.error('sign-in module failed:', e.message);
        setErr('The sign-in code could not start in this browser. Reload the page and try again.');
      } else setErr(`${names.account} could not be reached. Try again in a moment.`);
    });
  };
  useEffect(() => {
    if (!manual && !started.current) {
      started.current = true;
      begin(false);
    }
    // eslint-disable-next-line react-hooks/exhaustive-deps
  }, [manual, start]);

  if (profile !== 'ky' && !manual && !err) return <LoginLoader />;
  return (
    <main className="panel" style={{ margin: '2rem auto', maxWidth: 420 }}>
      {err && <p role="alert">{err}</p>}
      {manual && !keyring ? (
        <a className="btn" href={`${start}&retry=1&fresh=1`}>Sign in again</a>
      ) : manual || err ? (
        <button type="button" className="btn" onClick={() => begin(true)}>{manual ? 'Sign in again' : 'Try again'}</button>
      ) : <p role="status">Opening {names.account}…</p>}
    </main>
  );
}

interface LoginProps {
  onSuccess: (user: SessionUser, signedIn: SignedIn) => void;
  appName: string;
  emailFirst?: boolean;
}

interface MFAChallenge {
  mfa_token: string;
}

export const Login: React.FC<LoginProps> = ({ onSuccess, appName, emailFirst }) => {
  const [step, setStep] = useState<'email' | 'sso' | 'password'>(emailFirst ? 'email' : 'password');
  const [email, setEmail] = useState('');
  const [username, setUsername] = useState<string>('');
  const [password, setPassword] = useState<string>('');
  const [captchaToken, setCaptchaToken] = useState<string>('');
  const [captchaRound, setCaptchaRound] = useState<number>(0);
  const [mfaChallenge, setMfaChallenge] = useState<MFAChallenge | null>(null);
  const [mfaCode, setMfaCode] = useState<string>('');
  const [isRecoveryCode, setIsRecoveryCode] = useState<boolean>(false);
  const [loading, setLoading] = useState<boolean>(false);
  const [error, setError] = useState<string>('');

  const routeEmail = async (e: React.FormEvent) => {
    e.preventDefault();
    setError('');
    setLoading(true);
    try {
      const response = await fetch('/api/auth/sign-in-route', {
        method: 'POST',
        headers: { 'Content-Type': 'application/json' },
        body: JSON.stringify({ email: email.trim() }),
      });
      if (response.status === 429) {
        setError('Too many sign-in attempts. Wait a minute and try again.');
        return;
      }
      if (response.status === 400) {
        setError('Enter a valid email address.');
        return;
      }
      if (!response.ok) throw new Error();
      const { method } = obj(await response.json());
      if (method !== 'sso' && method !== 'password') throw new Error();
      setStep(method);
    } catch {
      setStep('password');
      setError(`Could not check how to sign in. Use ${names.account} or a local password.`);
    } finally {
      setLoading(false);
    }
  };

  const startSSO = async (e: React.FormEvent) => {
    e.preventDefault();
    setError('');
    setLoading(true);
    try {
      const response = await fetch(ssoStart, {
        method: 'POST',
        headers: { 'Content-Type': 'application/json' },
        body: JSON.stringify({ login_hint: email.trim(), return_to: returnPath() }),
      });
      if (!response.ok) throw new Error();
      const target = new URL(str(obj(await response.json()).authorization_url, 8192));
      if ((target.protocol !== 'https:' && target.protocol !== 'http:') || target.username || target.password) throw new Error();
      location.assign(target.href);
    } catch {
      setError(`${names.account} sign-in could not start. Try again or use a local password.`);
      setLoading(false);
    }
  };

  const usePassword = () => {
    setError('');
    setStep('password');
  };

  const handleLogin = async (e: React.FormEvent) => {
    e.preventDefault();
    setError('');
    setLoading(true);

    const seen = dataMark();
    try {
      const resp = await fetch('/api/auth/login', {
        method: 'POST',
        headers: { 'Content-Type': 'application/json' },
        body: JSON.stringify({
          username,
          password,
          captcha_token: captchaToken || undefined,
        }),
      });

      const data = await resp.json();
      if (!resp.ok) {
        throw new Error(data.error || 'Login failed');
      }

      if (data.mfa_required) {
        setMfaChallenge(data);
        return;
      }

      if (data.authenticated) {
        onSuccess(parseUser(data.user), { ...parseSignIn(data), res: resp, seen });
      }
    } catch (err) {
      setError(err instanceof Error ? err.message : 'Login failed');
    } finally {
      setLoading(false);
      // The attempt spent the token, whatever the answer: solve a fresh challenge.
      setCaptchaToken('');
      setCaptchaRound((r) => r + 1);
    }
  };

  const handleMFASubmit = async (e: React.FormEvent) => {
    e.preventDefault();
    if (!mfaChallenge) return;
    setError('');
    setLoading(true);

    const seen = dataMark();
    try {
      const endpoint = isRecoveryCode ? '/api/auth/mfa/recovery-code' : '/api/auth/mfa/totp';
      const resp = await fetch(endpoint, {
        method: 'POST',
        headers: { 'Content-Type': 'application/json' },
        body: JSON.stringify({
          mfa_token: mfaChallenge.mfa_token,
          code: mfaCode.trim(),
        }),
      });

      const data = await resp.json();
      if (!resp.ok) {
        throw new Error(data.error || 'MFA verification failed');
      }

      if (data.authenticated) {
        onSuccess(parseUser(data.user), { ...parseSignIn(data), res: resp, seen });
      }
    } catch (err) {
      setError(err instanceof Error ? err.message : 'Invalid verification code');
    } finally {
      setLoading(false);
    }
  };

  return (
    <div
      style={{
        minHeight: '100vh',
        display: 'flex',
        flexDirection: 'column',
        alignItems: 'center',
        justifyContent: 'center',
        padding: '20px',
        background: 'var(--bg)',
      }}
    >
      <div style={{ position: 'absolute', top: 20, right: 20 }}>
        <ThemeSwitcher />
      </div>

      {/* Auto margins centre the form in the space the footer leaves, which sits at the bottom. */}
      <div style={{ width: '100%', maxWidth: '420px', margin: 'auto 0' }}>
        <div style={{ textAlign: 'center', marginBottom: '24px' }}>
          <div
            style={{
              display: 'inline-flex',
              padding: '12px',
              background: 'var(--accent-soft)',
              borderRadius: '12px',
              color: 'var(--accent)',
              marginBottom: '12px',
            }}
          >
            <img src="/app-icon.png" width={56} height={56} alt="" />
          </div>
          <h1 style={{ fontSize: '24px', fontWeight: 'bold', overflowWrap: 'anywhere' }}>{appName || names.chat}</h1>
        </div>

        <div className="panel">
          {error && (
            <div
              role="alert"
              style={{
                display: 'flex',
                alignItems: 'center',
                gap: '8px',
                background: 'rgba(239, 68, 68, 0.1)',
                border: '1px solid var(--danger)',
                borderRadius: '6px',
                padding: '10px',
                color: 'var(--danger)',
                fontSize: '13px',
                marginBottom: '16px',
              }}
            >
              <AlertCircle size={16} />
              <span>{error}</span>
            </div>
          )}

          {step === 'email' ? (
            <form onSubmit={routeEmail} style={{ display: 'grid', gap: 12 }}>
              <h2 style={{ fontSize: 18 }}>Sign in</h2>
              <label htmlFor="login-email">Email address</label>
              <input id="login-email" type="email" autoComplete="email" autoFocus required maxLength={254}
                value={email} onChange={(e) => setEmail(e.target.value)} disabled={loading} />
              <button type="submit" disabled={loading}>{loading ? 'Checking…' : 'Continue'}</button>
            </form>
          ) : step === 'sso' ? (
            <form onSubmit={startSSO} style={{ display: 'grid', gap: 12 }}>
              <h2 style={{ fontSize: 18 }}>Continue with {names.account}</h2>
              <p>{names.account} will ask you to sign in.</p>
              <button type="submit" autoFocus disabled={loading}>{loading ? `Opening ${names.account}…` : `Continue to ${names.account}`}</button>
              <PasswordInstead onClick={usePassword} disabled={loading} />
            </form>
          ) : mfaChallenge ? (
            <form onSubmit={handleMFASubmit}>
              <h2 style={{ fontSize: '18px', marginBottom: '8px' }}>Two-Factor Verification</h2>
              <p style={{ color: 'var(--ink)', fontSize: '13px', marginBottom: '16px' }}>
                {isRecoveryCode ? 'Enter one of your single-use recovery codes.' : 'Enter the 6-digit code from your authenticator app.'}
              </p>

              <div style={{ marginBottom: '16px' }}>
                <label htmlFor="login-mfa-code" style={{ display: 'block', fontSize: '13px', color: 'var(--ink)', marginBottom: '6px' }}>
                  {isRecoveryCode ? 'Recovery Code' : 'Authenticator Code'}
                </label>
                <input
                  id="login-mfa-code"
                  type="text"
                  autoComplete="one-time-code"
                  autoFocus
                  value={mfaCode}
                  onChange={(e) => setMfaCode(e.target.value)}
                  placeholder={isRecoveryCode ? 'XXXX-XXXX' : '123456'}
                  style={{ fontFamily: 'var(--font-mono)', fontSize: '18px', letterSpacing: '2px', textAlign: 'center' }}
                  required
                />
              </div>

              <button type="submit" style={{ width: '100%', justifyContent: 'center' }} disabled={loading}>
                {loading ? 'Verifying...' : 'Verify & Sign In'}
              </button>

              <div style={{ textAlign: 'center', marginTop: '16px' }}>
                <button
                  type="button"
                  className="btn-secondary"
                  style={{ background: 'transparent', border: 'none', color: 'var(--accent)', fontSize: '12px' }}
                  onClick={() => setIsRecoveryCode(!isRecoveryCode)}
                >
                  {isRecoveryCode ? 'Use Authenticator App' : 'Use a Recovery Code'}
                </button>
              </div>
            </form>
          ) : (
            <form onSubmit={handleLogin}>
              <div style={{ marginBottom: '16px' }}>
                <label htmlFor="login-username" style={{ display: 'block', fontSize: '13px', color: 'var(--ink)', marginBottom: '6px' }}>Username</label>
                <input
                  id="login-username"
                  type="text"
                  autoComplete="username"
                  autoFocus
                  value={username}
                  onChange={(e) => setUsername(e.target.value)}
                  placeholder="admin"
                  required
                />
              </div>

              <div style={{ marginBottom: '16px' }}>
                <label htmlFor="login-password" style={{ display: 'block', fontSize: '13px', color: 'var(--ink)', marginBottom: '6px' }}>Password</label>
                <input
                  id="login-password"
                  type="password"
                  autoComplete="current-password"
                  value={password}
                  onChange={(e) => setPassword(e.target.value)}
                  placeholder="••••••••••••"
                  required
                />
              </div>

              <CaptchaWidget onToken={setCaptchaToken} round={captchaRound} />

              <button type="submit" style={{ width: '100%', justifyContent: 'center', marginTop: '8px' }} disabled={loading}>
                <LogIn size={16} />
                <span>{loading ? 'Signing in...' : 'Sign In'}</span>
              </button>

              <div style={{ marginTop: '20px', borderTop: '1px solid var(--line)', paddingTop: '16px' }}>
                <div style={{ fontSize: '12px', color: 'var(--ink)', textAlign: 'center', marginBottom: '12px' }}>
                  Or continue with Single Sign-On
                </div>
                <a
                  href={ssoStart}
                  className="btn btn-secondary"
                  style={{ width: '100%', justifyContent: 'center', textDecoration: 'none' }}
                >
                  <Key size={16} style={{ color: 'var(--accent)' }} />
                  <span>Sign in with {names.account}</span>
                </a>
              </div>
            </form>
          )}
        </div>
      </div>
      <LegalFooter />
    </div>
  );
};

function PasswordInstead({ onClick, disabled }: { onClick: () => void; disabled?: boolean }) {
  return (
    <button type="button" className="btn-secondary" onClick={onClick} disabled={disabled}
      style={{ background: 'transparent', border: 0, color: 'var(--ink)', textDecoration: 'underline', fontSize: 13 }}>
      Use a password instead
    </button>
  );
}
