package store

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/Busnes-app/ky_server_base/internal/testdb"
)

// A role or status change and the end of the user's sessions commit together: when deleting the
// grants fails part-way, the profile is unchanged too, so a retry still sees the change to make.
func TestProfileChangeAndRevocationCommitTogether(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	opened, err := Open(ctx, testdb.Config(t))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = opened.Close() })
	s := opened.(*SQLStore)
	u := &User{ID: "usr_profile_revoke", Username: "profilerevoke", Role: "user", Status: "active", SSOProvider: "scim"}
	if err := s.Users().CreateUser(ctx, u); err != nil {
		t.Fatal(err)
	}
	if err := s.Sessions().CreateSession(ctx, &Session{TokenHash: "hash_profile_revoke", UserID: u.ID, ExpiresAt: time.Now().Add(time.Hour)}, ""); err != nil {
		t.Fatal(err)
	}
	// The last table deleteGrants clears is missing: the change fails after the sessions went.
	if _, err := s.db.ExecContext(ctx, `ALTER TABLE e2ee_pairings RENAME TO e2ee_pairings_off`); err != nil {
		t.Fatal(err)
	}
	changed := *u
	changed.Role = "admin"
	if err := s.Users().UpdateProfileRevokingGrants(ctx, &changed, true); err == nil {
		t.Fatal("a change whose revocation failed was committed")
	}
	if _, err := s.db.ExecContext(ctx, `ALTER TABLE e2ee_pairings_off RENAME TO e2ee_pairings`); err != nil {
		t.Fatal(err)
	}
	if got, err := s.Users().GetUserByID(ctx, u.ID); err != nil || got.Role != "user" {
		t.Fatalf("role after the failed change: %+v %v", got, err)
	}
	if _, err := s.Sessions().GetSession(ctx, "hash_profile_revoke"); err != nil {
		t.Fatalf("session after the failed change: %v", err)
	}
	// The retry makes both.
	if err := s.Users().UpdateProfileRevokingGrants(ctx, &changed, true); err != nil {
		t.Fatal(err)
	}
	if got, _ := s.Users().GetUserByID(ctx, u.ID); got.Role != "admin" {
		t.Fatalf("role after the retry: %s", got.Role)
	}
	if _, err := s.Sessions().GetSession(ctx, "hash_profile_revoke"); !errors.Is(err, ErrSessionRevoked) {
		t.Fatalf("session after the retry: %v, want revoked", err)
	}
}
