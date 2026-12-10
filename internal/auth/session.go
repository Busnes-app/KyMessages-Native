package auth

import (
	"context"
	"crypto/subtle"
	"errors"
	"net/http"
	"strings"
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

// ErrOrgInactive refuses a credential whose org is suspended or otherwise not serving.
var ErrOrgInactive = errors.New("organization is suspended or inactive")

type SessionManager struct {
	store  store.Store
	config config.SecurityConfig
	// orgActive, set in multi mode only, refuses every credential of an org that stopped serving.
	orgActive func(ctx context.Context, orgID string) (bool, error)
}

// SetOrgCheck makes authentication refuse a user or bot whose org is not active (multi mode).
func (sm *SessionManager) SetOrgCheck(fn func(ctx context.Context, orgID string) (bool, error)) {
	sm.orgActive = fn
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
	return sm.IssueDerivedSession(ctx, w, r, user, time.Now().UTC())
}

// IssueDerivedSession issues a session whose credentials were verified at authenticatedAt,
// for a session minted from another one (device pairing) without a fresh sign-in.
func (sm *SessionManager) IssueDerivedSession(ctx context.Context, w http.ResponseWriter, r *http.Request, user *store.User, authenticatedAt time.Time, binding ...store.SSOSession) (*store.Session, string, error) {
	rawToken := crypto.RandomHex(32)
	tokenHash := crypto.SHA256Hex([]byte(rawToken))

	ttl := sm.config.SessionTTL
	if ttl <= 0 {
		ttl = 7 * 24 * time.Hour
	}

	sess := &store.Session{
		TokenHash: tokenHash,
		UserID:    user.ID,
		UserAgent: r.UserAgent(),
		IPAddress: ClientIP(r, sm.config.TrustedProxies),
		CreatedAt: authenticatedAt,
		ExpiresAt: time.Now().UTC().Add(ttl),
	}

	if len(binding) > 0 {
		sess.SSOSession = binding[0]
	}
	if err := sm.store.Sessions().CreateSession(ctx, sess, user.PasswordHash); err != nil {
		return nil, "", err
	}

	// Set HttpOnly session cookie
	http.SetCookie(w, &http.Cookie{
		Name:     CookieName(SessionCookieName, sm.config),
		Value:    rawToken,
		Path:     "/",
		Expires:  sess.ExpiresAt,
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
		Expires:  sess.ExpiresAt,
		HttpOnly: false, // Read by JS to put into X-CSRF-Token header
		Secure:   sm.config.CookieSecure,
		SameSite: http.SameSiteLaxMode,
		Domain:   sm.config.CookieDomain,
	})

	return sess, rawToken, nil
}

// IssueNativeSession creates a Bearer-only session without writing browser cookies, keeping
// CreatedAt pinned to authenticatedAt (KyIdentity auth_time) for e2eeFresh checks.
func (sm *SessionManager) IssueNativeSession(ctx context.Context, r *http.Request, user *store.User, authenticatedAt time.Time, binding ...store.SSOSession) (*store.Session, string, error) {
	rawToken := NativeTokenPrefix + crypto.RandomHex(32)
	tokenHash := crypto.SHA256Hex([]byte(rawToken))

	ttl := sm.config.SessionTTL
	if ttl <= 0 {
		ttl = 7 * 24 * time.Hour
	}

	sess := &store.Session{
		TokenHash: tokenHash,
		UserID:    user.ID,
		UserAgent: r.UserAgent(),
		IPAddress: ClientIP(r, sm.config.TrustedProxies),
		CreatedAt: authenticatedAt,
		ExpiresAt: time.Now().UTC().Add(ttl),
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

// AgentTokenPrefix identifies native KyMessages bot bearer tokens.
const AgentTokenPrefix = "kybot_"

// AgentSessionPrefix tags synthetic Session.TokenHash values returned for authenticated bots.
const AgentSessionPrefix = "agent:"

// AuthenticateRequest extracts the session token from cookie or Authorization header and returns the user.
func (sm *SessionManager) AuthenticateRequest(r *http.Request) (*store.User, *store.Session, error) {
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

	tokenHash := crypto.SHA256Hex([]byte(rawToken))
	sess, err := sm.store.Sessions().GetSession(r.Context(), tokenHash)
	if err != nil {
		return nil, nil, err
	}

	user, err := sm.store.Users().GetUserByID(r.Context(), sess.UserID)
	if err != nil {
		return nil, nil, err
	}
	allowed, ownershipErr := sm.store.InstallerUserAllowed(r.Context(), user)
	if ownershipErr != nil || !allowed || user.Status != "active" {
		_ = sm.store.Sessions().RevokeSessionToken(r.Context(), tokenHash)
		return nil, nil, store.ErrSessionRevoked
	}

	// The password transaction may revoke the session between the two reads.
	// Recheck after loading the user so an old session cannot inherit a cleared flag.
	if _, err := sm.store.Sessions().GetSession(r.Context(), tokenHash); err != nil {
		return nil, nil, err
	}

	// The session is kept: tenancy sync revokes it, and a lookup error must not sign anyone out.
	if err := sm.orgRefusal(r.Context(), user); err != nil {
		return nil, nil, err
	}

	// A restricted session never authorizes product operations or private settings.
	if user.MustChangePassword && !((r.Method == http.MethodGet && r.URL.Path == "/api/auth/me") || (r.Method == http.MethodPost && (r.URL.Path == "/api/auth/change-password" || r.URL.Path == "/api/auth/logout"))) {
		return nil, nil, ErrPasswordChangeRequired
	}
	return user, sess, nil
}

func (sm *SessionManager) authenticateAgent(ctx context.Context, rawToken string) (*store.User, *store.Session, error) {
	tokenHash := crypto.SHA256Hex([]byte(rawToken))
	agent, err := sm.store.Agents().GetAgentByTokenHash(ctx, tokenHash)
	if err != nil {
		return nil, nil, store.ErrNotFound
	}
	botUser, err := sm.store.Users().GetUserByID(ctx, agent.UserID)
	if err != nil || botUser.Status != "active" || botUser.Role != "bot" {
		return nil, nil, store.ErrNotFound
	}
	owner, err := sm.store.Users().GetUserByID(ctx, agent.OwnerUserID)
	if err != nil || owner.Status != "active" {
		return nil, nil, store.ErrNotFound
	}
	allowed, ownershipErr := sm.store.InstallerUserAllowed(ctx, owner)
	if ownershipErr != nil || !allowed {
		return nil, nil, store.ErrNotFound
	}
	if err := errors.Join(sm.orgRefusal(ctx, botUser), sm.orgRefusal(ctx, owner)); err != nil {
		return nil, nil, err
	}
	now := time.Now().UTC()
	if agent.LastUsedAt == nil || now.Sub(*agent.LastUsedAt) >= 5*time.Minute {
		_ = sm.store.Agents().TouchAgentLastUsed(ctx, agent.ID, now)
	}
	return botUser, &store.Session{
		TokenHash: AgentSessionPrefix + agent.ID + ":" + tokenHash,
		UserID:    botUser.ID,
		CreatedAt: agent.CreatedAt,
	}, nil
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

// RevokeSession deletes the active session and clears the browser cookies.
func (sm *SessionManager) RevokeSession(ctx context.Context, w http.ResponseWriter, r *http.Request) error {
	rawToken := strings.TrimPrefix(r.Header.Get("Authorization"), "Bearer ")
	if !strings.HasPrefix(r.Header.Get("Authorization"), "Bearer ") {
		rawToken = ""
	}
	if rawToken == "" {
		if cookie, err := r.Cookie(CookieName(SessionCookieName, sm.config)); err == nil {
			rawToken = cookie.Value
		}
	}

	if rawToken != "" {
		tokenHash := crypto.SHA256Hex([]byte(rawToken))
		_ = sm.store.Sessions().RevokeSessionToken(ctx, tokenHash)
	}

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

	return nil
}
