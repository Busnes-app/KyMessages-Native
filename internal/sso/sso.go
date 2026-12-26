package sso

import (
	"errors"
	"time"
)

var (
	ErrInvalidState     = errors.New("invalid or expired SSO state")
	ErrInvalidIDToken   = errors.New("invalid ID token")
	ErrProviderDisabled = errors.New("SSO provider is not enabled")
)

// IdentityClaims holds the unified identity extracted from any SSO provider.
type IdentityClaims struct {
	SessionID         string
	IssuedAt          int64
	Issuer            string `json:"-"`
	Subject           string `json:"sub"`
	OrgID             string `json:"org_id,omitempty"`
	OrgName           string `json:"org_name,omitempty"`
	Email             string `json:"email"`
	Name              string `json:"name"`
	PreferredUsername string `json:"preferred_username"`
	Role              string `json:"role,omitempty"`
	// Roles are the person's roles in this app (the roles claim), which decide on hosted servers.
	Roles []string `json:"-"`
	// ExportOnly is KyIdentity's export_only claim: the person may only take their data out.
	ExportOnly bool   `json:"-"`
	Provider   string `json:"provider"` // "kyidentity"
	// AuthenticatedAt is the signed auth_time, or zero when absent or implausible. The IdP
	// may reuse an old login, so only this, never the callback time, says how fresh it is.
	AuthenticatedAt time.Time `json:"-"`
	// KeyringHandoff is true when the ID token carries KyIdentity's keyring_handoff claim (an
	// authorization that carried keyring_pk); KeyringOrgID is that claim's org_id.
	KeyringHandoff bool   `json:"-"`
	KeyringOrgID   string `json:"-"`
	// ClientID is the OAuth client this sign-in used (the ID token's audience).
	ClientID string `json:"-"`
}

// SSOState represents ephemeral state held during OAuth/OIDC authorization flow.
type SSOState struct {
	State        string    `json:"state"`
	Verifier     string    `json:"verifier"`
	Provider     string    `json:"provider"`
	RedirectBack string    `json:"redirect_back"`
	CreatedAt    time.Time `json:"created_at"`
}
