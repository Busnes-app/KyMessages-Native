import { LoginLoader } from './LoginLoader';
import React, { useCallback, useEffect, useMemo, useRef, useState } from 'react';
import { flushSync } from 'react-dom';
import { Loader2, Mic, MicOff } from 'lucide-react';
import { AppHeader } from './components/AppHeader';
import { Dashboard } from './pages/Dashboard';
import { HostedSignIn, Login } from './pages/Login';
import { ChangePassword } from './pages/ChangePassword';
import { Backup } from './pages/Backup';
import { SCIMAdmin } from './pages/SCIMAdmin';
import { Agents } from './pages/Agents';
import { Settings } from './pages/Settings';
import { Health } from './pages/Health';
import { Audit } from './pages/Audit';
import { ExportOnly, ExportPanel } from './pages/Export';
import { ConfirmItsYou } from './components/ConfirmItsYou';
import { TwoFactorSetup } from './components/TwoFactorSetup';
import { ThemeSwitcher } from './components/ThemeSwitcher';
import { Chat, type ActiveCallSummary } from './pages/Chat';
import { GuestMeeting } from './pages/GuestMeeting';
import './styles/theme.css';
import './ky-ui/tokens.css';
import './ky-ui/navigation.css';
import './ky-ui/shell.css';
import { errorMessage, secureFetch } from './api';
import { browserPushEndpoint, closeShownNotifications, forgetNotifications } from './chat/push';
import { announceSignOut, closeSearchIndex, forgetOtherSearchIndexes, forgetSearchIndex, onSignOutElsewhere, type SessionOver } from './chat/searchIndex';
import { abandonDevice, closeDevice, forgetCryptoStore, finishKeyBackup, forgetOtherCryptoStores, lostAtSignOut, retireDevice, type LostAtSignOut } from './chat/e2ee';
import { holdSends, letHoldRunOut, releaseSends } from './chat/leaveGuard';
import { allDone, dataMark, endData, mustDelete, ownMark, setTimeLimit, signInOf, someoneElse, startData, type Mark, type SignedIn } from './localData';
import { parseSessionKeyring, parseSettings, parseSignIn, parseUser, type SessionUser, type SiteSettings } from './dto';
import { closeKeyring, forgetKey, initKeyring } from './chat/keyring';
import { ErrorBoundary } from './components/ErrorBoundary';
import { DialogLayer } from './components/chat/dialogLayer';
import { SignOutAnyway } from './components/SignOutAnyway';
import { AppRail, loadSuiteApps, type SuiteApp } from './components/AppRail';
import { LegalFooter } from './components/LegalFooter';
import { LicenseFooter } from './components/LicenseFooter';
import { names, profile, TRUST_TEXT } from './brand';
import { isOrgNotActive, orgRetryMs, type Unavailable } from './orgActive';

/** While the server cannot check the session: not signed out, so nothing is cleared. */
const UNAVAILABLE = `${names.chat} is temporarily unavailable. Trying again…`;

const ENDED = 'Your session ended. Sign in again to continue.';
const NOT_DELETED = `This browser could not delete all of its local message data. Close all ${names.chat} tabs and open ${names.chat} again.`;

/** The one clean-up behind every way out: the search index (readable history), the device's keys
 * (`device`), the cached keyring key and what belongs to notifications. `say` is what the other tabs
 * are told about the sign-in of `seen`; nothing when one of them told this one. */
const cleanUp = (device: () => Promise<void>, say?: SessionOver, seen?: Mark) => {
  if (say) announceSignOut(say, signInOf(seen ?? null) ?? signInOf(ownMark()));
  return allDone([forgetKey(), forgetSearchIndex(), device(), forgetNotifications()]);
};

/** Before anything of the person who signed in opens: nothing that others left here stays. 'blocked'
 * when that failed: then nothing may open. 'stale' when somebody has signed in here since. */
async function enter({ id }: SessionUser, signedIn: SignedIn): Promise<'open' | 'blocked' | 'stale'> {
  if (id === undefined) return 'open';
  try {
    const current = await startData(id, signedIn, () => cleanUp(forgetCryptoStore), async (another) => {
      const left = await Promise.allSettled([forgetOtherSearchIndexes(id), forgetOtherCryptoStores(id)]);
      if (another || left.some((l) => l.status === 'rejected' || l.value)) await forgetNotifications();
      await allDone(left.map((l) => (l.status === 'rejected' ? Promise.reject(l.reason as Error) : undefined)));
    });
    return current ? 'open' : 'stale';
  } catch {
    return 'blocked';
  }
}

interface Leaving {
  /** Cleans up this browser's encryption device: deleted on sign-out, abandoned (retired after the next
   * sign-in) when the session can no longer delete it. Without it the session only ran out: the device
   * and the search index stay for the next sign-in, closed. */
  device?: () => Promise<void>;
  /** The sign-in that is over; this tab's by default. */
  seen?: Mark;
  say?: SessionOver;
}

/** Instead of the app, while the organization is not active: the session and everything kept in
 * this browser stay, and the page goes on by itself once it is active again. */
const OrgNotActive: React.FC<{ appName: string }> = ({ appName }) => (
  <main className="chat-empty-stage" style={{ height: '100dvh' }} role="status">
    <img src="/app-icon.png" width={36} height={36} alt="" />
    <h2>Your organization isn’t active in {appName}</h2>
    <p>Ask your organization’s administrator. You stay signed in, and this page continues by itself once the organization is active again.</p>
  </main>
);

function extractMeetToken(): string | null {
  if (typeof window === 'undefined') return null;
  const match = /^\/meet\/([A-Za-z0-9_-]{8,128})\/?$/.exec(window.location.pathname);
  return match ? match[1] : null;
}

export const App: React.FC = () => {
  const meetToken = extractMeetToken();
  const [user, setUser] = useState<SessionUser | null>(null);
  const [notice, setNotice] = useState('');
  const [manualHostedSignIn, setManualHostedSignIn] = useState(false);
  const [blocked, setBlocked] = useState(false); // signed in, but a deletion that was due failed
  // This sign-in may only export the user's own data: the app is the export page, and no device starts.
  const [exportOnly, setExportOnly] = useState(false);
  const signedInRef = useRef(false);
  signedInRef.current = user !== null;
  // A sign-out under way: one at a time, and over once this tab leaves for another reason.
  const signingOut = useRef<symbol | undefined>(undefined);
  const [leaving, setLeaving] = useState(false);
  const [askSignOut, setAskSignOut] = useState<{ lost: LostAtSignOut; answer: (anyway: boolean) => void } | null>(null);
  // This tab leaves without an answer: the sign-out that asked ends too.
  const dropQuestion = () => setAskSignOut((q) => {
    q?.answer(false);
    return null;
  });

  // Leaving the signed-in app: unmount it (so nothing reopens the search index), then clean up and say
  // if that failed, so a shared browser is not left holding readable history. Nothing is touched once
  // somebody has signed in here again, in another tab.
  const leave = useCallback(async (message: string, { device, seen = ownMark(), say }: Leaving) => {
    signedInRef.current = false;
    signingOut.current = undefined;
    setLeaving(false);
    dropQuestion();
    setActiveCallSummary(null);
    setSuiteApps([]);
    setManualHostedSignIn(true);
    setUser(null);
    setExportOnly(false);
    closeKeyring();
    void closeShownNotifications();
    const close = () => { closeDevice(); return closeSearchIndex(); };
    if (!device) await close();
    try {
      const same = await endData(seen, device !== undefined, () => (device ? cleanUp(device, say, seen) : forgetKey()));
      if (!same) await close();
      setNotice(message);
    } catch {
      await close();
      setNotice(`${message} ${NOT_DELETED}`.trim());
    }
  }, []);

  // What ends the session in another tab ends it here too, even if this WebSocket missed it.
  useEffect(() => onSignOutElsewhere((how) => {
    if (signedInRef.current) void leave(how === 'ended' ? ENDED : 'You signed out in another tab.', { device: how === 'ended' ? abandonDevice : forgetCryptoStore });
  }), [leave]);
  const [error, setError] = useState('');
  const [loading, setLoading] = useState<boolean>(!meetToken);

  // Another person has signed in here, in another tab: this one lets go of everything it holds and
  // starts again as theirs. It deletes nothing, because what is stored is theirs by now.
  const startOver = useCallback(() => {
    if (!signedInRef.current) return;
    signedInRef.current = false;
    signingOut.current = undefined;
    // At once: a mounted page would still go on, and ask before it is left.
    flushSync(() => {
      setLoading(true);
      setUser(null);
      setLeaving(false);
      dropQuestion();
    });
    closeKeyring();
    closeDevice();
    void closeSearchIndex();
    window.location.reload();
  }, []);
  useEffect(() => {
    const check = () => { if (someoneElse()) startOver(); };
    window.addEventListener('storage', check);
    window.addEventListener('pageshow', check); // a page from the back/forward cache heard nothing meanwhile
    return () => {
      window.removeEventListener('storage', check);
      window.removeEventListener('pageshow', check);
    };
  }, [startOver]);
  const [activeTab, setActiveTab] = useState<string>('chat');
  const [settings, setSettings] = useState<SiteSettings | null>(null);
  const [suiteApps, setSuiteApps] = useState<SuiteApp[]>([]);
  const [activeCallSummary, setActiveCallSummary] = useState<ActiveCallSummary | null>(null);
  // The chat socket was closed as unavailable (the server cannot serve this session for now):
  // every signed-in view is hidden, but stays mounted, so drafts and keys stay in memory.
  const [unavailable, setUnavailable] = useState<Unavailable>(false);
  const [orgInactive, setOrgInactive] = useState(false); // found while loading
  const [dialogContainer, setDialogContainer] = useState<HTMLDivElement | null>(null);
  const dialogLayer = useMemo(() => ({ container: dialogContainer, hidden: unavailable !== false }), [dialogContainer, unavailable]);
  useEffect(() => {
    if (unavailable) void closeShownNotifications();
  }, [unavailable]);

  // A notification click names a room: show Chat on it from any page. A mounted Chat also
  // switches rooms itself; one still loading picks the room up from the hash.
  useEffect(() => {
    if (typeof navigator === 'undefined' || !('serviceWorker' in navigator)) return;
    const onSwMessage = (ev: MessageEvent) => {
      const data: unknown = ev.data;
      if (!data || typeof data !== 'object' || !('type' in data) || data.type !== 'kymessages.navigate') return;
      if (!('roomId' in data) || typeof data.roomId !== 'string' || !data.roomId) return;
      window.location.hash = `#room=${encodeURIComponent(data.roomId)}`;
      setActiveTab('chat');
    };
    navigator.serviceWorker.addEventListener('message', onSwMessage);
    return () => navigator.serviceWorker.removeEventListener('message', onSwMessage);
  }, []);

  useEffect(() => {
    if (meetToken) {
      void fetch('/api/settings')
        .then((r) => (r.ok ? r.json() : null))
        .then((data) => {
          if (data) setSettings(parseSettings(data));
        })
        .catch(() => undefined);
      return;
    }
    let stopped = false;
    let retry: ReturnType<typeof setTimeout> | undefined;
    let attempt = 0;
    // Asks again: after the server's Retry-After or a doubling delay, at most 30 s, with jitter.
    const askAgain = (retryAfter: number) => {
      const seconds = Math.min(30, Math.max(retryAfter, 2 ** Math.min(attempt, 5)));
      attempt++;
      retry = setTimeout(() => { if (!stopped) void checkAuth(); }, seconds * (0.5 + Math.random() / 2) * 1000);
    };
    const checkAuth = async () => {
      let again = false;
      try {
        // What /api/auth/me said, read only from an answer of the expected shape. Anything else
        // (a 503 while the server cannot reach its database, another body, no answer at all)
        // says nothing about the session: no sign-out, the keyring key stays, and we ask again.
        type Me = { user?: unknown; keyring?: unknown; export_only?: unknown; reason?: unknown };
        let me: { authenticated: boolean; body: Me } | null = null;
        let loaded: ReturnType<typeof parseSettings> | null = null;
        let retryAfter = 0;
        let inactive = false;
        let meResp: Response | undefined;
        const mark = dataMark();
        try {
          const [authResp, setResp] = useResponses(
            await fetch('/api/auth/me'),
            await fetch('/api/settings')
          );
          meResp = authResp;
          loaded = setResp.ok ? parseSettings(await setResp.json()) : null;
          retryAfter = Math.max(Number(authResp.headers.get('Retry-After')) || 0, Number(setResp.headers.get('Retry-After')) || 0);
          inactive = await isOrgNotActive(authResp);
          if (authResp.ok) {
            const a: unknown = await authResp.json();
            if (typeof a === 'object' && a !== null && 'authenticated' in a && typeof a.authenticated === 'boolean') {
              me = { authenticated: a.authenticated, body: a as Me };
            }
          }
        } catch {
          me = null;
        }
        if (loaded) {
          setSettings(loaded);
          setTimeLimit(loaded.sign_in_mode === 'hosted');
        }
        setOrgInactive(inactive);
        if (inactive) {
          again = true;
          retry = setTimeout(() => { if (!stopped) void checkAuth(); }, orgRetryMs());
          return;
        }
        if (!me) {
          setError(UNAVAILABLE);
          again = true;
          askAgain(retryAfter);
          return;
        }
        if (!me.authenticated && meResp) {
          if (me.body.reason === 'renewed') {
            again = true; // this browser's new cookie is on its way
            askAgain(0);
            return;
          }
          // An explicit authenticated:false from a server that answered (signed out elsewhere,
          // back-channel logout): the cached key goes too, whatever /api/settings answered.
          const keyring = !loaded || loaded.keyring !== undefined;
          const deletes = await mustDelete(me.body.reason, meResp);
          try {
            const same = await endData(mark, deletes, async () => {
              if (deletes) await cleanUp(abandonDevice, 'ended', mark);
              else if (keyring) await forgetKey();
            });
            if (!same) {
              again = true; // somebody signed in in another tab meanwhile
              askAgain(0);
              return;
            }
            setNotice((n) => (n === NOT_DELETED ? '' : n));
          } catch {
            // Said here, so a hosted sign-in waits for the person instead of going on by itself.
            setNotice(NOT_DELETED);
            setManualHostedSignIn(true);
          }
          if (keyring) closeKeyring();
        }
        if (!loaded) {
          // Without the settings neither the sign-in nor the keyring can start: ask again.
          setError(UNAVAILABLE);
          again = true;
          askAgain(retryAfter);
          return;
        }
        attempt = 0;
        setError((e) => (e === UNAVAILABLE ? '' : e));
        if (me.authenticated) {
          const u = parseUser(me.body.user);
          // First, so what another tab still hears about an earlier sign-in never takes this one's key.
          const entered = await enter(u, { ...parseSignIn(me.body), res: meResp, seen: mark });
          if (entered === 'stale') {
            again = true;
            askAgain(0);
            return;
          }
          if (entered === 'blocked') {
            setBlocked(true);
            return;
          }
          // Hosted: open or fetch the keyring key before Chat mounts, so no screen starts without it.
          if (loaded.keyring && u.org_id && u.sso_subject) {
            await initKeyring(loaded.keyring, { orgId: u.org_id, userId: u.sso_subject }, parseSessionKeyring(me.body.keyring));
          }
          setExportOnly(me.body.export_only === true);
          setUser(u);
        }
      } catch (err) {
        setError(`Could not load the console: ${err instanceof Error ? err.message : 'unknown error'}`);
      } finally {
        if (!again) setLoading(false);
      }
    };

    void checkAuth();
    return () => {
      stopped = true;
      clearTimeout(retry);
    };
  }, []);

  useEffect(() => {
    if (!user || user.must_change_password || exportOnly) {
      setSuiteApps([]);
      return;
    }
    let live = true;
    void loadSuiteApps().then((apps) => {
      if (live) setSuiteApps(apps);
    });
    return () => { live = false; };
  }, [user, exportOnly]);

  // /api/settings returns more fields once authenticated, so re-read it after login.
  const loadSettings = async () => {
    try {
      const resp = await fetch('/api/settings');
      if (resp.ok) setSettings(parseSettings(await resp.json()));
    } catch (err) {
      setError(`Could not load settings: ${err instanceof Error ? err.message : 'unknown error'}`);
    }
  };

  // The person decides about what a sign-out would delete for good: keys that are not in the key
  // backup or never go there, messages that were not sent. False: stay, or this tab has left meanwhile.
  const mayLose = async (run: symbol, lost: LostAtSignOut): Promise<boolean> => {
    const go = await new Promise<boolean>((answer) => setAskSignOut({ lost, answer }));
    if (signingOut.current !== run) return false;
    setAskSignOut(null);
    if (!go) endSignOut(run);
    return go;
  };
  const endSignOut = (run: symbol) => {
    if (signingOut.current !== run) return;
    signingOut.current = undefined;
    setLeaving(false);
  };

  // Only a confirmed sign-out leaves the console; otherwise the session may still be live.
  const handleLogout = async () => {
    if (signingOut.current) return;
    const run = Symbol();
    signingOut.current = run;
    setLeaving(true); // nothing new is sent from here on
    setError('');
    const id = user?.id;
    const nothing: LostAtSignOut = { keys: false, unsent: [] };
    const unknown: LostAtSignOut = { keys: true, onlyHere: 'unknown', unsent: [], unread: true };
    const lost = id === undefined ? nothing : await finishKeyBackup(id).catch(() => unknown);
    if (signingOut.current !== run) return;
    if ((lost.keys || lost.onlyHere || lost.unsent.length > 0) && !(await mayLose(run, lost))) return;
    let retirement: ReturnType<typeof retireDevice> | undefined;
    try {
      // The server drops this browser's push subscription with the session, so a refused
      // sign-out leaves notifications as they were.
      const pushEndpoint = await browserPushEndpoint();
      // The device's keys go before the session does; its local store goes either way below.
      // An export-only sign-in cannot delete a device: it is retired after the next full sign-in.
      await holdSends(); // in every tab
      if (signingOut.current !== run) return;
      retirement = exportOnly ? undefined : retireDevice(lost.keys);
      let retired = await retirement?.wait;
      // Another tab may have written a message meanwhile, or a last key may not have got through:
      // asked about again, if it is not what the person already gave up.
      for (let known = lost; id !== undefined;) {
        const now = await lostAtSignOut(id, !retirement?.unsaved()).catch(() => unknown);
        if (signingOut.current !== run) return;
        if (!((now.keys && !known.keys) || (now.onlyHere && !known.onlyHere) || (now.unread && !known.unread) || now.unsent.some((k) => !known.unsent.includes(k)))) break;
        letHoldRunOut();
        if (!(await mayLose(run, now))) {
          if (signedInRef.current) void retirement?.replaceIfRetired().catch(() => undefined);
          return;
        }
        known = now;
        await holdSends(); // the answer may have taken longer than the hold lasts
        if (signingOut.current !== run) return;
      }
      if (retirement?.unsaved()) { // left in place until the person had decided
        retirement = retireDevice(true);
        retired = await retirement.wait;
        if (signingOut.current !== run) return;
      }
      const over: Leaving = { device: retired ? forgetCryptoStore : abandonDevice, seen: dataMark(), say: 'signed-out' };
      const logout = () => secureFetch('/api/auth/logout', {
        method: 'POST',
        headers: { 'Content-Type': 'application/json' },
        body: JSON.stringify({ push_endpoint: pushEndpoint }),
      });
      let res = await logout();
      if (res.status === 403) {
        // A lost CSRF cookie refuses every write. /api/auth/me issues a new one to a live
        // session: retry once. A session already gone means signed out.
        const me = await fetch('/api/auth/me');
        const state: unknown = me.ok ? await me.json() : null;
        if (typeof state === 'object' && state !== null && 'authenticated' in state && state.authenticated === false) {
          await leave('', over);
          return;
        }
        if (me.ok) res = await logout();
      }
      if (!res.ok) throw new Error(await errorMessage(res, 'Sign-out failed'));
      // A device the server still lists is retired after the next sign-in here.
      await leave('', over);
    } catch (err) {
      if (signingOut.current !== run) return; // left meanwhile, and said why
      // Still signed in, but the old device is gone from the server: start a new one. (If the
      // delete failed, the device and its store are still intact and stay in use.)
      void retirement?.replaceIfRetired().catch(() => undefined);
      setError(`You are still signed in: ${err instanceof Error ? err.message : 'sign-out failed'}`);
    } finally {
      releaseSends();
      endSignOut(run);
    }
  };
  const errorAlert = error && <div className="dr-alert dr-alert-error" role="alert" style={{ margin: 16 }}><span>{error}</span></div>;

  const signOutQuestion = askSignOut
    ? <SignOutAnyway lost={askSignOut.lost} canSend={!exportOnly} onAnswer={askSignOut.answer} />
    : leaving && <div className="dr-alert app-floating-alert" role="status"><span>Saving your message keys and signing out…</span></div>;

  if (meetToken) {
    return <GuestMeeting token={meetToken} appName={settings?.app_name || names.chat} />;
  }

  if (loading && orgInactive) return <OrgNotActive appName={settings?.app_name || names.chat} />;

  if (loading) {
    if (profile !== 'ky') return <>{errorAlert}<LoginLoader /></>;
    return (
      <>{errorAlert}<div
        role="status"
        style={{
          minHeight: '100dvh',
          display: 'flex',
          flexDirection: 'column',
          alignItems: 'center',
          justifyContent: 'center',
          gap: '12px',
          background: 'var(--bg)',
          color: 'var(--ink)',
        }}
      >
        <img src="/app-icon.png" width={40} height={40} alt="" />
        <div style={{ display: 'inline-flex', alignItems: 'center', gap: '8px', fontSize: '14px' }}>
          <Loader2 size={16} className="animate-spin" aria-hidden="true" />
          <span>Loading {settings?.app_name || names.chat}…</span>
        </div>
      </div></>
    );
  }

  if (blocked) {
    return <main className="panel" style={{ margin: '2rem auto', maxWidth: 420 }}>
      <p role="alert">{NOT_DELETED}</p>
      <button type="button" className="btn" onClick={() => window.location.reload()}>Try again</button>
    </main>;
  }

  if (!user) {
    if (!settings) {
      return <main className="panel" style={{ margin: '2rem auto', maxWidth: 420 }}>
        <h1>Sign-in is unavailable</h1>
        <button type="button" onClick={() => window.location.reload()}>Try again</button>
      </main>;
    }
    return (
      <>
      {notice && <p role="status" style={{ padding: 16 }}>{notice}</p>}
      {errorAlert}
      {settings.sign_in_mode === 'hosted' ? <div className="ky-legal-page"><HostedSignIn manual={manualHostedSignIn} keyring={settings.keyring} /><LegalFooter /></div> : <Login
        appName={settings.app_name || names.chat}
        emailFirst={settings.sign_in_mode === 'email'}
        onSuccess={(u, signedIn) => {
          setNotice('');
          setError('');
          void enter(u, signedIn).then((entered) => {
            if (entered === 'stale') {
              window.location.reload(); // it asks who is signed in now
              return;
            }
            if (entered === 'blocked') {
              setBlocked(true);
              return;
            }
            setUser(u);
            void loadSettings();
          });
        }}
      />}
      </>
    );
  }

  if (user.must_change_password) {
    return <>{errorAlert}{signOutQuestion}<ChangePassword onLogout={handleLogout} onComplete={() => {
      // The server ended every session of the account, as after any other sign-out.
      void leave('Password changed. Sign in with your new password.', { device: abandonDevice, say: 'ended' });
    }} /></>;
  }

  if (exportOnly) {
    return <>{signOutQuestion}<ExportOnly user={user} appName={settings?.app_name || names.chat} version={settings?.version} error={errorAlert} onLogout={() => void handleLogout()} onAnotherAccount={startOver} /></>;
  }

  const isAdmin = user.role === 'admin';
  const currentTab = isAdmin ? activeTab : activeTab === 'settings' ? 'settings' : 'chat';
  const appName = settings?.app_name || names.chat;
  const isChatView = currentTab === 'chat';

  return (
    <>
      {signOutQuestion}
      {unavailable === 'org_not_active' && <OrgNotActive appName={appName} />}
      {unavailable === 'unavailable' && (
        <main className="chat-empty-stage" style={{ height: '100dvh' }} role="status">
          <img src="/app-icon.png" width={36} height={36} alt="" />
          <p style={{ display: 'inline-flex', alignItems: 'center', gap: '0.45rem' }}>
            <Loader2 size={15} className="ky-spin" aria-hidden="true" />
            <span>{appName} is temporarily unavailable. Trying again…</span>
          </p>
        </main>
      )}
      <div style={{ display: unavailable ? 'none' : 'contents' }} aria-hidden={unavailable !== false || undefined} data-testid="signed-in-views">
      <DialogLayer.Provider value={dialogLayer}>
      <div
        className="app-shell-chat"
        hidden={!isChatView}
        style={isChatView ? undefined : { display: 'none' }}
      >
        {/* Every signed-in user: encryption setup, reset and backup deletion need a recent sign-in. */}
        {isChatView && !unavailable && <ConfirmItsYou username={user.username} />}
        {isChatView && error && (
          <div className="dr-alert dr-alert-error app-floating-alert" role="alert">
            <span>{error}</span>
          </div>
        )}
        <ErrorBoundary key="chat">
          <Chat
            appName={appName}
            appVersion={settings?.version}
            user={user}
            suiteApps={suiteApps}
            isActive={isChatView}
            onOpenSettings={() => setActiveTab('settings')}
            onLogout={handleLogout}
            signingOut={leaving}
            onActiveCallChange={setActiveCallSummary}
            onUnavailableChange={setUnavailable}
            onAuthRevoked={(keep, seen) => void leave(ENDED, keep ? { seen } : { device: abandonDevice, seen, say: 'ended' })}
          />
        </ErrorBoundary>
      </div>

      {!isChatView && (
        <div className="ky-app">
            <AppHeader
              appName={appName}
              appVersion={settings?.version}
              activeTab={currentTab}
              onTabChange={(t) => setActiveTab(t)}
              user={user}
              suiteApps={suiteApps}
              onLogout={handleLogout}
            />

            <main className="ky-content">
              {activeCallSummary && (
                <div className="ky-call-mini-bar" role="region" aria-label="Active call controls">
                  <span>
                    In call in <strong>{activeCallSummary.roomName}</strong> ({activeCallSummary.participantCount})
                  </span>
                  <div className="ky-call-mini-actions">
                    <button
                      type="button"
                      className={`ky-lobby-btn ${activeCallSummary.audio ? 'is-neutral' : 'is-deny'}`}
                      aria-pressed={activeCallSummary.audio}
                      aria-label="Microphone"
                      title={activeCallSummary.audio ? 'Mute microphone' : 'Unmute microphone'}
                      onClick={activeCallSummary.onToggleAudio}
                    >
                      {activeCallSummary.audio ? (
                        <Mic size={12} aria-hidden="true" />
                      ) : (
                        <MicOff size={12} aria-hidden="true" />
                      )}
                      <span>{activeCallSummary.audio ? 'Mic' : 'Muted'}</span>
                    </button>
                    <button
                      type="button"
                      className="ky-lobby-btn is-admit"
                      onClick={() => {
                        setActiveTab('chat');
                        activeCallSummary.onReturn();
                      }}
                    >
                      Return to call
                    </button>
                    <button
                      type="button"
                      className="ky-lobby-btn is-deny"
                      onClick={activeCallSummary.onLeave}
                    >
                      Leave
                    </button>
                  </div>
                </div>
              )}

              {isAdmin && !unavailable && <ConfirmItsYou username={user.username} />}
              {errorAlert}
              <ErrorBoundary key={currentTab}>
                {!isAdmin && currentTab === 'settings' && (
                  <div className="ky-settings-page">
                    <h1 style={{ fontSize: '22px', fontWeight: 700, marginBottom: '6px' }}>Preferences</h1>
                    <p style={{ color: 'var(--ink)', fontSize: '14px', marginBottom: '20px' }}>
                      Appearance and account details for {user.display_name || user.username}.
                    </p>
                    <div className="panel" style={{ display: 'flex', flexDirection: 'column', gap: '16px' }}>
                      <div>
                        <h2 style={{ fontSize: '15px', marginBottom: '6px' }}>Color theme</h2>
                        <p style={{ color: 'var(--ink)', fontSize: '13px', marginBottom: '10px' }}>
                          Choose a palette for this browser.
                        </p>
                        <ThemeSwitcher />
                      </div>
                      <div style={{ borderTop: '1px solid var(--line)', paddingTop: '14px', fontSize: '13px', color: 'var(--ink)' }}>
                        Signed in as <strong style={{ color: 'var(--ink-strong)' }}>{user.display_name || user.username}</strong> (@{user.username})
                      </div>
                      <p style={{ borderTop: '1px solid var(--line)', paddingTop: '14px', fontSize: '13px', color: 'var(--ink)' }}>{TRUST_TEXT}</p>
                    </div>
                    <div style={{ marginTop: '20px' }}><ExportPanel user={user} appName={appName} onAnotherAccount={startOver} /></div>
                  </div>
                )}
                {isAdmin && activeTab === 'dashboard' && <Dashboard settings={settings} user={user} onNavigate={(t) => setActiveTab(t)} />}
                {isAdmin && activeTab === 'health' && <Health />}
                {isAdmin && activeTab === 'audit' && <Audit />}
                {isAdmin && activeTab === 'scim' && <SCIMAdmin />}
                {isAdmin && activeTab === 'agents' && <Agents />}
                {isAdmin && activeTab === 'backup' && <Backup />}
                {isAdmin && activeTab === 'settings' && <Settings settings={settings} onBrandingChanged={() => void loadSettings()} />}
                {isAdmin && activeTab === 'settings' && <TwoFactorSetup />}
                {isAdmin && activeTab === 'settings' && (
                  <div style={{ boxSizing: 'border-box', width: '100%', maxWidth: '1080px', margin: '0 auto', padding: '0 20px 32px' }}><ExportPanel user={user} appName={appName} onAnotherAccount={startOver} /></div>
                )}
              </ErrorBoundary>
              <LicenseFooter version={settings?.version} className="ky-content-foot">
                <AppRail apps={suiteApps} />
              </LicenseFooter>
              <LegalFooter />
            </main>
          </div>
      )}
      {/* Chat dialogs mount here, so they hide with the views. */}
      <div ref={setDialogContainer} />
      </DialogLayer.Provider>
      </div>
    </>
  );
};

function useResponses(r1: Response, r2: Response): [Response, Response] {
  return [r1, r2];
}
