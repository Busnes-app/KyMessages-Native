package auth

import (
	"context"
	"crypto/subtle"
	"errors"
	"net/http"
	"slices"
	"strings"
	"sync/atomic"
	"time"

	"github.com/Busnes-app/ky_server_base/internal/config"
	"github.com/Busnes-app/ky_server_base/internal/crypto"
	"github.com/Busnes-app/ky_server_base/internal/store"
)

// Base cookie names. A deployment with secure cookies and no KY_COOKIE_DOMAIN sends them
// with the __Host- prefix (CookieName), so a sibling subdomain cannot plant or shadow them.
const (
	SessionCookieName = "ky_session"
	CSRFCookieName    = "ky_csrf"
	HeaderCSRF        = "X-CSRF-Token"
)

// CookieName is base with the __Host- prefix when the cookie can carry it: browsers accept
// the prefix only on a Secure, host-only cookie with Path=/.
func CookieName(base string, cfg config.SecurityConfig) string {
	if cfg.CookieSecure && cfg.CookieDomain == "" {
		return "__Host-" + base
	}
	return base
}

var ErrPasswordChangeRequired = errors.New("password change required")

// ErrOrgInactive refuses a credential whose org is suspended or otherwise not serving, or whose
// person or bot owner is store.UserPaused.
var ErrOrgInactive = errors.New("organization is suspended or inactive")

// ErrExportOnly refuses an export-only session (store.SSOSession.ExportOnly) anything but ExportRoutes.
var ErrExportOnly = errors.New("this sign-in can only export data")

// ExportRoutes are the route patterns an export-only session reaches: its own session and sign-out,
// the key handoff, and what the browser reads for an export. None writes anything of the
// organization's.
var ExportRoutes = map[string]bool{
	"/api/auth/me": true, "/api/auth/logout": true, "POST /api/auth/sso/keyring-binding": true, "/api/settings": true,
	"GET /api/v1/users": true, "GET /api/v1/rooms": true, "GET /api/v1/rooms/{id}": true, "GET /api/v1/rooms/{id}/messages": true,
	"GET /api/v1/attachments/{id}": true, "GET /api/v1/keys/master": true, "GET /api/v1/keys/backup": true,
}

// SignedOut reports whether an AuthenticateRequest error means no valid credential: none sent,
// unknown, revoked or expired. Any other error is the store failing to answer, which must never
// read as signed out (a client would drop its session over a database outage).
func SignedOut(err error) bool {
	return errors.Is(err, store.ErrNotFound) || errors.Is(err, store.ErrSessionExpired) || errors.Is(err, store.ErrAgentTokenExpired)
}

// EndedCookieTTL is how long the browser's cookies outlive the session. They open nothing then, but
// a browser that was closed when its session ended learns from /api/auth/me how (EndReason).
const EndedCookieTTL = store.EndReasonTTL

type SessionManager struct {
	store  store.Store
	config config.SecurityConfig
	hosted bool
	// orgActive, set in multi mode only, refuses every credential of an org that stopped serving.
	orgActive func(ctx context.Context, orgID string) (bool, error)
	clockFn   atomic.Pointer[func() time.Time]
}

// EnableHostedCeilings enforces hosted multi-tenant session and bot token ceilings.
func (sm *SessionManager) EnableHostedCeilings() {
	sm.hosted = true
	sm.config = sm.config.EffectiveForTenancy(config.TenancyConfig{Mode: config.TenancyMulti})
}

// SetClock overrides the wall clock used for session issuance and expiry (tests only). Pass nil to reset.
func (sm *SessionManager) SetClock(fn func() time.Time) {
	if fn == nil {
		sm.clockFn.Store(nil)
		return
	}
	sm.clockFn.Store(&fn)
}

func (sm *SessionManager) now() time.Time {
	if fn := sm.clockFn.Load(); fn != nil && *fn != nil {
		return (*fn)().UTC()
	}
	return time.Now().UTC()
}

// EffectiveAgentExpiry returns the absolute expiry deadline for a bot token in hosted mode.
// When ExpiresAt is unset (e.g. a row created without an explicit expiry), it falls back to
// CreatedAt + HostedAgentTokenMaxTTL.
func EffectiveAgentExpiry(a *store.Agent) time.Time {
	if a == nil {
		return time.Time{}
	}
	if a.ExpiresAt != nil && !a.ExpiresAt.IsZero() {
		return a.ExpiresAt.UTC()
	}
	return a.CreatedAt.UTC().Add(config.HostedAgentTokenMaxTTL)
}

// SetOrgCheck makes authentication refuse a user or bot whose org is not active (multi mode).
// fn must answer as the store's org serving check (GetTenant: row found, effective status
// active, directory ready): a session request uses the answer its own statement read
// (store.RequestChecks.OrgServing) in its place.
func (sm *SessionManager) SetOrgCheck(fn func(ctx context.Context, orgID string) (bool, error)) {
	sm.orgActive = fn
}

// orgRefusalWith is orgRefusal, answered from checks when the session's statement read the org.
// An export-only session needs the org to be open for export on every request, whether it serves
// or not: once it serves without that, the session has ended (ErrSessionExpired) and its user
// signs in as usual.
func (sm *SessionManager) orgRefusalWith(ctx context.Context, u *store.User, exportOnly bool, checks *store.RequestChecks) error {
	if exportOnly {
		if checks != nil && checks.OrgExportOpen {
			return nil
		}
		if err := sm.orgRefusalWith(ctx, u, false, checks); err != nil {
			return err
		}
		return store.ErrSessionExpired
	}
	if sm.orgActive == nil || u.OrgID == "" {
		return nil
	}
	if checks == nil || checks.OrgServing == nil || strings.TrimSpace(u.OrgID) != u.OrgID {
		return sm.orgRefusal(ctx, u)
	}
	if !*checks.OrgServing {
		return ErrOrgInactive
	}
	return nil
}

// orgRefusal is ErrOrgInactive when u's org stopped serving, or the lookup's error.
func (sm *SessionManager) orgRefusal(ctx context.Context, u *store.User) error {
	if sm.orgActive == nil || u.OrgID == "" {
		return nil
	}
	ok, err := sm.orgActive(ctx, u.OrgID)
	if err == nil && !ok {
		err = ErrOrgInactive
	}
	return err
}

func NewSessionManager(st store.Store, cfg config.SecurityConfig) *SessionManager {
	return &SessionManager{
		store:  st,
		config: cfg,
	}
}

// IssueSession creates an active session for credentials verified just now and writes the
// HttpOnly cookie + CSRF token.
func (sm *SessionManager) IssueSession(ctx context.Context, w http.ResponseWriter, r *http.Request, user *store.User) (*store.Session, string, error) {
	return sm.IssueFreshSession(ctx, w, r, user, sm.now())
}

// IssueFreshSession creates a browser session from a fresh sign-in (local password or OIDC
// callback), keeping CreatedAt pinned to authenticatedAt for step-up checks while granting a
// full hosted session lifetime from issuance.
func (sm *SessionManager) IssueFreshSession(ctx context.Context, w http.ResponseWriter, r *http.Request, user *store.User, authenticatedAt time.Time, binding ...store.SSOSession) (*store.Session, string, error) {
	return sm.issueWebSession(ctx, w, r, user, authenticatedAt, time.Time{}, binding...)
}

// IssueDerivedSession issues a session derived from an existing parent session (such as device
// pairing or in-session TOTP enablement) without a fresh sign-in. In hosted mode, the child
// session's hard deadline and cookie lifetime are capped to the earlier of parentHardExpiresAt
// and the configured maximum so pairing can never extend the absolute ceiling.
func (sm *SessionManager) IssueDerivedSession(ctx context.Context, w http.ResponseWriter, r *http.Request, user *store.User, authenticatedAt, parentHardExpiresAt time.Time, binding ...store.SSOSession) (*store.Session, string, error) {
	if sm.hosted && parentHardExpiresAt.IsZero() {
		return nil, "", store.ErrSessionExpired
	}
	return sm.issueWebSession(ctx, w, r, user, authenticatedAt, parentHardExpiresAt, binding...)
}

func (sm *SessionManager) issueWebSession(ctx context.Context, w http.ResponseWriter, r *http.Request, user *store.User, authenticatedAt, parentHardExpiresAt time.Time, binding ...store.SSOSession) (*store.Session, string, error) {
	sess, rawToken, err := sm.newWebSession(user, authenticatedAt, parentHardExpiresAt, binding...)
	if err != nil {
		return nil, "", err
	}
	prior, err := sm.endReason(r)
	if err != nil {
		return nil, "", err
	}
	sess.SignIn, sess.PriorEnded = crypto.RandomHex(16), prior == store.SessionEnded
	if err := sm.store.Sessions().CreateSession(ctx, sess, user.PasswordHash); err != nil {
		return nil, "", err
	}
	sm.setCookies(w, sess, rawToken)
	return sess, rawToken, nil
}

// ReplaceSession gives the browser that holds old a new session in its place: the same sign-in, no
// longer lived. save stores it and ends old in one transaction; without that the browser keeps old.
func (sm *SessionManager) ReplaceSession(w http.ResponseWriter, user *store.User, old *store.Session, save func(next *store.Session) error) error {
	next, rawToken, err := sm.newWebSession(user, old.CreatedAt, old.EffectiveHardExpiry(), old.SSOSession)
	if err != nil {
		return err
	}
	next.SignIn, next.PriorEnded = old.SignIn, old.PriorEnded
	if err := save(next); err != nil {
		return err
	}
	sm.setCookies(w, next, rawToken)
	return nil
}

func (sm *SessionManager) newWebSession(user *store.User, authenticatedAt, parentHardExpiresAt time.Time, binding ...store.SSOSession) (*store.Session, string, error) {
	rawToken := crypto.RandomHex(32)
	if len(binding) > 0 && binding[0].ExportOnly {
		rawToken = ExportTokenPrefix + rawToken
	}
	now := sm.now()

	sess := &store.Session{
		TokenHash:   SessionTokenHash(rawToken),
		UserID:      user.ID,
		UserAgent:   "",
		IPAddress:   "",
		CreatedAt:   authenticatedAt,
		SessionKind: store.SessionKindWeb,
	}
	if len(binding) > 0 {
		sess.SSOSession = binding[0]
	}

	if sm.hosted {
		eff := sm.config.EffectiveForTenancy(config.TenancyConfig{Mode: config.TenancyMulti})
		absTTL := eff.SessionTTL
		if sess.ExportOnly {
			absTTL = min(absTTL, config.ExportOnlySessionTTL)
		}
		idleTTL := eff.SessionIdleTTL
		hardExpires := now.Add(absTTL)
		if !parentHardExpiresAt.IsZero() {
			p := parentHardExpiresAt.UTC()
			if !now.Before(p) {
				return nil, "", store.ErrSessionExpired
			}
			if p.Before(hardExpires) {
				hardExpires = p
			}
		}
		lastActive := now
		sess.HardExpiresAt = hardExpires
		sess.IdleTTL = idleTTL
		sess.ExpiresAt = now.Add(idleTTL)
		if sess.ExpiresAt.After(hardExpires) {
			sess.ExpiresAt = hardExpires
		}
		sess.LastActiveAt = &lastActive
	} else {
		ttl := sm.config.SessionTTL
		if ttl <= 0 {
			ttl = config.SingleTenantSessionTTL
		}
		sess.ExpiresAt = now.Add(ttl)
	}
	return sess, rawToken, nil
}

// setCookies gives the browser its session and a CSRF token.
func (sm *SessionManager) setCookies(w http.ResponseWriter, sess *store.Session, rawToken string) {
	cookieExpires := sess.EffectiveHardExpiry().Add(EndedCookieTTL)
	cookieMaxAge := 0
	if !sess.HardExpiresAt.IsZero() {
		cookieMaxAge = max(int(cookieExpires.Sub(sm.now())/time.Second), 1)
	}

	// Set HttpOnly session cookie
	http.SetCookie(w, &http.Cookie{
		Name:     CookieName(SessionCookieName, sm.config),
		Value:    rawToken,
		Path:     "/",
		Expires:  cookieExpires,
		MaxAge:   cookieMaxAge,
		HttpOnly: true,
		Secure:   sm.config.CookieSecure,
		SameSite: http.SameSiteLaxMode,
		Domain:   sm.config.CookieDomain,
	})

	// Generate CSRF token for state-modifying endpoints
	csrfToken := crypto.RandomHex(24)
	http.SetCookie(w, &http.Cookie{
		Name:     CookieName(CSRFCookieName, sm.config),
		Value:    csrfToken,
		Path:     "/",
		Expires:  cookieExpires,
		MaxAge:   cookieMaxAge,
		HttpOnly: false, // Read by JS to put into X-CSRF-Token header
		Secure:   sm.config.CookieSecure,
		SameSite: http.SameSiteLaxMode,
		Domain:   sm.config.CookieDomain,
	})
}

// IssueNativeSession creates a Bearer-only session without writing browser cookies, keeping
// CreatedAt pinned to authenticatedAt (KyIdentity auth_time) for e2eeFresh checks.
func (sm *SessionManager) IssueNativeSession(ctx context.Context, r *http.Request, user *store.User, authenticatedAt time.Time, binding ...store.SSOSession) (*store.Session, string, error) {
	rawToken := NativeTokenPrefix + crypto.RandomHex(32)
	tokenHash := crypto.SHA256Hex([]byte(rawToken))
	now := sm.now()

	sess := &store.Session{
		TokenHash:   tokenHash,
		UserID:      user.ID,
		UserAgent:   "",
		IPAddress:   "",
		CreatedAt:   authenticatedAt,
		SessionKind: store.SessionKindNative,
	}

	if sm.hosted {
		eff := sm.config.EffectiveForTenancy(config.TenancyConfig{Mode: config.TenancyMulti})
		absTTL := eff.NativeSessionTTL
		idleTTL := eff.NativeSessionIdleTTL
		hardExpires := now.Add(absTTL)
		sess.HardExpiresAt = hardExpires
		sess.IdleTTL = idleTTL
		if idleTTL > 0 && idleTTL < absTTL {
			sess.ExpiresAt = now.Add(idleTTL)
			lastActive := now
			sess.LastActiveAt = &lastActive
		} else {
			sess.ExpiresAt = hardExpires
		}
	} else {
		ttl := sm.config.SessionTTL
		if ttl <= 0 {
			ttl = config.SingleTenantSessionTTL
		}
		sess.ExpiresAt = now.Add(ttl)
	}
	if len(binding) > 0 {
		sess.SSOSession = binding[0]
	}
	if err := sm.store.Sessions().CreateSession(ctx, sess, user.PasswordHash); err != nil {
		return nil, "", err
	}
	return sess, rawToken, nil
}

// NativeTokenPrefix marks a native app session token: Authorization: Bearer only, never a cookie.
const NativeTokenPrefix = "kyn_"

// ExportTokenPrefix marks the token of an export-only session.
const ExportTokenPrefix = "kyx_"

// SessionTokenHash is the key a session token is stored under. An export-only session's has a form
// of its own, so a server version that does not know such sessions never finds one. It is cut to the
// column's 64 characters, which leaves 228 bits of the hash.
func SessionTokenHash(rawToken string) string {
	hash := crypto.SHA256Hex([]byte(rawToken))
	if strings.HasPrefix(rawToken, ExportTokenPrefix) {
		return store.ExportSessionPrefix + hash[len(store.ExportSessionPrefix):]
	}
	return hash
}

// AgentTokenPrefix identifies native KyMessages bot bearer tokens.
const AgentTokenPrefix = "kybot_"

// AgentSessionPrefix tags synthetic Session.TokenHash values returned for authenticated bots.
const AgentSessionPrefix = "agent:"

type sessionWithUserGetter interface {
	GetSessionWithUser(ctx context.Context, tokenHash string) (*store.Session, *store.User, error)
}

// requestSessionGetter and installerConfigChecker let a session request read its installer and
// org inputs in the session's own statement (one round trip instead of three).
type requestSessionGetter interface {
	GetSessionForRequest(ctx context.Context, tokenHash string, withOrg bool) (*store.Session, *store.User, *store.RequestChecks, error)
}

type installerConfigChecker interface {
	InstallerUserAllowedWith(ctx context.Context, u *store.User, raw string, set bool) (bool, error)
}

// AuthenticateRequest extracts the session token from cookie or Authorization header and returns the user.
func (sm *SessionManager) AuthenticateRequest(r *http.Request) (*store.User, *store.Session, error) {
	user, sess, err := sm.authenticate(r)
	if err != nil {
		return nil, nil, err
	}
	return user, sess, nil
}

// AuthenticateSignOut is AuthenticateRequest for a sign-out: with ErrOrgInactive it also returns
// the user and the session, which are valid and must end as completely as any other.
func (sm *SessionManager) AuthenticateSignOut(r *http.Request) (*store.User, *store.Session, error) {
	return sm.authenticate(r)
}

func (sm *SessionManager) authenticate(r *http.Request) (*store.User, *store.Session, error) {
	var rawToken string
	fromBearer := false

	// 1. Check Bearer token header
	authHeader := r.Header.Get("Authorization")
	if strings.HasPrefix(authHeader, "Bearer ") {
		rawToken = strings.TrimSpace(strings.TrimPrefix(authHeader, "Bearer "))
		fromBearer = rawToken != ""
	}

	// Native bot bearer tokens are accepted only via Authorization: Bearer (never cookies).
	if fromBearer && strings.HasPrefix(rawToken, AgentTokenPrefix) {
		return sm.authenticateAgent(r.Context(), rawToken)
	}

	// 2. Fallback to HttpOnly cookie
	if rawToken == "" {
		if cookie, err := r.Cookie(CookieName(SessionCookieName, sm.config)); err == nil && cookie.Value != "" {
			rawToken = cookie.Value
			if strings.HasPrefix(rawToken, NativeTokenPrefix) {
				return nil, nil, store.ErrNotFound
			}
		}
	}

	if rawToken == "" {
		return nil, nil, store.ErrNotFound
	}

	tokenHash := SessionTokenHash(rawToken)
	var sess *store.Session
	var user *store.User
	var checks *store.RequestChecks
	var err error
	fast, fastOK := sm.store.Sessions().(requestSessionGetter)
	installer, installerOK := sm.store.(installerConfigChecker)
	if fastOK && installerOK {
		sess, user, checks, err = fast.GetSessionForRequest(r.Context(), tokenHash, sm.orgActive != nil)
		if err != nil {
			return nil, nil, err
		}
	} else if joined, ok := sm.store.Sessions().(sessionWithUserGetter); ok {
		sess, user, err = joined.GetSessionWithUser(r.Context(), tokenHash)
		if err != nil {
			return nil, nil, err
		}
	} else {
		sess, err = sm.store.Sessions().GetSession(r.Context(), tokenHash)
		if err != nil {
			return nil, nil, err
		}
		user, err = sm.store.Users().GetUserByID(r.Context(), sess.UserID)
		if err != nil {
			return nil, nil, err
		}
	}
	var allowed bool
	var ownershipErr error
	if checks != nil {
		allowed, ownershipErr = installer.InstallerUserAllowedWith(r.Context(), user, checks.InstallerConfig, checks.InstallerConfigSet)
	} else {
		allowed, ownershipErr = sm.store.InstallerUserAllowed(r.Context(), user)
	}
	if ownershipErr != nil {
		// A lookup that failed is no answer: revoking here would sign people out over an outage.
		return nil, nil, ownershipErr
	}
	if user.Status == store.UserPaused {
		return user, sess, ErrOrgInactive // the session is kept, as for an org below
	}
	if !allowed || user.Status != "active" {
		// session_revoked makes clients delete local data, so it is answered only once the
		// revocation record is written; a write that failed is the store's error, not a sign-out.
		if err := sm.store.Sessions().RevokeSessionToken(r.Context(), tokenHash); err != nil {
			return nil, nil, err
		}
		return nil, nil, store.ErrSessionRevoked
	}

	// The local password-change transaction may revoke the session between reads.
	// Recheck after loading a local user so an old session cannot inherit a cleared flag.
	if user.SSOProvider == "local" {
		if _, err := sm.store.Sessions().GetSession(r.Context(), tokenHash); err != nil {
			return nil, nil, err
		}
	}

	// The session is kept: it works again once the org is active, and a lookup error must not
	// sign anyone out.
	if err := sm.orgRefusalWith(r.Context(), user, sess.ExportOnly, checks); err != nil {
		if errors.Is(err, ErrOrgInactive) {
			return user, sess, err // only AuthenticateSignOut passes them on
		}
		return nil, nil, err
	}

	if sess.ExportOnly && !ExportRoutes[r.Pattern] {
		return nil, nil, ErrExportOnly
	}

	// A restricted session never authorizes product operations or private settings.
	if user.MustChangePassword && !((r.Method == http.MethodGet && r.URL.Path == "/api/auth/me") || (r.Method == http.MethodPost && (r.URL.Path == "/api/auth/change-password" || r.URL.Path == "/api/auth/logout"))) {
		return nil, nil, ErrPasswordChangeRequired
	}

	now := sm.now()
	isNative := fromBearer && strings.HasPrefix(rawToken, NativeTokenPrefix)
	if sm.hosted && sess.HardExpiresAt.IsZero() {
		eff := sm.config.EffectiveForTenancy(config.TenancyConfig{Mode: config.TenancyMulti})
		if isNative {
			absTTL := eff.NativeSessionTTL
			idleTTL := eff.NativeSessionIdleTTL
			if idleTTL > 0 && sess.LastActiveAt != nil && !now.Before(sess.LastActiveAt.UTC().Add(idleTTL)) {
				_ = sm.store.Sessions().ExpireSessionToken(r.Context(), tokenHash)
				return nil, nil, store.ErrSessionExpired
			}
			hardExpires := sess.ExpiresAt.UTC()
			if c := now.Add(absTTL); c.Before(hardExpires) {
				hardExpires = c
			}
			if !now.Before(hardExpires) {
				_ = sm.store.Sessions().ExpireSessionToken(r.Context(), tokenHash)
				return nil, nil, store.ErrSessionExpired
			}
			idleExpires := hardExpires
			if idleTTL > 0 && idleTTL < absTTL {
				if c := now.Add(idleTTL); c.Before(idleExpires) {
					idleExpires = c
				}
			}
			if err := sm.store.Sessions().ClampSessionCeiling(r.Context(), tokenHash, idleExpires, hardExpires, now, idleTTL, store.SessionKindNative); err != nil {
				return nil, nil, err
			}
			sess.ExpiresAt = idleExpires
			sess.HardExpiresAt = hardExpires
			sess.IdleTTL = idleTTL
			sess.SessionKind = store.SessionKindNative
			t := now
			sess.LastActiveAt = &t
			return user, sess, nil
		}
		absTTL := eff.SessionTTL
		idleTTL := eff.SessionIdleTTL
		if sess.LastActiveAt != nil && !now.Before(sess.LastActiveAt.UTC().Add(idleTTL)) {
			_ = sm.store.Sessions().ExpireSessionToken(r.Context(), tokenHash)
			return nil, nil, store.ErrSessionExpired
		}
		hardExpires := now.Add(absTTL)
		if sess.LastActiveAt != nil {
			if c := sess.LastActiveAt.UTC().Add(absTTL); c.Before(hardExpires) {
				hardExpires = c
			}
		}
		if sess.ExpiresAt.UTC().Before(hardExpires) {
			hardExpires = sess.ExpiresAt.UTC()
		}
		if !now.Before(hardExpires) {
			_ = sm.store.Sessions().ExpireSessionToken(r.Context(), tokenHash)
			return nil, nil, store.ErrSessionExpired
		}
		idleExpires := now.Add(idleTTL)
		if idleExpires.After(hardExpires) {
			idleExpires = hardExpires
		}
		if err := sm.store.Sessions().ClampSessionCeiling(r.Context(), tokenHash, idleExpires, hardExpires, now, idleTTL, store.SessionKindWeb); err != nil {
			return nil, nil, err
		}
		sess.ExpiresAt = idleExpires
		sess.HardExpiresAt = hardExpires
		sess.IdleTTL = idleTTL
		sess.SessionKind = store.SessionKindWeb
		t := now
		sess.LastActiveAt = &t
		return user, sess, nil
	}
	if sess.IdleTTL > 0 {
		touchInterval := min(5*time.Minute, sess.IdleTTL/4)
		if sess.LastActiveAt == nil || now.Sub(*sess.LastActiveAt) >= touchInterval {
			newExpires := now.Add(sess.IdleTTL)
			if !sess.HardExpiresAt.IsZero() && newExpires.After(sess.HardExpiresAt) {
				newExpires = sess.HardExpiresAt
			}
			if newExpires.After(sess.ExpiresAt) {
				if err := sm.store.Sessions().TouchSession(r.Context(), tokenHash, newExpires, now); err != nil {
					return nil, nil, err
				}
				sess.ExpiresAt = newExpires
				t := now
				sess.LastActiveAt = &t
			}
		}
	}
	return user, sess, nil
}

func (sm *SessionManager) authenticateAgent(ctx context.Context, rawToken string) (*store.User, *store.Session, error) {
	tokenHash := crypto.SHA256Hex([]byte(rawToken))
	// Only a definite "no such row" refuses the token; a store that does not answer is an error.
	agent, err := sm.store.Agents().GetAgentByTokenHash(ctx, tokenHash)
	if err != nil {
		return nil, nil, err
	}
	botUser, err := sm.store.Users().GetUserByID(ctx, agent.UserID)
	if err != nil {
		return nil, nil, err
	}
	if botUser.Status != "active" || botUser.Role != "bot" {
		return nil, nil, store.ErrNotFound
	}
	owner, err := sm.store.Users().GetUserByID(ctx, agent.OwnerUserID)
	if err != nil {
		return nil, nil, err
	}
	if owner.Status == store.UserPaused {
		return nil, nil, ErrOrgInactive
	}
	if owner.Status != "active" {
		return nil, nil, store.ErrNotFound
	}
	allowed, ownershipErr := sm.store.InstallerUserAllowed(ctx, owner)
	if ownershipErr != nil {
		return nil, nil, ownershipErr
	}
	if !allowed {
		return nil, nil, store.ErrNotFound
	}
	if err := errors.Join(sm.orgRefusal(ctx, botUser), sm.orgRefusal(ctx, owner)); err != nil {
		return nil, nil, err
	}
	now := sm.now()
	if sm.hosted {
		exp := EffectiveAgentExpiry(agent)
		if !now.Before(exp) {
			return nil, nil, store.ErrAgentTokenExpired
		}
	}
	if agent.LastUsedAt == nil || now.Sub(*agent.LastUsedAt) >= 5*time.Minute {
		_ = sm.store.Agents().TouchAgentLastUsed(ctx, agent.ID, now)
	}
	return botUser, &store.Session{
		TokenHash: AgentSessionPrefix + agent.ID + ":" + tokenHash,
		UserID:    botUser.ID,
		CreatedAt: agent.CreatedAt,
	}, nil
}

// EndReason tells a browser how the session of its cookie ended, given the error AuthenticateRequest
// answered: store.SessionEndReason, or "" without such a cookie.
func (sm *SessionManager) EndReason(r *http.Request, authErr error) (string, error) {
	if !errors.Is(authErr, store.ErrSessionRevoked) && !errors.Is(authErr, store.ErrSessionExpired) {
		return "", nil
	}
	return sm.endReason(r)
}

// endReason is about the session cookie alone. Whoever sends an Authorization header is no browser,
// and an app's token is never a cookie.
func (sm *SessionManager) endReason(r *http.Request) (string, error) {
	cookie, err := r.Cookie(CookieName(SessionCookieName, sm.config))
	if err != nil || r.Header.Get("Authorization") != "" || strings.HasPrefix(cookie.Value, NativeTokenPrefix) {
		return "", nil
	}
	return sm.store.Sessions().SessionEndReason(r.Context(), SessionTokenHash(cookie.Value))
}

// HasSessionCookie reports whether the request carries a session cookie.
func (sm *SessionManager) HasSessionCookie(r *http.Request) bool {
	cookie, err := r.Cookie(CookieName(SessionCookieName, sm.config))
	return err == nil && cookie.Value != ""
}

func (sm *SessionManager) ValidateCSRF(r *http.Request) bool {
	cookie, err := r.Cookie(CookieName(CSRFCookieName, sm.config))
	if err != nil || cookie.Value == "" {
		return false
	}
	header := r.Header.Get(HeaderCSRF)
	return len(header) == len(cookie.Value) && subtle.ConstantTimeCompare([]byte(header), []byte(cookie.Value)) == 1
}

// RevokeSession deletes the request's sessions and then clears the browser cookies: the bearer
// token's and the session cookie's, when a request carries both. A session the store did not
// delete stays valid, so then the cookies are kept (a retry ends it) and the error is returned.
func (sm *SessionManager) RevokeSession(ctx context.Context, w http.ResponseWriter, r *http.Request) error {
	var tokens []string
	if bearer, ok := strings.CutPrefix(r.Header.Get("Authorization"), "Bearer "); ok && bearer != "" {
		tokens = append(tokens, bearer)
	}
	if cookie, err := r.Cookie(CookieName(SessionCookieName, sm.config)); err == nil && cookie.Value != "" && !slices.Contains(tokens, cookie.Value) {
		tokens = append(tokens, cookie.Value)
	}
	for _, raw := range tokens {
		if err := sm.store.Sessions().RevokeSessionToken(ctx, SessionTokenHash(raw)); err != nil {
			return err
		}
	}
	sm.ClearSessionCookies(w)
	return nil
}

// EnsureCSRFCookie gives a cookie session whose CSRF cookie is gone (cleared by the browser) a
// new one, so its writes and its sign-out can go on: they all need it (ValidateCSRF). It lives as
// long as the session cookie. A request authenticated by a bearer token gets none.
func (sm *SessionManager) EnsureCSRFCookie(w http.ResponseWriter, r *http.Request, sess *store.Session) {
	if sess == nil || strings.HasPrefix(r.Header.Get("Authorization"), "Bearer ") || !sm.HasSessionCookie(r) {
		return
	}
	if c, err := r.Cookie(CookieName(CSRFCookieName, sm.config)); err == nil && c.Value != "" {
		return
	}
	expires := sess.ExpiresAt
	if !sess.HardExpiresAt.IsZero() {
		expires = sess.HardExpiresAt
	}
	expires = expires.Add(EndedCookieTTL)
	http.SetCookie(w, &http.Cookie{
		Name:     CookieName(CSRFCookieName, sm.config),
		Value:    crypto.RandomHex(24),
		Path:     "/",
		Expires:  expires,
		HttpOnly: false, // read by JS into the X-CSRF-Token header
		Secure:   sm.config.CookieSecure,
		SameSite: http.SameSiteLaxMode,
		Domain:   sm.config.CookieDomain,
	})
}

// ClearSessionCookies expires the session and CSRF cookies, for a session already gone.
func (sm *SessionManager) ClearSessionCookies(w http.ResponseWriter) {
	http.SetCookie(w, &http.Cookie{
		Name:     CookieName(SessionCookieName, sm.config),
		Value:    "",
		Path:     "/",
		Expires:  time.Unix(0, 0),
		HttpOnly: true,
		Secure:   sm.config.CookieSecure,
		SameSite: http.SameSiteLaxMode,
		Domain:   sm.config.CookieDomain,
	})

	http.SetCookie(w, &http.Cookie{
		Name:     CookieName(CSRFCookieName, sm.config),
		Value:    "",
		Path:     "/",
		Expires:  time.Unix(0, 0),
		HttpOnly: false,
		Secure:   sm.config.CookieSecure,
		SameSite: http.SameSiteLaxMode,
		Domain:   sm.config.CookieDomain,
	})
}
