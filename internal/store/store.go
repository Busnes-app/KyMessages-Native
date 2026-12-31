package store

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/Busnes-app/ky-primitives/applysetup"
	"github.com/Busnes-app/ky_server_base/internal/blobs"
)

var (
	ErrCallOwnerLost      = errors.New("call room owner is unavailable")
	ErrCallStateStale     = errors.New("call epoch is stale")
	ErrCallCleanupPending = errors.New("call cleanup is pending")
	ErrNotFound           = errors.New("record not found")
	ErrSharingOff         = errors.New("status sharing is off")
	// ErrE2EEKeyMismatch: an upload names an existing device with different identity keys.
	ErrE2EEKeyMismatch = errors.New("device keys do not match the registered device")
	// ErrE2EETooManyKeys: an upload would leave a device holding more one-time keys than allowed.
	ErrE2EETooManyKeys = errors.New("too many one-time keys for this device")
	// ErrE2EEVersion: a write names a master key, pin set or backup version that is not current.
	ErrE2EEVersion   = errors.New("encryption identity version is not current")
	ErrAlreadyExists = errors.New("record already exists")
	// ErrUsernameTaken: another account holds the username (exact case, as the column is unique).
	ErrUsernameTaken     = fmt.Errorf("username is taken: %w", ErrAlreadyExists)
	ErrSessionExpired    = errors.New("session expired")
	ErrAgentTokenEnded   = errors.New("the sign-in with which the agent's owner issues this token has ended")
	ErrSessionRevoked    = fmt.Errorf("session revoked: %w", ErrNotFound)
	ErrAgentTokenExpired = errors.New("agent token expired")
	ErrNativeFlowQuota   = errors.New("native flow quota exceeded")
	ErrPairingExpired    = errors.New("pairing session expired")
	ErrRoomClosed        = errors.New("room is closed")
	// ErrNotRoomModerator: the acting user no longer moderates the room when the change commits.
	ErrNotRoomModerator  = errors.New("room moderator role required")
	ErrReplyNotFound     = errors.New("reply target is not a message in this room")
	ErrAttachmentInvalid = errors.New("attachment not found, not owned by sender, or already attached")
	// ErrAttachmentNotCommitted marks an upload failure before commit was attempted.
	ErrAttachmentNotCommitted = errors.New("attachment commit was not attempted")
	ErrErasureOrgMismatch     = errors.New("erasure org mismatch")
	ErrSubjectErased          = errors.New("subject erased")
	// ErrSubjectHasAccount: the person got their account after the caller looked for it. Nothing was
	// written; look again.
	ErrSubjectHasAccount              = errors.New("the person has an account by now")
	ErrAttachmentUploadQuotaExceeded  = errors.New("organization upload quota exceeded")
	ErrAttachmentTenantQuotaExceeded  = errors.New("workspace attachment storage quota exceeded")
	ErrAttachmentPendingQuotaExceeded = errors.New("pending attachment quota exceeded")
	// ErrPoolFull: the write would pass the org's storage-pool grant.
	ErrPoolFull = errors.New("org storage pool grant exceeded")
	// ErrPoolUnavailable: the org holds no unexpired storage-pool grant.
	ErrPoolUnavailable = errors.New("org storage pool grant unknown or expired")
	ErrForbidden       = errors.New("forbidden")
	ErrMessageChanged  = errors.New("the message was edited meanwhile")
	// ErrMailboxFull: a sender's unread to-device mail for one device is at its cap.
	ErrMailboxFull = errors.New("mailbox full")
	// ErrMeetingExpired indicates that the final invitation window has ended.
	ErrMeetingExpired = errors.New("meeting window has ended")

	// ErrMeetingGuestLimitReached: a meeting already holds the maximum number of active guest links.
	ErrMeetingGuestLimitReached = errors.New("meeting active guest link limit reached")

	// ErrMeetingGuestsOff: the org/install outside-meeting-guest switch is off.
	ErrMeetingGuestsOff = errors.New("external meeting guests are disabled")
)

// Store defines the unified storage contract implemented across SQLite, PostgreSQL, and MySQL.
type Store interface {
	ApplyInstaller(context.Context, applysetup.Common, bool) (applysetup.Report, error)
	InstallerIdentity(context.Context, string, string) (bool, bool, error)
	InstallerUserAllowed(context.Context, *User) (bool, error)
	ApplyInstallerDirectory(ctx context.Context, issuer, subject, event, version, digest string, active, paused, administrator bool, orgID string, until int64) (userID string, again bool, err error)

	Users() UserStore
	Sessions() SessionStore
	Devices() DeviceStore
	Groups() GroupStore
	Audit() AuditStore
	Settings() SettingsStore
	Agents() AgentStore
	Chat() ChatStore
	SuiteReplay() SuiteReplayStore
	Presence() PresenceStore
	E2EE() E2EEStore

	// Notify emits a PostgreSQL NOTIFY on channel with payload (no-op on SQLite).
	Notify(ctx context.Context, channel, payload string) error

	InvalidateRestoredGrants(context.Context) error
	ResumePoolReports(context.Context) error
	// AcquireLease takes or renews a background job's lease (multi mode); see leases.go.
	AcquireLease(ctx context.Context, name, holder string, ttl time.Duration) (bool, error)
	ReleaseLease(ctx context.Context, name, holder string) error
	// AcquireLeases and ReleaseLeases do the same for many leases in one statement (storage
	// reports take one lease per org), and wait for no row another transaction has locked.
	AcquireLeases(ctx context.Context, leases []Lease, ttl time.Duration) (held []string, err error)
	ReleaseLeases(ctx context.Context, leases []Lease) error
	// Multi mode's shared limits, spent proof-of-work and lobby sessions (shared_limits.go,
	// guest_sessions.go). Single mode keeps them in process memory.
	BumpAttempt(ctx context.Context, key string, window time.Duration) (int64, error)
	AttemptState(ctx context.Context, key string) (int64, time.Duration, error)
	SpendPoW(ctx context.Context, signature string, expiresAtUnix int64) (bool, error)
	PruneShared(ctx context.Context, keepIdleGuests bool) error
	GuestSessions() *GuestSessionStore
	Driver() string
	Ping(ctx context.Context) error
	// Reachable is Ping for a probe: ErrPoolBusy when it only waited for a free connection.
	Reachable(ctx context.Context) error
	Close() error
}

// E2EEDeviceRef identifies one device belonging to a user.
type E2EEDeviceRef struct {
	UserID   string
	DeviceID string
}

// E2EEStore is the end-to-end encryption key server: public device keys, claim-once one-time
// keys and the to-device mailbox. It holds no private key and no plaintext.
type E2EEStore interface {
	// UpsertDevice registers a device, or accepts an identical re-upload; ErrE2EEKeyMismatch
	// when the device exists with other keys or in another tenant.
	UpsertDevice(ctx context.Context, d *E2EEDevice) error
	GetDevice(ctx context.Context, userID, deviceID string) (*E2EEDevice, error)
	// GetDevices loads the named devices belonging to tenantID in a single query; unknown or
	// cross-tenant devices are omitted.
	GetDevices(ctx context.Context, tenantID string, refs []E2EEDeviceRef) (map[E2EEDeviceRef]*E2EEDevice, error)
	// ListDevices returns userIDs' devices in tenantID only.
	ListDevices(ctx context.Context, tenantID string, userIDs []string) ([]E2EEDevice, error)
	// DeleteDevice removes the device with its one-time keys and mail. ErrNotFound if absent.
	DeleteDevice(ctx context.Context, userID, deviceID string) error
	// AddOneTimeKeys stores keys; a fallback key retires the device's previous one, and a key
	// ID already stored (live or retired) keeps its first value. If the device would then hold more than max
	// one-time keys it stores nothing and returns ErrE2EETooManyKeys; a retried upload of keys
	// already stored adds none, so it never trips the cap.
	AddOneTimeKeys(ctx context.Context, userID, deviceID string, keys []E2EEOneTimeKey, max int) error
	CountOneTimeKeys(ctx context.Context, userID, deviceID string) (int, error)
	// HasFallbackKey reports whether the device has a live fallback key (restore retires it).
	HasFallbackKey(ctx context.Context, userID, deviceID string) (bool, error)
	// ClaimOneTimeKey retires and returns one one-time key, never the same key twice across
	// replicas; with none left it returns the fallback key without removing it, or ErrNotFound.
	ClaimOneTimeKey(ctx context.Context, userID, deviceID string) (*E2EEOneTimeKey, error)
	// FallbackKey returns the device's live fallback key and takes nothing, or ErrNotFound.
	FallbackKey(ctx context.Context, userID, deviceID string) (*E2EEOneTimeKey, error)
	SendToDevice(ctx context.Context, msgs []E2EEToDevice) error
	// SendToDeviceCapped is SendToDevice that refuses the whole batch with ErrMailboxFull when
	// any sender would hold more than maxCount unread messages, or maxBytes of content, for one
	// recipient device. The check and the insert are one transaction, serialized per sender and
	// device across replicas.
	SendToDeviceCapped(ctx context.Context, msgs []E2EEToDevice, maxCount int, maxBytes int64) error
	// ToDevice reads a device's oldest unacknowledged mail with an ID above after. Keep after
	// within one read: on PostgreSQL IDs are assigned at insert, not commit, so a row with a
	// lower ID can appear later, and a stored cursor would skip it.
	ToDevice(ctx context.Context, userID, deviceID string, after int64, limit int) ([]E2EEToDevice, error)
	// AckToDevice deletes exactly the named messages of a device, never one it was not shown.
	AckToDevice(ctx context.Context, userID, deviceID string, ids []int64) error
	PruneToDevice(ctx context.Context, before time.Time) error

	// GetMasterKey reads a user's master key record; ErrNotFound when there is none.
	GetMasterKey(ctx context.Context, userID string) (*E2EEMasterKey, error)
	// GetOwnMasterKey is GetMasterKey with LastRestore in one read; the restore also with ErrNotFound.
	GetOwnMasterKey(ctx context.Context, userID string) (*E2EEMasterKey, int64, error)
	// ListMasterKeys returns userIDs' master keys in tenantID only, with their public fields
	// alone (key, self-binding, version, device list): never the wraps or the pin set.
	ListMasterKeys(ctx context.Context, tenantID string, userIDs []string) ([]E2EEMasterKey, error)
	// PutMasterKey stores m as version expected+1 when the stored version is expected (0: none),
	// else ErrE2EEVersion. Replacing a master key deletes its key backup and pin set and every
	// device cross-signature it made, in the same transaction.
	PutMasterKey(ctx context.Context, m *E2EEMasterKey, expected int64) error
	// SignDevice stores a device's cross-signature by master key version once proof accepts it
	// against that version's master key and the device row, both read in the write's
	// transaction; ErrE2EEVersion when version is not current in tenantID, ErrNotFound when
	// there is no such device there. xwingKey is the device's X-Wing key the signature covers
	// ("" for a v2 signature): once set it never changes and a v2 signature is refused
	// (ErrE2EEKeyMismatch), so a device signed with its key is never signed without it again.
	SignDevice(ctx context.Context, tenantID, userID, deviceID string, version int64, signature, xwingKey string, proof func(masterKey string, d *E2EEDevice) error) error
	// PutPins stores the user's sealed pin set as counter (above expected) under master key version,
	// while the stored one is expected, once proof accepts the write against that version's master
	// key (all in one transaction).
	PutPins(ctx context.Context, tenantID, userID string, version, expected, counter int64, pins string, proof Proof) error
	// LastRestore names the last restore of this database from a backup, 0 for none: a number that
	// only says whether it is still the same one.
	LastRestore(ctx context.Context) (int64, error)
	// ReserveDeviceList reserves the device list's next epoch under version, while it is at epoch
	// expected, for the list whose digest is given, until now+ttl, and answers that epoch. The
	// same digest keeps its epoch (an honest retry, also after a lapse); a different one gets an
	// epoch above every one granted before, so two proposals are never signable at one epoch.
	// proof checks the reservation's master-key signature against that version's master key,
	// read and locked in the same transaction (its error is returned as is). ErrE2EEVersion
	// unless the list is at expected and no other live reservation holds it; then Until is the
	// holder's lapse (zero when the list moved on).
	ReserveDeviceList(ctx context.Context, tenantID, userID string, version, expected int64, digest string, now time.Time, ttl time.Duration, proof Proof) (E2EEReservation, error)
	// PutDeviceList stores the master-signed device list at epoch under version, once proof
	// accepts it against that version's master key and a reservation names its digest and epoch,
	// live at now() read after the master row is locked, while the list is at expected (all in
	// one transaction); ErrE2EEVersion otherwise.
	PutDeviceList(ctx context.Context, tenantID, userID string, version, expected, epoch int64, list, digest, signature string, now func() time.Time, proof Proof) error
	// PutKeptDeviceList stores a list that was signed and stored before and that a restore lost, as a
	// device kept it: without a reservation, only above the stored list's epoch and once proof accepts
	// it. It ends a reservation another device holds. ErrE2EEVersion when the stored list is as new.
	PutKeptDeviceList(ctx context.Context, tenantID, userID string, version, epoch int64, list, signature string, proof Proof) error
	// PutBackupSessions adds sealed sessions to backup version and generation once proof
	// accepts the batch against that version's master key: a session already stored is replaced
	// only by a copy with a lower first index; either is stored only within maxSessions and
	// maxBytes of sealed text (the result lists the others as Refused). ErrE2EEVersion when
	// version or generation is not current in tenantID.
	PutBackupSessions(ctx context.Context, tenantID, userID string, version, generation int64, sessions []E2EEBackupSession, maxSessions int, maxBytes int64, proof Proof) (E2EEBackupResult, error)
	// ListBackupSessions pages backup version in bytewise (room, sender key, session) order
	// after the cursor.
	ListBackupSessions(ctx context.Context, tenantID, userID string, version int64, after E2EEBackupCursor, limit int) ([]E2EEBackupSession, error)
	// DeletePairingUnsealed cancels a pairing only while no keys were sealed to it, so a sender
	// whose seal answer was lost cannot destroy keys it already transmitted.
	DeletePairingUnsealed(ctx context.Context, tenantID, userID, id string) error
	// DeleteBackup removes every session of backup version and bumps its generation, so no
	// write signed before it lands after; it returns the new generation. ErrE2EEVersion when
	// version is not current.
	DeleteBackup(ctx context.Context, tenantID, userID string, version int64) (int64, error)

	// CreatePairing opens a QR pairing, cancelling the user's other pairings, only while
	// p.MasterVersion is the user's identity version and the initiator is cross-signed by it and
	// on the user's signed device list, if there is one (ErrE2EEVersion otherwise).
	CreatePairing(ctx context.Context, p *E2EEPairing) error
	// GetPairing reads an unexpired pairing of the user in the tenant, else ErrNotFound.
	GetPairing(ctx context.Context, tenantID, userID, id string, now time.Time) (*E2EEPairing, error)
	// JoinPairing records the new device and its ephemeral key, once; ErrNotFound otherwise.
	JoinPairing(ctx context.Context, tenantID, userID, id, newDevice, ephemeralKey string, now time.Time) error
	// SealPairing stores the sealed keys from the initiator, once, after a join; ErrE2EEVersion
	// when the initiator is no longer what CreatePairing asks for.
	SealPairing(ctx context.Context, tenantID, userID, id, initiator, sealed string, now time.Time) error
	// ConsumePairing deletes a sealed pairing for its new device and returns it, exactly once.
	ConsumePairing(ctx context.Context, tenantID, userID, id, newDevice string, now time.Time) (*E2EEPairing, error)
	DeletePairing(ctx context.Context, tenantID, userID, id string) error
	PrunePairings(ctx context.Context, now time.Time) error

	// ListBotDevices reads the owner-signed device lists of the named bots in tenantID.
	ListBotDevices(ctx context.Context, tenantID string, botIDs []string) ([]E2EEBotDevices, error)
	// PutBotDevices stores b at b.Epoch once proof accepts it against the owner's master key at
	// b.OwnerVersion (read and locked in the same transaction), while the bot's list is at epoch
	// expected; ErrE2EEVersion otherwise. expected 0 writes a first list or replaces one another
	// owner identity (owner or version) signed; within one identity the epoch only rises.
	PutBotDevices(ctx context.Context, b *E2EEBotDevices, expected int64, proof Proof) error
	// DeleteUserDevices removes every device of userID, with its keys and mail.
	DeleteUserDevices(ctx context.Context, userID string) error
}

// E2EEBotDevices is the device list a bot's owner signed with their master key (E4): Devices is
// the JSON array of {device_id, curve25519, ed25519}, sorted by device ID.
type E2EEBotDevices struct {
	TenantID, BotUserID, OwnerUserID string
	OwnerVersion, Epoch              int64
	Devices, Signature               string
	UpdatedAt                        time.Time
}

// E2EEMasterKey is a user's encryption identity: the hybrid master public key and its
// self-binding, the X-Wing backup public key the master key signed, the recovery-key wraps of
// both private seeds and the sealed pin set. Signatures and keys are JSON or base64 as the API
// validated them; the server cannot open the wraps or the pins.
type E2EEMasterKey struct {
	TenantID, UserID               string
	Version                        int64
	MasterKey, SelfSignature       string
	BackupKey, BackupSignature     string
	RecoveryMaster, RecoveryBackup string
	PinsCounter                    int64
	Pins                           string
	// DeviceList is the JSON array of device IDs the master key signed at DeviceListEpoch.
	DeviceList, DeviceListSignature string
	DeviceListEpoch                 int64
	// BackupGeneration is bumped by each backup deletion.
	BackupGeneration int64
	UpdatedAt        time.Time
}

// E2EEBackupSession is one Megolm session sealed to the user's X-Wing backup key.
type E2EEBackupSession struct {
	RoomID, SenderKey, SessionID string
	FirstIndex                   int64
	Sealed                       string
}

// E2EEBackupResult says what a backup write did: Stored new rows and better copies, Kept rows
// already as good, and Refused the indexes of entries that did not fit the caps.
type E2EEBackupResult struct {
	Stored, Kept int
	Refused      []int
}

// E2EEReservation is a device list reservation: the epoch it may sign and when it lapses.
type E2EEReservation struct {
	Epoch int64
	Until time.Time
}

// E2EEBackupCursor is the last (room, sender key, session) a backup page ended on.
type E2EEBackupCursor struct {
	RoomID, SenderKey, SessionID string
}

// E2EEPairing is a QR verification in progress, between two devices of one user.
type E2EEPairing struct {
	ID, TenantID, UserID       string
	InitiatorDevice, NewDevice string
	MasterVersion              int64
	EphemeralKey, Sealed       string
	ExpiresAt                  time.Time
}

// E2EEDevice is one device's public identity keys and its self-signature over them, and
// the master key's cross-signature (empty until the device is verified) with its version.
type E2EEDevice struct {
	TenantID, UserID, DeviceID string
	Curve25519, Ed25519        string
	Signature                  string
	MasterSignature            string
	MasterVersion              int64
	// XWingKey is the device's X-Wing public key (E7), set once with a kymessages.device.v3
	// cross-signature and never changed.
	XWingKey  string
	CreatedAt time.Time
}

// E2EEOneTimeKey is one public Curve25519 key the device signed.
type E2EEOneTimeKey struct {
	KeyID, Key, Signature string
	Fallback              bool
}

// E2EEToDevice is one opaque message (an Olm ciphertext) for one device.
type E2EEToDevice struct {
	ID                                 int64
	TenantID                           string
	RecipientUserID, RecipientDeviceID string
	SenderUserID, SenderDeviceID       string
	// The sender device's self-signed public keys when it sent the mail.
	SenderCurve25519, SenderEd25519 string
	SenderSignature                 string
	SenderMasterSignature           string // its master cross-signature then, if verified
	SenderXWingKey                  string // the X-Wing key that cross-signature covers (E7)
	Type, Content                   string
	CreatedAt                       time.Time
}

// PresenceStore holds each user's suite status inputs, keyed by (tenant, user).
type PresenceStore interface {
	// Presence reads the rows of userIDs in tenantID; a user without one is absent from the map.
	Presence(ctx context.Context, tenantID string, userIDs []string) (map[string]Presence, error)
	// SetSharing turns sharing on or off; off clears every other input in the same write.
	SetSharing(ctx context.Context, tenantID, userID string, on bool) error
	// SetManual sets a manual status, or clears it with state "". ErrSharingOff while off.
	SetManual(ctx context.Context, tenantID, userID, state string, until time.Time) error
	// SetCalendar and SetOutOfOffice store a push unless its revision is older than the stored
	// one (PresenceStale) or sharing is off (PresenceSharingOff). A zero OOO period is off.
	SetCalendar(ctx context.Context, tenantID, userID string, revision int64, busy []BusyWindow) (PresenceOutcome, error)
	SetOutOfOffice(ctx context.Context, tenantID, userID string, revision int64, start, end time.Time) (PresenceOutcome, error)
}

// Presence is one user's stored status inputs. Zero times are unset.
type Presence struct {
	ShareOff            bool
	ManualState         string // available, busy, away or ""
	ManualUntil         time.Time
	OOOStart, OOOEnd    time.Time
	CalendarAt          time.Time // when the last calendar push was stored
	Busy                []BusyWindow
	CalendarRev, OOORev int64
}

// BusyWindow is one calendar busy block, [Start, End).
type BusyWindow struct {
	Start, End time.Time
}

// PresenceOutcome is what a calendar or out-of-office push did.
type PresenceOutcome string

const (
	PresenceApplied    PresenceOutcome = "applied"
	PresenceStale      PresenceOutcome = "stale"
	PresenceSharingOff PresenceOutcome = "sharing_off"
)

// SuiteReplayStore tracks verified suite syncauth event IDs in the primary database so
// replays are rejected across restarts and across replicas.
type SuiteReplayStore interface {
	// Record records eventID as seen if it has not been recorded yet. It returns fresh=true
	// when eventID was inserted for the first time and fresh=false when it already existed.
	Record(ctx context.Context, eventID string, nowUnix, expiresAtUnix int64) (fresh bool, err error)
	// Forget removes eventID so a failed transient request (5xx) can be retried.
	Forget(ctx context.Context, eventID string) error
	// Prune removes expired replay rows whose expires_at <= beforeUnix.
	Prune(ctx context.Context, beforeUnix int64) error
	// SweepDirectoryEvents forgets directory event IDs keepSeconds after it first saw them, except
	// those from up to the sender's last restore or the first sweep. more says that a batch was full.
	SweepDirectoryEvents(ctx context.Context, nowUnix, keepSeconds int64) (more bool, err error)
}

// DirectoryEvent identifies one signed directory delivery: the sender's event ID and the
// per-user revision it carries.
type DirectoryEvent struct {
	ID       string
	Revision int64
	// Until is the issue time, in Unix seconds, up to which it ends sign-ins, or 0 for all of them.
	// Only a two-step reset uses it: what the person signed in with later stays.
	Until int64
}

// TenancyModeSettingKey persists the database's tenancy mode ("single" or "multi") so an
// instance cannot silently flip modes across restarts. TenancyStaffOrgSettingKey locks
// KY_STAFF_ORG_ID once initialized in multi-tenant mode.
const (
	TenancyModeSettingKey     = "tenancy.mode"
	TenancyStaffOrgSettingKey = "tenancy.staff_org_id"
)

// UserFilter selects users by one exact attribute; the zero value matches everyone.
// Provider and OrgID, when set, also limit the result to that sso_provider / org_id.
type UserFilter struct {
	Field    UserField
	Value    string
	Provider string
	OrgID    string
}

type UserField int

const (
	UserFieldNone     UserField = iota
	UserFieldUsername           // case-insensitive
	UserFieldEmail              // case-insensitive
	UserFieldSubject            // exact sso_subject (SCIM externalId)
)

// UserStore defines repository operations for accounts.
type UserStore interface {
	CreateUser(ctx context.Context, u *User) error
	// CreateSSOUser creates the account of a first sign-in. It returns ErrNotFound when a logout or
	// directory event has ended that sign-in meanwhile or the person's org is not active, and
	// ErrSubjectHasAccount when the person has an account by now.
	CreateSSOUser(ctx context.Context, u *User, signIn SSOSession) error
	GetUserByID(ctx context.Context, id string) (*User, error)
	GetLocalUserByUsername(ctx context.Context, username string) (*User, error)
	GetUserByEmail(ctx context.Context, email string) (*User, error)
	GetUserBySSO(ctx context.Context, provider, subject string) (*User, error)
	UpdateUser(ctx context.Context, u *User) error
	// UpdateProfile writes username, email, display name, role and status only.
	UpdateProfile(ctx context.Context, u *User) error
	// UpdateProfileRevokingGrants is UpdateProfile that, when the write changes the stored role
	// or status, deletes the user's grants in the same transaction; it reports whether it did.
	UpdateProfileRevokingGrants(ctx context.Context, u *User) (bool, error)
	// Directory updates are ordered per SSO provider and subject by a record that outlives
	// the user. Each event ID is used once, whether or not it applied, until
	// SuiteReplayStore.SweepDirectoryEvents forgets it; an event applies only
	// when its revision is newer than the last applied one or is -1 (the sender's
	// post-restore resend), atomically with its write, and reports whether it applied.
	ApplyDirectoryProfile(ctx context.Context, u *User, ev DirectoryEvent) (applied, revoked bool, err error)
	// ResetDirectoryMFA also takes a person without an account (u.ID empty): sign-ins from issuer
	// that began before the reset then end without an account or session.
	ResetDirectoryMFA(ctx context.Context, u *User, issuer string, ev DirectoryEvent) (bool, error)
	// CreateDirectoryUser, FenceDirectorySubject and ResetDirectoryMFA without an account answer
	// ErrSubjectHasAccount, with nothing written, when the person has one by now.
	// In a deleted org CreateDirectoryUser records the event, creates nobody and reports false.
	CreateDirectoryUser(ctx context.Context, u *User, ev DirectoryEvent) (bool, error)
	// FenceDirectorySubject records an event that takes access from a person without an account. It
	// creates none, and ends sign-ins as ResetDirectoryMFA does.
	FenceDirectorySubject(ctx context.Context, u *User, issuer string, ev DirectoryEvent) (bool, error)
	// DeleteDirectoryUser deletes the account and ends sign-ins as ResetDirectoryMFA does.
	DeleteDirectoryUser(ctx context.Context, u *User, issuer string, ev DirectoryEvent) (bool, error)
	// DirectoryStatuses maps each subject of provider to its user's status, or to "deleted"
	// when the directory deleted it (an order row with no user). Of several rows for one
	// subject, a non-active status wins.
	DirectoryStatuses(ctx context.Context, provider string) (map[string]string, error)
	ResetAdminPassword(ctx context.Context, userID, newHash string) error
	CompletePasswordChange(ctx context.Context, userID, oldHash, newHash, ip string) error
	UpdateRecoveryCodes(ctx context.Context, userID, oldHashes, newHashes string) error
	// SpendTOTPCounter records counter as used. It returns ErrAlreadyExists when counter is
	// not greater than the stored one, which is how a replayed code inside the skew window fails.
	SpendTOTPCounter(ctx context.Context, userID string, counter int64) error
	// TOTP enrolment for local accounts: a pending secret, then enable (revoking every
	// session, MFA challenge and pairing) or disable. Each is ErrNotFound when the account
	// is not in the expected state.
	SetPendingTOTP(ctx context.Context, userID, secretEnc string) error
	EnableTOTP(ctx context.Context, userID, secretEnc, recoveryHashes, replaced string, next *Session) error
	DisableTOTP(ctx context.Context, userID string) error
	DeleteUser(ctx context.Context, id string) error
	ListUsers(ctx context.Context, offset, limit int, filter UserFilter) ([]*User, int, error)
	CountUsers(ctx context.Context) (int, error)
}

// SessionStore defines repository operations for active login sessions.
type SessionStore interface {
	SSOGeneration(ctx context.Context) (int64, error)
	// CheckSSOSignIn asks, without changing anything, what issuing the session would: ErrNotFound when
	// a logout or directory event has ended the sign-in, ErrSubjectErased for an erased person. userID
	// is "" without an account. It holds no lock: only issuing one decides.
	CheckSSOSignIn(ctx context.Context, userID, subject, orgID string, signIn SSOSession) error
	ApplySSOLogout(ctx context.Context, issuer, subject, orgID, sid, jti string, issuedAt int64) (string, []string, error)
	// EndExportSessions ends the export-only sessions a logout caused by the org names, as expired, and
	// refuses such a sign-in under way. It answers the logout's account: "" when there is none,
	// ErrNotFound when the subject belongs to another org.
	EndExportSessions(ctx context.Context, issuer, subject, orgID, sid string, issuedAt int64) (string, error)
	// ApplySSOSignInAgain is ApplySSOLogout with the sessions ended as expired, not as revoked.
	ApplySSOSignInAgain(ctx context.Context, issuer, subject, orgID, sid, jti string, issuedAt int64) (string, []string, error)
	// ApplySSORestored is ApplySSOSignInAgain after which a browser keeps its data too, as after a
	// session that ran out.
	ApplySSORestored(ctx context.Context, issuer, subject, orgID, sid, jti string, issuedAt int64) (string, []string, error)
	ApplySSOOrgPause(ctx context.Context, issuer, subject, orgID, sid, jti string, issuedAt int64) (string, []string, error)
	// SessionEndReason is what the browser whose cookie names an ended session is told: SessionEnded,
	// SessionRanOut, SessionRenewed or "".
	SessionEndReason(ctx context.Context, tokenHash string) (string, error)
	// ClearPriorEnded forgets Session.PriorEnded: the browser deleted what it stored before.
	ClearPriorEnded(ctx context.Context, tokenHash string) error
	CreateSession(ctx context.Context, s *Session, expectedPasswordHash string) error
	GetSession(ctx context.Context, tokenHash string) (*Session, error)
	// TouchSession slides a session's idle expiry forward (never past its hard cap) and records activity.
	TouchSession(ctx context.Context, tokenHash string, expiresAt, activeAt time.Time) error
	// ClampSessionCeiling persists idle and hard expiry ceilings and session kind onto a legacy session whose hard_expires_at is NULL.
	ClampSessionCeiling(ctx context.Context, tokenHash string, expiresAt, hardExpiresAt, activeAt time.Time, idleTTL time.Duration, kind string) error
	// ExpireSessionToken deletes a session and records a 100-day expired tombstone so callers see ErrSessionExpired.
	ExpireSessionToken(ctx context.Context, tokenHash string) error
	// SetKeyringBinding records the keyring state of a sign-in (sessions.keyring_expected) and
	// the binding JSON claimable once until expiresAt (empty when none).
	SetKeyringBinding(ctx context.Context, tokenHash string, state int, binding string, expiresAt time.Time) error
	// ClaimKeyringBinding returns the binding once; ErrNotFound on replay, expiry or none.
	ClaimKeyringBinding(ctx context.Context, tokenHash string) (string, error)
	// CreateNativeFlow stores a pending native OIDC+keyring flow with hierarchical prefix quotas
	// and fair eviction (never evicting rows younger than 60 s or fair-share prefixes).
	CreateNativeFlow(ctx context.Context, flow *NativeFlow, now time.Time) error
	// ConsumeNativeFlow atomically deletes and returns an unexpired native flow by state.
	ConsumeNativeFlow(ctx context.Context, state string, now time.Time) (*NativeFlow, error)
	// RevokeSessionToken deletes a session and records a 100-day revocation tombstone (upgrading an expiry tombstone) so
	// native clients distinguish revocation from expiry after presenting the revoked token.
	RevokeSessionToken(ctx context.Context, tokenHash string) error
	DeleteSession(ctx context.Context, tokenHash string) error
	DeleteUserSessions(ctx context.Context, userID string) error
	// PauseUserGrants ends what a member of an org that stopped serving still has running, but
	// keeps their sessions and push registrations, which the org check refuses until it serves.
	PauseUserGrants(ctx context.Context, userID string) error
	CleanExpiredSessions(ctx context.Context) (int, error)
	CreateMFAChallenge(ctx context.Context, challenge *MFAChallenge, expectedPasswordHash string) error
	ConsumeMFAChallenge(ctx context.Context, tokenHash string) (userID, passwordHash string, err error)
}

// DeviceStore handles 90s ephemeral QR pairing sessions and paired push clients.
type DeviceStore interface {
	CreatePairing(ctx context.Context, p *DevicePairing, expectedPasswordHash string) error
	GetPairingBySecret(ctx context.Context, secret string) (*DevicePairing, error)
	ConsumePairing(ctx context.Context, secret, deviceName, platform, pushToken string) error
	CleanExpiredPairings(ctx context.Context) error
}

// GroupStore defines repository operations for SCIM and RBAC groups.
type GroupStore interface {
	CreateGroup(ctx context.Context, g *Group) error
	GetGroupByID(ctx context.Context, id string) (*Group, error)
	GetGroupByName(ctx context.Context, name string) (*Group, error)
	UpdateGroup(ctx context.Context, g *Group) error
	DeleteGroup(ctx context.Context, id string) error
	ListGroups(ctx context.Context, offset, limit int) ([]*Group, int, error)
	// WriteGroup creates (create) or replaces a group with exactly g.Members in one transaction:
	// every member must be an account whose SSO provider is memberProvider (else a
	// *GroupMemberError naming it), the display name must be free (ErrAlreadyExists), and a
	// replaced group must exist (ErrNotFound). On any failure nothing is written.
	WriteGroup(ctx context.Context, g *Group, create bool, memberProvider string) error
	AddGroupMember(ctx context.Context, groupID, userID string) error
	RemoveGroupMember(ctx context.Context, groupID, userID string) error
	GetUserGroups(ctx context.Context, userID string) ([]*Group, error)
}

// AuditStore logs security events.
type AuditStore interface {
	LogAudit(ctx context.Context, r *AuditRecord) error
	// ListAuditRecords pages rows newest first by insertion order. With prefixes, only rows
	// whose action starts with one of them; the count is of those rows.
	ListAuditRecords(ctx context.Context, offset, limit int, prefixes ...string) ([]*AuditRecord, int, error)
	LatestAuditRecord(ctx context.Context, action string) (*AuditRecord, error)
	// PruneAudit deletes rows written before the given time, a batch from the oldest at a time.
	PruneAudit(ctx context.Context, before time.Time) (int64, error)
}

// SettingsStore handles persistent key-value configuration.
type SettingsStore interface {
	GetSetting(ctx context.Context, key string) (string, error)
	SetSetting(ctx context.Context, key, val string) error
	// SetSettingOnce stores val only if key is unset, and returns the stored value: the
	// first writer across replicas wins.
	SetSettingOnce(ctx context.Context, key, val string) (string, error)
	DeleteSetting(ctx context.Context, key string) error
	GetAllSettings(ctx context.Context) (map[string]string, error)
}

// AgentTokenExpect names the agent token snapshot that SetAgentToken compares against.
type AgentTokenExpect struct {
	TokenHash string
	State     string
	Revision  int64
}

// AgentIssuer is who issues a token: the signed-in account, its session (Session.TokenHash), and the
// time KyIdentity signed into that sign-in's ID token (Unix seconds, Session.IssuedAt; 0 without one).
// A sign-out everywhere is told by the same clock, so this server's own never decides which tokens it
// ends.
type AgentIssuer struct {
	UserID      string
	SessionHash string
	SignedInAt  int64
}

// AgentStore is the registry of native chat bot/agent accounts.
type AgentStore interface {
	// CreateAgent returns ErrAlreadyExists when the username or backing user_id is taken, and
	// ErrAgentTokenEnded when the owner issues it with a sign-in no newer than their last sign-out
	// everywhere, or from a session that ended meanwhile.
	CreateAgent(ctx context.Context, a *Agent) error
	GetAgent(ctx context.Context, id string) (*Agent, error)
	// GetAgentByUserID returns the agent record for a bot user ID, or ErrNotFound.
	GetAgentByUserID(ctx context.Context, userID string) (*Agent, error)
	// GetAgentByTokenHash returns the active agent matching the SHA-256 token hash, or ErrNotFound.
	GetAgentByTokenHash(ctx context.Context, tokenHash string) (*Agent, error)
	// ListAgents returns every agent, oldest first.
	ListAgents(ctx context.Context) ([]*Agent, error)
	// ListAgentsByOwner returns agents owned by ownerUserID.
	ListAgentsByOwner(ctx context.Context, ownerUserID string) ([]*Agent, error)
	// SetAgentToken records the agent's current token hash, state, and optional absolute expiry,
	// incrementing token_revision: a non-empty hash with AgentTokenActive, or "" (with nil
	// expiresAt) with AgentTokenRevoked or AgentTokenExpired. It returns ErrNotFound unless the
	// agent still matches from (token_hash, token_state, and token_revision), so a concurrent
	// revoke or change is never overwritten. When invalidateDevices is true, it also removes the
	// bot's E2EE devices and clears its owner-signed bot device list while advancing its epoch
	// in the same transaction so concurrent pre-renewal vouches cannot commit. A new token can be
	// refused with ErrAgentTokenEnded, as in CreateAgent.
	SetAgentToken(ctx context.Context, id string, from AgentTokenExpect, newTokenHash, state string, expiresAt *time.Time, invalidateDevices bool, by AgentIssuer) error
	// EndOwnerAgentTokens records that the KyIdentity person signed out everywhere at before (Unix
	// seconds; only ever moved forward) and revokes the tokens of their agents issued with a sign-in at
	// or before it, deleting the bots' devices, in one transaction; invalidateDevices is SetAgentToken's. It returns the owner's account ID ("" when
	// there is none) and the agents as they were; ErrNotFound when the subject belongs to another org.
	EndOwnerAgentTokens(ctx context.Context, subject, orgID string, before int64, invalidateDevices bool) (ownerID string, ended []*Agent, err error)
	// TouchAgentLastUsed records the most recent authenticated API/WS use of the agent.
	TouchAgentLastUsed(ctx context.Context, id string, at time.Time) error
	DeleteAgent(ctx context.Context, id string) error
}

// ChatStore handles multi-tenant native KyMessages tenants, rooms, messages and reactions.
// TenantUser pairs a tenant ID with a user ID for cross-tenant batched membership reads.
type TenantUser struct {
	TenantID string
	UserID   string
}

type ChatStore interface {
	QueueOwnedCallSeatRemoval(ctx context.Context, cs *CallSession, seats ...CallSeat) error
	RecoverCallSession(ctx context.Context, lease CallLease) (*CallSession, error)
	CallSeats(ctx context.Context, tenantID, roomID string) ([]CallSeat, error)
	AcquireCallRoom(ctx context.Context, tenantID, roomID, holder string, ttl time.Duration) (CallLease, error)
	CallRoomHeld(ctx context.Context, lease CallLease) (bool, error)
	// RenewCallRooms extends those of leases that still stand and returns their rooms, also
	// beside an error.
	RenewCallRooms(ctx context.Context, leases []CallLease, ttl time.Duration) ([]string, error)
	ReleaseCallRoom(ctx context.Context, lease CallLease) error
	PutCallSeat(ctx context.Context, cs *CallSession, seat CallSeat) error
	UpdateCallForSeat(ctx context.Context, cs *CallSession, seat CallSeat) error
	QueueCallSeatRemoval(ctx context.Context, roomID, userID string) error
	QueueTenantCallSeatRemoval(ctx context.Context, tenantID string) error
	QueueCallRoomRemoval(ctx context.Context, tenantID, livekitRoom string) error
	QueueCallEviction(ctx context.Context, e CallEviction) error
	RetireStaleCallMedia(ctx context.Context, cs *CallSession, seat CallSeat, opened bool) (*CallEviction, error)
	PruneCallSeats(ctx context.Context, guestLive time.Duration) error
	PendingCallEvictions(ctx context.Context, tenantID, userID string, limit int) ([]CallEviction, error)
	// PendingCallEvictionsOf lists only the work of one call server, and of rooms known to be gone.
	PendingCallEvictionsOf(ctx context.Context, server, tenantID string, limit int) ([]CallEviction, error)
	// Several call servers in a hosted cell (call_servers.go).
	CallServer(ctx context.Context) (CallServerState, error)
	SwitchCallServer(ctx context.Context, cmd CallServerCommand) (st CallServerState, done bool, err error)
	RecordCallServerTest(ctx context.Context, generation int64) error
	CallServerWork(ctx context.Context) ([]CallServerLoad, error)
	// PendingCallEvictionsOn is the single-mode drain's view with LiveKit server configured (empty
	// for none): the rows it can retire now, and how many in scope wait (call_server.go).
	PendingCallEvictionsOn(ctx context.Context, server, tenantID, userID string, limit int, roomIDs ...string) (CallEvictionQueue, error)
	// DeferUnrecordedCallRoom notes a "not found" for a room whose server nobody knows: it stays
	// queued and is tried again after a growing pause (call_server.go).
	DeferUnrecordedCallRoom(ctx context.Context, e CallEviction) error
	// CountDirectCalls adds n to the direct calls of day (UTC, YYYY-MM-DD); after ErrCountUnknown it may be stored
	// already. BlockedCalls lists the days since, oldest first.
	CountDirectCalls(ctx context.Context, day string, n DirectCalls) error
	BlockedCalls(ctx context.Context, since time.Time) ([]BlockedCallsDay, error)
	// ForgetCallRooms drops what is queued and recorded for rooms on a server shut down for good.
	ForgetCallRooms(ctx context.Context, set CallRoomSet, lease LeaseHold, actor string, apply bool) (CallServerRecords, error)
	ClearCallEviction(ctx context.Context, e CallEviction) error
	// Single-mode call removal (call_removal.go).
	QueueCallRemoval(ctx context.Context, e CallEviction, roomID string) error
	CallRemovalsPending(ctx context.Context, tenantID, roomID string, userIDs []string) (map[string]bool, error)
	EndOrphanedCallSessions(ctx context.Context) (int64, error)
	RecordCallIssuedRoom(ctx context.Context, r CallIssuedRoom, userIDs []string) error
	CallIssuedRooms(ctx context.Context, userID string) ([]CallIssuedRoom, error)
	QueueUserCallRemovals(ctx context.Context, userID string) error
	EndCallSessionRetiringRooms(ctx context.Context, tenantID, callID string, endedAt int64) ([]string, error)
	EndOwnedCallSession(ctx context.Context, cs *CallSession, endedAt int64) error
	ApplyTenantDirectory(ctx context.Context, entry TenantDirectoryEntry) error
	SetServedCells(ctx context.Context, cells []string) error
	TenantHomeRegion(ctx context.Context, tenantID string) (string, error)
	// Tenants
	CreateTenant(ctx context.Context, t *Tenant) error
	EnsureTenant(ctx context.Context, tenantID string) (*Tenant, error)
	GetTenant(ctx context.Context, tenantID string) (*Tenant, error)
	ListTenants(ctx context.Context) ([]*Tenant, error)
	SetTenantDisplayName(ctx context.Context, tenantID, displayName string) error
	SetTenantStatus(ctx context.Context, tenantID, status string) error
	ApplyTenantLifecycle(ctx context.Context, tenantID, status string, revision int64) (bool, error)
	HoldsSingleTenantData(ctx context.Context) (bool, error)
	// OrgIDs lists every org ID the database binds: account org_ids and non-default tenants.
	OrgIDs(ctx context.Context) ([]string, error)
	UpdateTenantMediaPolicy(ctx context.Context, tenantID, policy string, maxVideo, maxAudio int, guestForceSFU bool) (*Tenant, error)
	UpdateTenantPolicy(ctx context.Context, tenantID, policy string, maxVideo, maxAudio int, guestForceSFU bool, allowMeetingGuests *bool) (*Tenant, []string, error)
	SetTenantAllowMeetingGuests(ctx context.Context, tenantID string, allow bool) (*Tenant, []string, error)

	// Rooms & Membership
	CreateRoom(ctx context.Context, r *Room, initialMemberIDs []string) error
	GetOrCreateDM(ctx context.Context, tenantID, userA, userB string) (*Room, bool, error)
	GetRoom(ctx context.Context, tenantID, roomID string) (*Room, error)
	ListUserRooms(ctx context.Context, tenantID, userID string) ([]*RoomSummary, error)
	ListUserRoomIDs(ctx context.Context, tenantID, userID string) ([]string, error)
	// ListUserRoomGens returns the user's current rooms and each room's membership_gen from the primary.
	ListUserRoomGens(ctx context.Context, tenantID, userID string) (map[string]int64, error)
	// BatchListUserRoomGens returns room_id -> membership_gen per user in userIDs from the primary.
	BatchListUserRoomGens(ctx context.Context, tenantID string, userIDs []string) (map[string]map[string]int64, error)
	// BatchListTenantUserRoomGens returns room_id -> membership_gen per normalized (TenantID, UserID)
	// pair from the primary, merging users across tenants into chunked queries.
	BatchListTenantUserRoomGens(ctx context.Context, users []TenantUser) (map[TenantUser]map[string]int64, error)
	// GetRoomMembershipGen reads the room's current membership_gen directly from the primary.
	// Returns ErrNotFound if the room does not exist.
	GetRoomMembershipGen(ctx context.Context, roomID string) (int64, error)
	// VerifyRoomMembers reads the room's current membership_gen and which of userIDs are live
	// members in a single primary query. Returns ErrNotFound if the room does not exist.
	VerifyRoomMembers(ctx context.Context, tenantID, roomID string, userIDs []string) (int64, map[string]bool, error)
	// SharesRoom reports whether users a and b are both members of some room of tenantID.
	SharesRoom(ctx context.Context, tenantID, a, b string) (bool, error)
	// SharesRoomWithUsers reports which users in otherUserIDs share at least one room of
	// tenantID with userID.
	SharesRoomWithUsers(ctx context.Context, tenantID, userID string, otherUserIDs []string) (map[string]bool, error)
	UpdateRoom(ctx context.Context, tenantID, roomID, name, topic string) (*Room, error)
	CloseRoom(ctx context.Context, tenantID, roomID string) (*Room, error)

	// AddRoomMember adds m. With actorID, the actor must still moderate the room under its lock
	// (ErrNotRoomModerator otherwise); "" adds without that check.
	AddRoomMember(ctx context.Context, m *RoomMember, actorID string) error
	// RemoveRoomMember returns the member it promoted to owner when the room would
	// otherwise be left without a moderator; "" when none was needed or possible.
	// Any bots owned by userID in the room are removed atomically in the same transaction.
	RemoveRoomMember(ctx context.Context, tenantID, roomID, userID string) (string, error)
	// WithRoomMember runs fn only while userID is a member, serialized with removal. lastSeq is the
	// room's last message then; none is added before fn returns.
	WithRoomMember(ctx context.Context, tenantID, roomID, userID string, fn func(lastSeq int64) error) error
	// RemoveRoomMemberWithBots returns the source room first and any derived meeting second.
	RemoveRoomMemberWithBots(ctx context.Context, tenantID, roomID, userID string) ([]RoomDeparture, error)
	// RemoveRoomMemberRetiringCalls is RemoveRoomMemberWithBots for a removal by actorID: in
	// the same transaction it queues the retirement of every LiveKit room each departing user
	// was handed a token for in the affected rooms (call_removal.go). actorID must still
	// moderate roomID under the room's lock, else ErrNotRoomModerator and nothing changes.
	RemoveRoomMemberRetiringCalls(ctx context.Context, tenantID, roomID, actorID, userID string) ([]RoomDeparture, error)
	GetRoomMember(ctx context.Context, tenantID, roomID, userID string) (*RoomMember, error)
	ListRoomMembers(ctx context.Context, tenantID, roomID string) ([]*RoomMember, error)
	ResolveDMRoomPeerNames(ctx context.Context, tenantID, selfID string, roomIDs []string) (map[string]string, error)
	UpdateReadCursor(ctx context.Context, tenantID, roomID, userID string, seq int64) (int64, bool, error)
	UpdateRoomNotifyMode(ctx context.Context, tenantID, roomID, userID, mode string) error

	// Web Push Subscriptions
	UpsertPushSubscription(ctx context.Context, sessionHash string, sub *PushSubscription, maxPerUser int) (*PushSubscription, error)
	ListPushSubscriptions(ctx context.Context, tenantID, userID string) ([]*PushSubscription, error)
	ListPushRecipients(ctx context.Context, tenantID, roomID string, userIDs []string) ([]*PushSubscription, error)
	ListRoomPushTargets(ctx context.Context, tenantID, roomID, excludeUserID string) (*RoomPushTargets, error)
	HasPushSubscriptions(ctx context.Context) (bool, error)
	DeletePushSubscriptionByEndpoint(ctx context.Context, tenantID, userID, endpoint string) error
	DeletePushSubscriptionByID(ctx context.Context, tenantID, userID, id string) error
	DeletePushSubscriptionInternal(ctx context.Context, id string) error
	TouchPushSubscription(ctx context.Context, id string, usedAt int64) error
	// Native push targets (native_push.go): one sealed FCM or UnifiedPush target per session.
	UpsertNativePushTarget(ctx context.Context, t *NativePushTarget, maxPerUser int) (*NativePushTarget, error)
	GetNativePushTarget(ctx context.Context, sessionHash string) (*NativePushTarget, error)
	DeleteNativePushTarget(ctx context.Context, sessionHash string) error
	// Push ringing (call_rings*.go, push_wakes.go; spec 2026-12-11 §4.3-§4.6).
	CreateCallRings(ctx context.Context, cs *CallSession, callerID string, video bool, seats RingSeats) error
	CreateOwnedCallSessionRinging(ctx context.Context, cs *CallSession, seat CallSeat, video bool) error
	RingTargetJoined(ctx context.Context, callID, userID string) error
	CancelCallRings(ctx context.Context, cs *CallSession, callerID string) error
	ExpireDueRings(ctx context.Context) ([]NoAnswerCall, error)
	SweepRings(ctx context.Context, seats RingSeats) ([]NoAnswerCall, error)
	CallNoAnswer(ctx context.Context, tenantID, callID string) (bool, error)
	ClaimWake(ctx context.Context, w, sessionHash string, seats RingSeats) (*RingClaim, error)
	DeclineRing(ctx context.Context, ringID, sessionHash, userID, tenantID string) (string, error)
	AnswerRing(ctx context.Context, a RingAnswer, seats RingSeats) (RingJoin, error)
	CheckRingAnswer(ctx context.Context, a RingAnswer, seats RingSeats) (RingJoin, error)
	PutCallSeatForRing(ctx context.Context, cs *CallSession, seat CallSeat, a RingAnswer) (RingJoin, error)
	DueWakes(ctx context.Context, limit, perTenant, perUser int) ([]DueWake, error)
	LeaseWake(ctx context.Context, id, holder string) (WakeLease, error)
	RenewWakeLease(ctx context.Context, l WakeLease) error
	GuardWake(ctx context.Context, l WakeLease, seats RingSeats) (*WakeDelivery, error)
	MarkWakeSent(ctx context.Context, l WakeLease) error
	DropWake(ctx context.Context, l WakeLease) error
	RetryWake(ctx context.Context, l WakeLease, after time.Duration) error
	DeleteNativePushTargetIfGeneration(ctx context.Context, id string, generation int64) error
	MarkNativePushTargetOK(ctx context.Context, id string, generation int64) error

	// Messages & Reactions
	CreateMessage(ctx context.Context, p CreateMessageParams) (*Message, bool, error)
	GetMessage(ctx context.Context, tenantID, roomID, messageID string) (*Message, error)
	// MessageStates reports, for the given IDs, the messages userID can still read in tenantID:
	// in a room they are a member of. Others are left out. It returns no message content. rooms, when
	// given, names the room of each ID: then those of their rooms that a restore lost come too (Lost).
	MessageStates(ctx context.Context, tenantID, userID string, ids, rooms []string) ([]MessageState, error)
	ListMessages(ctx context.Context, q MessagePageQuery) ([]*Message, bool, error)
	// ListMemberMessagesAfter is ListMessages for a live catch-up (AfterSeq > 0) by userID with
	// the membership check in the same primary statement: ErrNotFound for a non-member.
	ListMemberMessagesAfter(ctx context.Context, q MessagePageQuery, userID string) ([]*Message, bool, error)
	// EditMessage replaces the sender's own message. expected, when given, is the edited_at the edit
	// was made from (0: never edited): ErrMessageChanged when the message is no longer that version.
	EditMessage(ctx context.Context, tenantID, roomID, messageID, actorID, newBody, encoding string, expected *int64) (*Message, error)
	DeleteMessage(ctx context.Context, tenantID, roomID, messageID, actorID string, allowModerator bool) (*Message, error)

	AddReaction(ctx context.Context, tenantID, roomID, messageID, userID, emoji string) error
	RemoveReaction(ctx context.Context, tenantID, roomID, messageID, userID, emoji string) error

	// Attachments
	// FileOrgs and AdoptFiles are the offline step after files were copied into another bucket.
	FileOrgs(ctx context.Context) ([]string, error)
	AdoptFiles(ctx context.Context, tenantID string, files map[string]blobs.FileVersion, apply bool) (AdoptedFiles, error)
	RetainedAttachmentVersions(ctx context.Context, tenantID, uploaderID string) ([]RetainedAttachmentVersion, error)
	CreateAttachment(ctx context.Context, a *Attachment) error
	ReserveAttachmentQuota(ctx context.Context, tenantID, uploaderID string, requestedBytes int64, limits AttachmentQuotaLimits, ttl time.Duration) (*AttachmentQuotaReservation, error)
	ReleaseAttachmentQuota(ctx context.Context, tenantID, reservationID string) error
	CommitAttachmentWithQuota(ctx context.Context, reservationID string, a *Attachment, limits AttachmentQuotaLimits) error
	GetAttachment(ctx context.Context, tenantID, attachmentID string) (*Attachment, error)
	ListMessageAttachments(ctx context.Context, tenantID, roomID, messageID string) ([]Attachment, error)
	ListStagedAttachments(ctx context.Context, tenantID, roomID, uploaderID string) ([]Attachment, error)
	DeleteAttachment(ctx context.Context, tenantID, attachmentID string) error
	DeleteStagedAttachment(ctx context.Context, tenantID, attachmentID, uploaderID string) (string, error)
	SumAttachmentBytesByTenant(ctx context.Context, tenantID string) (int64, error)
	SumPendingAttachmentBytesByUploader(ctx context.Context, tenantID, uploaderID string) (int64, error)
	PurgeOrphanAttachments(ctx context.Context, olderThanMilli int64, limit int) ([]BlobRef, error)
	// Org storage pool (multi mode, pool.go).
	PoolUsages(ctx context.Context, nowMs int64, tenantID string) ([]PoolUsage, error)
	NextPoolReport(ctx context.Context, tenantID string) (seq, used int64, err error)
	SetPoolGrant(ctx context.Context, tenantID string, seq, reportedBytes, ceilingBytes, expiresAtMs int64) error
	// NextPoolReports and SetPoolGrants do the same for a batch of orgs in a fixed number of
	// statements (the periodic report, pool.go).
	NextPoolReports(ctx context.Context, tenantIDs []string) (numbered []PoolReportNumber, skipped []string, err error)
	SetPoolGrants(ctx context.Context, grants []PoolGrant) (stored int, busy []string, err error)
	EndPoolOutageGrace(ctx context.Context, reports []PoolReportNumber) error
	RecordStalePoolReport(ctx context.Context, tenantID string, sentSeq, heldSeq int64) error
	RaisePoolSeq(ctx context.Context, tenantID string, seq int64) error
	// Tenancy sync and the org purge (multi mode, tenancy_sync.go).
	TenancySyncState(ctx context.Context) (settings map[string]string, pendingRevocations []string, err error)
	FinishTenancyFullSync(ctx context.Context) error
	StampTenancySynced(ctx context.Context) error
	TenancySettingAge(ctx context.Context, key string) (time.Duration, error)
	MissingTenantIDs(ctx context.Context) ([]string, error)
	TenantSyncSnapshot(ctx context.Context) (map[string]TenantSyncRow, error)
	ActiveTenantIDs(ctx context.Context) ([]string, error)
	DeletedUnpurgedTenants(ctx context.Context) ([]string, error)
	DuePurgeTenants(ctx context.Context, now time.Time) ([]string, error)
	DeferTenantPurge(ctx context.Context, tenantID string, until time.Time) error
	StartTenantPurge(ctx context.Context, tenantID string, now time.Time) (time.Time, error)
	TenantQueuedBlobDeletes(ctx context.Context, tenantID string) (int, error)
	PendingTenantRevocations(ctx context.Context) ([]string, error)
	// CompleteTenantRevocation drops the org's pending revocation after its sweep. ended says the
	// sweep also ended the members' sessions; without it, an org deleted meanwhile stays pending.
	CompleteTenantRevocation(ctx context.Context, tenantID string, ended bool) error
	MarkTenantMissing(ctx context.Context, tenantID string, nowMs int64) (bool, error)
	ClearTenantMissing(ctx context.Context, tenantID string, revision int64) (bool, error)
	TenantMissing(ctx context.Context, tenantID string) (bool, error)
	PurgeAttachmentBatch(ctx context.Context, tenantID string, limit int) ([]BlobRef, error)
	DeleteAttachmentRows(ctx context.Context, tenantID string, refs []BlobRef) error
	PurgeTenantRows(ctx context.Context, tenantID string) error
	MarkTenantPurged(ctx context.Context, tenantID string) error
	// Erasure of one person (multi mode, erase.go, erase_batches.go).
	ErasureBlobs(ctx context.Context, tenantID, userID string) ([]BlobRef, error)
	ErasureTargets(ctx context.Context, provider, subject string) ([]*User, error)
	RememberErasedSubject(ctx context.Context, subject, orgID string) error
	DeactivateForErasure(ctx context.Context, tenantID, userID string) error
	BeginErasure(ctx context.Context, tenantID string, user *User) ([]BlobRef, error)
	EraseNext(ctx context.Context, ownerID string) (refs []BlobRef, open bool, err error)
	OpenErasures(ctx context.Context) ([]OpenErasure, error)
	EraseUser(ctx context.Context, tenantID string, user *User) ([]BlobRef, error)
	PendingBlobDeletes(ctx context.Context, limit int) ([]BlobRef, error)
	QueueUploadIntent(ctx context.Context, tenantID, key, uploaderID string, notBefore int64) error
	QueueLateUploadCleanup(ctx context.Context, tenantID, key, uploaderID string) error
	AdmitUpload(ctx context.Context, tenantID, reservationID, key, uploaderID string, activeUploader bool, notBefore int64) error
	HoldUploadIntent(ctx context.Context, tenantID, key string, until time.Time) error
	DuePendingBlobDeletes(ctx context.Context, limit int, now time.Time, lease time.Duration) ([]BlobRef, error)
	ClearPendingBlobDeletes(ctx context.Context, refs []BlobRef) error
	DeferPendingBlobDeletes(ctx context.Context, refs []BlobRef, until time.Time) error
	// DueRetainedVersions lists retained versions eligible for an expiry check (hosted TTL);
	// RecordRetainedVersionChecks releases the ones the bucket confirmed gone and stamps the rest.
	DueRetainedVersions(ctx context.Context, cutoff, checkedBefore time.Time, limit int) ([]RetainedVersionRef, error)
	RecordRetainedVersionChecks(ctx context.Context, released, kept []RetainedVersionRef, at time.Time) (int, error)
	// AttachmentTenant returns the org of the attachment stored under blobKey.
	AttachmentTenant(ctx context.Context, blobKey string) (string, error)

	// Call Sessions
	CreateCallSession(ctx context.Context, cs *CallSession) error

	// CreateOwnedCallSession atomically creates the call and admits its first seat.
	CreateOwnedCallSession(ctx context.Context, cs *CallSession, seat CallSeat) error
	GetActiveCallSession(ctx context.Context, tenantID, roomID string) (*CallSession, error)
	// ListActiveCallRoomIDs returns the subset of roomIDs in tenantID that currently have an
	// active (ended_at IS NULL) call session.
	ListActiveCallRoomIDs(ctx context.Context, tenantID string, roomIDs []string) ([]string, error)
	UpdateCallSession(ctx context.Context, cs *CallSession) error
	EndCallSession(ctx context.Context, tenantID, callID string, endedAt int64) error

	// Native Meetings & External Guest Links
	UpsertMeeting(ctx context.Context, p UpsertMeetingParams) (*UpsertMeetingResult, error)
	GetMeeting(ctx context.Context, tenantID, meetingID string) (*Meeting, []MeetingWindow, []MeetingGuest, error)
	GetMeetingByRoomID(ctx context.Context, tenantID, roomID string) (*Meeting, []MeetingWindow, error)
	CreateMeetingGuest(ctx context.Context, g *MeetingGuest) error
	CreateMeetingGuestCapped(ctx context.Context, g *MeetingGuest, maxActive int, grantor string) error
	EnsureChannelMeetingGuest(ctx context.Context, p ChannelMeetingGuestParams) (*ChannelMeetingGuestResult, error)
	// RevokeMeetingGuest, RevokeAllMeetingGuests and CloseMeetingAs change a meeting for actor, who
	// must still manage it under the room's lock, else ErrNotRoomModerator and nothing changes.
	RevokeMeetingGuest(ctx context.Context, tenantID, meetingID, guestKey string, actor MeetingActor) (revokedGuestIDs []string, err error)
	RevokeAllMeetingGuests(ctx context.Context, tenantID, meetingID string, actor MeetingActor) (revokedKeys []string, revokedGuestIDs []string, err error)
	GetMeetingGuestByTokenHash(ctx context.Context, tokenHash string) (*MeetingGuest, *Meeting, []MeetingWindow, error)
	// CloseMeeting closes a meeting for KyCalendar, whose signed request names no acting person.
	CloseMeeting(ctx context.Context, tenantID, meetingID string) (*Meeting, error)
	CloseMeetingAs(ctx context.Context, tenantID, meetingID string, actor MeetingActor) (*Meeting, error)
}
