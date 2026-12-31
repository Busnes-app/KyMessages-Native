package store

import (
	"context"
	"crypto/rand"
	"database/sql"
	"errors"
	"time"
)

func (s *sessionStore) SSOGeneration(ctx context.Context) (int64, error) {
	var generation int64
	err := s.store.db.QueryRowContext(ctx, "SELECT generation FROM sso_generation WHERE id = 1").Scan(&generation)
	return generation, err
}

// subjectFenced holds for a sign-in (sid, sid, issued at, generation) that a subject fence r ends.
// exportFenced is the same for an export-only one and the fences of EndExportSessions, whose sid starts
// with ExportSessionPrefix: they mean nothing to any other sign-in.
const (
	subjectFenced = `(r.sid NOT LIKE '` + ExportSessionPrefix + `%' AND ((r.sid <> '' AND (r.sid = ? OR ? = '')) OR (r.sid = '' AND (r.issued_before >= ? OR r.generation > ?))))`
	exportFenced  = `((r.sid LIKE '` + ExportSessionPrefix + `_%' AND (SUBSTR(r.sid, 8) = ? OR ? = '')) OR (r.sid = '` + ExportSessionPrefix + `' AND (r.issued_before >= ? OR r.generation > ?)))`
)

// Every issuance holds the user row through its fence check and commit. Logout takes the
// same row, so either the new grant is swept or it observes the committed revocation.
func checkSSOFence(ctx context.Context, st *SQLStore, tx *sql.Tx, userID string, binding SSOSession) error {
	var count int
	err := tx.QueryRowContext(ctx, st.rebind(`SELECT COUNT(*) FROM sso_revocations WHERE user_id = ? AND
        ((sid <> '' AND (sid = ? OR ? = '')) OR (sid = '' AND (issued_before >= ? OR generation > ?)))`),
		userID, binding.SID, binding.SID, binding.IssuedAt, binding.Generation).Scan(&count)
	if err != nil {
		return err
	}
	if count > 0 {
		return ErrNotFound
	}
	fences := []string{subjectFenced}
	if binding.ExportOnly {
		fences = append(fences, exportFenced)
	}
	for _, fenced := range fences {
		err := tx.QueryRowContext(ctx, st.rebind(`SELECT COUNT(*) FROM sso_subject_revocations r JOIN users u ON u.id = ?
        WHERE u.sso_provider = 'kyidentity' AND r.subject = u.sso_subject AND r.org_id = u.org_id AND (r.issuer = ? OR ? = '')
        AND `+fenced),
			userID, binding.Issuer, binding.Issuer, binding.SID, binding.SID, binding.IssuedAt, binding.Generation).Scan(&count)
		if err != nil {
			return err
		}
		if count > 0 {
			return ErrNotFound
		}
	}
	return nil
}

// checkSubjectFence is checkSSOFence for a person without an account.
func checkSubjectFence(ctx context.Context, st *SQLStore, tx *sql.Tx, subject, orgID string, binding SSOSession) error {
	var fences int
	err := tx.QueryRowContext(ctx, st.rebind(`SELECT COUNT(*) FROM sso_subject_revocations r WHERE r.issuer = ? AND r.subject = ? AND r.org_id = ? AND `+subjectFenced),
		binding.Issuer, subject, orgID, binding.SID, binding.SID, binding.IssuedAt, binding.Generation).Scan(&fences)
	if err == nil && fences > 0 {
		return ErrNotFound
	}
	return err
}

func (s *sessionStore) CheckSSOSignIn(ctx context.Context, userID, subject, orgID string, signIn SSOSession) error {
	tx, err := s.store.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	var erased int
	if err := tx.QueryRowContext(ctx, s.store.rebind(`SELECT COUNT(*) FROM erased_subjects WHERE subject = ?`), subject).Scan(&erased); err != nil {
		return err
	}
	if erased > 0 {
		return ErrSubjectErased
	}
	if userID == "" {
		return checkSubjectFence(ctx, s.store, tx, subject, orgID, signIn)
	}
	return checkSSOFence(ctx, s.store, tx, userID, signIn)
}

// The identity row exists before an account does. Both logout and grant issuance lock it
// before the user row, so first-login provisioning cannot race past a logout fence.
func lockSSOIdentity(ctx context.Context, st *SQLStore, tx *sql.Tx, subject, orgID string) error {
	_, err := tx.ExecContext(ctx, st.rebind(`INSERT INTO sso_identities (subject,org_id) VALUES (?,?) ON CONFLICT (subject,org_id) DO UPDATE SET subject=excluded.subject`), subject, orgID)
	return err
}

func nextSSOGeneration(ctx context.Context, tx *sql.Tx) (int64, error) {
	// Only revocations advance this counter; ordinary callback starts read the primary.
	if _, err := tx.ExecContext(ctx, "UPDATE sso_generation SET generation = generation + 1 WHERE id = 1"); err != nil {
		return 0, err
	}
	var generation int64
	err := tx.QueryRowContext(ctx, "SELECT generation FROM sso_generation WHERE id = 1").Scan(&generation)
	return generation, err
}

// fenceTime is what a new fence is stored with: a sign-in issued up to issuedBefore is refused, and one
// begun before now, whatever its time, by the generation. With until it is refused by that time alone.
func fenceTime(ctx context.Context, tx *sql.Tx, until int64) (issuedBefore, generation int64, err error) {
	if until > 0 {
		return until, 0, nil
	}
	generation, err = nextSSOGeneration(ctx, tx)
	return time.Now().Unix(), generation, err
}

// keepStricter keeps, of a stored fence and a new one, the later time and the later generation.
func keepStricter(table string) string {
	return `issued_before=CASE WHEN ` + table + `.issued_before>excluded.issued_before THEN ` + table + `.issued_before ELSE excluded.issued_before END,
        generation=CASE WHEN ` + table + `.generation>excluded.generation THEN ` + table + `.generation ELSE excluded.generation END`
}

func recordSSOFence(ctx context.Context, st *SQLStore, tx *sql.Tx, userID string, until int64) error {
	issuedBefore, generation, err := fenceTime(ctx, tx, until)
	if err != nil {
		return err
	}
	_, err = tx.ExecContext(ctx, st.rebind(`INSERT INTO sso_revocations (user_id,sid,issued_before,generation) VALUES (?,'',?,?)
        ON CONFLICT (user_id,sid) DO UPDATE SET `+keepStricter("sso_revocations")), userID, issuedBefore, generation)
	return err
}

func recordSubjectFence(ctx context.Context, st *SQLStore, tx *sql.Tx, issuer, subject, orgID, sid string, issuedAt int64) error {
	generation, err := nextSSOGeneration(ctx, tx)
	if err != nil {
		return err
	}
	return storeSubjectFence(ctx, st, tx, issuer, subject, orgID, sid, issuedAt, generation)
}

func storeSubjectFence(ctx context.Context, st *SQLStore, tx *sql.Tx, issuer, subject, orgID, sid string, issuedBefore, generation int64) error {
	_, err := tx.ExecContext(ctx, st.rebind(`INSERT INTO sso_subject_revocations (issuer,subject,org_id,sid,issued_before,generation) VALUES (?,?,?,?,?,?)
        ON CONFLICT (issuer,subject,org_id,sid) DO UPDATE SET `+keepStricter("sso_subject_revocations")), issuer, subject, orgID, sid, issuedBefore, generation)
	return err
}

// lockMissingPerson takes the identity's lock for a person the caller found no account for, and is
// ErrSubjectHasAccount if they have one by now. Every account of a person is created under this
// lock, so there is never a second one.
func lockMissingPerson(ctx context.Context, st *SQLStore, tx *sql.Tx, user *User) error {
	if err := lockSSOIdentity(ctx, st, tx, user.SSOSubject, user.OrgID); err != nil {
		return err
	}
	var accounts int
	if err := tx.QueryRowContext(ctx, st.rebind(`SELECT COUNT(*) FROM users WHERE sso_provider = ? AND sso_subject = ?`), user.SSOProvider, user.SSOSubject).Scan(&accounts); err != nil {
		return err
	}
	if accounts != 0 {
		return ErrSubjectHasAccount
	}
	return nil
}

// fenceMissingPerson leaves the fence a logout leaves for a person without an account: a sign-in
// under way gets neither an account nor a session. Every sign-in holds the identity's lock for
// both, so it either comes after the fence, or its account is there by now (ErrSubjectHasAccount).
// until is DirectoryEvent.Until: with one, a sign-in issued later is let in.
func fenceMissingPerson(ctx context.Context, st *SQLStore, tx *sql.Tx, issuer string, user *User, until int64) error {
	if err := lockMissingPerson(ctx, st, tx, user); err != nil {
		return err
	}
	issuedBefore, generation, err := fenceTime(ctx, tx, until)
	if err != nil {
		return err
	}
	return storeSubjectFence(ctx, st, tx, issuer, user.SSOSubject, user.OrgID, "", issuedBefore, generation)
}

// Reset revisions have their own replay set; profile revisions cannot supersede them.
func recordMFAReset(ctx context.Context, st *SQLStore, tx *sql.Tx, provider, subject, key string) (bool, error) {
	// Serialize reset admission with a restore resend's generation change. SQLite's
	// write transaction and PostgreSQL's row lock provide the same ordering.
	if _, err := tx.ExecContext(ctx, st.rebind(`UPDATE directory_sync_state SET restore_generation = restore_generation WHERE provider = ? AND subject = ?`), provider, subject); err != nil {
		return false, err
	}
	var generation int64
	err := tx.QueryRowContext(ctx, st.rebind(`SELECT restore_generation FROM directory_sync_state WHERE provider = ? AND subject = ?`), provider, subject).Scan(&generation)
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		return false, err
	}
	res, err := tx.ExecContext(ctx, st.rebind(`INSERT INTO directory_mfa_resets (provider, subject, restore_generation, reset_key) VALUES (?, ?, ?, ?) ON CONFLICT (provider, subject, restore_generation, reset_key) DO NOTHING`), provider, subject, generation, key)
	if err != nil {
		return false, err
	}
	n, err := res.RowsAffected()
	return n == 1, err
}

// revokeSSOGrants runs inside the directory revision transaction, including its fence and the
// person's bot tokens (revokeOwnerAgents, whose lock the caller holds).
func revokeSSOGrants(ctx context.Context, st *SQLStore, tx *sql.Tx, userID string) error {
	return endSSOGrants(ctx, st, tx, userID, 0, endRevoked)
}

// resetSSOGrants is revokeSSOGrants for a two-step reset: the person stays and only signs in again,
// so the sessions end as expired. With until (DirectoryEvent.Until) what they signed in with later
// stays; that second ends.
func resetSSOGrants(ctx context.Context, st *SQLStore, tx *sql.Tx, userID string, until int64) error {
	return endSSOGrants(ctx, st, tx, userID, until, endSignInAgain)
}

func endSSOGrants(ctx context.Context, st *SQLStore, tx *sql.Tx, userID string, until int64, end sessionEnd) error {
	before := until
	if until == 0 {
		before = allSignIns
		if _, err := tx.ExecContext(ctx, st.rebind("UPDATE users SET password_hash = ? WHERE id = ?"), "revoked:"+rand.Text(), userID); err != nil {
			return err
		}
	} else if _, err := tx.ExecContext(ctx, st.rebind("UPDATE users SET id = id WHERE id = ?"), userID); err != nil { // the fence alone refuses a sign-in under way
		return err
	}
	if err := recordSSOFence(ctx, st, tx, userID, until); err != nil {
		return err
	}
	if err := revokeOwnerAgentsBefore(ctx, st, tx, userID, before); err != nil {
		return err
	}
	return endGrants(ctx, st, tx, userID, before, end)
}

// ssoLogoutAccount is the account a verified logout of subject in orgID is for: "" when there is
// none, ErrNotFound when the subject belongs to another org.
func ssoLogoutAccount(ctx context.Context, st *SQLStore, q *sql.Tx, subject, orgID string) (string, error) {
	var userID, accountOrg string
	var count int
	if err := q.QueryRowContext(ctx, st.rebind(`SELECT COUNT(*),COALESCE(MAX(id),''),COALESCE(MAX(org_id),'') FROM users WHERE sso_provider='kyidentity' AND sso_subject=?`), subject).Scan(&count, &userID, &accountOrg); err != nil {
		return "", err
	}
	if count > 1 || (count == 1 && accountOrg != orgID) {
		return "", ErrNotFound
	}
	return userID, nil
}

// ApplySSOLogout checks the immutable subject/org binding before spending the jti. The
// replay record, fence and deletions commit together. Records are deliberately permanent.
func (s *sessionStore) ApplySSOLogout(ctx context.Context, issuer, subject, orgID, sid, jti string, issuedAt int64) (string, []string, error) {
	return s.applySSOLogout(ctx, issuer, subject, orgID, sid, jti, issuedAt, endRevoked)
}

// ApplySSOSignInAgain ends the same sessions as expired: the client keeps its data and asks for a
// new sign-in. A later ApplySSOLogout still turns them into revocations.
func (s *sessionStore) ApplySSOSignInAgain(ctx context.Context, issuer, subject, orgID, sid, jti string, issuedAt int64) (string, []string, error) {
	return s.applySSOLogout(ctx, issuer, subject, orgID, sid, jti, issuedAt, endSignInAgain)
}

// ApplySSORestored is ApplySSOSignInAgain for a logout that only a restore of KyIdentity caused:
// browsers keep their data too, unless something stronger is on record or comes later.
func (s *sessionStore) ApplySSORestored(ctx context.Context, issuer, subject, orgID, sid, jti string, issuedAt int64) (string, []string, error) {
	return s.applySSOLogout(ctx, issuer, subject, orgID, sid, jti, issuedAt, endRestored)
}

// ApplySSOOrgPause is ApplySSOSignInAgain for a logout caused by the org or a pause of the person:
// browsers keep their data too.
func (s *sessionStore) ApplySSOOrgPause(ctx context.Context, issuer, subject, orgID, sid, jti string, issuedAt int64) (string, []string, error) {
	return s.applySSOLogout(ctx, issuer, subject, orgID, sid, jti, issuedAt, endOrg)
}

// EndExportSessions ends the export-only sessions that a logout names, as expired, and refuses such a
// sign-in under way. The person's other sessions, and the logout's jti, are left alone. It answers the
// account the logout is for: "" when there is none, ErrNotFound when the subject belongs to another org.
func (s *sessionStore) EndExportSessions(ctx context.Context, issuer, subject, orgID, sid string, issuedAt int64) (string, error) {
	tx, err := s.store.db.BeginTx(ctx, nil)
	if err != nil {
		return "", err
	}
	defer tx.Rollback()
	if err := lockSSOIdentity(ctx, s.store, tx, subject, orgID); err != nil {
		return "", err
	}
	userID, err := ssoLogoutAccount(ctx, s.store, tx, subject, orgID)
	if err != nil || userID == "" { // nobody without an account signs in to export
		return "", err
	}
	if _, err := tx.ExecContext(ctx, s.store.rebind(`UPDATE users SET id=id WHERE id=?`), userID); err != nil {
		return "", err
	}
	if err := recordSubjectFence(ctx, s.store, tx, issuer, subject, orgID, ExportSessionPrefix+sid, issuedAt); err != nil {
		return "", err
	}
	predicate := "user_id = ? AND token_hash LIKE '" + ExportSessionPrefix + "%'"
	args := []any{userID}
	if sid != "" {
		predicate += " AND (sso_sid = ? OR sso_sid = '')"
		args = append(args, sid)
	}
	if err := s.store.finalizeSessionRingsTx(ctx, tx, true, predicate, args...); err != nil {
		return "", err
	}
	if err := recordSessionEndsTx(ctx, s.store, tx, time.Now(), endOrg, predicate, args...); err != nil {
		return "", err
	}
	if _, err := tx.ExecContext(ctx, s.store.rebind("DELETE FROM sessions WHERE "+predicate), args...); err != nil {
		return "", err
	}
	return userID, tx.Commit()
}

func (s *sessionStore) applySSOLogout(ctx context.Context, issuer, subject, orgID, sid, jti string, issuedAt int64, end sessionEnd) (string, []string, error) {
	tx, err := s.store.db.BeginTx(ctx, nil)
	if err != nil {
		return "", nil, err
	}
	defer tx.Rollback()
	if err := lockSSOIdentity(ctx, s.store, tx, subject, orgID); err != nil {
		return "", nil, err
	}
	// Compare every existing binding before spending the jti or retaining any fence.
	// An absent account is allowed: the verified identity still owns a durable logout.
	userID, err := ssoLogoutAccount(ctx, s.store, tx, subject, orgID)
	if err != nil {
		return "", nil, err
	}
	if userID != "" {
		if err := oneRow(tx.ExecContext(ctx, s.store.rebind(`UPDATE users SET id=id WHERE id=? AND sso_provider='kyidentity' AND sso_subject=? AND org_id=?`), userID, subject, orgID)); err != nil {
			return "", nil, err
		}
	}
	result, err := tx.ExecContext(ctx, s.store.rebind(`INSERT INTO sso_logout_events (issuer, jti) VALUES (?, ?) ON CONFLICT (issuer, jti) DO NOTHING`), issuer, jti)
	if err != nil {
		return "", nil, err
	}
	if n, err := result.RowsAffected(); err != nil {
		return "", nil, err
	} else if n != 1 {
		return "", nil, ErrAlreadyExists
	}
	if err := recordSubjectFence(ctx, s.store, tx, issuer, subject, orgID, sid, issuedAt); err != nil {
		return "", nil, err
	}
	if userID == "" {
		return "", nil, tx.Commit()
	}
	predicate := "user_id = ?"
	args := []any{userID}
	if sid != "" {
		// Unbound legacy sessions belong to this already-verified subject/org. With no
		// IdP sid to narrow them further, every logout of that subject must cover them.
		predicate += " AND (sso_sid = ? OR sso_sid = '')"
		args = append(args, sid)
	}
	rows, err := tx.QueryContext(ctx, s.store.rebind("SELECT token_hash FROM sessions WHERE "+predicate), args...)
	if err != nil {
		return "", nil, err
	}
	var hashes []string
	for rows.Next() {
		var hash string
		if err := rows.Scan(&hash); err != nil {
			rows.Close()
			return "", nil, err
		}
		hashes = append(hashes, hash)
	}
	if err := errors.Join(rows.Err(), rows.Close()); err != nil {
		return "", nil, err
	}
	if err := s.store.finalizeSessionRingsTx(ctx, tx, true, predicate, args...); err != nil {
		return "", nil, err
	}
	if err := recordSessionEndsTx(ctx, s.store, tx, time.Now(), end, predicate, args...); err != nil {
		return "", nil, err
	}
	if _, err := tx.ExecContext(ctx, s.store.rebind("DELETE FROM sessions WHERE "+predicate), args...); err != nil {
		return "", nil, err
	}
	if err := strengthenTombstonesTx(ctx, s.store, tx, userID, sid, time.Now().UTC(), end); err != nil {
		return "", nil, err
	}
	if sid != "" {
		if _, err := tx.ExecContext(ctx, s.store.rebind("DELETE FROM device_pairings WHERE user_id = ? AND sso_sid = ?"), userID, sid); err != nil {
			return "", nil, err
		}
	}
	if sid != "" {
		// Delete after sessions: registration locks its session through commit, so a
		// concurrent registration is either refused or included in this sweep.
		if _, err := tx.ExecContext(ctx, s.store.rebind("DELETE FROM push_subscriptions WHERE user_id = ? AND sso_sid = ?"), userID, sid); err != nil {
			return "", nil, err
		}
	}
	if sid == "" {
		if err := endGrants(ctx, s.store, tx, userID, allSignIns, end); err != nil {
			return "", nil, err
		}
	}
	if err := tx.Commit(); err != nil {
		return "", nil, err
	}
	return userID, hashes, nil
}
