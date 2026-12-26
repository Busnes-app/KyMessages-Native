package store

import (
	"context"
	"crypto/cipher"
	"database/sql"
	"errors"
	"fmt"
	"math"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/Busnes-app/ky_server_base/internal/store/migrations"
)

// SQLStore implements Store on top of database/sql.
type SQLStore struct {
	// Call generations with a ring expired outside the timer (a claim, decline or send
	// guard): kept per open ring transaction, queued on commit, and rechecked for "No
	// answer" by the next ExpireDueRings, after every concurrent writer has committed.
	noAnswerMu    sync.Mutex
	noAnswerTxs   map[*sql.Tx][]string
	noAnswerQueue []string

	db          *sql.DB
	readDB      *sql.DB
	driver      string
	users       *userStore
	sessions    *sessionStore
	devices     *deviceStore
	groups      *groupStore
	audit       *auditStore
	settings    *settingsStore
	agents      *agentStore
	chat        *chatStore
	suiteReplay *suiteReplayStore
	presence    *presenceStore
	e2ee        *e2eeStore
	pushAEAD    cipher.AEAD // seals push_subscriptions.auth_secret; nil without a key
	nativeToken cipher.AEAD // seals native_push_targets.token_sealed; nil without a key
	nativeAuth  cipher.AEAD // seals native_push_targets.auth_sealed; nil without a key
	wakeSeal    cipher.AEAD // seals push_wakes.wake_sealed; nil without a key
	snapSeal    cipher.AEAD // seals push_wakes.target_snapshot_sealed; nil without a key
	clockFn     atomic.Pointer[func() time.Time]
}

// SetClock overrides the wall clock used for session expiry checks (tests only). Pass nil to reset.
func (s *SQLStore) SetClock(fn func() time.Time) {
	if fn == nil {
		s.clockFn.Store(nil)
		return
	}
	s.clockFn.Store(&fn)
}

func (s *SQLStore) now() time.Time {
	if fn := s.clockFn.Load(); fn != nil && *fn != nil {
		return (*fn)().UTC()
	}
	return time.Now().UTC()
}

// newSQLStore creates and initializes a SQLStore, running migrations automatically.
func newSQLStore(ctx context.Context, db, readDB *sql.DB, driver string, key []byte) (*SQLStore, error) {
	driver = strings.ToLower(driver)
	if driver == "postgresql" {
		driver = "postgres"
	}

	if err := migrations.Run(ctx, db, driver); err != nil {
		if readDB != nil && readDB != db {
			_ = readDB.Close()
		}
		_ = db.Close()
		return nil, fmt.Errorf("migration failure on driver %s: %w", driver, err)
	}

	if readDB == nil {
		readDB = db
	}

	aead, err := newPushSealer(key)
	nativeToken, terr := newSealer(key, nativeTokenSealLabel)
	nativeAuth, aerr := newSealer(key, nativeAuthSealLabel)
	wakeSeal, werr := newSealer(key, wakeSealLabel)
	snapSeal, serr := newSealer(key, snapshotSealLabel)
	if err := errors.Join(err, terr, aerr, werr, serr); err != nil {
		_ = db.Close()
		return nil, err
	}
	s := &SQLStore{
		db:          db,
		readDB:      readDB,
		driver:      driver,
		pushAEAD:    aead,
		nativeToken: nativeToken,
		nativeAuth:  nativeAuth,
		wakeSeal:    wakeSeal,
		snapSeal:    snapSeal,
	}
	if err := s.sealLegacyPushAuth(ctx); err != nil {
		if readDB != db {
			_ = readDB.Close()
		}
		_ = db.Close()
		return nil, fmt.Errorf("seal push subscription secrets: %w", err)
	}

	s.users = &userStore{store: s}
	s.sessions = &sessionStore{store: s}
	s.devices = &deviceStore{store: s}
	s.groups = &groupStore{store: s}
	s.audit = &auditStore{store: s}
	s.settings = &settingsStore{store: s}
	s.agents = &agentStore{store: s}
	s.chat = &chatStore{store: s}
	s.suiteReplay = &suiteReplayStore{store: s}
	s.presence = &presenceStore{store: s}
	s.e2ee = &e2eeStore{store: s}

	return s, nil
}

func (s *SQLStore) Users() UserStore              { return s.users }
func (s *SQLStore) Sessions() SessionStore        { return s.sessions }
func (s *SQLStore) Devices() DeviceStore          { return s.devices }
func (s *SQLStore) Groups() GroupStore            { return s.groups }
func (s *SQLStore) Audit() AuditStore             { return s.audit }
func (s *SQLStore) Settings() SettingsStore       { return s.settings }
func (s *SQLStore) Agents() AgentStore            { return s.agents }
func (s *SQLStore) Chat() ChatStore               { return s.chat }
func (s *SQLStore) SuiteReplay() SuiteReplayStore { return s.suiteReplay }
func (s *SQLStore) Presence() PresenceStore       { return s.presence }
func (s *SQLStore) E2EE() E2EEStore               { return s.e2ee }

func (s *SQLStore) read() *sql.DB {
	if s.readDB != nil {
		return s.readDB
	}
	return s.db
}

func (s *SQLStore) Notify(ctx context.Context, channel, payload string) error {
	if s.driver != "postgres" {
		return nil
	}
	_, err := s.db.ExecContext(ctx, `SELECT pg_notify($1, $2)`, channel, payload)
	return err
}

func (s *SQLStore) Driver() string                 { return s.driver }
func (s *SQLStore) Ping(ctx context.Context) error { return s.db.PingContext(ctx) }

// ErrPoolBusy: no connection was free in time, which says nothing about the database.
var ErrPoolBusy = errors.New("every database connection is in use")

// Reachable asks the database through the pool; hosted pools have no connection to spare for it.
func (s *SQLStore) Reachable(ctx context.Context) error {
	err := s.db.PingContext(ctx)
	if st := s.db.Stats(); errors.Is(err, context.DeadlineExceeded) && st.MaxOpenConnections > 0 && st.InUse >= st.MaxOpenConnections {
		return ErrPoolBusy
	}
	return err
}

func (s *SQLStore) Close() error {
	var err error
	if s.readDB != nil && s.readDB != s.db {
		err = s.readDB.Close()
	}
	return errors.Join(err, s.db.Close())
}

// rebind converts '?' placeholders to '$1, $2, ...' for Postgres
func (s *SQLStore) rebind(query string) string {
	if s.driver != "postgres" {
		return query
	}

	var b strings.Builder
	b.Grow(len(query) + 16)
	paramIdx := 1

	for i := 0; i < len(query); i++ {
		if query[i] == '?' {
			b.WriteByte('$')
			b.WriteString(strconv.Itoa(paramIdx))
			paramIdx++
		} else {
			b.WriteByte(query[i])
		}
	}
	return b.String()
}

// ---------------------------------------------------------------------
// User Store
// ---------------------------------------------------------------------

type userStore struct {
	store *SQLStore
}

func (u *userStore) CreateUser(ctx context.Context, user *User) error {
	tx, err := u.store.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	if err := u.insertUser(ctx, tx, user); err != nil {
		return err
	}
	return tx.Commit()
}

func (u *userStore) CreateSSOUser(ctx context.Context, user *User, signIn SSOSession) error {
	return againAfterDeadlock(func() error { return u.createSSOUser(ctx, user, signIn) })
}

func (u *userStore) createSSOUser(ctx context.Context, user *User, signIn SSOSession) error {
	tx, err := u.store.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	if err := lockMissingPerson(ctx, u.store, tx, user); err != nil {
		return err
	}
	if err := lockOpenOrg(ctx, u.store, tx, user.OrgID, false); err != nil {
		return err
	}
	var fences int
	if err := tx.QueryRowContext(ctx, u.store.rebind(`SELECT COUNT(*) FROM sso_subject_revocations r WHERE r.issuer = ? AND r.subject = ? AND r.org_id = ? AND `+subjectFenced),
		signIn.Issuer, user.SSOSubject, user.OrgID, signIn.SID, signIn.SID, signIn.IssuedAt, signIn.Generation).Scan(&fences); err != nil {
		return err
	}
	if fences > 0 {
		return ErrNotFound
	}
	if err := u.insertUser(ctx, tx, user); err != nil {
		return err
	}
	return tx.Commit()
}

// execQuerier is *sql.DB or *sql.Tx.
type execQuerier interface {
	ExecContext(context.Context, string, ...any) (sql.Result, error)
	QueryRowContext(context.Context, string, ...any) *sql.Row
}

const removedPrefix = "removed:"

// RemovedUsername is the username of a removed person's account, whose own name is free again.
func RemovedUsername(id string) string { return removedPrefix + id }

// reservedUsername reports whether user has a RemovedUsername that is not theirs: only a KyIdentity
// account that is not in use has one, its own.
func reservedUsername(user *User) bool {
	if !strings.HasPrefix(strings.ToLower(strings.TrimSpace(user.Username)), removedPrefix) {
		return false
	}
	unused := user.SSOProvider == "kyidentity" && (user.Status == "inactive" || user.Status == "deleted")
	return !unused || user.ID == "" || user.Username != RemovedUsername(user.ID)
}

// freeStaleUsername takes user's username from another KyIdentity account that is not in use, and
// records it. KyIdentity gives a name to one person at a time, so its new holder proves that the old
// one's here is out of date: the app hears of no rename while it is off for that person. That holds
// across organizations too, KyIdentity's usernames are unique over all of them. The old holder gets
// their present name when they are enabled again. Call it once user's own row is locked and known to
// stay. Two people who take each other's name lock the two rows crosswise: againAfterDeadlock.
func (u *userStore) freeStaleUsername(ctx context.Context, tx *sql.Tx, user *User) error {
	if user.SSOProvider != "kyidentity" || user.Status != "active" || reservedUsername(user) {
		return nil
	}
	var from string
	err := tx.QueryRowContext(ctx, u.store.rebind(`UPDATE users SET username = '`+removedPrefix+`' || id, display_name = CASE WHEN display_name = '' AND status = 'inactive' THEN username ELSE display_name END
 WHERE username = ? AND id <> ? AND sso_provider = 'kyidentity' AND status IN ('inactive', 'deleted')
 AND NOT EXISTS (SELECT 1 FROM server_settings z WHERE z.key LIKE 'installer.user.%' AND 'usr_' || substr(z.key,16,24) = users.id) RETURNING id`), user.Username, user.ID).Scan(&from)
	if errors.Is(err, sql.ErrNoRows) {
		return nil
	}
	if err != nil {
		return uniqueError(err)
	}
	_, err = tx.ExecContext(ctx, u.store.rebind(`INSERT INTO audit_records (action, resource, details, created_at) VALUES ('sso.username_freed', ?, ?, ?)`),
		"user:"+from, fmt.Sprintf("taken_by=%q", user.ID), time.Now().UTC())
	return err
}

// againAfterDeadlock runs a transaction once more when PostgreSQL ended it to resolve a deadlock.
func againAfterDeadlock(run func() error) error {
	err := run()
	if ErrorCode(err) == "40P01" {
		err = run()
	}
	return err
}

// usernameTaken returns ErrUsernameTaken when another account holds user's username, or it is
// reserved, so a clash is a typed error on both engines rather than a driver-specific constraint
// failure.
func (u *userStore) usernameTaken(ctx context.Context, tx *sql.Tx, user *User) error {
	if reservedUsername(user) {
		return ErrUsernameTaken
	}
	var one int
	err := tx.QueryRowContext(ctx, u.store.rebind(`SELECT 1 FROM users WHERE username = ? AND id <> ?`), user.Username, user.ID).Scan(&one)
	if err == nil {
		return ErrUsernameTaken
	}
	if errors.Is(err, sql.ErrNoRows) {
		return nil
	}
	return err
}

func (u *userStore) insertUser(ctx context.Context, tx *sql.Tx, user *User) error {
	if err := u.freeStaleUsername(ctx, tx, user); err != nil {
		return err
	}
	if err := u.usernameTaken(ctx, tx, user); err != nil {
		return err
	}
	now := time.Now().UTC()
	if user.CreatedAt.IsZero() {
		user.CreatedAt = now
	}
	if user.UpdatedAt.IsZero() {
		user.UpdatedAt = now
	}
	if user.RecoveryCodesHash == "" {
		user.RecoveryCodesHash = "[]"
	}

	q := u.store.rebind(`
INSERT INTO users (
    id, username, email, display_name, password_hash, role, status,
    sso_provider, sso_subject, org_id, totp_secret_enc, totp_enabled,
    recovery_codes_hash, push_device_id, must_change_password,
    created_at, updated_at, last_login_at
) SELECT ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ? WHERE (? <> 'kyidentity' OR NOT EXISTS (SELECT 1 FROM server_settings WHERE key='installer.config'))
`)

	var lastLogin sql.NullTime
	if user.LastLoginAt != nil {
		lastLogin = sql.NullTime{Time: *user.LastLoginAt, Valid: true}
	}

	result, err := tx.ExecContext(ctx, q,
		user.ID, user.Username, user.Email, user.DisplayName, user.PasswordHash,
		user.Role, user.Status, user.SSOProvider, user.SSOSubject, user.OrgID,
		user.TOTPSecretEnc, user.TOTPEnabled, user.RecoveryCodesHash,
		user.PushDeviceID, user.MustChangePassword,
		user.CreatedAt, user.UpdatedAt, lastLogin, user.SSOProvider,
	)
	if err != nil {
		return uniqueError(err)
	}
	n, err := result.RowsAffected()
	if err != nil {
		return err
	}
	if n != 1 {
		return errors.New("managed identity requires installer directory")
	}
	return nil
}

// uniqueError types a users-table unique violation: on username (a write that lost a race after
// usernameTaken passed) ErrUsernameTaken, any other ErrAlreadyExists. The wording is the
// engines': SQLite names table.column, Postgres the column constraint users_username_key.
func uniqueError(err error) error {
	if err != nil && (strings.HasPrefix(err.Error(), "constraint failed: erased_subject (") || strings.HasPrefix(err.Error(), "ERROR: erased_subject (SQLSTATE 23514)")) {
		return ErrSubjectErased
	}
	if err == nil {
		return nil
	}
	s := err.Error()
	switch {
	case strings.Contains(s, "UNIQUE constraint failed: users.username"), strings.Contains(s, `"users_username_key"`):
		return ErrUsernameTaken
	case strings.Contains(s, "UNIQUE"), strings.Contains(s, "duplicate key"):
		return ErrAlreadyExists
	}
	return err
}

func (u *userStore) scanUser(row interface{ Scan(...any) error }) (*User, error) {
	var user User
	var lastLogin sql.NullTime

	err := row.Scan(
		&user.ID, &user.Username, &user.Email, &user.DisplayName, &user.PasswordHash,
		&user.Role, &user.Status, &user.SSOProvider, &user.SSOSubject, &user.OrgID,
		&user.TOTPSecretEnc, &user.TOTPEnabled, &user.RecoveryCodesHash,
		&user.PushDeviceID, &user.MustChangePassword, &user.TOTPLastCounter,
		&user.CreatedAt, &user.UpdatedAt, &lastLogin,
	)
	if err != nil {
		if errorsIs(err, sql.ErrNoRows) {
			return nil, ErrNotFound
		}
		return nil, err
	}
	if lastLogin.Valid {
		user.LastLoginAt = &lastLogin.Time
	}
	return &user, nil
}

func (u *userStore) GetUserByID(ctx context.Context, id string) (*User, error) {
	q := u.store.rebind(`
SELECT id, username, email, display_name, password_hash, role, status,
       sso_provider, sso_subject, org_id, totp_secret_enc, totp_enabled,
       recovery_codes_hash, push_device_id, must_change_password,
       totp_last_counter, created_at, updated_at, last_login_at
FROM users WHERE id = ?
`)
	return u.scanUser(u.store.db.QueryRowContext(ctx, q, id))
}

// GetLocalUserByUsername finds a password account. Usernames are unique only case-sensitively,
// so an SSO row named as a case variant of a local account must never be returned here.
func (u *userStore) GetLocalUserByUsername(ctx context.Context, username string) (*User, error) {
	q := u.store.rebind(`
SELECT id, username, email, display_name, password_hash, role, status,
       sso_provider, sso_subject, org_id, totp_secret_enc, totp_enabled,
       recovery_codes_hash, push_device_id, must_change_password,
       totp_last_counter, created_at, updated_at, last_login_at
FROM users WHERE sso_provider = 'local' AND LOWER(username) = LOWER(?)
ORDER BY username = ? DESC, id LIMIT 1
`)
	return u.scanUser(u.store.db.QueryRowContext(ctx, q, username, username))
}

func (u *userStore) GetUserByEmail(ctx context.Context, email string) (*User, error) {
	q := u.store.rebind(`
SELECT id, username, email, display_name, password_hash, role, status,
       sso_provider, sso_subject, org_id, totp_secret_enc, totp_enabled,
       recovery_codes_hash, push_device_id, must_change_password,
       totp_last_counter, created_at, updated_at, last_login_at
FROM users WHERE LOWER(email) = LOWER(?)
`)
	return u.scanUser(u.store.db.QueryRowContext(ctx, q, email))
}

func (u *userStore) GetUserBySSO(ctx context.Context, provider, subject string) (*User, error) {
	q := u.store.rebind(`
SELECT id, username, email, display_name, password_hash, role, status,
       sso_provider, sso_subject, org_id, totp_secret_enc, totp_enabled,
       recovery_codes_hash, push_device_id, must_change_password,
       totp_last_counter, created_at, updated_at, last_login_at
FROM users WHERE sso_provider = ? AND sso_subject = ?
`)
	return u.scanUser(u.store.db.QueryRowContext(ctx, q, provider, subject))
}

func (u *userStore) UpdateUser(ctx context.Context, user *User) error {
	if reservedUsername(user) {
		return ErrUsernameTaken
	}
	user.UpdatedAt = time.Now().UTC()
	var lastLogin sql.NullTime
	if user.LastLoginAt != nil {
		lastLogin = sql.NullTime{Time: *user.LastLoginAt, Valid: true}
	}

	q := u.store.rebind(`
UPDATE users SET
    username = ?, email = ?, display_name = ?, password_hash = ?,
    role = ?, status = ?, sso_provider = ?, sso_subject = ?,
    totp_secret_enc = ?, totp_enabled = ?, recovery_codes_hash = ?,
    push_device_id = ?, must_change_password = ?, updated_at = ?,
    last_login_at = ?
WHERE id = ? AND NOT EXISTS (SELECT 1 FROM server_settings z WHERE z.key LIKE 'installer.user.%' AND 'usr_' || substr(z.key,16,24) = users.id)
`)

	res, err := u.store.db.ExecContext(ctx, q,
		user.Username, user.Email, user.DisplayName, user.PasswordHash,
		user.Role, user.Status, user.SSOProvider, user.SSOSubject,
		user.TOTPSecretEnc, user.TOTPEnabled, user.RecoveryCodesHash,
		user.PushDeviceID, user.MustChangePassword, user.UpdatedAt,
		lastLogin, user.ID,
	)
	if err != nil {
		return err
	}
	rows, _ := res.RowsAffected()
	if rows == 0 {
		return ErrNotFound
	}
	return nil
}

// UpdateProfile writes only directory-owned fields. Provisioning reads a user, edits it and
// writes it back; including credential columns would let that stale copy undo a concurrent
// password change or recovery-code redemption.
func (u *userStore) UpdateProfile(ctx context.Context, user *User) error {
	_, err := u.updateProfile(ctx, user, false)
	return err
}

// UpdateProfileRevokingGrants is UpdateProfile that, when the write changes the stored role or
// status, also ends every grant the user holds (sessions, pairings, challenges: endGrants, as expired
// for somebody who stays active) and
// ends their bots' tokens (revokeOwnerAgents) in the same transaction, so such a change never commits
// while what it ends survives (a retry would see no change). It reports whether it revoked.
func (u *userStore) UpdateProfileRevokingGrants(ctx context.Context, user *User) (bool, error) {
	return u.updateProfile(ctx, user, true)
}

func (u *userStore) updateProfile(ctx context.Context, user *User, revokeOnChange bool) (bool, error) {
	if reservedUsername(user) {
		return false, ErrUsernameTaken
	}
	user.UpdatedAt = time.Now().UTC()
	tx, err := u.store.db.BeginTx(ctx, nil)
	if err != nil {
		return false, err
	}
	defer tx.Rollback()
	revoke := false
	if revokeOnChange {
		role, status, err := u.lockPrivileges(ctx, tx, user.ID)
		if errors.Is(err, sql.ErrNoRows) {
			return false, ErrNotFound
		} else if err != nil {
			return false, err
		}
		revoke = privilegesChange(role, status, user)
	}
	q := u.store.rebind(`UPDATE users SET username = ?, email = ?, display_name = ?, role = ?, status = ?, updated_at = ? WHERE id = ? AND NOT EXISTS (SELECT 1 FROM server_settings z WHERE z.key LIKE 'installer.user.%' AND 'usr_' || substr(z.key,16,24) = users.id)`)
	res, err := tx.ExecContext(ctx, q, user.Username, user.Email, user.DisplayName, user.Role, user.Status, user.UpdatedAt, user.ID)
	if err != nil {
		return false, err
	}
	if rows, _ := res.RowsAffected(); rows == 0 {
		return false, ErrNotFound
	}
	if revoke {
		if err := revokeOwnerAgents(ctx, u.store, tx, user.ID); err != nil {
			return false, err
		}
		if err := endGrants(ctx, u.store, tx, user.ID, allSignIns, signInAgainIf(user.Status == "active")); err != nil {
			return false, err
		}
	}
	return revoke, tx.Commit()
}

// lockPrivileges locks the user's row (before deleteGrants touches its sessions, the order every
// writer uses) and returns its role and status. A missing row is sql.ErrNoRows.
func (u *userStore) lockPrivileges(ctx context.Context, tx *sql.Tx, userID string) (role, status string, err error) {
	if _, err := tx.ExecContext(ctx, u.store.rebind(`UPDATE users SET id = id WHERE id = ?`), userID); err != nil {
		return "", "", err
	}
	err = tx.QueryRowContext(ctx, u.store.rebind(`SELECT role, status FROM users WHERE id = ?`), userID).Scan(&role, &status)
	return role, status, err
}

// privilegesChange reports whether writing user changes the stored role or status. Going back
// from UserPaused to active is no change: the kept sessions work again.
func privilegesChange(role, status string, user *User) bool {
	if status == UserPaused && user.Status == "active" {
		status = "active"
	}
	return role != user.Role || status != user.Status
}

// directoryWrite advances the subject's directory order and runs write in one transaction.
// The order row outlives the user, so a superseded update cannot recreate a deleted account.
func (u *userStore) directoryWrite(ctx context.Context, user *User, ev DirectoryEvent, write func(*sql.Tx) error) (bool, error) {
	tx, err := u.store.db.BeginTx(ctx, nil)
	if err != nil {
		return false, err
	}
	defer tx.Rollback()
	var managed int
	if err = tx.QueryRowContext(ctx, u.store.rebind("SELECT COUNT(*) FROM server_settings z WHERE z.key LIKE 'installer.user.%' AND 'usr_' || substr(z.key,16,24) = ?"), user.ID).Scan(&managed); err != nil {
		return false, err
	}
	if managed != 0 {
		return false, errors.New("managed directory requires installer authority")
	}

	// Every delivered event ID is kept, applied or not. A -1 resend resets the revision
	// order, which would otherwise make an earlier event eligible to apply again.
	res, err := tx.ExecContext(ctx, u.store.rebind(`INSERT INTO directory_sync_events (provider, event_id) VALUES (?, ?) ON CONFLICT (provider, event_id) DO NOTHING`), user.SSOProvider, ev.ID)
	if err != nil {
		return false, err
	}
	if rows, err := res.RowsAffected(); err != nil || rows == 0 {
		return false, err
	}
	var restoreBump int64
	if ev.Revision == -1 {
		restoreBump = 1
	}
	res, err = tx.ExecContext(ctx, u.store.rebind(`INSERT INTO directory_sync_state (provider, subject, revision, restore_generation) VALUES (?, ?, ?, ?)
ON CONFLICT (provider, subject) DO UPDATE SET revision = excluded.revision,
    restore_generation = directory_sync_state.restore_generation + excluded.restore_generation
WHERE directory_sync_state.revision < excluded.revision OR excluded.revision = -1`), user.SSOProvider, user.SSOSubject, ev.Revision, restoreBump)
	if err != nil {
		return false, err
	}
	if rows, err := res.RowsAffected(); err != nil || rows == 0 {
		// Superseded: keep only the event ID, so this event stays spent.
		return false, errors.Join(err, commitKnown(ctx, tx))
	}
	if err := write(tx); err != nil {
		// A delayed directory delivery cannot recreate an erased subject. Roll back its
		// event/revision writes and acknowledge the permanent tombstone instead.
		if errors.Is(uniqueError(err), ErrSubjectErased) {
			return false, nil
		}
		return false, err
	}
	return true, commitKnown(ctx, tx)
}

// ApplyDirectoryProfile applies a directory profile event. When it changes the stored role or
// status it ends the user's grants (endGrants) and their bots' tokens
// (revokeOwnerAgents) in the same transaction as the profile, the event ID and the revision, so a
// failure leaves the event unspent for redelivery instead of spending it with the old sessions still
// valid. A profile that is UserPaused revokes nothing:
// it ends what PauseUserGrants ends, and only an active person becomes it (directoryStatus: user
// then holds the status that stayed). An empty user.Role keeps the stored one, which user then holds.
// It reports whether the event applied and whether it revoked; a duplicate or superseded event does
// neither.
func (u *userStore) ApplyDirectoryProfile(ctx context.Context, user *User, ev DirectoryEvent) (applied, revoked bool, err error) {
	nextStatus, nextRole := user.Status, user.Role
	err = againAfterDeadlock(func() (err error) {
		user.Status, user.Role = nextStatus, nextRole
		applied, revoked, err = u.applyDirectoryProfile(ctx, user, ev)
		return err
	})
	return applied, revoked, err
}

func (u *userStore) applyDirectoryProfile(ctx context.Context, user *User, ev DirectoryEvent) (applied, revoked bool, err error) {
	applied, err = u.directoryWrite(ctx, user, ev, func(tx *sql.Tx) error {
		revoked = false
		if err := lockSSOIdentity(ctx, u.store, tx, user.SSOSubject, user.OrgID); err != nil {
			return err
		}
		role, status, err := u.lockPrivileges(ctx, tx, user.ID)
		if errors.Is(err, sql.ErrNoRows) || status == "deleted" {
			return nil // the account is gone; only the event is spent
		}
		if err != nil {
			return err
		}
		user.Status = directoryStatus(status, user.Status)
		if user.Role == "" {
			user.Role = role
		}
		if err := u.freeStaleUsername(ctx, tx, user); err != nil {
			return err
		}
		if err := u.usernameTaken(ctx, tx, user); err != nil {
			return err
		}
		change := privilegesChange(role, status, user)
		user.UpdatedAt = time.Now().UTC()
		if _, err := tx.ExecContext(ctx, u.store.rebind(`UPDATE users SET username = ?, email = ?, display_name = ?, role = ?, status = ?, updated_at = ? WHERE id = ?`),
			user.Username, user.Email, user.DisplayName, user.Role, user.Status, user.UpdatedAt, user.ID); err != nil {
			return uniqueError(err)
		}
		if user.Status == UserPaused {
			return pauseGrants(ctx, u.store, tx, user.ID)
		}
		if change {
			if err := revokeOwnerAgents(ctx, u.store, tx, user.ID); err != nil {
				return err
			}
			// Whoever stays active, in another role, only signs in again.
			if err := endGrants(ctx, u.store, tx, user.ID, allSignIns, signInAgainIf(user.Status == "active")); err != nil {
				return err
			}
			revoked = true
		}
		return nil
	})
	return applied, applied && revoked, err
}

// ResetDirectoryMFA deduplicates resets independently of profile ordering. An unseen reset
// still revokes grants after a newer profile delivery, without rewriting that profile. For a person
// without an account it only leaves a fence (fenceMissingPerson). With ev.Until it takes only what was
// signed in up to then.
func (u *userStore) ResetDirectoryMFA(ctx context.Context, user *User, issuer string, ev DirectoryEvent) (bool, error) {
	tx, err := u.store.db.BeginTx(ctx, nil)
	if err != nil {
		return false, err
	}
	defer tx.Rollback()
	var managed int
	if err := tx.QueryRowContext(ctx, u.store.rebind("SELECT COUNT(*) FROM server_settings z WHERE z.key LIKE 'installer.user.%' AND 'usr_' || substr(z.key,16,24) = ?"), user.ID).Scan(&managed); err != nil {
		return false, err
	}
	if managed != 0 {
		return false, errors.New("managed directory requires installer authority")
	}
	res, err := tx.ExecContext(ctx, u.store.rebind(`INSERT INTO directory_sync_events (provider, event_id) VALUES (?, ?) ON CONFLICT (provider, event_id) DO NOTHING`), user.SSOProvider, ev.ID)
	if err != nil {
		return false, err
	}
	if n, err := res.RowsAffected(); err != nil || n == 0 {
		return false, err
	}
	key := fmt.Sprintf("revision:%d", ev.Revision)
	if ev.Revision == -1 {
		key = "restore:" + ev.ID
	}
	fresh, err := recordMFAReset(ctx, u.store, tx, user.SSOProvider, user.SSOSubject, key)
	if err != nil {
		return false, err
	}
	if fresh && user.ID == "" {
		if err := fenceMissingPerson(ctx, u.store, tx, issuer, user, ev.Until); err != nil {
			return false, err
		}
	}
	if !fresh || user.ID == "" {
		return false, commitKnown(ctx, tx)
	}
	if err := lockSSOIdentity(ctx, u.store, tx, user.SSOSubject, user.OrgID); err != nil {
		return false, err
	}
	// As expired: the person stays and only signs in again.
	if err := resetSSOGrants(ctx, u.store, tx, user.ID, ev.Until); err != nil {
		return false, err
	}
	return true, commitKnown(ctx, tx)
}

func (u *userStore) CreateDirectoryUser(ctx context.Context, user *User, ev DirectoryEvent) (created bool, err error) {
	err = againAfterDeadlock(func() (err error) {
		created, err = u.createDirectoryUser(ctx, user, ev)
		return err
	})
	return created, err
}

func (u *userStore) createDirectoryUser(ctx context.Context, user *User, ev DirectoryEvent) (bool, error) {
	created := false
	applied, err := u.directoryWrite(ctx, user, ev, func(tx *sql.Tx) error {
		if err := lockMissingPerson(ctx, u.store, tx, user); err != nil {
			return err
		}
		if user.OrgID != "" {
			// Nothing would ever delete an account created after its org's purge: the event is spent
			// without one. The org row's lock orders this against the deletion.
			err := oneRow(tx.ExecContext(ctx, u.store.rebind(`UPDATE tenants SET id = id WHERE id = ? AND status <> ?`), user.OrgID, TenantStatusDeleted))
			if errors.Is(err, ErrNotFound) {
				return nil
			}
			if err != nil {
				return err
			}
		}
		created = true
		return u.insertUser(ctx, tx, user)
	})
	return applied && created, err
}

func (u *userStore) FenceDirectorySubject(ctx context.Context, user *User, issuer string, ev DirectoryEvent) (bool, error) {
	return u.directoryWrite(ctx, user, ev, func(tx *sql.Tx) error { return fenceMissingPerson(ctx, u.store, tx, issuer, user, 0) })
}

func (u *userStore) DeleteDirectoryUser(ctx context.Context, user *User, issuer string, ev DirectoryEvent) (bool, error) {
	return u.directoryWrite(ctx, user, ev, func(tx *sql.Tx) error {
		if err := lockSSOIdentity(ctx, u.store, tx, user.SSOSubject, user.OrgID); err != nil {
			return err
		}
		// Pairing creation locks this row too; it cannot land behind the grant sweep.
		if _, err := tx.ExecContext(ctx, u.store.rebind("UPDATE users SET id = id WHERE id = ?"), user.ID); err != nil {
			return err
		}
		// The account's own fence goes with its row; this one refuses a sign-in under way.
		// Before the grants, as a logout and a reset: all three then lock the fences before any call.
		if err := recordSubjectFence(ctx, u.store, tx, issuer, user.SSOSubject, user.OrgID, "", time.Now().Unix()); err != nil {
			return err
		}
		if err := revokeOwnerAgents(ctx, u.store, tx, user.ID); err != nil {
			return err
		}
		if err := deleteGrants(ctx, u.store, tx, user.ID); err != nil {
			return err
		}
		if err := rememberSubject(ctx, u.store, tx, user); err != nil {
			return err
		}
		if _, err := tx.ExecContext(ctx, u.store.rebind(`UPDATE session_revocations SET user_id = '', sso_sid = '' WHERE user_id = ?`), user.ID); err != nil {
			return err
		}
		_, err := tx.ExecContext(ctx, u.store.rebind(`DELETE FROM users WHERE id = ?`), user.ID)
		return err
	})
}

// rememberSubject keeps an org-bound account's subject-to-ID mapping when its row goes
// (multi mode only: single-mode accounts carry no org).
func rememberSubject(ctx context.Context, s *SQLStore, tx *sql.Tx, user *User) error {
	if user.ID == "" || user.OrgID == "" || user.SSOSubject == "" {
		return nil
	}
	_, err := tx.ExecContext(ctx, s.rebind(`INSERT INTO user_subjects (provider, subject, user_id, org_id) VALUES (?, ?, ?, ?) ON CONFLICT (provider, subject, user_id) DO NOTHING`),
		user.SSOProvider, user.SSOSubject, user.ID, user.OrgID)
	return err
}

func (u *userStore) UpdateRecoveryCodes(ctx context.Context, userID, oldHashes, newHashes string) error {
	q := u.store.rebind("UPDATE users SET recovery_codes_hash = ?, updated_at = ? WHERE id = ? AND recovery_codes_hash = ?")
	res, err := u.store.db.ExecContext(ctx, q, newHashes, time.Now().UTC(), userID, oldHashes)
	if err != nil {
		return err
	}
	rows, err := res.RowsAffected()
	if err != nil {
		return err
	}
	if rows != 1 {
		return ErrAlreadyExists
	}
	return nil
}

func (u *userStore) SpendTOTPCounter(ctx context.Context, userID string, counter int64) error {
	q := u.store.rebind("UPDATE users SET totp_last_counter = ?, updated_at = ? WHERE id = ? AND totp_last_counter < ?")
	res, err := u.store.db.ExecContext(ctx, q, counter, time.Now().UTC(), userID, counter)
	if err != nil {
		return err
	}
	rows, err := res.RowsAffected()
	if err != nil {
		return err
	}
	if rows != 1 {
		return ErrAlreadyExists
	}
	return nil
}

// SetPendingTOTP stores an encrypted enrolment secret on a local account whose TOTP is off.
// Sign-in ignores it until EnableTOTP.
func (u *userStore) SetPendingTOTP(ctx context.Context, userID, secretEnc string) error {
	q := u.store.rebind(`UPDATE users SET totp_secret_enc = ?, updated_at = ? WHERE id = ? AND sso_provider = 'local' AND totp_enabled = ?`)
	return oneRow(u.store.db.ExecContext(ctx, q, secretEnc, time.Now().UTC(), userID, false))
}

// EnableTOTP turns on the pending secret, still secretEnc, with fresh recovery codes, and
// ends every grant issued before the second factor existed, the sessions as expired. In the same
// transaction next takes the place of the session replaced, which must still exist (ErrNotFound): the
// browser that asked is never without one.
func (u *userStore) EnableTOTP(ctx context.Context, userID, secretEnc, recoveryHashes, replaced string, next *Session) error {
	tx, err := u.store.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	q := u.store.rebind(`UPDATE users SET totp_enabled = ?, recovery_codes_hash = ?, updated_at = ? WHERE id = ? AND sso_provider = 'local' AND totp_enabled = ? AND totp_secret_enc = ?`)
	if err := oneRow(tx.ExecContext(ctx, q, true, recoveryHashes, time.Now().UTC(), userID, false, secretEnc)); err != nil {
		return err
	}
	// The users row is locked: whatever else ends this session has done so, or waits.
	var one int
	if err := tx.QueryRowContext(ctx, u.store.rebind(`SELECT 1 FROM sessions WHERE token_hash = ? AND user_id = ?`), replaced, userID).Scan(&one); err != nil {
		if errorsIs(err, sql.ErrNoRows) {
			return ErrNotFound
		}
		return err
	}
	if err := endGrants(ctx, u.store, tx, userID, allSignIns, endSignInAgain); err != nil {
		return err
	}
	if _, err := tx.ExecContext(ctx, u.store.rebind(`UPDATE session_revocations SET ended_by = ? WHERE token_hash = ?`), string(endRenewed), replaced); err != nil {
		return err
	}
	if err := insertSessionTx(ctx, u.store, tx, next); err != nil {
		return err
	}
	return tx.Commit()
}

// DisableTOTP removes the second factor, its secret and recovery codes.
func (u *userStore) DisableTOTP(ctx context.Context, userID string) error {
	q := u.store.rebind(`UPDATE users SET totp_enabled = ?, totp_secret_enc = '', recovery_codes_hash = '[]', updated_at = ? WHERE id = ? AND totp_enabled = ?`)
	return oneRow(u.store.db.ExecContext(ctx, q, false, time.Now().UTC(), userID, true))
}

// oneRow is ErrNotFound unless the statement changed exactly one row.
func oneRow(res sql.Result, err error) error {
	if err != nil {
		return err
	}
	n, err := res.RowsAffected()
	if err == nil && n != 1 {
		err = ErrNotFound
	}
	return err
}

func (u *userStore) DeleteUser(ctx context.Context, id string) error {
	tx, err := u.store.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback() }()
	// The user row is locked before its sessions, the order every other writer (push registration)
	// uses.
	if _, err := tx.ExecContext(ctx, u.store.rebind(`UPDATE users SET id = id WHERE id = ?`), id); err != nil {
		return err
	}
	if err := revokeOwnerAgents(ctx, u.store, tx, id); err != nil {
		return err
	}
	// Before the row goes, and the sessions with it: each app hears session_revoked, one whose
	// session had only expired too. The records no longer name the person.
	if err := deleteGrants(ctx, u.store, tx, id); err != nil {
		return err
	}
	if _, err := tx.ExecContext(ctx, u.store.rebind(`UPDATE session_revocations SET user_id = '', sso_sid = '' WHERE user_id = ?`), id); err != nil {
		return err
	}
	q := u.store.rebind("DELETE FROM users WHERE id = ? AND NOT EXISTS (SELECT 1 FROM server_settings z WHERE z.key LIKE 'installer.user.%' AND 'usr_' || substr(z.key,16,24) = users.id)")
	res, err := tx.ExecContext(ctx, q, id)
	if err != nil {
		return err
	}
	rows, _ := res.RowsAffected()
	if rows == 0 {
		return ErrNotFound
	}
	return tx.Commit()
}

func (u *userStore) ListUsers(ctx context.Context, offset, limit int, filter UserFilter) ([]*User, int, error) {
	if limit <= 0 {
		limit = 50
	}
	if offset < 0 {
		offset = 0
	}

	where, args := " WHERE 1 = 1", []any{}
	switch filter.Field {
	case UserFieldUsername:
		where, args = where+" AND LOWER(username) = LOWER(?)", []any{filter.Value}
	case UserFieldEmail:
		where, args = where+" AND LOWER(email) = LOWER(?)", []any{filter.Value}
	case UserFieldSubject:
		where, args = where+" AND sso_subject = ?", []any{filter.Value}
	}
	if filter.Provider != "" {
		where, args = where+" AND sso_provider = ?", append(args, filter.Provider)
	}
	if filter.OrgID != "" {
		where, args = where+" AND org_id = ?", append(args, filter.OrgID)
	}
	countQuery := "SELECT COUNT(1) FROM users" + where
	countArgs := args
	listQuery := `
SELECT id, username, email, display_name, password_hash, role, status,
       sso_provider, sso_subject, org_id, totp_secret_enc, totp_enabled,
       recovery_codes_hash, push_device_id, must_change_password,
       totp_last_counter, created_at, updated_at, last_login_at
FROM users` + where + `
ORDER BY created_at DESC LIMIT ? OFFSET ?`
	listArgs := append(append([]any{}, args...), limit, offset)

	var total int
	err := u.store.db.QueryRowContext(ctx, u.store.rebind(countQuery), countArgs...).Scan(&total)
	if err != nil {
		return nil, 0, err
	}

	rows, err := u.store.db.QueryContext(ctx, u.store.rebind(listQuery), listArgs...)
	if err != nil {
		return nil, 0, err
	}
	defer rows.Close()

	var users []*User
	for rows.Next() {
		user, err := u.scanUser(rows)
		if err != nil {
			return nil, 0, err
		}
		users = append(users, user)
	}

	return users, total, rows.Err()
}

func (u *userStore) CountUsers(ctx context.Context) (int, error) {
	var count int
	err := u.store.db.QueryRowContext(ctx, "SELECT COUNT(1) FROM users").Scan(&count)
	return count, err
}

// ---------------------------------------------------------------------
// Session Store
// ---------------------------------------------------------------------

type sessionStore struct {
	store *SQLStore
}

// withPassword serializes credential-derived grants with password replacement.
// Updating the same user row takes a write lock on both supported databases.
func (s *SQLStore) withPassword(ctx context.Context, userID, expectedHash string, apply func(*sql.Tx) error) error {
	return s.withGrant(ctx, userID, expectedHash, false, apply)
}

// withGrant is withPassword; exportOnly asks the org whether its members may export instead of
// whether it is serving.
func (s *SQLStore) withGrant(ctx context.Context, userID, expectedHash string, exportOnly bool, apply func(*sql.Tx) error) error {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	if s.driver == "sqlite" {
		// Reserve SQLite's single writer before reading identity state; a deferred
		// read transaction cannot upgrade after a competing logout commits.
		if _, err := tx.ExecContext(ctx, "UPDATE sso_generation SET generation=generation WHERE id=1"); err != nil {
			return err
		}
	}
	var provider, subject, orgID string
	if err := tx.QueryRowContext(ctx, s.rebind("SELECT sso_provider, sso_subject, org_id FROM users WHERE id = ?"), userID).Scan(&provider, &subject, &orgID); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return ErrNotFound
		}
		return err
	}
	if provider == "kyidentity" {
		if err := lockSSOIdentity(ctx, s, tx, subject, orgID); err != nil {
			return err
		}
	}
	result, err := tx.ExecContext(ctx, s.rebind("UPDATE users SET id = id WHERE id = ? AND password_hash = ? AND status = 'active'"), userID, expectedHash)
	if err != nil {
		return err
	}
	n, err := result.RowsAffected()
	if err != nil {
		return err
	}
	if n != 1 {
		return ErrNotFound
	}
	if err := lockOpenOrg(ctx, s, tx, orgID, exportOnly); err != nil {
		return err
	}
	if err := apply(tx); err != nil {
		return err
	}
	return tx.Commit()
}

// lockOpenOrg: an org-bound person gets an account at sign-in or a grant only while their org is
// active, an export-only grant while it is open for export; otherwise ErrNotFound. Locking the org
// row orders this against a suspension: one that committed first refuses, and one that waits for it
// then ends it with everything else of the org.
func lockOpenOrg(ctx context.Context, s *SQLStore, tx *sql.Tx, orgID string, exportOnly bool) error {
	if orgID == "" {
		return nil
	}
	q, args := "UPDATE tenants SET id = id WHERE id = ? AND status = ? AND NOT EXISTS (SELECT 1 FROM tenant_pending_revocations p WHERE p.tenant_id = tenants.id) AND (NOT EXISTS (SELECT 1 FROM server_settings WHERE key = 'tenancy.mode' AND value = 'multi') OR "+directoryReadySQL+")", []any{orgID, TenantStatusActive}
	if exportOnly {
		q, args = "UPDATE tenants SET id = id WHERE id = ? AND "+exportOpenSQL, []any{orgID}
	}
	return oneRow(tx.ExecContext(ctx, s.rebind(q), args...))
}

func (s *sessionStore) CreateSession(ctx context.Context, sess *Session, expectedPasswordHash string) error {
	if sess.ExportOnly != strings.HasPrefix(sess.TokenHash, ExportSessionPrefix) {
		return errors.New("an export-only session needs a token hash of its own form")
	}
	return s.store.withGrant(ctx, sess.UserID, expectedPasswordHash, sess.ExportOnly, func(tx *sql.Tx) error {
		if err := checkSSOFence(ctx, s.store, tx, sess.UserID, sess.SSOSession); err != nil {
			return err
		}
		// Before succeedTx, which takes away the session this browser has: that one counts here as well.
		if err := s.signInRoleTx(ctx, tx, sess); err != nil {
			return err
		}
		if err := s.succeedTx(ctx, tx, sess); err != nil {
			return err
		}
		return insertSessionTx(ctx, s.store, tx, sess)
	})
}

// signInRoleTx stores the role that sess gives (SSOSession.Role), under the locks of withGrant.
// Another role than before ends what the person has besides sess, as a role change from the directory
// does (ApplyDirectoryProfile). A sign-in older than one they have now is ErrNotFound instead: the
// newer one has decided, unless it is export-only, which decides no role.
func (s *sessionStore) signInRoleTx(ctx context.Context, tx *sql.Tx, sess *Session) error {
	sess.RoleChanged = false
	if sess.Role == "" {
		return nil
	}
	var role string
	var newer int
	if err := tx.QueryRowContext(ctx, s.store.rebind(`SELECT role, (SELECT COUNT(*) FROM sessions WHERE user_id = users.id AND sso_issued_at > ? AND token_hash NOT LIKE '`+ExportSessionPrefix+`%') FROM users WHERE id = ?`), sess.IssuedAt, sess.UserID).Scan(&role, &newer); err != nil {
		return err
	}
	if role == sess.Role {
		return nil
	}
	if newer > 0 {
		return ErrNotFound
	}
	now := time.Now().UTC()
	if _, err := tx.ExecContext(ctx, s.store.rebind(`UPDATE users SET role = ?, updated_at = ? WHERE id = ?`), sess.Role, now, sess.UserID); err != nil {
		return err
	}
	if err := revokeOwnerAgents(ctx, s.store, tx, sess.UserID); err != nil {
		return err
	}
	if err := endGrants(ctx, s.store, tx, sess.UserID, allSignIns, endSignInAgain); err != nil {
		return err
	}
	if _, err := tx.ExecContext(ctx, s.store.rebind(`INSERT INTO audit_records (user_id, action, resource, details, ip_address, created_at) VALUES (?, 'sso.role_changed', 'user', ?, ?, ?)`), sess.UserID, fmt.Sprintf("from=%q to=%q", role, sess.Role), sess.IPAddress, now); err != nil {
		return err
	}
	sess.RoleChanged = true
	return nil
}

// succeedTx looks at the session the browser held before sess (sess.Before). A live one of the same
// person gives way to sess, which stays the same sign-in: one browser has one session, and what ends
// it later finds every tab. Of any other it only notes whether something had ended it.
func (s *sessionStore) succeedTx(ctx context.Context, tx *sql.Tx, sess *Session) error {
	if sess.Before == "" {
		return nil
	}
	now := s.store.now()
	const live = `token_hash = ? AND user_id = ? AND expires_at > ? AND (hard_expires_at IS NULL OR hard_expires_at > ?)`
	args := []any{sess.Before, sess.UserID, now, now}
	if err := s.store.finalizeSessionRingsTx(ctx, tx, true, live, args...); err != nil {
		return err
	}
	var signIn string
	var priorEnded bool
	err := tx.QueryRowContext(ctx, s.store.rebind(`SELECT sign_in, prior_ended FROM sessions WHERE `+live), args...).Scan(&signIn, &priorEnded)
	if errorsIs(err, sql.ErrNoRows) {
		reason, err := s.endReason(ctx, tx, sess.Before)
		sess.PriorEnded = reason == SessionEnded
		return err
	}
	if err != nil {
		return err
	}
	if signIn != "" {
		sess.SignIn, sess.PriorEnded = signIn, priorEnded
	}
	if err := recordSessionEndsTx(ctx, s.store, tx, now, endRenewed, live, args...); err != nil {
		return err
	}
	for _, table := range []string{"session_keyring_bindings", "sessions"} {
		if _, err := tx.ExecContext(ctx, s.store.rebind("DELETE FROM "+table+" WHERE token_hash = ?"), sess.Before); err != nil {
			return err
		}
	}
	sess.Replaced = sess.Before
	return nil
}

func (s *sessionStore) ClearPriorEnded(ctx context.Context, tokenHash string) error {
	_, err := s.store.db.ExecContext(ctx, s.store.rebind(`UPDATE sessions SET prior_ended = 0 WHERE token_hash = ?`), tokenHash)
	return err
}

func insertSessionTx(ctx context.Context, st *SQLStore, tx *sql.Tx, sess *Session) error {
	var hardExpires, lastActive any
	if !sess.HardExpiresAt.IsZero() {
		hardExpires = sess.HardExpiresAt.UTC()
	}
	if sess.LastActiveAt != nil {
		lastActive = sess.LastActiveAt.UTC()
	}
	priorEnded := 0
	if sess.PriorEnded {
		priorEnded = 1
	}
	_, err := tx.ExecContext(ctx, st.rebind(`INSERT INTO sessions (token_hash, user_id, user_agent, ip_address, created_at, expires_at, hard_expires_at, idle_ttl_secs, last_active_at, session_kind, sso_sid, sso_issued_at, sso_generation, sso_issuer, sign_in, prior_ended) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`), sess.TokenHash, sess.UserID, sess.UserAgent, sess.IPAddress, sess.CreatedAt, sess.ExpiresAt, hardExpires, max(int64(sess.IdleTTL/time.Second), 0), lastActive, sess.SessionKind, sess.SID, sess.IssuedAt, sess.Generation, sess.Issuer, sess.SignIn, priorEnded)
	return err
}

func (u *userStore) CompletePasswordChange(ctx context.Context, userID, oldHash, newHash, ip string) error {
	return u.store.withPassword(ctx, userID, oldHash, func(tx *sql.Tx) error {
		now := time.Now().UTC()
		result, err := tx.ExecContext(ctx, u.store.rebind(`UPDATE users SET password_hash = ?, must_change_password = ?, updated_at = ? WHERE id = ? AND must_change_password = ? AND sso_provider = 'local'`), newHash, false, now, userID, true)
		if err != nil {
			return err
		}
		n, err := result.RowsAffected()
		if err != nil {
			return err
		}
		if n != 1 {
			return ErrNotFound
		}
		return u.revokePasswordGrants(ctx, tx, userID, "forced replacement; sessions revoked", ip, now)
	})
}

// ResetAdminPassword is the operator recovery path, including disabled local accounts. The account's
// bot tokens end with its sessions: whoever had it may have made them.
func (u *userStore) ResetAdminPassword(ctx context.Context, userID, newHash string) error {
	tx, err := u.store.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	now := time.Now().UTC()
	result, err := tx.ExecContext(ctx, u.store.rebind(`UPDATE users SET password_hash = ?, must_change_password = ?, status = 'active', role = 'admin', updated_at = ? WHERE id = ? AND sso_provider = 'local'`), newHash, true, now, userID)
	if err != nil {
		return err
	}
	n, err := result.RowsAffected()
	if err != nil {
		return err
	}
	if n != 1 {
		return ErrNotFound
	}
	if err := u.revokePasswordGrants(ctx, tx, userID, "operator reset; sessions revoked", "", now); err != nil {
		return err
	}
	if err := revokeOwnerAgents(ctx, u.store, tx, userID); err != nil {
		return err
	}
	return tx.Commit()
}

// revokePasswordGrants ends every grant after a changed or reset password, the sessions as expired:
// the person only signs in again.
func (u *userStore) revokePasswordGrants(ctx context.Context, tx *sql.Tx, userID, details, ip string, now time.Time) error {
	if err := endGrants(ctx, u.store, tx, userID, allSignIns, endSignInAgain); err != nil {
		return err
	}
	_, err := tx.ExecContext(ctx, u.store.rebind(`INSERT INTO audit_records (user_id, action, resource, details, ip_address, created_at) VALUES (?, ?, ?, ?, ?, ?)`), userID, "auth.password_changed", "user", details, ip, now)
	return err
}

func (s *sessionStore) GetSession(ctx context.Context, tokenHash string) (*Session, error) {
	return s.getSession(ctx, tokenHash, true)
}

// GetSessionWithUser loads both the session and its owning user in one JOIN query, preserving
// GetSession's expiry/tombstone and concurrent-touch retry semantics.
func (s *sessionStore) GetSessionWithUser(ctx context.Context, tokenHash string) (*Session, *User, error) {
	sess, user, _, err := s.getSessionWithUser(ctx, tokenHash, true, nil)
	return sess, user, err
}

// RequestChecks are the inputs of a signed-in request's installer and organization checks,
// read on the primary in the session's own statement (GetSessionForRequest).
type RequestChecks struct {
	// InstallerConfig is the installer.config setting, if InstallerConfigSet (see
	// SQLStore.InstallerUserAllowedWith).
	InstallerConfig    string
	InstallerConfigSet bool
	// OrgServing, when read, is GetTenant's answer for the user's org_id as the org check uses
	// it: the row exists, its effective status is active and its directory is ready. A missing
	// row is false, never active.
	OrgServing *bool
	// OrgExportOpen is read with OrgServing: GetTenant's ExportOpen.
	OrgExportOpen bool
}

// GetSessionForRequest is GetSessionWithUser that also reads the request's RequestChecks in the
// same statement; withOrg adds the user's org (multi mode's org check).
func (s *sessionStore) GetSessionForRequest(ctx context.Context, tokenHash string, withOrg bool) (*Session, *User, *RequestChecks, error) {
	checks := &RequestChecks{}
	if withOrg {
		checks.OrgServing = new(bool)
	}
	return s.getSessionWithUser(ctx, tokenHash, true, checks)
}

func (s *sessionStore) getSessionWithUser(ctx context.Context, tokenHash string, allowRetry bool, checks *RequestChecks) (*Session, *User, *RequestChecks, error) {
	var extraCols, extraJoins string
	if checks != nil {
		extraCols = `,
       CASE WHEN ic.key IS NULL THEN 0 ELSE 1 END, COALESCE(ic.value, '')`
		extraJoins = `
LEFT JOIN server_settings ic ON ic.key = '` + InstallerConfigKey + `'`
		if checks.OrgServing != nil {
			// GetTenant's columns and joins (tenantStatusEvalColsSQL, tenantStatusFromSQL).
			extraCols += `,
       CASE WHEN t.id IS NULL THEN 0 ELSE 1 END, COALESCE(t.id, ''), COALESCE(t.status, ''),
       COALESCE(t.lifecycle_revision, 0),` + tenantStatusEvalColsSQL
			extraJoins += `
LEFT JOIN tenants t ON t.id = u.org_id
LEFT JOIN tenant_directory d ON d.tenant_id = t.id
LEFT JOIN tenant_pending_revocations p ON p.tenant_id = t.id`
		}
	}
	q := s.store.rebind(`
SELECT s.token_hash, s.user_id, s.user_agent, s.ip_address, s.created_at, s.expires_at,
       s.hard_expires_at, s.idle_ttl_secs, s.last_active_at, s.session_kind,
       s.sso_sid, s.sso_issued_at, s.sso_generation, s.sso_issuer, s.keyring_expected, s.sign_in, s.prior_ended,
       u.id, u.username, u.email, u.display_name, u.password_hash,
       u.role, u.status, u.sso_provider, u.sso_subject, u.org_id,
       u.totp_secret_enc, u.totp_enabled, u.recovery_codes_hash,
       u.push_device_id, u.must_change_password, u.totp_last_counter,
       u.created_at, u.updated_at, u.last_login_at` + extraCols + `
FROM sessions s
INNER JOIN users u ON u.id = s.user_id` + extraJoins + `
WHERE s.token_hash = ?
`)
	var sess Session
	var hardExpires, lastActive sql.NullTime
	var idleSecs int64
	var user User
	var lastLogin sql.NullTime
	dest := []any{
		&sess.TokenHash, &sess.UserID, &sess.UserAgent, &sess.IPAddress,
		&sess.CreatedAt, &sess.ExpiresAt, &hardExpires, &idleSecs, &lastActive, &sess.SessionKind,
		&sess.SID, &sess.IssuedAt, &sess.Generation, &sess.Issuer, &sess.KeyringState, &sess.SignIn, &sess.PriorEnded,
		&user.ID, &user.Username, &user.Email, &user.DisplayName, &user.PasswordHash,
		&user.Role, &user.Status, &user.SSOProvider, &user.SSOSubject, &user.OrgID,
		&user.TOTPSecretEnc, &user.TOTPEnabled, &user.RecoveryCodesHash,
		&user.PushDeviceID, &user.MustChangePassword, &user.TOTPLastCounter,
		&user.CreatedAt, &user.UpdatedAt, &lastLogin,
	}
	var installerSet, orgFound, pendingRev, dirEnabled, dirValid, hasDir, cellServed int
	var orgID, orgStatus, dirStatus, tenancyMode, staffOrgID string
	var lifecycleRev, dirRev, exportRev int64
	if checks != nil {
		dest = append(dest, &installerSet, &checks.InstallerConfig)
		if checks.OrgServing != nil {
			dest = append(dest, &orgFound, &orgID, &orgStatus, &lifecycleRev,
				&pendingRev, &dirStatus, &dirEnabled, &dirValid, &dirRev, &exportRev, &hasDir, &tenancyMode, &staffOrgID, &cellServed)
		}
	}
	err := s.store.db.QueryRowContext(ctx, q, tokenHash).Scan(dest...)
	now := s.store.now()
	if err != nil {
		if errorsIs(err, sql.ErrNoRows) {
			kind, terr := s.tombstone(ctx, tokenHash, now)
			if terr != nil {
				return nil, nil, nil, terr
			}
			switch kind {
			case tombstoneRevoked:
				return nil, nil, nil, ErrSessionRevoked
			case tombstoneExpired:
				return nil, nil, nil, ErrSessionExpired
			}
			return nil, nil, nil, ErrNotFound
		}
		return nil, nil, nil, err
	}
	sess.ExportOnly = strings.HasPrefix(sess.TokenHash, ExportSessionPrefix)
	if checks != nil {
		checks.InstallerConfigSet = installerSet != 0
		if checks.OrgServing != nil {
			status, ready := evalTenantStatus(orgID, orgStatus, lifecycleRev, pendingRev != 0, hasDir != 0,
				dirStatus, dirEnabled != 0, dirValid != 0, dirRev, tenancyMode, staffOrgID, cellServed != 0)
			*checks.OrgServing = orgFound != 0 && status == TenantStatusActive && ready
			checks.OrgExportOpen = orgFound != 0 && evalExportOpen(orgStatus, lifecycleRev, dirRev, exportRev, cellServed != 0)
		}
	}
	if hardExpires.Valid {
		sess.HardExpiresAt = hardExpires.Time.UTC()
	}
	if idleSecs > 0 {
		sess.IdleTTL = time.Duration(idleSecs) * time.Second
	}
	if lastActive.Valid {
		t := lastActive.Time.UTC()
		sess.LastActiveAt = &t
	}
	if lastLogin.Valid {
		user.LastLoginAt = &lastLogin.Time
	}
	effectiveExpires := sess.ExpiresAt.UTC()
	if !sess.HardExpiresAt.IsZero() && sess.HardExpiresAt.Before(effectiveExpires) {
		effectiveExpires = sess.HardExpiresAt
	}
	if !now.Before(effectiveExpires) {
		expired, err := s.expireSessionIfExpired(ctx, tokenHash, sess.UserID, sess.SID, now)
		if err != nil {
			return nil, nil, nil, err
		}
		if expired {
			return nil, nil, nil, ErrSessionExpired
		}
		if allowRetry {
			return s.getSessionWithUser(ctx, tokenHash, false, checks)
		}
		return nil, nil, nil, ErrSessionExpired
	}
	return &sess, &user, checks, nil
}

// BatchValidateActiveSessions checks regular (non-agent) sessions in batched SQL queries on
// the primary and returns a map of tokenHash -> user org_id for sessions that pass session,
// user status, expiry, and installer-config checks right now. Callers in hosted multi-tenant
// mode must additionally enforce tenant-serving checks (e.g., via BatchActiveTenants /
// isTenantActive) per distinct org_id before confirming a session. Sessions absent from the
// returned map (missing, expired, inactive, restricted, or when installer.config is present)
// should be verified individually so expiry tombstones and installer rules run identically.
func (s *SQLStore) BatchValidateActiveSessions(ctx context.Context, sessions map[string]string) (map[string]string, error) {
	if len(sessions) == 0 {
		return nil, nil
	}
	_, err := s.Settings().GetSetting(ctx, InstallerConfigKey)
	if err == nil {
		return map[string]string{}, nil
	}
	if !errors.Is(err, ErrNotFound) {
		return nil, err
	}

	hashes := make([]string, 0, len(sessions))
	for h := range sessions {
		if h != "" {
			hashes = append(hashes, h)
		}
	}
	now := s.now()
	valid := make(map[string]string, len(hashes))

	const chunkSize = 500
	for start := 0; start < len(hashes); start += chunkSize {
		end := min(start+chunkSize, len(hashes))
		chunk := hashes[start:end]
		placeholders := strings.Repeat("?,", len(chunk))
		placeholders = placeholders[:len(placeholders)-1]
		args := make([]any, len(chunk))
		for i, h := range chunk {
			args[i] = h
		}
		q := s.rebind(`
SELECT s.token_hash, s.user_id, s.expires_at, s.hard_expires_at,
       u.status, u.must_change_password, u.org_id
FROM sessions s
INNER JOIN users u ON u.id = s.user_id
WHERE s.token_hash IN (` + placeholders + `)
`)
		rows, err := s.db.QueryContext(ctx, q, args...)
		if err != nil {
			return nil, err
		}
		for rows.Next() {
			var tokHash, userID, status, orgID string
			var expiresAt time.Time
			var hardExpires sql.NullTime
			var mustChange bool
			if err := rows.Scan(&tokHash, &userID, &expiresAt, &hardExpires, &status, &mustChange, &orgID); err != nil {
				_ = rows.Close()
				return nil, err
			}
			if sessions[tokHash] != userID || status != "active" || mustChange {
				continue
			}
			effectiveExpires := expiresAt.UTC()
			if hardExpires.Valid && hardExpires.Time.UTC().Before(effectiveExpires) {
				effectiveExpires = hardExpires.Time.UTC()
			}
			if !now.Before(effectiveExpires) {
				continue
			}
			valid[tokHash] = orgID
		}
		if err := rows.Err(); err != nil {
			_ = rows.Close()
			return nil, err
		}
		_ = rows.Close()
	}

	return valid, nil
}

func (s *sessionStore) getSession(ctx context.Context, tokenHash string, allowRetry bool) (*Session, error) {
	q := s.store.rebind(`
SELECT token_hash, user_id, user_agent, ip_address, created_at, expires_at, hard_expires_at, idle_ttl_secs, last_active_at, session_kind, sso_sid, sso_issued_at, sso_generation, sso_issuer, keyring_expected, sign_in, prior_ended
FROM sessions WHERE token_hash = ?
`)
	var sess Session
	var hardExpires, lastActive sql.NullTime
	var idleSecs int64
	err := s.store.db.QueryRowContext(ctx, q, tokenHash).Scan(
		&sess.TokenHash, &sess.UserID, &sess.UserAgent, &sess.IPAddress,
		&sess.CreatedAt, &sess.ExpiresAt, &hardExpires, &idleSecs, &lastActive, &sess.SessionKind,
		&sess.SID, &sess.IssuedAt, &sess.Generation, &sess.Issuer, &sess.KeyringState, &sess.SignIn, &sess.PriorEnded,
	)
	sess.ExportOnly = strings.HasPrefix(sess.TokenHash, ExportSessionPrefix)
	now := s.store.now()
	if err != nil {
		if errorsIs(err, sql.ErrNoRows) {
			kind, terr := s.tombstone(ctx, tokenHash, now)
			if terr != nil {
				return nil, terr
			}
			switch kind {
			case tombstoneRevoked:
				return nil, ErrSessionRevoked
			case tombstoneExpired:
				return nil, ErrSessionExpired
			}
			return nil, ErrNotFound
		}
		return nil, err
	}
	if hardExpires.Valid {
		sess.HardExpiresAt = hardExpires.Time.UTC()
	}
	if idleSecs > 0 {
		sess.IdleTTL = time.Duration(idleSecs) * time.Second
	}
	if lastActive.Valid {
		t := lastActive.Time.UTC()
		sess.LastActiveAt = &t
	}
	effectiveExpires := sess.ExpiresAt.UTC()
	if !sess.HardExpiresAt.IsZero() && sess.HardExpiresAt.Before(effectiveExpires) {
		effectiveExpires = sess.HardExpiresAt
	}
	if !now.Before(effectiveExpires) {
		// Delete and tombstone only if the persisted row is still expired (a concurrent
		// TouchSession may have extended a sliding session after our SELECT).
		expired, err := s.expireSessionIfExpired(ctx, tokenHash, sess.UserID, sess.SID, now)
		if err != nil {
			return nil, err
		}
		if expired {
			return nil, ErrSessionExpired
		}
		if allowRetry {
			return s.getSession(ctx, tokenHash, false)
		}
		return nil, ErrSessionExpired
	}
	return &sess, nil
}

func (s *sessionStore) TouchSession(ctx context.Context, tokenHash string, expiresAt, activeAt time.Time) error {
	// Never slide past hard_expires_at or backwards on an out-of-order concurrent request.
	next := expiresAt.UTC()
	act := activeAt.UTC()
	if s.store.driver == "postgres" {
		_, err := s.store.db.ExecContext(ctx, `
UPDATE sessions
SET expires_at = LEAST($1::timestamptz, COALESCE(hard_expires_at, $1::timestamptz)),
    last_active_at = $2
WHERE token_hash = $3
  AND expires_at < LEAST($1::timestamptz, COALESCE(hard_expires_at, $1::timestamptz))
`, next, act, tokenHash)
		return err
	}
	tx, err := s.store.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback() }()
	var currentExpires time.Time
	var hardExpires sql.NullTime
	err = tx.QueryRowContext(ctx, `SELECT expires_at, hard_expires_at FROM sessions WHERE token_hash = ?`, tokenHash).Scan(&currentExpires, &hardExpires)
	if errorsIs(err, sql.ErrNoRows) {
		return nil
	}
	if err != nil {
		return err
	}
	if hardExpires.Valid && next.After(hardExpires.Time.UTC()) {
		next = hardExpires.Time.UTC()
	}
	if !next.After(currentExpires.UTC()) {
		return nil
	}
	if _, err := tx.ExecContext(ctx, `UPDATE sessions SET expires_at = ?, last_active_at = ? WHERE token_hash = ?`, next, act, tokenHash); err != nil {
		return err
	}
	return tx.Commit()
}

func (s *sessionStore) ClampSessionCeiling(ctx context.Context, tokenHash string, expiresAt, hardExpiresAt, activeAt time.Time, idleTTL time.Duration, kind string) error {
	idleSecs := int64(idleTTL / time.Second)
	if idleSecs < 0 {
		idleSecs = 0
	}
	next := expiresAt.UTC()
	hard := hardExpiresAt.UTC()
	if next.After(hard) {
		next = hard
	}
	act := activeAt.UTC()
	if s.store.driver == "postgres" {
		_, err := s.store.db.ExecContext(ctx, `
UPDATE sessions
SET expires_at = LEAST(expires_at, $1::timestamptz),
    hard_expires_at = LEAST(expires_at, $2::timestamptz),
    idle_ttl_secs = $3,
    last_active_at = $4,
    session_kind = $5
WHERE token_hash = $6 AND hard_expires_at IS NULL
`, next, hard, idleSecs, act, kind, tokenHash)
		return err
	}
	tx, err := s.store.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback() }()
	var cur time.Time
	var existingHard sql.NullTime
	err = tx.QueryRowContext(ctx, `SELECT expires_at, hard_expires_at FROM sessions WHERE token_hash = ?`, tokenHash).Scan(&cur, &existingHard)
	if errorsIs(err, sql.ErrNoRows) || (err == nil && existingHard.Valid) {
		return nil
	}
	if err != nil {
		return err
	}
	curUTC := cur.UTC()
	if curUTC.Before(hard) {
		hard = curUTC
	}
	if curUTC.Before(next) {
		next = curUTC
	}
	if next.After(hard) {
		next = hard
	}
	if _, err := tx.ExecContext(ctx, `UPDATE sessions SET expires_at = ?, hard_expires_at = ?, idle_ttl_secs = ?, last_active_at = ?, session_kind = ? WHERE token_hash = ? AND hard_expires_at IS NULL`, next, hard, idleSecs, act, kind, tokenHash); err != nil {
		return err
	}
	return tx.Commit()
}

func (s *sessionStore) ExpireSessionToken(ctx context.Context, tokenHash string) error {
	var userID, sid string
	err := s.store.db.QueryRowContext(ctx, s.store.rebind(`SELECT user_id, sso_sid FROM sessions WHERE token_hash = ?`), tokenHash).Scan(&userID, &sid)
	if errorsIs(err, sql.ErrNoRows) {
		return nil
	}
	if err != nil {
		return err
	}
	return s.expireSession(ctx, tokenHash, userID, sid)
}

// SetKeyringBinding records the sign-in's keyring outcome on the session and, when there is
// a binding, stores it for one claim. Expired rows go with it.
func (s *sessionStore) SetKeyringBinding(ctx context.Context, tokenHash string, state int, binding string, expiresAt time.Time) error {
	tx, err := s.store.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback() }()
	res, err := tx.ExecContext(ctx, s.store.rebind(`UPDATE sessions SET keyring_expected = ? WHERE token_hash = ?`), state, tokenHash)
	if err != nil {
		return err
	}
	if n, err := res.RowsAffected(); err != nil || n != 1 {
		return ErrNotFound
	}
	if _, err := tx.ExecContext(ctx, s.store.rebind(`DELETE FROM session_keyring_bindings WHERE expires_at <= ? OR token_hash = ?`), time.Now().Unix(), tokenHash); err != nil {
		return err
	}
	if binding != "" {
		if _, err := tx.ExecContext(ctx, s.store.rebind(`INSERT INTO session_keyring_bindings (token_hash, binding, expires_at) VALUES (?, ?, ?)`), tokenHash, binding, expiresAt.Unix()); err != nil {
			return err
		}
	}
	return tx.Commit()
}

// ClaimKeyringBinding deletes and returns the binding in one statement, so a replay finds none.
func (s *sessionStore) ClaimKeyringBinding(ctx context.Context, tokenHash string) (string, error) {
	var binding string
	err := s.store.db.QueryRowContext(ctx, s.store.rebind(`DELETE FROM session_keyring_bindings WHERE token_hash = ? AND expires_at > ? RETURNING binding`), tokenHash, time.Now().Unix()).Scan(&binding)
	if errorsIs(err, sql.ErrNoRows) {
		return "", ErrNotFound
	}
	return binding, err
}

func (s *sessionStore) DeleteSession(ctx context.Context, tokenHash string) error {
	tx, err := s.store.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback() }()
	if err := s.store.finalizeSessionRingsTx(ctx, tx, true, `token_hash = ?`, tokenHash); err != nil {
		return err
	}
	if _, err := tx.ExecContext(ctx, s.store.rebind("DELETE FROM sessions WHERE token_hash = ?"), tokenHash); err != nil {
		return err
	}
	if _, err := tx.ExecContext(ctx, s.store.rebind("DELETE FROM session_keyring_bindings WHERE token_hash = ?"), tokenHash); err != nil {
		return err
	}
	return tx.Commit()
}

// DeleteUserSessions revokes every grant the user holds: sessions, pending MFA challenges,
// device pairings (which would otherwise still mint a session) and QR encryption pairings
// (which would otherwise still hand out the account's keys).
func (s *sessionStore) DeleteUserSessions(ctx context.Context, userID string) error {
	tx, err := s.store.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	// The user row first, as every other caller: a session being created is swept too, with its record.
	if _, err := tx.ExecContext(ctx, s.store.rebind(`UPDATE users SET id = id WHERE id = ?`), userID); err != nil {
		return err
	}
	if err := deleteGrants(ctx, s.store, tx, userID); err != nil {
		return err
	}
	return tx.Commit()
}

// PauseUserGrants is DeleteUserSessions for a member of an org that stopped serving but is not
// deleted: open rings, call seats and pending sign-in steps end, while sessions stay (the org
// check refuses them) with no revocation on record, because clients delete their local data on
// session_revoked. Push registrations stay too: every send checks the org.
func (s *sessionStore) PauseUserGrants(ctx context.Context, userID string) error {
	tx, err := s.store.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	if err := pauseGrants(ctx, s.store, tx, userID); err != nil {
		return err
	}
	return tx.Commit()
}

func pauseGrants(ctx context.Context, st *SQLStore, tx *sql.Tx, userID string) error {
	// The delivery snapshot lets a ring_end still reach a ringing device: a send through the live
	// target needs an active person in a serving org.
	if err := st.finalizeSessionRingsTx(ctx, tx, true, `user_id = ?`, userID); err != nil {
		return err
	}
	if err := queueCallSeatsTx(ctx, st, tx, `call_seats.user_id=?`, userID); err != nil {
		return err
	}
	for _, table := range []string{"mfa_challenges", "device_pairings", "e2ee_pairings"} {
		if _, err := tx.ExecContext(ctx, st.rebind("DELETE FROM "+table+" WHERE user_id = ?"), userID); err != nil {
			return err
		}
	}
	return nil
}

// deleteGrants revokes every grant the user holds, including sessions that had only expired.
func deleteGrants(ctx context.Context, st *SQLStore, tx *sql.Tx, userID string) error {
	return endGrants(ctx, st, tx, userID, allSignIns, endRevoked)
}

// allSignIns is a before that every sign-in is up to.
const allSignIns = math.MaxInt64

// endGrants is deleteGrants for what the person signed in with up to before (Unix seconds by
// KyIdentity's clock; a session without such a time is always meant). Any other end than endRevoked
// ends the sessions as expired instead (the app keeps its data and asks for a new sign-in) and never
// weakens an earlier record.
func endGrants(ctx context.Context, st *SQLStore, tx *sql.Tx, userID string, before int64, end sessionEnd) error {
	const ended = `user_id = ? AND sso_issued_at <= ?`
	if err := st.finalizeSessionRingsTx(ctx, tx, true, ended, userID, before); err != nil {
		return err
	}
	if err := queueCallSeatsTx(ctx, st, tx, `call_seats.user_id=? AND call_seats.session_hash NOT IN (SELECT token_hash FROM sessions WHERE user_id=? AND sso_issued_at>?)`, userID, userID, before); err != nil {
		return err
	}
	now := time.Now()
	if err := recordSessionEndsTx(ctx, st, tx, now, end, ended, userID, before); err != nil {
		return err
	}
	if err := strengthenTombstonesTx(ctx, st, tx, userID, "", now, end); err != nil {
		return err
	}
	for _, table := range []string{"sessions", "device_pairings"} {
		if _, err := tx.ExecContext(ctx, st.rebind("DELETE FROM "+table+" WHERE "+ended), userID, before); err != nil {
			return err
		}
	}
	// e2ee_pairings: a pending QR offer is a short-lived grant of the account's encryption keys.
	for _, table := range []string{"mfa_challenges", "e2ee_pairings"} {
		if _, err := tx.ExecContext(ctx, st.rebind("DELETE FROM "+table+" WHERE user_id = ?"), userID); err != nil {
			return err
		}
	}
	// A browser's push subscription goes unless a session of its sign-in is left.
	_, err := tx.ExecContext(ctx, st.rebind(`DELETE FROM push_subscriptions WHERE user_id = ? AND (sso_sid = '' OR sso_sid NOT IN (SELECT sso_sid FROM sessions WHERE user_id = ?))`), userID, userID)
	return err
}

// ExpiredSessionBatch bounds one CleanExpiredSessions.
const ExpiredSessionBatch = 500

// CleanExpiredSessions tombstones each expired session as expired before it goes, so a client
// that was offline past the TTL still hears session_expired. It takes up to ExpiredSessionBatch and
// returns how many.
func (s *sessionStore) CleanExpiredSessions(ctx context.Context) (int, error) {
	const expired = `(expires_at <= ? OR (hard_expires_at IS NOT NULL AND hard_expires_at <= ?))`
	now := s.store.now()
	rows, err := s.store.db.QueryContext(ctx, s.store.rebind(`SELECT token_hash FROM sessions WHERE `+expired+` LIMIT ?`), now, now, ExpiredSessionBatch)
	if err != nil {
		return 0, err
	}
	hashes, err := scanStrings(rows)
	if err != nil {
		return 0, err
	}
	tx, err := s.store.db.BeginTx(ctx, nil)
	if err != nil {
		return 0, err
	}
	defer tx.Rollback()
	if len(hashes) == 0 {
		if _, err := tx.ExecContext(ctx, s.store.rebind(`DELETE FROM session_revocations WHERE expires_at <= ?`), now.Unix()); err != nil {
			return 0, err
		}
		return 0, tx.Commit()
	}
	args := make([]any, 0, len(hashes)+2)
	for _, h := range hashes {
		args = append(args, h)
	}
	args = append(args, now, now)
	where := `token_hash IN (` + strings.TrimSuffix(strings.Repeat("?,", len(hashes)), ",") + `) AND ` + expired
	// It locks the sessions first, so none of them is extended between its record and its end.
	if err := s.store.finalizeSessionRingsTx(ctx, tx, true, where, args...); err != nil {
		return 0, err
	}
	if err := recordSessionEndsTx(ctx, s.store, tx, now, endTime, where, args...); err != nil {
		return 0, err
	}
	if _, err := tx.ExecContext(ctx, s.store.rebind(`DELETE FROM sessions WHERE `+where), args...); err != nil {
		return 0, err
	}
	return len(hashes), tx.Commit()
}

func (s *sessionStore) CreateMFAChallenge(ctx context.Context, challenge *MFAChallenge, expectedPasswordHash string) error {
	return s.store.withPassword(ctx, challenge.UserID, expectedPasswordHash, func(tx *sql.Tx) error {
		_, err := tx.ExecContext(ctx, s.store.rebind("INSERT INTO mfa_challenges (token_hash, user_id, expires_at, password_hash) VALUES (?, ?, ?, ?)"), challenge.TokenHash, challenge.UserID, challenge.ExpiresAt, expectedPasswordHash)
		return err
	})
}

func (s *sessionStore) ConsumeMFAChallenge(ctx context.Context, tokenHash string) (string, string, error) {
	tx, err := s.store.db.BeginTx(ctx, nil)
	if err != nil {
		return "", "", err
	}
	defer tx.Rollback()
	q := s.store.rebind("SELECT user_id, expires_at, password_hash FROM mfa_challenges WHERE token_hash = ?")
	var userID, passwordHash string
	var expiresAt time.Time
	if err := tx.QueryRowContext(ctx, q, tokenHash).Scan(&userID, &expiresAt, &passwordHash); err != nil {
		if errorsIs(err, sql.ErrNoRows) {
			return "", "", ErrNotFound
		}
		return "", "", err
	}
	if !time.Now().UTC().Before(expiresAt) {
		return "", "", ErrSessionExpired
	}
	deleteQ := s.store.rebind("DELETE FROM mfa_challenges WHERE token_hash = ?")
	res, err := tx.ExecContext(ctx, deleteQ, tokenHash)
	if err != nil {
		return "", "", err
	}
	rows, err := res.RowsAffected()
	if err != nil || rows != 1 {
		return "", "", ErrNotFound
	}
	if err := tx.Commit(); err != nil {
		return "", "", err
	}
	return userID, passwordHash, nil
}

// ---------------------------------------------------------------------
// Device Pairing Store
// ---------------------------------------------------------------------

type deviceStore struct {
	store *SQLStore
}

func (d *deviceStore) CreatePairing(ctx context.Context, p *DevicePairing, expectedPasswordHash string) error {
	now := d.store.now()
	if p.CreatedAt.IsZero() {
		p.CreatedAt = now
	}
	if p.ExpiresAt.IsZero() {
		p.ExpiresAt = now.Add(90 * time.Second) // 90-second ephemeral pairing standard
	}
	var parentHard any
	if !p.ParentHardExpiresAt.IsZero() {
		parentHard = p.ParentHardExpiresAt.UTC()
	}

	q := d.store.rebind(`
INSERT INTO device_pairings (secret, user_id, device_name, platform, push_token, status, created_at, expires_at, authenticated_at, parent_hard_expires_at, sso_sid, sso_issued_at, sso_generation, sso_issuer)
VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)
`)
	return d.store.withPassword(ctx, p.UserID, expectedPasswordHash, func(tx *sql.Tx) error {
		if err := checkSSOFence(ctx, d.store, tx, p.UserID, p.SSOSession); err != nil {
			return err
		}
		_, err := tx.ExecContext(ctx, q,
			p.Secret, p.UserID, p.DeviceName, p.Platform, p.PushToken,
			p.Status, p.CreatedAt, p.ExpiresAt, p.AuthenticatedAt, parentHard, p.SID, p.IssuedAt, p.Generation, p.Issuer,
		)
		return err
	})
}

func (d *deviceStore) GetPairingBySecret(ctx context.Context, secret string) (*DevicePairing, error) {
	q := d.store.rebind(`
SELECT secret, user_id, device_name, platform, push_token, status, created_at, expires_at, authenticated_at, parent_hard_expires_at, sso_sid, sso_issued_at, sso_generation, sso_issuer
FROM device_pairings WHERE secret = ?
`)
	return d.scanPairing(d.store.db.QueryRowContext(ctx, q, secret))
}

func (d *deviceStore) scanPairing(row interface{ Scan(...any) error }) (*DevicePairing, error) {
	var p DevicePairing
	var parentHard sql.NullTime
	err := row.Scan(
		&p.Secret, &p.UserID, &p.DeviceName, &p.Platform,
		&p.PushToken, &p.Status, &p.CreatedAt, &p.ExpiresAt, &p.AuthenticatedAt, &parentHard, &p.SID, &p.IssuedAt, &p.Generation, &p.Issuer,
	)
	if err != nil {
		if errorsIs(err, sql.ErrNoRows) {
			return nil, ErrNotFound
		}
		return nil, err
	}
	if parentHard.Valid {
		p.ParentHardExpiresAt = parentHard.Time.UTC()
	}
	if d.store.now().After(p.ExpiresAt) {
		return nil, ErrPairingExpired
	}
	return &p, nil
}

func (d *deviceStore) ConsumePairing(ctx context.Context, secret, deviceName, platform, pushToken string) error {
	q := d.store.rebind(`
UPDATE device_pairings SET status = 'consumed', device_name = ?, platform = ?, push_token = ?
WHERE secret = ? AND status = 'pending' AND expires_at > ?
`)
	res, err := d.store.db.ExecContext(ctx, q, deviceName, platform, pushToken, secret, d.store.now())
	if err != nil {
		return err
	}
	rows, _ := res.RowsAffected()
	if rows == 0 {
		return ErrNotFound
	}
	return nil
}

func (d *deviceStore) CleanExpiredPairings(ctx context.Context) error {
	q := d.store.rebind("DELETE FROM device_pairings WHERE expires_at < ?")
	_, err := d.store.db.ExecContext(ctx, q, time.Now().UTC())
	return err
}

// ---------------------------------------------------------------------
// Group Store
// ---------------------------------------------------------------------

type groupStore struct {
	store *SQLStore
}

func (g *groupStore) CreateGroup(ctx context.Context, group *Group) error {
	now := time.Now().UTC()
	if group.CreatedAt.IsZero() {
		group.CreatedAt = now
	}
	if group.UpdatedAt.IsZero() {
		group.UpdatedAt = now
	}

	q := g.store.rebind(`
INSERT INTO groups (id, display_name, external_id, created_at, updated_at)
VALUES (?, ?, ?, ?, ?)
`)
	_, err := g.store.db.ExecContext(ctx, q, group.ID, group.DisplayName, group.ExternalID, group.CreatedAt, group.UpdatedAt)
	if err != nil {
		if strings.Contains(err.Error(), "UNIQUE") || strings.Contains(err.Error(), "duplicate key") {
			return ErrAlreadyExists
		}
		return err
	}
	return nil
}

func (g *groupStore) GetGroupByID(ctx context.Context, id string) (*Group, error) {
	q := g.store.rebind("SELECT id, display_name, external_id, created_at, updated_at FROM groups WHERE id = ?")
	var grp Group
	err := g.store.db.QueryRowContext(ctx, q, id).Scan(&grp.ID, &grp.DisplayName, &grp.ExternalID, &grp.CreatedAt, &grp.UpdatedAt)
	if err != nil {
		if errorsIs(err, sql.ErrNoRows) {
			return nil, ErrNotFound
		}
		return nil, err
	}

	members, err := g.getMembers(ctx, grp.ID)
	if err != nil {
		return nil, err
	}
	grp.Members = members
	return &grp, nil
}

func (g *groupStore) GetGroupByName(ctx context.Context, name string) (*Group, error) {
	q := g.store.rebind("SELECT id, display_name, external_id, created_at, updated_at FROM groups WHERE LOWER(display_name) = LOWER(?)")
	var grp Group
	err := g.store.db.QueryRowContext(ctx, q, name).Scan(&grp.ID, &grp.DisplayName, &grp.ExternalID, &grp.CreatedAt, &grp.UpdatedAt)
	if err != nil {
		if errorsIs(err, sql.ErrNoRows) {
			return nil, ErrNotFound
		}
		return nil, err
	}
	members, err := g.getMembers(ctx, grp.ID)
	if err != nil {
		return nil, err
	}
	grp.Members = members
	return &grp, nil
}

func (g *groupStore) getMembers(ctx context.Context, groupID string) ([]string, error) {
	q := g.store.rebind("SELECT user_id FROM group_members WHERE group_id = ?")
	rows, err := g.store.db.QueryContext(ctx, q, groupID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	var members []string
	for rows.Next() {
		var uid string
		if err := rows.Scan(&uid); err == nil {
			members = append(members, uid)
		}
	}
	return members, rows.Err()
}

func (g *groupStore) UpdateGroup(ctx context.Context, group *Group) error {
	group.UpdatedAt = time.Now().UTC()
	q := g.store.rebind("UPDATE groups SET display_name = ?, external_id = ?, updated_at = ? WHERE id = ?")
	res, err := g.store.db.ExecContext(ctx, q, group.DisplayName, group.ExternalID, group.UpdatedAt, group.ID)
	if err != nil {
		return err
	}
	rows, _ := res.RowsAffected()
	if rows == 0 {
		return ErrNotFound
	}
	return nil
}

func (g *groupStore) DeleteGroup(ctx context.Context, id string) error {
	q := g.store.rebind("DELETE FROM groups WHERE id = ?")
	res, err := g.store.db.ExecContext(ctx, q, id)
	if err != nil {
		return err
	}
	rows, _ := res.RowsAffected()
	if rows == 0 {
		return ErrNotFound
	}
	return nil
}

func (g *groupStore) ListGroups(ctx context.Context, offset, limit int) ([]*Group, int, error) {
	if limit <= 0 {
		limit = 50
	}
	if offset < 0 {
		offset = 0
	}

	var count int
	err := g.store.db.QueryRowContext(ctx, "SELECT COUNT(1) FROM groups").Scan(&count)
	if err != nil {
		return nil, 0, err
	}

	q := g.store.rebind("SELECT id, display_name, external_id, created_at, updated_at FROM groups ORDER BY display_name ASC LIMIT ? OFFSET ?")
	rows, err := g.store.db.QueryContext(ctx, q, limit, offset)
	if err != nil {
		return nil, 0, err
	}
	defer rows.Close()

	var groups []*Group
	for rows.Next() {
		var grp Group
		if err := rows.Scan(&grp.ID, &grp.DisplayName, &grp.ExternalID, &grp.CreatedAt, &grp.UpdatedAt); err != nil {
			return nil, 0, err
		}
		groups = append(groups, &grp)
	}

	for _, grp := range groups {
		members, _ := g.getMembers(ctx, grp.ID)
		grp.Members = members
	}

	return groups, count, rows.Err()
}

// GroupMemberError is WriteGroup's refusal of a member that is not an account of its provider.
type GroupMemberError struct{ ID string }

func (e *GroupMemberError) Error() string { return "group member " + e.ID + " is not allowed" }

func (g *groupStore) WriteGroup(ctx context.Context, group *Group, create bool, memberProvider string) error {
	tx, err := g.store.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	now := time.Now().UTC()
	group.UpdatedAt = now
	if create {
		if group.CreatedAt.IsZero() {
			group.CreatedAt = now
		}
		if _, err := tx.ExecContext(ctx, g.store.rebind(`INSERT INTO groups (id, display_name, external_id, created_at, updated_at) VALUES (?, ?, ?, ?, ?)`),
			group.ID, group.DisplayName, group.ExternalID, group.CreatedAt, group.UpdatedAt); err != nil {
			return uniqueError(err)
		}
	} else {
		res, err := tx.ExecContext(ctx, g.store.rebind(`UPDATE groups SET display_name = ?, external_id = ?, updated_at = ? WHERE id = ?`),
			group.DisplayName, group.ExternalID, group.UpdatedAt, group.ID)
		if err != nil {
			return uniqueError(err)
		}
		if n, _ := res.RowsAffected(); n == 0 {
			return ErrNotFound
		}
		if _, err := tx.ExecContext(ctx, g.store.rebind(`DELETE FROM group_members WHERE group_id = ?`), group.ID); err != nil {
			return err
		}
	}
	seen := make(map[string]bool, len(group.Members))
	for _, id := range group.Members {
		if seen[id] {
			continue
		}
		seen[id] = true
		var provider string
		err := tx.QueryRowContext(ctx, g.store.rebind(`SELECT sso_provider FROM users WHERE id = ?`), id).Scan(&provider)
		if errors.Is(err, sql.ErrNoRows) || (err == nil && provider != memberProvider) {
			return &GroupMemberError{ID: id}
		}
		if err != nil {
			return err
		}
		if _, err := tx.ExecContext(ctx, g.store.rebind(`INSERT INTO group_members (group_id, user_id) VALUES (?, ?)`), group.ID, id); err != nil {
			return err
		}
	}
	return tx.Commit()
}

func (g *groupStore) AddGroupMember(ctx context.Context, groupID, userID string) error {
	q := g.store.rebind("INSERT INTO group_members (group_id, user_id) VALUES (?, ?) ON CONFLICT DO NOTHING")
	_, err := g.store.db.ExecContext(ctx, q, groupID, userID)
	return err
}

func (g *groupStore) RemoveGroupMember(ctx context.Context, groupID, userID string) error {
	q := g.store.rebind("DELETE FROM group_members WHERE group_id = ? AND user_id = ?")
	_, err := g.store.db.ExecContext(ctx, q, groupID, userID)
	return err
}

func (g *groupStore) GetUserGroups(ctx context.Context, userID string) ([]*Group, error) {
	q := g.store.rebind(`
SELECT g.id, g.display_name, g.external_id, g.created_at, g.updated_at
FROM groups g
JOIN group_members gm ON g.id = gm.group_id
WHERE gm.user_id = ?
ORDER BY g.display_name ASC
`)
	rows, err := g.store.db.QueryContext(ctx, q, userID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	var groups []*Group
	for rows.Next() {
		var grp Group
		if err := rows.Scan(&grp.ID, &grp.DisplayName, &grp.ExternalID, &grp.CreatedAt, &grp.UpdatedAt); err != nil {
			return nil, err
		}
		groups = append(groups, &grp)
	}
	return groups, rows.Err()
}

// ---------------------------------------------------------------------
// Audit Store
// ---------------------------------------------------------------------

type auditStore struct {
	store *SQLStore
}

// LatestAuditRecord uses insertion order, including when the wall clock moves back.
func (a *auditStore) LatestAuditRecord(ctx context.Context, action string) (*AuditRecord, error) {
	q := a.store.rebind(`SELECT id, user_id, action, resource, details, ip_address, created_at
FROM audit_records WHERE action = ? ORDER BY id DESC LIMIT 1`)
	var r AuditRecord
	err := a.store.db.QueryRowContext(ctx, q, action).Scan(&r.ID, &r.UserID, &r.Action, &r.Resource, &r.Details, &r.IPAddress, &r.CreatedAt)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, ErrNotFound
	}
	if err != nil {
		return nil, err
	}
	return &r, nil
}

// AuditPruneBatch keeps one prune short; the maintenance loop runs one a minute while they are full.
const AuditPruneBatch = 1000

// PruneAudit deletes the oldest rows written before the given time. Without an index on the time
// it reads on until it has a batch, the whole table when there is little to delete. The latest
// backup run stays: the console reads it (LatestAuditRecord).
func (a *auditStore) PruneAudit(ctx context.Context, before time.Time) (int64, error) {
	res, err := a.store.db.ExecContext(ctx, a.store.rebind(`DELETE FROM audit_records WHERE id IN (
 SELECT id FROM audit_records WHERE created_at < ? AND id <> COALESCE((SELECT MAX(id) FROM audit_records WHERE action = 'admin.backup_run'), 0)
 ORDER BY id LIMIT ?)`), before.UTC(), AuditPruneBatch)
	if err != nil {
		return 0, err
	}
	return res.RowsAffected()
}

func (a *auditStore) LogAudit(ctx context.Context, r *AuditRecord) error {
	if r.CreatedAt.IsZero() {
		r.CreatedAt = time.Now().UTC()
	}
	q := a.store.rebind(`
INSERT INTO audit_records (user_id, action, resource, details, ip_address, created_at)
VALUES (?, ?, ?, ?, ?, ?)
`)
	_, err := a.store.db.ExecContext(ctx, q, r.UserID, r.Action, r.Resource, r.Details, r.IPAddress, r.CreatedAt)
	return err
}

func (a *auditStore) ListAuditRecords(ctx context.Context, offset, limit int, prefixes ...string) ([]*AuditRecord, int, error) {
	if limit <= 0 {
		limit = 50
	}
	if offset < 0 {
		offset = 0
	}
	// substr, not LIKE: '_' in "admin.backup_" is a LIKE wildcard, and the engines disagree
	// on LIKE's case rules.
	where, args := "", []any{}
	for i, p := range prefixes {
		if i == 0 {
			where = " WHERE "
		} else {
			where += " OR "
		}
		where += "substr(action, 1, ?) = ?"
		args = append(args, len(p), p)
	}
	var count int
	if err := a.store.db.QueryRowContext(ctx, a.store.rebind("SELECT COUNT(1) FROM audit_records"+where), args...).Scan(&count); err != nil {
		return nil, 0, err
	}
	q := a.store.rebind("SELECT id, user_id, action, resource, details, ip_address, created_at FROM audit_records" +
		where + " ORDER BY id DESC LIMIT ? OFFSET ?")
	rows, err := a.store.db.QueryContext(ctx, q, append(args, limit, offset)...)
	if err != nil {
		return nil, 0, err
	}
	defer rows.Close()
	var records []*AuditRecord
	for rows.Next() {
		var r AuditRecord
		if err := rows.Scan(&r.ID, &r.UserID, &r.Action, &r.Resource, &r.Details, &r.IPAddress, &r.CreatedAt); err != nil {
			return nil, 0, err
		}
		records = append(records, &r)
	}
	return records, count, rows.Err()
}

// ---------------------------------------------------------------------
// Settings Store
// ---------------------------------------------------------------------

type settingsStore struct {
	store *SQLStore
}

func (s *settingsStore) GetSetting(ctx context.Context, key string) (string, error) {
	q := s.store.rebind("SELECT value FROM server_settings WHERE key = ?")
	var val string
	err := s.store.db.QueryRowContext(ctx, q, key).Scan(&val)
	if err != nil {
		if errorsIs(err, sql.ErrNoRows) {
			return "", ErrNotFound
		}
		return "", err
	}
	return val, nil
}

func (s *settingsStore) SetSetting(ctx context.Context, key, val string) error {
	if strings.HasPrefix(key, "installer.") {
		return errors.New("installer-owned setting")
	}
	now := time.Now().UTC()
	q := s.store.rebind(`
INSERT INTO server_settings (key, value, updated_at)
VALUES (?, ?, ?)
ON CONFLICT(key) DO UPDATE SET value = excluded.value, updated_at = excluded.updated_at
`)
	_, err := s.store.db.ExecContext(ctx, q, key, val, now)
	return err
}

func (s *settingsStore) SetSettingOnce(ctx context.Context, key, val string) (string, error) {
	if strings.HasPrefix(key, "installer.") {
		return "", errors.New("installer-owned setting")
	}
	if _, err := s.store.db.ExecContext(ctx, s.store.rebind(`INSERT INTO server_settings (key, value, updated_at) VALUES (?, ?, ?) ON CONFLICT(key) DO NOTHING`),
		key, val, time.Now().UTC()); err != nil {
		return "", err
	}
	return s.GetSetting(ctx, key)
}

func (s *settingsStore) DeleteSetting(ctx context.Context, key string) error {
	if strings.HasPrefix(key, "installer.") {
		return errors.New("installer-owned setting")
	}
	_, err := s.store.db.ExecContext(ctx, s.store.rebind(`DELETE FROM server_settings WHERE key = ?`), key)
	return err
}

func (s *settingsStore) GetAllSettings(ctx context.Context) (map[string]string, error) {
	rows, err := s.store.db.QueryContext(ctx, "SELECT key, value FROM server_settings")
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	settings := make(map[string]string)
	for rows.Next() {
		var k, v string
		if err := rows.Scan(&k, &v); err != nil {
			return nil, err
		}
		settings[k] = v
	}
	return settings, rows.Err()
}

func errorsIs(err, target error) bool {
	if err == nil || target == nil {
		return err == target
	}
	return err == target || strings.Contains(err.Error(), target.Error())
}

func (u *userStore) DirectoryStatuses(ctx context.Context, provider string) (map[string]string, error) {
	rows, err := u.store.db.QueryContext(ctx, u.store.rebind(`SELECT sso_subject, CASE WHEN role='admin' AND EXISTS (SELECT 1 FROM server_settings z WHERE z.key LIKE 'installer.user.%' AND 'usr_' || substr(z.key,16,24) = users.id) THEN 'inactive' ELSE status END FROM users WHERE sso_provider = ? AND sso_subject <> ''
UNION ALL SELECT s.subject, 'deleted' FROM directory_sync_state s
WHERE s.provider = ? AND NOT EXISTS (SELECT 1 FROM users x WHERE x.sso_provider = s.provider AND x.sso_subject = s.subject)`), provider, provider)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := map[string]string{}
	for rows.Next() {
		var sub, status string
		if err := rows.Scan(&sub, &status); err != nil {
			return nil, err
		}
		// Several rows for one subject: any non-active one wins (fail closed).
		if prev, seen := out[sub]; !seen || prev == "active" {
			out[sub] = status
		}
	}
	return out, rows.Err()
}
