package sso_test

import (
	"encoding/json"
	"errors"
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
