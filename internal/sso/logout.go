package sso

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"log"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/Busnes-app/ky_server_base/internal/config"
	"github.com/coreos/go-oidc/v3/oidc"
)

const logoutEvent = "http://schemas.openid.net/event/backchannel-logout"

// LogoutOrgNotActive is KyIdentity's ky_reason for a logout caused by the organization
// (suspended, deletion scheduled, app turned off for it), not by the person or their account.
const LogoutOrgNotActive = "org_not_active"

// LogoutSignInAgain is KyIdentity's ky_reason for a logout after which the person only signs in again
// (a sign-out, KyIdentity restored from a backup): the session ends as expired, not as revoked.
const LogoutSignInAgain = "sign_in_again"

// LogoutClaims has passed the issuer's asymmetric signature (ML-DSA-65 or RS256) and the logout-only profile.
type LogoutClaims struct {
	Subject   string                     `json:"sub"`
	OrgID     string                     `json:"org_id"`
	SID       string                     `json:"sid"`
	JTI       string                     `json:"jti"`
	IssuedAt  int64                      `json:"iat"`
	ExpiresAt int64                      `json:"exp"`
	Events    map[string]json.RawMessage `json:"events"`
	// Reason says why KyIdentity ended the session. Absent, or any other than the two above: revoked.
	// Such a logout can follow one with a reason for the same sid (a new jti).
	Reason string `json:"ky_reason"`
	// Restored is ky_restored: KyIdentity was restored from a backup, and nothing else has ended this
	// sign-in, so a browser keeps its data too. Only the JSON value true together with
	// LogoutSignInAgain counts; anything else is ignored and never spoils the token.
	Restored bool `json:"-"`
}

// LogoutMarker is what a sid that names no session asks for. A real KyIdentity sid is 64 hex digits.
type LogoutMarker int

const (
	LogoutSession       LogoutMarker = iota // an ordinary logout
	LogoutAgents                            // "agents.<unix seconds>.<64 hex>": the person's bot tokens
	LogoutUnknownMarker                     // another "<word>.<unix seconds>.<64 hex>", from a newer KyIdentity
)

var logoutMarkerSID = regexp.MustCompile(`^([a-z][a-z0-9_-]*)\.([1-9][0-9]{0,17})\.[0-9a-f]{64}$`)

// Marker reads the sid. For LogoutAgents, before is the time (Unix seconds) up to which tokens end:
// the marker's, but not after the token's own. Any other sid that begins with "agents." is
// ErrInvalidIDToken; every other sid is an ordinary one, whatever it contains.
func (c *LogoutClaims) Marker() (marker LogoutMarker, before int64, err error) {
	m := logoutMarkerSID.FindStringSubmatch(c.SID)
	switch {
	case m == nil && strings.HasPrefix(c.SID, "agents."):
		return 0, 0, ErrInvalidIDToken
	case m == nil:
		return LogoutSession, 0, nil
	case m[1] != "agents":
		return LogoutUnknownMarker, 0, nil
	}
	before, err = strconv.ParseInt(m[2], 10, 64)
	return LogoutAgents, min(before, c.IssuedAt), err
}

// DirectoryOrg narrows the signed top-level org_id before directory authority is used.
// Single-mode KyIdentity omits it; that mode retains its existing directory behavior.
func DirectoryOrg(body []byte, tenancy config.TenancyConfig) (string, error) {
	if !tenancy.IsMultiTenant() {
		return "", nil
	}
	var payload struct {
		OrgID string `json:"org_id"`
	}
	if json.Unmarshal(body, &payload) != nil || !config.IsCanonicalUUID(payload.OrgID) {
		return "", ErrSyncMalformed
	}
	return payload.OrgID, nil
}

// ErrLogoutUnchecked says a logout token could not be checked with the keys read so far. It says
// nothing about the token: read the keys (ReadLogoutKeys), check again, else ask for it again later.
var ErrLogoutUnchecked = errors.New("logout token could not be checked")

// logoutKeys is what logout tokens are checked with: KyIdentity's discovery and keys as last read.
type logoutKeys struct {
	mu    sync.Mutex
	flow  *oauthFlow    // from the last successful read, nil before it; not changed afterwards
	read  time.Time     // when that read began
	tried time.Time     // when the last read began, successful or not
	done  chan struct{} // closed when the running read ends, nil without one
}

// ReadLogoutKeys reads KyIdentity's discovery and keys for VerifyLogout. One read runs at a time and
// callers share it. None begins sooner than interval after the one before it, so tokens that name
// invented keys cannot cause a read each.
func (k *KyIdentityClient) ReadLogoutKeys(ctx context.Context, interval time.Duration) {
	l := &k.logoutKeys
	l.mu.Lock()
	if l.done == nil {
		if time.Since(l.tried) < interval {
			l.mu.Unlock()
			return
		}
		l.tried, l.done = time.Now(), make(chan struct{})
		go k.readLogoutKeys(context.WithoutCancel(ctx), l.tried, l.done)
	}
	done := l.done
	l.mu.Unlock()
	select {
	case <-done:
	case <-ctx.Done():
	}
}

func (k *KyIdentityClient) readLogoutKeys(ctx context.Context, began time.Time, done chan struct{}) {
	ctx, cancel := context.WithTimeout(ctx, idpTimeout)
	defer cancel()
	// k.flow is set once, in NewKyIdentityClient, also for a managed setup (issuer and client ID
	// from config.Installer); currentFlow only reads the secret file anew, which a logout doesn't need.
	flow := newOAuthFlow(k.flow.issuer, k.flow.clientID, "")
	_, err := flow.getProvider(ctx)
	if err == nil {
		flow.keys.cachedKeys, err = flow.keys.fetchKeys(ctx)
		flow.keys.fixed = true
	}
	if err == nil && !flow.keys.usable() {
		err = errors.New("no usable signing key among them")
	}
	if err != nil {
		log.Printf("[SSO] KyIdentity's signing keys could not be read for a logout: %v", err)
	}
	l := &k.logoutKeys
	l.mu.Lock()
	defer l.mu.Unlock()
	if err == nil {
		l.flow, l.read = flow, began
	}
	l.done = nil
	close(done)
}

// logoutVerifier returns the verifier for a token signed with alg and kid that arrived at arrived.
// Only keys read since then can say that no such key exists: it may be newer than those read before.
func (k *KyIdentityClient) logoutVerifier(alg, kid string, arrived time.Time) (*oidc.IDTokenVerifier, error) {
	k.logoutKeys.mu.Lock()
	flow, read := k.logoutKeys.flow, k.logoutKeys.read
	k.logoutKeys.mu.Unlock()
	if flow != nil && time.Since(read) < maxJWKSCacheTTL && flow.keys.has(alg, kid) {
		return flow.verifier, nil
	}
	if flow != nil && !read.Before(arrived) {
		return nil, ErrInvalidIDToken
	}
	return nil, ErrLogoutUnchecked
}

// VerifyLogout checks a token that arrived at arrived with the keys already read; it never waits for
// KyIdentity. ErrLogoutUnchecked is no answer about the token, any other error is an invalid token.
func (k *KyIdentityClient) VerifyLogout(ctx context.Context, raw string, arrived time.Time) (*LogoutClaims, error) {
	parts := strings.Split(raw, ".")
	if len(parts) != 3 {
		return nil, ErrInvalidIDToken
	}
	headerBytes, err := base64.RawURLEncoding.DecodeString(parts[0])
	var header struct {
		Type  string `json:"typ"`
		Alg   string `json:"alg"`
		KeyID string `json:"kid"`
	}
	if err != nil || json.Unmarshal(headerBytes, &header) != nil || header.Type != "logout+jwt" ||
		header.KeyID == "" || !allowedOIDCSigningAlgs[header.Alg] {
		return nil, ErrInvalidIDToken
	}
	verifier, err := k.logoutVerifier(header.Alg, header.KeyID, arrived)
	if err != nil {
		return nil, err
	}
	token, err := verifier.Verify(ctx, raw)
	if err != nil {
		return nil, err
	}
	// coreos verifies the signature/issuer/audience/expiry; the security-event profile
	// additionally requires an explicit type, event, bounded iat/exp and no login claims.
	var fields map[string]json.RawMessage
	if err := token.Claims(&fields); err != nil {
		return nil, err
	}
	if _, present := fields["nonce"]; present {
		return nil, ErrInvalidIDToken
	}
	if _, present := fields["token_use"]; present {
		return nil, ErrInvalidIDToken
	}
	var claims LogoutClaims
	if err := token.Claims(&claims); err != nil {
		return nil, ErrInvalidIDToken
	}
	now := time.Now().Unix()
	if claims.Subject == "" || len(claims.Subject) > 256 || claims.JTI == "" || len(claims.JTI) > 256 || len(claims.SID) > 256 ||
		claims.IssuedAt <= 0 || claims.IssuedAt > now || claims.IssuedAt < now-120 || claims.ExpiresAt <= now ||
		claims.ExpiresAt <= claims.IssuedAt || claims.ExpiresAt-claims.IssuedAt > 120 {
		return nil, ErrInvalidIDToken
	}
	if sid, present := fields["sid"]; present && (string(sid) == "null" || claims.SID == "") {
		return nil, ErrInvalidIDToken
	}
	var event map[string]json.RawMessage
	if json.Unmarshal(claims.Events[logoutEvent], &event) != nil || event == nil {
		return nil, ErrInvalidIDToken
	}
	if k.tenancy.IsMultiTenant() && !config.IsCanonicalUUID(claims.OrgID) {
		return nil, ErrSyncMalformed
	}
	if !k.tenancy.IsMultiTenant() {
		if _, present := fields["org_id"]; present {
			return nil, errors.New("unexpected organization claim")
		}
	}
	claims.Restored = claims.Reason == LogoutSignInAgain && string(fields["ky_restored"]) == "true"
	return &claims, nil
}
