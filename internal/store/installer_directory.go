package store

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"github.com/Busnes-app/ky-primitives/applysetup"
	"strconv"
	"time"
)

// ErrDirectoryRefused is an event ApplyInstallerDirectory can never apply as sent. Any other error
// is a temporary failure: the same event may apply when it is sent again.
var ErrDirectoryRefused = errors.New("directory event refused")

func refuseDirectory(why string) error { return fmt.Errorf("%w: %s", ErrDirectoryRefused, why) }

// ErrDirectoryState is this server's own record for the event, its configuration, an identity's
// binding or account or the last event applied, missing, unreadable or changed here. The event is
// not at fault: once the record is repaired it applies as sent.
var ErrDirectoryState = errors.New("retained directory state unreadable")

func directoryState(why string) error { return fmt.Errorf("%w: %s", ErrDirectoryState, why) }

// directoryStatus is the status a directory update to next leaves a person in whose status is
// current. Deleted is final, and only an active person is paused: lifting a pause must not bring
// back someone who was deleted or disabled before it.
func directoryStatus(current, next string) string {
	if current == "deleted" || next == UserPaused && current != "active" {
		return current
	}
	return next
}

// ApplyInstallerDirectory receives authenticated, narrowed directory desired state.
// It updates only an owned subject and preserves role, local credentials and tickets. Taking access
// away needs that subject alone; giving it also needs the role setup assigned.
// It returns the user ID whose access the event ends, so callers can end live
// connections; "" when access stays. again is a replay: it ends nothing, but live connections of
// what the first delivery ended may be left. paused is an inactive profile that revokes nothing
// (UserPaused). until is DirectoryEvent.Until.
func (s *SQLStore) ApplyInstallerDirectory(ctx context.Context, issuer, subject, event, version, digest string, active, paused, administrator bool, orgID string, until int64) (userID string, again bool, err error) {
	revision, err := strconv.ParseUint(version, 10, 64)
	if err != nil || revision == 0 || strconv.FormatUint(revision, 10) != version {
		return "", false, refuseDirectory("invalid directory revision")
	}
	rawConfig, e := s.Settings().GetSetting(ctx, InstallerConfigKey)
	var config applysetup.Common
	if e != nil && !errors.Is(e, ErrNotFound) {
		return "", false, e
	}
	if e != nil || applysetup.DecodeRaw([]byte(rawConfig), &config) != nil || config.SSO == nil || config.SSO.IssuerURL != issuer {
		return "", false, directoryState("configuration")
	}
	managed, _, err := s.InstallerIdentity(ctx, issuer, subject)
	if errors.Is(err, errIdentityNotOwned) {
		return "", false, directoryState("identity binding")
	}
	if err != nil && !errors.Is(err, ErrNotFound) { // an account that is gone is settled below
		return "", false, err
	}
	if !managed {
		return "", false, directoryState("configuration")
	}
	hash := sha256.Sum256([]byte(issuer + "\x00" + subject))
	key := "installer.user." + hex.EncodeToString(hash[:])
	value, err := s.Settings().GetSetting(ctx, key)
	if err != nil && !errors.Is(err, ErrNotFound) {
		return "", false, err
	}
	if err != nil {
		// An account of this identity was assigned once: its record is lost, not the event wrong.
		var accounts int
		if err := s.db.QueryRowContext(ctx, s.rebind("SELECT COUNT(*) FROM users WHERE sso_provider='kyidentity' AND sso_subject=? AND org_id=?"), subject, orgID).Scan(&accounts); err != nil {
			return "", false, err
		}
		if accounts > 0 {
			return "", false, directoryState("identity binding")
		}
		return "", false, refuseDirectory("directory identity is not assigned")
	}
	var owned installerIdentity
	if json.Unmarshal([]byte(value), &owned) != nil || owned.Issuer != issuer || owned.Subject != subject {
		return "", false, directoryState("identity binding")
	}
	status := "inactive"
	switch event {
	case "user.created", "user.updated", "user.mfa_reset":
		if active && (owned.Role != "admin" || administrator) {
			status = "active"
		} else if paused {
			status = UserPaused
		}
	case "user.deleted":
		status = "deleted"
	case "user.deactivated":
	default:
		return "", false, refuseDirectory("unsupported directory event")
	}
	ended := ""
	if status != "active" || event == "user.mfa_reset" {
		ended = owned.UserID
	}
	tx, err := s.db.BeginTx(ctx, &sql.TxOptions{Isolation: sql.LevelSerializable})
	if err != nil {
		return "", false, err
	}
	defer tx.Rollback()
	// Check binding inside the write transaction, before even accepting a duplicate.
	var storedOrg string
	gone := false
	if err := tx.QueryRowContext(ctx, s.rebind("SELECT org_id FROM users WHERE id=? AND sso_provider='kyidentity' AND sso_subject=?"), owned.UserID, subject).Scan(&storedOrg); errors.Is(err, sql.ErrNoRows) {
		// A removal has nothing left to take from an account that is gone: it is recorded as applied.
		// One that is another sign-in's now, or this person's under another ID, isn't gone.
		var accounts int
		if err := tx.QueryRowContext(ctx, s.rebind("SELECT COUNT(*) FROM users WHERE id=? OR sso_provider='kyidentity' AND sso_subject=?"), owned.UserID, subject).Scan(&accounts); err != nil {
			return "", false, err
		}
		if accounts > 0 || status == "active" && event != "user.mfa_reset" {
			return "", false, directoryState("assigned account")
		}
		gone = true
	} else if err != nil {
		return "", false, err
	}
	if !gone && storedOrg != orgID {
		return "", false, fmt.Errorf("%w: %w", ErrDirectoryRefused, ErrForbidden)
	}
	if !gone {
		if err := lockSSOIdentity(ctx, s, tx, subject, orgID); err != nil {
			return "", false, err
		}
	}
	if event == "user.mfa_reset" {
		fresh, err := recordMFAReset(ctx, s, tx, "kyidentity", subject, "revision:"+version)
		if err != nil {
			return "", false, err
		}
		if !fresh {
			return owned.UserID, true, nil
		}
		if err := resetSSOGrants(ctx, s, tx, owned.UserID, until); err != nil {
			return "", false, err
		}
		if _, err := tx.ExecContext(ctx, s.rebind("INSERT INTO audit_records(user_id,action,resource,details,ip_address,created_at) VALUES(?,?,?,?,?,?)"), owned.UserID, "installer.directory_applied", subject, version, "kyidentity", time.Now().UTC()); err != nil {
			return "", false, err
		}
		if err := tx.Commit(); err != nil {
			return "", false, err
		}
		return owned.UserID, false, nil
	}
	stateKey := "installer.directory." + hex.EncodeToString(hash[:])
	var prior string
	err = tx.QueryRowContext(ctx, s.rebind("SELECT value FROM server_settings WHERE key=?"), stateKey).Scan(&prior)
	if err == nil {
		var prev struct {
			Revision uint64
			Digest   string
		}
		if json.Unmarshal([]byte(prior), &prev) != nil || prev.Revision == 0 || prev.Digest == "" {
			return "", false, directoryState("last event")
		}
		if prev.Revision > revision {
			return "", false, refuseDirectory("stale directory event")
		}
		if prev.Revision == revision {
			if prev.Digest != digest {
				return "", false, refuseDirectory("conflicting directory revision")
			}
			return ended, true, nil
		}
	} else if !errors.Is(err, sql.ErrNoRows) {
		return "", false, err
	}
	now := time.Now().UTC()
	if !gone {
		var previousStatus string
		if err = tx.QueryRowContext(ctx, s.rebind("SELECT status FROM users WHERE id=?"), owned.UserID).Scan(&previousStatus); err != nil {
			return "", false, err
		}
		if previousStatus == "deleted" && status == "active" {
			return "", false, refuseDirectory("deleted directory identity cannot be reactivated")
		}
		status = directoryStatus(previousStatus, status)
		result, err := tx.ExecContext(ctx, s.rebind("UPDATE users SET status=?,updated_at=? WHERE id=? AND sso_provider=? AND sso_subject=? AND (? <> 'active' OR role=?)"), status, now, owned.UserID, "kyidentity", subject, status, owned.Role)
		if err != nil {
			return "", false, err
		}
		n, err := result.RowsAffected()
		if err != nil {
			return "", false, err
		}
		if n != 1 { // its role was changed here
			return "", false, directoryState("assigned account")
		}
	}
	if status == UserPaused {
		if err = pauseGrants(ctx, s, tx, owned.UserID); err != nil {
			return "", false, err
		}
	} else if ended != "" {
		if err = revokeSSOGrants(ctx, s, tx, owned.UserID); err != nil {
			return "", false, err
		}
	}
	next, _ := json.Marshal(struct {
		Revision uint64
		Digest   string
	}{revision, digest})
	if _, err = tx.ExecContext(ctx, s.rebind("INSERT INTO server_settings(key,value,updated_at) VALUES(?,?,?) ON CONFLICT(key) DO UPDATE SET value=excluded.value,updated_at=excluded.updated_at"), stateKey, string(next), now); err != nil {
		return "", false, err
	}
	if _, err = tx.ExecContext(ctx, s.rebind("INSERT INTO audit_records(user_id,action,resource,details,ip_address,created_at) VALUES(?,?,?,?,?,?)"), owned.UserID, "installer.directory_applied", subject, version, "kyidentity", now); err != nil {
		return "", false, err
	}
	if err = tx.Commit(); err != nil {
		return "", false, err
	}
	return ended, false, nil
}

func (s *SQLStore) InstallerUserAllowed(ctx context.Context, u *User) (bool, error) {
	if u.SSOProvider != "kyidentity" {
		return true, nil
	}
	raw, err := s.Settings().GetSetting(ctx, InstallerConfigKey)
	if errors.Is(err, ErrNotFound) {
		return true, nil
	}
	if err != nil {
		return false, err
	}
	return s.InstallerUserAllowedWith(ctx, u, raw, true)
}

// InstallerUserAllowedWith is InstallerUserAllowed with installer.config already read on the
// primary in this request (GetSessionForRequest): raw is its value when set.
func (s *SQLStore) InstallerUserAllowedWith(ctx context.Context, u *User, raw string, set bool) (bool, error) {
	if u.SSOProvider != "kyidentity" || !set {
		return true, nil
	}
	var cfg struct {
		SetupID string `json:"setupId"`
		SSO     struct {
			IssuerURL string `json:"issuerUrl"`
		} `json:"sso"`
	}
	if json.Unmarshal([]byte(raw), &cfg) != nil {
		return false, errors.New("invalid owned issuer")
	}
	// A definite "not allowed" is (false, nil): the session is revoked and clients are told so.
	// An error is a store that did not answer (or a corrupt record), never read as a sign-out.
	hash := sha256.Sum256([]byte(cfg.SSO.IssuerURL + "\x00" + u.SSOSubject))
	value, err := s.Settings().GetSetting(ctx, "installer.user."+hex.EncodeToString(hash[:]))
	if errors.Is(err, ErrNotFound) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	var owned installerIdentity
	if err := json.Unmarshal([]byte(value), &owned); err != nil {
		return false, fmt.Errorf("owned identity record: %w", err)
	}
	// u decides, never a second read of the account: a pause that landed since would read as "not
	// allowed" here and revoke a session that the pause keeps.
	return owned.UserID == u.ID && owned.Role == u.Role && u.Status == "active" &&
		owned.SetupID == cfg.SetupID && owned.Issuer == cfg.SSO.IssuerURL && owned.Subject == u.SSOSubject, nil
}
