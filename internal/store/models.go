package store

import (
	"time"
)

// UserPaused is the status of a person KyIdentity turned the app off for, through no act of their
// own: refused everywhere as org_not_active, with nothing revoked. Every check for "active"
// refuses it too.
const UserPaused = "paused"

// User represents an identity within the system.
type User struct {
	ID                 string     `json:"id"`
	Username           string     `json:"username"`
	Email              string     `json:"email"`
	DisplayName        string     `json:"display_name"`
	PasswordHash       string     `json:"-"`            // Never serialized to JSON
	Role               string     `json:"role"`         // "admin", "user", "manager"
	Status             string     `json:"status"`       // "active", "suspended", "inactive", UserPaused
	SSOProvider        string     `json:"sso_provider"` // "local", "kyidentity", "scim"
	SSOSubject         string     `json:"sso_subject,omitempty"`
	OrgID              string     `json:"org_id,omitempty"`
	TOTPSecretEnc      string     `json:"-"` // AES-256-GCM encrypted
	TOTPEnabled        bool       `json:"totp_enabled"`
	TOTPLastCounter    int64      `json:"-"` // last RFC 6238 counter accepted; refuses replay inside the skew window
	RecoveryCodesHash  string     `json:"-"` // JSON array of sha256 hashes
	PushDeviceID       string     `json:"push_device_id,omitempty"`
	MustChangePassword bool       `json:"must_change_password"`
	CreatedAt          time.Time  `json:"created_at"`
	UpdatedAt          time.Time  `json:"updated_at"`
	LastLoginAt        *time.Time `json:"last_login_at,omitempty"`
}

// Session represents an active authenticated user session.
// SSOSession is the verified IdP binding, inherited unchanged by paired devices.
// Generation is the shared revocation generation read before code exchange.
type SSOSession struct {
	Issuer     string `json:"-"`
	SID        string `json:"-"`
	IssuedAt   int64  `json:"-"`
	Generation int64  `json:"-"`
	// ExportOnly marks a session that reaches only auth.ExportRoutes. No other session derives from
	// it. It is stored as the token hash's ExportSessionPrefix, not in a column.
	ExportOnly bool `json:"-"`
	// Role is the role this sign-in gives the person (CreateSession); "" leaves the stored one.
	Role string `json:"-"`
}

// ExportSessionPrefix starts Session.TokenHash of every export-only session and of no other.
const ExportSessionPrefix = "export:"

// Session kinds distinguish browser cookie sessions from native Bearer sessions.
// Pre-migration rows have an empty SessionKind until first authenticated use.
const (
	SessionKindWeb    = "web"
	SessionKindNative = "native"
)

type Session struct {
	SSOSession
	// KeyringState is what the callback recorded about the keyring handoff: 0 none, 1 expected
	// (the ID token carried keyring_handoff), 2 declined (a keyring flow whose token had none).
	KeyringState int `json:"-"`
	// RoleChanged is set by CreateSession when Role was another one than stored: everything else
	// the person was signed in with has ended.
	RoleChanged bool   `json:"-"`
	TokenHash   string `json:"token_hash"`
	UserID      string `json:"user_id"`
	UserAgent   string `json:"user_agent"`
	IPAddress   string `json:"ip_address"`
	// CreatedAt is when the credentials behind this session were verified. Step-up reads it,
	// so a session derived by pairing carries its parent's time, never a fresh one.
	CreatedAt time.Time `json:"created_at"`
	ExpiresAt time.Time `json:"expires_at"`
	// HardExpiresAt is the non-sliding absolute cap for hosted sessions (zero when fixed/single-tenant).
	HardExpiresAt time.Time `json:"-"`
	// IdleTTL is the sliding idle window for hosted sessions (zero when non-sliding).
	IdleTTL time.Duration `json:"-"`
	// LastActiveAt records the most recent authenticated request (or migration baseline) for sliding sessions.
	LastActiveAt *time.Time `json:"-"`
	// SessionKind records SessionKindWeb or SessionKindNative (empty for pre-migration rows).
	SessionKind string `json:"-"`
	// SignIn names the sign-in behind a browser session (random; empty before migration 93 and for
	// apps). A session that replaces another in the same browser keeps it. PriorEnded: something had
	// ended the session this browser held before that sign-in.
	SignIn     string `json:"-"`
	PriorEnded bool   `json:"-"`
	// Before is the token hash of the session cookie a browser signs in with (CreateSession), and
	// Replaced the same once that session, live and of the same person, gave way to this one.
	Before   string `json:"-"`
	Replaced string `json:"-"`
}

// EffectiveHardExpiry returns the session's non-sliding absolute ceiling: HardExpiresAt
// when set on a hosted session, otherwise ExpiresAt.
func (s *Session) EffectiveHardExpiry() time.Time {
	if !s.HardExpiresAt.IsZero() {
		return s.HardExpiresAt.UTC()
	}
	return s.ExpiresAt.UTC()
}

type MFAChallenge struct {
	TokenHash string
	UserID    string
	ExpiresAt time.Time
}

// DevicePairing represents a 90-second ephemeral session to link mobile/PWA wrappers.
type DevicePairing struct {
	SSOSession
	// Secret and PushToken never serialise: this record is reached by unauthenticated
	// pair/verify and pair/poll callers. A handler that must return one needs its own type.
	Secret     string    `json:"-"` // Ephemeral secret for exchange
	UserID     string    `json:"user_id,omitempty"`
	DeviceName string    `json:"device_name,omitempty"`
	Platform   string    `json:"platform,omitempty"` // "android", "ios", "pwa", "desktop"
	PushToken  string    `json:"-"`
	Status     string    `json:"status"` // "pending", "approved", "consumed", "expired"
	CreatedAt  time.Time `json:"created_at"`
	// AuthenticatedAt is the initiating session's credential time, inherited by the paired session.
	AuthenticatedAt time.Time `json:"-"`
	// ParentHardExpiresAt carries the initiating session's absolute hard deadline so a paired
	// child session can never outlive its parent's hosted ceiling.
	ParentHardExpiresAt time.Time `json:"-"`
	ExpiresAt           time.Time `json:"expires_at"`
}

// Group represents a SCIM/RBAC user group.
type Group struct {
	ID          string    `json:"id"`
	DisplayName string    `json:"display_name"`
	ExternalID  string    `json:"external_id,omitempty"`
	Members     []string  `json:"members,omitempty"` // User IDs
	CreatedAt   time.Time `json:"created_at"`
	UpdatedAt   time.Time `json:"updated_at"`
}

// AuditRecord logs security and operational events with tamper-evident structure.
type AuditRecord struct {
	ID        int64     `json:"id"`
	UserID    string    `json:"user_id"`
	Action    string    `json:"action"` // e.g. "auth.login", "scim.user_created"
	Resource  string    `json:"resource"`
	Details   string    `json:"details,omitempty"`
	IPAddress string    `json:"ip_address"`
	CreatedAt time.Time `json:"created_at"`
}

// Setting represents a durable server-wide key-value configuration entry.
type Setting struct {
	Key       string    `json:"key"`
	Value     string    `json:"value"`
	UpdatedAt time.Time `json:"updated_at"`
}

// Agent token states: an active bearer token, revoked by an admin, or expired unused.
const (
	AgentTokenActive  = "active"
	AgentTokenRevoked = "revoked"
	AgentTokenExpired = "expired"
)

// Agent is a native chat bot/agent account backed by a users row (Role="bot", SSOProvider="bot")
// and owned by an active human user (OwnerUserID). Its bearer token (kybot_<hex>) is shown once
// at creation/rotation; only its SHA-256 hex digest is persisted in TokenHash.
type Agent struct {
	ID            string     `json:"id"`
	UserID        string     `json:"user_id"`
	Username      string     `json:"username"`
	DisplayName   string     `json:"display_name"`
	OwnerUserID   string     `json:"owner_user_id"`
	TokenHash     string     `json:"-"`
	TokenState    string     `json:"token_state"`
	TokenRevision int64      `json:"-"`
	LastUsedAt    *time.Time `json:"last_used_at,omitempty"`
	ExpiresAt     *time.Time `json:"expires_at,omitempty"`
	CreatedBy     string     `json:"created_by"`
	CreatedAt     time.Time  `json:"created_at"`

	// SessionHash and SignedInAt are AgentIssuer's of CreatedBy, for CreateAgent only.
	SessionHash string `json:"-"`
	SignedInAt  int64  `json:"-"`
}
