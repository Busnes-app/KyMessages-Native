package store

import (
	"context"
	"strconv"
	"testing"

	"github.com/Busnes-app/ky-primitives/applysetup"
	"github.com/google/uuid"
)

// What each directory update leaves a person in, on both routes. Deleted is final and only an
// active person is paused, so lifting a pause brings back nobody who was deleted or disabled. The
// second update is the one that turns the app on again.
func TestDirectoryStatusTransitions(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	managed, synced := openRevokeTestStore(t), openRevokeTestStore(t)
	const issuer = "https://identity.example.test"
	b := applysetup.Common{Schema: applysetup.Schema, Service: "kymessage", SetupID: "271333e2-c221-4601-b249-563b3d828530",
		SSO:    &applysetup.SSO{IssuerURL: issuer, ClientID: "message", ClientSecretFile: "/run/secrets/a", DirectorySecretFile: "/run/secrets/b", RedirectURI: "https://message.example.test/api/sso/kyidentity/callback"},
		Admins: []applysetup.Identity{{Issuer: issuer, Subject: "owner-sub", Username: "owner-admin"}}}
	cases := []struct {
		from, update, want string
		back               string // after an active update
	}{
		{"active", "active", "active", "active"},
		{"active", UserPaused, UserPaused, "active"},
		{"active", "inactive", "inactive", "active"},
		{UserPaused, "active", "active", "active"},
		{UserPaused, UserPaused, UserPaused, "active"},
		{UserPaused, "inactive", "inactive", "active"},
		{"inactive", "active", "active", "active"},
		{"inactive", UserPaused, "inactive", "active"},
		{"inactive", "inactive", "inactive", "active"},
		{"suspended", UserPaused, "suspended", "active"},
		{"deleted", "active", "deleted", "deleted"},
		{"deleted", UserPaused, "deleted", "deleted"},
		{"deleted", "inactive", "deleted", "deleted"},
	}
	name := func(i int) string { return "everyday" + strconv.Itoa(i) }
	for i := range cases {
		b.Everyday = append(b.Everyday, applysetup.Identity{Issuer: issuer, Subject: "managed-" + name(i), Username: name(i)})
	}
	if _, err := managed.ApplyInstaller(ctx, b, false); err != nil {
		t.Fatal(err)
	}
	var revision int64
	for _, route := range []struct {
		name  string
		s     *SQLStore
		apply func(u *User, status string)
	}{
		{"installer", managed, func(u *User, status string) {
			_, _, err := managed.ApplyInstallerDirectory(ctx, issuer, u.SSOSubject, "user.updated", strconv.FormatInt(revision, 10), "digest-"+strconv.FormatInt(revision, 10), status == "active", status == UserPaused, false, "", 0)
			if refused := err != nil; refused != (u.Status == "deleted" && status == "active") {
				t.Fatalf("installer: %s to %s: %v", u.Status, status, err)
			}
		}},
		{"sync", synced, func(u *User, status string) {
			changed := *u
			changed.Status, changed.DisplayName = status, "Changed"
			applied, _, err := synced.Users().ApplyDirectoryProfile(ctx, &changed, DirectoryEvent{ID: uuid.NewString(), Revision: revision})
			if err != nil || !applied {
				t.Fatalf("sync: %s to %s: applied %v, %v", u.Status, status, applied, err)
			}
		}},
	} {
		s := route.s
		for i, c := range cases {
			subject := "managed-" + name(i)
			if s == synced {
				if err := s.Users().CreateUser(ctx, &User{ID: "usr_" + subject, Username: subject, Role: "user", Status: "active", SSOProvider: "kyidentity", SSOSubject: subject}); err != nil {
					t.Fatal(err)
				}
			}
			u, err := s.Users().GetUserBySSO(ctx, "kyidentity", subject)
			if err != nil {
				t.Fatal(err)
			}
			if _, err := s.db.ExecContext(ctx, s.rebind(`UPDATE users SET status = ? WHERE id = ?`), c.from, u.ID); err != nil {
				t.Fatal(err)
			}
			for _, step := range []struct{ update, want string }{{c.update, c.want}, {"active", c.back}} {
				if u, err = s.Users().GetUserByID(ctx, u.ID); err != nil {
					t.Fatal(err)
				}
				revision++
				route.apply(u, step.update)
				after, err := s.Users().GetUserByID(ctx, u.ID)
				if err != nil {
					t.Fatal(err)
				}
				if after.Status != step.want {
					t.Errorf("%s: %s, then %s = %s, want %s", route.name, u.Status, step.update, after.Status, step.want)
				}
				if u.Status == "deleted" && after.DisplayName != u.DisplayName {
					t.Errorf("%s: an update to %s changed a deleted person", route.name, step.update)
				}
			}
		}
	}
}
