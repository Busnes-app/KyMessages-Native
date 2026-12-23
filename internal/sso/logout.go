package sso

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/Busnes-app/ky_server_base/internal/config"
)

const logoutEvent = "http://schemas.openid.net/event/backchannel-logout"

// LogoutOrgNotActive is KyIdentity's ky_reason for a logout caused by the organization
// (suspended, deletion scheduled, app turned off for it), not by the person or their account.
const LogoutOrgNotActive = "org_not_active"

// LogoutSignInAgain is KyIdentity's ky_reason for a logout nobody asked for (KyIdentity was
// restored from a backup): the session ends as expired, not as revoked.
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
	// Reason is absent for a sign-out, a disabled or removed account and a deleted organization.
	// Such a logout can follow one with a reason for the same sid (a new jti).
	Reason string `json:"ky_reason"`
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

// ErrLogoutUnchecked says a logout token could not be checked, because KyIdentity's discovery or
// keys (or the client secret file) could not be read. It says nothing about the token.
var ErrLogoutUnchecked = errors.New("logout token could not be checked")

// VerifyLogout returns ErrLogoutUnchecked for an outage; any other error is an invalid token.
func (k *KyIdentityClient) VerifyLogout(ctx context.Context, raw string) (*LogoutClaims, error) {
	flow, err := k.currentFlow(ctx)
	if err != nil {
		return nil, fmt.Errorf("%w: %w", ErrLogoutUnchecked, err)
	}
	if _, err := flow.getProvider(ctx); err != nil {
		return nil, fmt.Errorf("%w: %w", ErrLogoutUnchecked, err)
	}
	// coreos/go-oidc keeps only the text of a key set's error, so a failed read is noted here.
	var keysErr error
	token, err := flow.verifier.Verify(context.WithValue(idpContext(ctx), keysErrKey{}, &keysErr), raw)
	if keysErr != nil {
		return nil, fmt.Errorf("%w: %w", ErrLogoutUnchecked, keysErr)
	}
	if err != nil {
		return nil, err
	}
	// coreos verifies the signature/issuer/audience/expiry; the security-event profile
	// additionally requires an explicit type, event, bounded iat/exp and no login claims.
	parts := strings.Split(raw, ".")
	if len(parts) != 3 {
		return nil, ErrInvalidIDToken
	}
	headerBytes, err := base64.RawURLEncoding.DecodeString(parts[0])
	var header struct {
		Type string `json:"typ"`
	}
	if err != nil || json.Unmarshal(headerBytes, &header) != nil || header.Type != "logout+jwt" {
		return nil, ErrInvalidIDToken
	}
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
	return &claims, nil
}
