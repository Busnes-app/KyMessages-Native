package sso_test

import (
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"testing"

	"github.com/Busnes-app/ky_server_base/internal/sso"
	"github.com/Busnes-app/ky_server_base/internal/store"
)

// changed is a KyIdentity body with some fields replaced.
func changed(body []byte, fields map[string]any) []byte {
	var m map[string]any
	_ = json.Unmarshal(body, &m)
	for k, v := range fields {
		m[k] = v
	}
	out, _ := json.Marshal(m)
	return out
}

// removal is what KyIdentity sends when it sends no profile with one.
func removal(subject, reason string, revision int64) []byte {
	return changed(scimUser(subject, "user", false, revision), map[string]any{"userName": "", "displayName": "", "name": nil, "emails": nil, "roles": nil, "ky_reason": reason})
}

func (d *directory) wantName(subject, username, display, status string) *store.User {
	d.t.Helper()
	u := d.user(subject)
	if u == nil || u.Username != username || u.DisplayName != display || u.Status != status {
		d.t.Fatalf("%s = %+v, want username %q, shown as %q, %s", subject, u, username, display, status)
	}
	return u
}

func TestRemovalWithoutAUsernameFreesIt(t *testing.T) {
	t.Parallel()
	d := newDirectory(t)
	d.must("user.created", named("kid-ann", "ann", "user", 1))
	d.must("user.created", changed(named("kid-ben", "ben", "user", 1), map[string]any{"displayName": "", "name": nil}))
	ann, ben := d.user("kid-ann"), d.user("kid-ben")
	for revision := int64(2); revision < 4; revision++ { // a repeat changes nothing
		d.must("user.updated", removal("kid-ann", "", revision))
		d.must("user.updated", removal("kid-ben", "", revision))
		d.wantName("kid-ann", "removed:"+ann.ID, "Name kid-ann", "inactive")
		d.wantName("kid-ben", "removed:"+ben.ID, "ben", "inactive")
	}
	d.must("user.created", named("kid-new", "ben", "user", 1))
	d.wantName("kid-new", "ben", "Name kid-new", "active")
	d.must("user.updated", named("kid-ann", "ann", "user", 4))
	if u := d.wantName("kid-ann", "ann", "Name kid-ann", "active"); u.ID != ann.ID {
		t.Fatalf("enabled again under another account: %s, want %s", u.ID, ann.ID)
	}

	// What an earlier version left of a removal: no name at all.
	left := *d.user("kid-ben")
	left.Username, left.DisplayName = "", ""
	if err := d.st.Users().UpdateUser(t.Context(), &left); err != nil {
		t.Fatal(err)
	}
	for revision := int64(5); revision < 7; revision++ {
		d.must("user.updated", removal("kid-ben", "", revision))
		d.wantName("kid-ben", "removed:"+ben.ID, "", "inactive")
	}

	// Only paused with their organisation: everything stays.
	d.must("user.updated", removal("kid-ann", "org_not_active", 5))
	if u := d.wantName("kid-ann", "ann", "Name kid-ann", store.UserPaused); u.Email != "kid-ann@example.com" {
		t.Fatalf("a pause took the address: %+v", u)
	}
}

// KyIdentity gives a name to one person at a time and tells an app nothing about somebody it is off
// for. So a name that moves on is taken from an account not in use, and from no other.
func TestUsernameMovesOnFromAnAccountNotInUse(t *testing.T) {
	t.Parallel()
	d := newDirectory(t)
	off := func(subject, username string, revision int64) {
		t.Helper()
		d.must("user.updated", changed(named(subject, username, "user", revision), map[string]any{"active": false}))
	}
	d.must("user.created", named("kid-ann", "ann", "user", 1))
	off("kid-ann", "ann", 2)
	ann := d.wantName("kid-ann", "ann", "Name kid-ann", "inactive") // still theirs

	d.must("user.created", named("kid-new", "ann", "user", 1))
	d.wantName("kid-new", "ann", "Name kid-new", "active")
	d.wantName("kid-ann", "removed:"+ann.ID, "Name kid-ann", "inactive")
	off("kid-ann", "ann", 3) // an older message about them takes nothing back
	d.wantName("kid-ann", "removed:"+ann.ID, "Name kid-ann", "inactive")
	d.must("user.updated", named("kid-ann", "ann.b", "user", 4))
	d.wantName("kid-ann", "ann.b", "Name kid-ann", "active")

	// By a rename too, but only for somebody in use.
	off("kid-ann", "ann.b", 5)
	off("kid-new", "ann.b", 2)
	d.wantName("kid-ann", "ann.b", "Name kid-ann", "inactive")
	d.must("user.updated", named("kid-new", "ann.b", "user", 3))
	d.wantName("kid-new", "ann.b", "Name kid-new", "active")
	d.wantName("kid-ann", "removed:"+ann.ID, "Name kid-ann", "inactive")

	// Not from an account in use, a paused one or a local one.
	d.must("user.updated", removal("kid-new", "org_not_active", 4))
	if err := d.st.Users().CreateUser(t.Context(), &store.User{ID: "usr_local", Username: "ops", Role: "user", Status: "inactive", SSOProvider: "local"}); err != nil {
		t.Fatal(err)
	}
	d.must("user.created", named("kid-cat", "cat", "user", 1))
	for _, name := range []string{"ann.b", "ops", "cat"} {
		if err := d.send("user.created", named("kid-other", name, "user", 1)); !errors.Is(err, sso.ErrSyncUsernameConflict) {
			t.Errorf("a person named %s: %v, want a conflict", name, err)
		}
	}
	d.wantName("kid-new", "ann.b", "Name kid-new", store.UserPaused)
	d.wantName("kid-cat", "cat", "Name kid-cat", "active")
}

func TestNobodyIsGivenARemovedName(t *testing.T) {
	t.Parallel()
	d := newDirectory(t)
	ctx := t.Context()
	d.must("user.created", named("kid-ann", "ann", "user", 1))
	ann := d.user("kid-ann")
	for _, name := range []string{"removed:usr_1", " Removed:usr_1", "REMOVED:"} {
		if err := d.send("user.created", named("kid-new", name, "user", 1)); !errors.Is(err, sso.ErrSyncUsernameConflict) {
			t.Errorf("a new person named %q: %v, want a conflict", name, err)
		}
		if err := d.st.Users().CreateSSOUser(ctx, &store.User{ID: "usr_2", Username: name, Role: "user", Status: "active", SSOProvider: "kyidentity", SSOSubject: "kid-2"}, store.SSOSession{}); !errors.Is(err, store.ErrUsernameTaken) {
			t.Errorf("a first sign-in as %q: %v, want it taken", name, err)
		}
		renamed := *ann
		renamed.Username = name
		if err := d.st.Users().UpdateUser(ctx, &renamed); !errors.Is(err, store.ErrUsernameTaken) {
			t.Errorf("an update to %q: %v, want it taken", name, err)
		}
		if _, err := d.st.Users().UpdateProfileRevokingGrants(ctx, &renamed); !errors.Is(err, store.ErrUsernameTaken) {
			t.Errorf("a rename to %q: %v, want it taken", name, err)
		}
	}
	d.must("user.updated", named("kid-ann", "removed:usr_1", "admin", 2)) // everything but the name applies
	if u := d.wantName("kid-ann", "ann", "Name kid-ann", "active"); u.Role != "admin" {
		t.Errorf("role = %s, want admin", u.Role)
	}
}

// audited lists the records of action, as resource and details.
func (d *directory) audited(action string) (out []string) {
	d.t.Helper()
	records, _, err := d.st.Audit().ListAuditRecords(d.t.Context(), 0, 100, action)
	if err != nil {
		d.t.Fatal(err)
	}
	for _, r := range records {
		out = append(out, r.Resource+" "+r.Details)
	}
	slices.Sort(out)
	return out
}

func (d *directory) wantAudited(action string, want ...string) {
	d.t.Helper()
	slices.Sort(want)
	if got := d.audited(action); !slices.Equal(got, want) {
		d.t.Fatalf("%s = %q, want %q", action, got, want)
	}
}

func inactive(body []byte) []byte { return changed(body, map[string]any{"active": false}) }

// kyUser makes a KyIdentity account as it stands in the database.
func (d *directory) kyUser(id, username, display, status string) *store.User {
	d.t.Helper()
	u := &store.User{ID: id, Username: username, DisplayName: display, Role: "user", Status: status, SSOProvider: "kyidentity", SSOSubject: "kid-" + id}
	if err := d.st.Users().CreateUser(d.t.Context(), u); err != nil {
		d.t.Fatal(err)
	}
	return u
}

func TestOnlyAnAccountThatStaysTakesAName(t *testing.T) {
	t.Parallel()
	d := newDirectory(t)
	ctx := t.Context()
	d.kyUser("usr_old", "ann", "Ann", "inactive")

	deleted := d.kyUser("usr_deleted", "ben", "", "deleted")
	missing := &store.User{ID: "usr_missing", SSOProvider: "kyidentity", SSOSubject: "kid-usr_missing"}
	for i, u := range []*store.User{deleted, missing} {
		wants := *u
		wants.Username, wants.Role, wants.Status = "ann", "user", "active"
		if _, _, err := d.st.Users().ApplyDirectoryProfile(ctx, &wants, store.DirectoryEvent{ID: fmt.Sprint("late-", i), Revision: 9}); err != nil {
			t.Fatal(err)
		}
		d.wantName("kid-usr_old", "ann", "Ann", "inactive")
	}

	// A creation that fails takes nothing either.
	again := &store.User{ID: deleted.ID, Username: "ann", Role: "user", Status: "active", SSOProvider: "kyidentity", SSOSubject: "kid-again"}
	if err := d.st.Users().CreateUser(ctx, again); !errors.Is(err, store.ErrAlreadyExists) || errors.Is(err, store.ErrUsernameTaken) {
		t.Fatalf("a second account with one ID: %v, want ErrAlreadyExists", err)
	}
	d.wantName("kid-usr_old", "ann", "Ann", "inactive")

	d.wantAudited("sso.username_freed")

	// A first sign-in takes one, also from a deleted account.
	for _, name := range []string{"ann", "ben"} {
		u := &store.User{ID: "usr_" + name, Username: name, Role: "user", Status: "active", SSOProvider: "kyidentity", SSOSubject: "kid-" + name}
		if err := d.st.Users().CreateSSOUser(ctx, u, store.SSOSession{}); err != nil {
			t.Fatal(err)
		}
		d.wantName("kid-"+name, name, "", "active")
	}
	d.wantName("kid-usr_old", "removed:usr_old", "Ann", "inactive")
	d.wantName("kid-usr_deleted", "removed:usr_deleted", "", "deleted")
	d.wantAudited("sso.username_freed", `user:usr_old taken_by="usr_ann"`, `user:usr_deleted taken_by="usr_ben"`)
}

func TestNobodyInUseHasARemovedName(t *testing.T) {
	t.Parallel()
	d := newDirectory(t)
	d.must("user.created", named("kid-ann", "ann", "user", 1))
	d.must("user.updated", changed(named("kid-ann", "ann", "user", 2), map[string]any{"displayName": "", "name": nil, "active": false}))
	ann := d.wantName("kid-ann", "ann", "", "inactive")
	d.must("user.created", named("kid-new", "ann", "user", 1))
	removed := "removed:" + ann.ID
	d.wantName("kid-ann", removed, "ann", "inactive") // the name still shows

	// Whoever is switched off still reports the old name: no conflict, and a name to show stays.
	for revision := int64(3); revision < 6; revision++ {
		d.must("user.updated", changed(inactive(named("kid-ann", "ann", "user", revision)), map[string]any{"displayName": "", "name": nil}))
		d.wantName("kid-ann", removed, "ann", "inactive")
	}
	d.wantAudited("sso.sync_conflict")

	// Switched on again they need a name of their own.
	for _, body := range [][]byte{
		named("kid-ann", "ann", "admin", 6),
		named("kid-ann", removed, "admin", 6),
		named("kid-ann", "", "admin", 6),
	} {
		if err := d.send("user.updated", body); !errors.Is(err, sso.ErrSyncUsernameConflict) {
			t.Fatalf("enabled without a name of their own: %v, want a conflict", err)
		}
		if u := d.wantName("kid-ann", removed, "ann", "inactive"); u.Role != "user" {
			t.Fatalf("a refused event changed the role to %s", u.Role)
		}
	}
	if got := d.audited("sso.sync_conflict"); len(got) != 3 {
		t.Fatalf("conflicts = %q, want 3", got)
	}
	d.must("user.updated", named("kid-ann", "ann.b", "user", 6)) // the refused events are not spent
	d.wantName("kid-ann", "ann.b", "Name kid-ann", "active")
	d.must("user.updated", named("kid-ann", "", "admin", 7)) // no name: they keep theirs
	if u := d.wantName("kid-ann", "ann.b", "Name kid-ann", "active"); u.Role != "admin" {
		t.Fatalf("role = %s, want admin", u.Role)
	}
}
