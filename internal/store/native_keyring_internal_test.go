package store

import (
	"context"
	"database/sql"
	"errors"
	"testing"
	"time"
)

func tombstoneUser(t *testing.T, s *SQLStore, id, sid string, expiresIn time.Duration) string {
	t.Helper()
	ctx := context.Background()
	const org = "00000000-0000-4000-8000-000000000064"
	if _, err := s.Chat().EnsureTenant(ctx, org); err != nil {
		t.Fatal(err)
	}
	if err := s.Chat().ApplyTenantDirectory(ctx, TenantDirectoryEntry{TenantID: org, Status: TenantStatusActive, Enabled: true, Valid: true, Revision: 1}); err != nil {
		t.Fatal(err)
	}
	u := &User{ID: id, Username: id, SSOProvider: "kyidentity", SSOSubject: id, OrgID: "00000000-0000-4000-8000-000000000064", Role: "user", Status: "active"}
	if err := s.Users().CreateUser(ctx, u); err != nil {
		t.Fatalf("user: %v", err)
	}
	got, err := s.Users().GetUserByID(ctx, id)
	if err != nil {
		t.Fatal(err)
	}
	hash := "hash-" + id
	if err := s.Sessions().CreateSession(ctx, &Session{TokenHash: hash, UserID: id, CreatedAt: time.Now().Add(-2 * time.Hour), ExpiresAt: time.Now().Add(expiresIn), SSOSession: SSOSession{Issuer: "https://id.example", SID: sid, IssuedAt: time.Now().Unix()}}, got.PasswordHash); err != nil {
		t.Fatalf("session: %v", err)
	}
	return hash
}

// A revoked token must keep answering session_revoked past the 90-day native credential cap.
func TestRevocationTombstoneOutlivesNativeCredentialCap(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	s, _ := callRoutingStore(t)
	for _, age := range []time.Duration{31 * 24 * time.Hour, 99 * 24 * time.Hour} {
		hash := tombstoneUser(t, s, "ttl-user-"+age.String(), "sid", time.Hour)
		if err := s.Sessions().RevokeSessionToken(ctx, hash); err != nil {
			t.Fatal(err)
		}
		// Age the tombstone: it was written `age` ago.
		if _, err := s.db.ExecContext(ctx, s.rebind(`UPDATE session_revocations SET expires_at = expires_at - ? WHERE token_hash = ?`), int64(age.Seconds()), hash); err != nil {
			t.Fatal(err)
		}
		if _, err := s.Sessions().GetSession(ctx, hash); !errors.Is(err, ErrSessionRevoked) {
			t.Fatalf("revoked %s ago: %v, want ErrSessionRevoked", age, err)
		}
	}
}

// Once an expired session is tombstoned its row is gone: revocation must still reach it.
func TestRevocationUpgradesExpiredTombstone(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	s, _ := callRoutingStore(t)
	revoke := map[string]func(user, hash string) error{
		"delete-user": func(user, _ string) error { return s.Sessions().DeleteUserSessions(ctx, user) },
		"token":       func(_, hash string) error { return s.Sessions().RevokeSessionToken(ctx, hash) },
		"sid-logout": func(user, _ string) error {
			_, _, err := s.Sessions().ApplySSOLogout(ctx, "https://id.example", user, "00000000-0000-4000-8000-000000000064", "sid-"+user, "jti-"+user, time.Now().Unix())
			return err
		},
	}
	for name, fn := range revoke {
		user := "upg-" + name
		hash := tombstoneUser(t, s, user, "sid-"+user, -time.Minute)
		for i := 0; i < 2; i++ { // the first sight deletes the row; the second reads the tombstone
			if _, err := s.Sessions().GetSession(ctx, hash); !errors.Is(err, ErrSessionExpired) {
				t.Fatalf("%s: seen %d: %v, want ErrSessionExpired", name, i, err)
			}
		}
		if err := fn(user, hash); err != nil {
			t.Fatalf("%s: %v", name, err)
		}
		if _, err := s.Sessions().GetSession(ctx, hash); !errors.Is(err, ErrSessionRevoked) {
			t.Fatalf("%s: after revocation: %v, want ErrSessionRevoked", name, err)
		}
	}
}

// Erasure keeps the tombstone's answer but no longer names the person.
func TestErasureScrubsTombstoneOwner(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	s, _ := callRoutingStore(t)
	const org = "00000000-0000-4000-8000-000000000064"
	hash := tombstoneUser(t, s, "erase-tomb", "sid-erase", -time.Minute)
	if _, err := s.Sessions().GetSession(ctx, hash); !errors.Is(err, ErrSessionExpired) {
		t.Fatal(err)
	}
	u, err := s.Users().GetUserByID(ctx, "erase-tomb")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := s.Chat().EraseUser(ctx, org, u); err != nil {
		t.Fatal(err)
	}
	var owner, sid string
	if err := s.db.QueryRowContext(ctx, s.rebind(`SELECT user_id, sso_sid FROM session_revocations WHERE token_hash = ?`), hash).Scan(&owner, &sid); err != nil || owner != "" || sid != "" {
		t.Fatalf("tombstone still names the person: %q %q %v", owner, sid, err)
	}
	if _, err := s.Sessions().GetSession(ctx, hash); !errors.Is(err, ErrSessionRevoked) {
		t.Fatalf("after erasure: %v, want ErrSessionRevoked", err)
	}
}

// An expired session swept before its client returns still answers session_expired.
func TestSweepTombstonesExpiredSessions(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	s, _ := callRoutingStore(t)
	hash := tombstoneUser(t, s, "sweep-tomb", "sid-sweep", -time.Minute)
	if _, err := s.Sessions().CleanExpiredSessions(ctx); err != nil {
		t.Fatal(err)
	}
	if _, err := s.Sessions().GetSession(ctx, hash); !errors.Is(err, ErrSessionExpired) {
		t.Fatalf("swept session: %v, want ErrSessionExpired", err)
	}
	if err := s.Sessions().DeleteUserSessions(ctx, "sweep-tomb"); err != nil {
		t.Fatal(err)
	}
	if _, err := s.Sessions().GetSession(ctx, hash); !errors.Is(err, ErrSessionRevoked) {
		t.Fatalf("revoked after sweep: %v, want ErrSessionRevoked", err)
	}
}

// KyIdentity may send the same sign-out once more without a reason, up to about 97 days after the one
// that only asked for a new sign-in. The ended session is still known then, whatever cleaned up in
// between, and is revoked, by that sign-out or by a disabling; a session of a newer sign-in stays.
func TestEndedSessionIsStillRevokedWeeksLater(t *testing.T) {
	t.Parallel()
	const issuer, org, later = "https://id.example", "00000000-0000-4000-8000-000000000064", 97 * 24 * time.Hour
	ctx := context.Background()
	logout := func(apply func(context.Context, string, string, string, string, string, int64) (string, []string, error), id, jti string) error {
		_, _, err := apply(ctx, issuer, id, org, "sid", jti, time.Now().Unix())
		return err
	}
	ends := map[string]func(s *SQLStore, u *User) error{
		"sign in again": func(s *SQLStore, u *User) error { return logout(s.Sessions().ApplySSOSignInAgain, u.ID, "first") },
		"MFA reset": func(s *SQLStore, u *User) error {
			_, err := s.Users().ResetDirectoryMFA(ctx, u, issuer, DirectoryEvent{ID: "reset", Revision: 2})
			return err
		},
	}
	revokes := map[string]func(s *SQLStore, u *User) error{
		"the same sign-out": func(s *SQLStore, u *User) error { return logout(s.Sessions().ApplySSOLogout, u.ID, "second") },
		"a disabling": func(s *SQLStore, u *User) error {
			disabled := *u
			disabled.Status = "inactive"
			_, _, err := s.Users().ApplyDirectoryProfile(ctx, &disabled, DirectoryEvent{ID: "disabled", Revision: 3})
			return err
		},
	}
	for endName, end := range ends {
		for revokeName, revoke := range revokes {
			t.Run(endName+", then "+revokeName, func(t *testing.T) {
				t.Parallel()
				s, _ := callRoutingStore(t)
				hash := tombstoneUser(t, s, "weeks", "sid", time.Hour)
				person := func() *User {
					t.Helper()
					u, err := s.Users().GetUserByID(ctx, "weeks")
					if err != nil {
						t.Fatal(err)
					}
					return u
				}
				// pass lets the weeks go by for the record, with every clean-up behind them.
				pass := func(want error) {
					t.Helper()
					if _, err := s.db.ExecContext(ctx, s.rebind(`UPDATE session_revocations SET revoked_at = revoked_at - ?, expires_at = expires_at - ?`), int64(later.Seconds()), int64(later.Seconds())); err != nil {
						t.Fatal(err)
					}
					if _, err := s.Sessions().CleanExpiredSessions(ctx); err != nil {
						t.Fatal(err)
					}
					if _, err := s.Sessions().GetSession(ctx, hash); !errors.Is(err, want) {
						t.Fatalf("weeks later: %v, want %v", err, want)
					}
				}
				if err := end(s, person()); err != nil {
					t.Fatal(err)
				}
				pass(ErrSessionExpired)
				generation, err := s.Sessions().SSOGeneration(ctx)
				if err != nil {
					t.Fatal(err)
				}
				if err := s.Sessions().CreateSession(ctx, &Session{TokenHash: "newer", UserID: "weeks", CreatedAt: time.Now(), ExpiresAt: time.Now().Add(time.Hour), SSOSession: SSOSession{Issuer: issuer, SID: "sid-newer", IssuedAt: time.Now().Unix() + 1, Generation: generation}}, person().PasswordHash); err != nil {
					t.Fatal(err)
				}
				if err := revoke(s, person()); err != nil {
					t.Fatal(err)
				}
				if _, err := s.Sessions().GetSession(ctx, "newer"); revokeName == "the same sign-out" && err != nil || revokeName == "a disabling" && !errors.Is(err, ErrSessionRevoked) {
					t.Fatalf("the newer session: %v", err)
				}
				pass(ErrSessionRevoked) // the record begins anew with the revocation
			})
		}
	}
}

// A session that ended as expired and carries no sid, as one of a local sign-in's phone, is not the
// session another sid's sign-out names; the person's own sign-out still revokes it. A live session
// without a sid ends with any sign-out of the person.
func TestAnotherSignOutLeavesAnExpiredSessionWithoutASid(t *testing.T) {
	t.Parallel()
	const issuer, org, id = "https://id.example", "00000000-0000-4000-8000-000000000064", "unbound"
	ctx := context.Background()
	s, _ := callRoutingStore(t)
	hash := tombstoneUser(t, s, id, "", time.Hour)
	logout := func(sid, jti string) {
		t.Helper()
		if _, _, err := s.Sessions().ApplySSOLogout(ctx, issuer, id, org, sid, jti, time.Now().Unix()); err != nil {
			t.Fatal(err)
		}
	}
	expect := func(step, hash string, want error) {
		t.Helper()
		if _, err := s.Sessions().GetSession(ctx, hash); !errors.Is(err, want) {
			t.Fatalf("%s: %v, want %v", step, err, want)
		}
	}
	u, err := s.Users().GetUserByID(ctx, id)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := s.Users().ResetDirectoryMFA(ctx, u, issuer, DirectoryEvent{ID: "reset", Revision: 2}); err != nil {
		t.Fatal(err)
	}
	expect("reset", hash, ErrSessionExpired)
	if u, err = s.Users().GetUserByID(ctx, id); err != nil {
		t.Fatal(err)
	}
	generation, err := s.Sessions().SSOGeneration(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if err := s.Sessions().CreateSession(ctx, &Session{TokenHash: "live", UserID: id, CreatedAt: time.Now(), ExpiresAt: time.Now().Add(time.Hour), SSOSession: SSOSession{Issuer: issuer, IssuedAt: time.Now().Unix() + 1, Generation: generation}}, u.PasswordHash); err != nil {
		t.Fatal(err)
	}
	logout("another", "one")
	expect("another session signed out", hash, ErrSessionExpired)
	expect("another session signed out, the live one", "live", ErrSessionRevoked)
	logout("", "all")
	expect("the person signed out", hash, ErrSessionRevoked)
}

// Deleting an account keeps what its apps are to hear, without naming the person.
func TestDeletedUserLeavesRevokedRecords(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	s := openRevokeTestStore(t)
	u := &User{ID: "usr_deleted", Username: "deleted", Role: "user", Status: "active", SSOProvider: "scim"}
	revokeTestUser(t, s, u, "hash_live")
	if err := s.Sessions().CreateSession(ctx, &Session{TokenHash: "hash_expired", UserID: u.ID, ExpiresAt: time.Now().Add(-time.Minute)}, ""); err != nil {
		t.Fatal(err)
	}
	if _, err := s.Sessions().GetSession(ctx, "hash_expired"); !errors.Is(err, ErrSessionExpired) {
		t.Fatal(err)
	}
	if err := s.Users().DeleteUser(ctx, u.ID); err != nil {
		t.Fatal(err)
	}
	for _, hash := range []string{"hash_live", "hash_expired"} {
		if _, err := s.Sessions().GetSession(ctx, hash); !errors.Is(err, ErrSessionRevoked) {
			t.Errorf("%s: %v, want ErrSessionRevoked", hash, err)
		}
	}
	var named int
	if err := s.db.QueryRowContext(ctx, `SELECT COUNT(*) FROM session_revocations WHERE user_id <> '' OR sso_sid <> ''`).Scan(&named); err != nil || named != 0 {
		t.Errorf("%d records name the person, %v", named, err)
	}
}

// Ending a person's sessions waits for a session that is being created and ends that one too.
func TestDeleteUserSessionsIncludesASessionBeingCreated(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	s := openRevokeTestStore(t)
	if s.driver != "postgres" {
		t.Skip("SQLite has one writer")
	}
	u := &User{ID: "usr_creating", Username: "creating", Role: "user", Status: "active", SSOProvider: "local"}
	revokeTestUser(t, s, u, "hash_before")
	done := make(chan error, 1)
	if err := s.withPassword(ctx, u.ID, "", func(tx *sql.Tx) error {
		if _, err := tx.ExecContext(ctx, `INSERT INTO sessions (token_hash, user_id, user_agent, ip_address, created_at, expires_at) VALUES ('hash_new', $1, '', '', $2, $3)`, u.ID, time.Now(), time.Now().Add(time.Hour)); err != nil {
			return err
		}
		go func() { done <- s.Sessions().DeleteUserSessions(ctx, u.ID) }()
		time.Sleep(300 * time.Millisecond) // the sweep now waits for this commit
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	if err := <-done; err != nil {
		t.Fatal(err)
	}
	for _, hash := range []string{"hash_before", "hash_new"} {
		if _, err := s.Sessions().GetSession(ctx, hash); !errors.Is(err, ErrSessionRevoked) {
			t.Errorf("%s: %v, want ErrSessionRevoked", hash, err)
		}
	}
}
