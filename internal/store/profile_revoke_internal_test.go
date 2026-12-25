package store

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/Busnes-app/ky_server_base/internal/testdb"
	"github.com/google/uuid"
)

func openRevokeTestStore(t *testing.T) *SQLStore {
	t.Helper()
	opened, err := Open(context.Background(), testdb.Config(t))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = opened.Close() })
	return opened.(*SQLStore)
}

// breakGrants makes deleteGrants fail on its last table, after it deleted the sessions; mend
// undoes it.
func breakGrants(t *testing.T, s *SQLStore) (mend func()) {
	t.Helper()
	ctx := context.Background()
	if _, err := s.db.ExecContext(ctx, `ALTER TABLE e2ee_pairings RENAME TO e2ee_pairings_off`); err != nil {
		t.Fatal(err)
	}
	return func() {
		if _, err := s.db.ExecContext(ctx, `ALTER TABLE e2ee_pairings_off RENAME TO e2ee_pairings`); err != nil {
			t.Fatal(err)
		}
	}
}

func revokeTestUser(t *testing.T, s *SQLStore, u *User, tokenHash string) {
	t.Helper()
	ctx := context.Background()
	if err := s.Users().CreateUser(ctx, u); err != nil {
		t.Fatal(err)
	}
	if err := s.Sessions().CreateSession(ctx, &Session{TokenHash: tokenHash, UserID: u.ID, ExpiresAt: time.Now().Add(time.Hour)}, ""); err != nil {
		t.Fatal(err)
	}
}

func wantProfile(t *testing.T, s *SQLStore, id, role, status, tokenHash string, sessionLive bool) {
	t.Helper()
	ctx := context.Background()
	got, err := s.Users().GetUserByID(ctx, id)
	if err != nil || got.Role != role || got.Status != status {
		t.Fatalf("user = %+v %v, want role %s status %s", got, err, role, status)
	}
	_, err = s.Sessions().GetSession(ctx, tokenHash)
	if sessionLive && err != nil {
		t.Fatalf("session: %v, want it still valid", err)
	}
	ended := ErrSessionRevoked
	if status == "active" { // in another role: they only sign in again
		ended = ErrSessionExpired
	}
	if !sessionLive && !errors.Is(err, ended) {
		t.Fatalf("session: %v, want %v", err, ended)
	}
}

// A role or status change and the end of the user's sessions commit together: when deleting the
// grants fails part-way, the profile is unchanged too, so a retry still sees the change to make.
func TestProfileChangeAndRevocationCommitTogether(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	for name, change := range map[string]func(*User){
		"role up":    func(u *User) { u.Role = "admin" },
		"deactivate": func(u *User) { u.Status = "inactive" },
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			s := openRevokeTestStore(t)
			u := &User{ID: "usr_profile_revoke", Username: "profilerevoke", Role: "user", Status: "active", SSOProvider: "scim"}
			revokeTestUser(t, s, u, "hash_profile_revoke")
			changed := *u
			change(&changed)
			mend := breakGrants(t, s)
			if _, err := s.Users().UpdateProfileRevokingGrants(ctx, &changed); err == nil {
				t.Fatal("a change whose revocation failed was committed")
			}
			mend()
			wantProfile(t, s, u.ID, "user", "active", "hash_profile_revoke", true)
			// The retry makes both.
			if revoked, err := s.Users().UpdateProfileRevokingGrants(ctx, &changed); err != nil || !revoked {
				t.Fatalf("retry: revoked %v, %v", revoked, err)
			}
			wantProfile(t, s, u.ID, changed.Role, changed.Status, "hash_profile_revoke", false)
		})
	}
	// A change of name only ends nothing.
	s := openRevokeTestStore(t)
	u := &User{ID: "usr_profile_rename", Username: "profilerename", Role: "user", Status: "active", SSOProvider: "scim"}
	revokeTestUser(t, s, u, "hash_profile_rename")
	renamed := *u
	renamed.DisplayName = "Renamed"
	if revoked, err := s.Users().UpdateProfileRevokingGrants(ctx, &renamed); err != nil || revoked {
		t.Fatalf("rename: revoked %v, %v", revoked, err)
	}
	wantProfile(t, s, u.ID, "user", "active", "hash_profile_rename", true)
}

// A directory event that changes role or status spends its event ID and revision in the same
// transaction as the end of the sessions: when that fails, the event is not spent, and its
// redelivery makes the whole change. A redelivered or superseded event changes nothing, and a
// change of name only keeps the sessions.
func TestDirectoryProfileChangeAndRevocationCommitTogether(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	for name, change := range map[string]func(*User){
		"role up":    func(u *User) { u.Role = "admin" },
		"deactivate": func(u *User) { u.Status = "inactive" },
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			s := openRevokeTestStore(t)
			u := &User{ID: "usr_dir_revoke", Username: "dirrevoke", Role: "user", Status: "active", SSOProvider: "kyidentity", SSOSubject: "sub-dir-revoke"}
			revokeTestUser(t, s, u, "hash_dir_revoke")
			changed := *u
			change(&changed)
			ev := DirectoryEvent{ID: uuid.NewString(), Revision: 5}
			mend := breakGrants(t, s)
			if applied, _, err := s.Users().ApplyDirectoryProfile(ctx, &changed, ev); err == nil || applied {
				t.Fatalf("a directory change whose revocation failed: applied %v, %v", applied, err)
			}
			mend()
			wantProfile(t, s, u.ID, "user", "active", "hash_dir_revoke", true)
			// The redelivery of the same event applies and ends the session.
			if applied, revoked, err := s.Users().ApplyDirectoryProfile(ctx, &changed, ev); err != nil || !applied || !revoked {
				t.Fatalf("redelivery: applied %v revoked %v, %v", applied, revoked, err)
			}
			wantProfile(t, s, u.ID, changed.Role, changed.Status, "hash_dir_revoke", false)

			// A third delivery of the event, and an older event, change nothing: an active user's
			// new session stays valid, and an inactive one is not reactivated.
			check, live := "hash_dir_revoke", false
			if changed.Status == "active" {
				check, live = "hash_dir_revoke_2", true
				if err := s.Sessions().CreateSession(ctx, &Session{TokenHash: check, UserID: u.ID, ExpiresAt: time.Now().Add(time.Hour)}, ""); err != nil {
					t.Fatal(err)
				}
			}
			if applied, revoked, err := s.Users().ApplyDirectoryProfile(ctx, &changed, ev); err != nil || applied || revoked {
				t.Fatalf("duplicate: applied %v revoked %v, %v", applied, revoked, err)
			}
			older := *u // the original role and status
			if applied, revoked, err := s.Users().ApplyDirectoryProfile(ctx, &older, DirectoryEvent{ID: uuid.NewString(), Revision: 4}); err != nil || applied || revoked {
				t.Fatalf("out of order: applied %v revoked %v, %v", applied, revoked, err)
			}
			wantProfile(t, s, u.ID, changed.Role, changed.Status, check, live)
		})
	}
	s := openRevokeTestStore(t)
	u := &User{ID: "usr_dir_rename", Username: "dirrename", Role: "user", Status: "active", SSOProvider: "kyidentity", SSOSubject: "sub-dir-rename"}
	revokeTestUser(t, s, u, "hash_dir_rename")
	renamed := *u
	renamed.Username = "dirrenamed"
	if applied, revoked, err := s.Users().ApplyDirectoryProfile(ctx, &renamed, DirectoryEvent{ID: uuid.NewString(), Revision: 2}); err != nil || !applied || revoked {
		t.Fatalf("rename: applied %v revoked %v, %v", applied, revoked, err)
	}
	wantProfile(t, s, u.ID, "user", "active", "hash_dir_rename", true)
}

// A profile that is UserPaused revokes nothing: the session and the push subscription stay while
// a pending pairing ends in the same transaction. Going back to active keeps them, also when a
// second pause came first; inactive after a pause revokes.
func TestPausedDirectoryProfileKeepsSession(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	s := openRevokeTestStore(t)
	const hash = "hash_dir_pause"
	u := &User{ID: "usr_dir_pause", Username: "dirpause", Role: "user", Status: "active", SSOProvider: "kyidentity", SSOSubject: "sub-dir-pause"}
	revokeTestUser(t, s, u, hash)
	if _, err := s.db.ExecContext(ctx, s.rebind(`INSERT INTO device_pairings (secret, user_id, expires_at, created_at, authenticated_at) VALUES ('pair', ?, ?, ?, ?)`),
		u.ID, time.Now().Add(time.Hour).UTC(), time.Now().UTC(), time.Now().UTC()); err != nil {
		t.Fatal(err)
	}
	apply := func(status string, revision int64, wantRevoked bool) {
		t.Helper()
		changed := *u
		changed.Status = status
		if applied, revoked, err := s.Users().ApplyDirectoryProfile(ctx, &changed, DirectoryEvent{ID: uuid.NewString(), Revision: revision}); err != nil || !applied || revoked != wantRevoked {
			t.Fatalf("%s: applied %v revoked %v, %v", status, applied, revoked, err)
		}
		wantProfile(t, s, u.ID, "user", status, hash, !wantRevoked)
	}
	apply(UserPaused, 2, false)
	var pairings int
	if err := s.db.QueryRowContext(ctx, `SELECT COUNT(*) FROM device_pairings`).Scan(&pairings); err != nil || pairings != 0 {
		t.Fatalf("pairings after the pause = %d, %v", pairings, err)
	}
	apply(UserPaused, 3, false)
	apply("active", 4, false)
	apply(UserPaused, 5, false)
	apply("inactive", 6, true)
}
