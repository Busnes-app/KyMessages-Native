package sso_test

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"strings"
	"testing"
	"time"

	"github.com/Busnes-app/ky-primitives/syncauth"
	"github.com/Busnes-app/ky_server_base/internal/config"
	"github.com/Busnes-app/ky_server_base/internal/sso"
	"github.com/Busnes-app/ky_server_base/internal/store"
	"github.com/Busnes-app/ky_server_base/internal/testdb"
	"github.com/google/uuid"
)

// secret is shaped like the one KyIdentity shows once when pairing a suite webhook: 64 hex
// characters, used as ASCII key bytes.
const webhookSecret = "4f1c2a9e8b7d6c5e4f3a2b1c0d9e8f7a6b5c4d3e2f1a0b9c8d7e6f5a4b3c2d1e"

type directory struct {
	t      *testing.T
	st     store.Store
	client *sso.KyIdentityClient
}

func newDirectory(t *testing.T) *directory {
	t.Helper()
	db := testdb.Config(t)
	testdb.SeedSQLiteTemplate(t, db, func(dsn string) error {
		s, err := store.Open(context.Background(), config.DatabaseConfig{Driver: "sqlite", DSN: dsn})
		if err != nil {
			return err
		}
		return s.Close()
	})
	st, err := store.Open(context.Background(), db)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = st.Close() })
	return &directory{t: t, st: st, client: sso.NewKyIdentityClient(config.SSOConfig{KyIdentityHMACSecret: webhookSecret}, st)}
}

// restart is a new process on the same database.
func (d *directory) restart() {
	d.client = sso.NewKyIdentityClient(config.SSOConfig{KyIdentityHMACSecret: webhookSecret}, d.st)
}

// scimUser is the body KyIdentity's dispatcher sends (FormatUserAsSCIM plus meta.version).
func scimUser(subject, role string, active bool, revision int64) []byte {
	body, _ := json.Marshal(map[string]any{
		"schemas":     []string{"urn:ietf:params:scim:schemas:core:2.0:User"},
		"id":          subject,
		"externalId":  subject,
		"userName":    subject,
		"displayName": "Name " + subject,
		"name":        map[string]string{"formatted": "Name " + subject},
		"emails":      []map[string]any{{"value": subject + "@example.com", "type": "work", "primary": true}},
		"roles":       []map[string]any{{"value": role, "primary": true}},
		"active":      active,
		"meta":        map[string]any{"resourceType": "User", "version": fmt.Sprintf(`W/"%d"`, revision)},
	})
	return body
}

func (d *directory) send(eventType string, body []byte) error {
	return d.sendID(uuid.NewString(), eventType, body)
}

// sendID signs a delivery with a given event ID, as KyIdentity's outbox does on every retry.
func (d *directory) sendID(eventID, eventType string, body []byte) error {
	h, err := syncauth.Sign([]byte(webhookSecret), time.Now(), eventType, eventID, body)
	if err != nil {
		d.t.Fatal(err)
	}
	return d.client.HandleSyncWebhook(context.Background(), h, body)
}

func (d *directory) must(eventType string, body []byte) {
	d.t.Helper()
	if err := d.send(eventType, body); err != nil {
		d.t.Fatalf("%s: %v", eventType, err)
	}
}

func (d *directory) user(subject string) *store.User {
	d.t.Helper()
	u, err := d.st.Users().GetUserBySSO(context.Background(), "kyidentity", subject)
	if errors.Is(err, store.ErrNotFound) {
		return nil
	}
	if err != nil {
		d.t.Fatal(err)
	}
	return u
}

// KyIdentity sends the roles sorted by name with the first one primary, so admin can stand anywhere.
func TestDirectoryAdminRoleAnywhere(t *testing.T) {
	t.Parallel()
	d := newDirectory(t)
	for i, c := range []struct {
		roles []string
		want  string
	}{
		{[]string{"accounts", "admin", "support"}, "admin"},
		{[]string{"accounts", "administrator", "support"}, "user"},
		{[]string{"admin", "support"}, "admin"},
		{nil, "user"},
	} {
		roles := []map[string]any{}
		for j, name := range c.roles {
			roles = append(roles, map[string]any{"value": name, "primary": j == 0})
		}
		var body map[string]any
		if err := json.Unmarshal(scimUser("kid-roles", "", true, int64(i+1)), &body); err != nil {
			t.Fatal(err)
		}
		body["roles"] = roles
		raw, _ := json.Marshal(body)
		event := "user.updated"
		if i == 0 {
			event = "user.created"
		}
		d.must(event, raw)
		if u := d.user("kid-roles"); u == nil || u.Role != c.want {
			t.Fatalf("roles %q: account %+v, want %s", c.roles, u, c.want)
		}
	}
}

func TestDirectoryWebhookAppliesKyIdentityEvents(t *testing.T) {
	t.Parallel()
	d := newDirectory(t)
	d.must("user.created", scimUser("kid-bob", "user", true, 1))
	u := d.user("kid-bob")
	if u == nil || u.Username != "kid-bob" || u.Email != "kid-bob@example.com" || u.DisplayName != "Name kid-bob" || u.Role != "user" || u.Status != "active" {
		t.Fatalf("created user: %+v", u)
	}
	d.must("user.updated", scimUser("kid-bob", "admin", true, 2))
	if u := d.user("kid-bob"); u.Role != "admin" {
		t.Fatalf("promotion not applied: %+v", u)
	}
	// KyIdentity deactivates with user.updated and active:false.
	d.must("user.updated", scimUser("kid-bob", "admin", false, 3))
	if u := d.user("kid-bob"); u.Status != "inactive" {
		t.Fatalf("deactivation not applied: %+v", u)
	}
	// Roles other than admin (for example KyIdentity per-app roles) map to user.
	d.must("user.updated", scimUser("kid-bob", "editor", true, 4))
	if u := d.user("kid-bob"); u.Role != "user" || u.Status != "active" {
		t.Fatalf("unknown role not mapped to user: %+v", u)
	}
	d.must("user.deleted", []byte(`{"schemas":["urn:ietf:params:scim:schemas:core:2.0:User"],"id":"kid-bob","externalId":"kid-bob","userName":"","active":false,"roles":[],"meta":{"resourceType":"User","version":"W/\"5\""}}`))
	if d.user("kid-bob") != nil {
		t.Fatal("user.deleted did not delete")
	}
	d.must("group.updated", []byte(`{"id":"g1","meta":{"version":"W/\"1\""}}`)) // not for this product
}

func TestDirectoryWebhookRejectsUnauthenticatedAndMalformed(t *testing.T) {
	t.Parallel()
	d := newDirectory(t)
	body := scimUser("kid-eve", "admin", true, 1)
	h, _ := syncauth.Sign([]byte(webhookSecret), time.Now(), "user.created", uuid.NewString(), body)
	for name, tc := range map[string]struct {
		h    syncauth.Headers
		body []byte
	}{
		"tampered body":     {h, scimUser("kid-eve", "admin", true, 2)},
		"retyped event":     {syncauth.Headers{Signature: h.Signature, Timestamp: h.Timestamp, EventType: "user.deleted", EventID: h.EventID}, body},
		"no signature":      {syncauth.Headers{Timestamp: h.Timestamp, EventType: h.EventType, EventID: h.EventID}, body},
		"stale timestamp":   {signAt(t, time.Now().Add(-10*time.Minute), body), body},
		"old custom format": {syncauth.Headers{Signature: "deadbeef"}, []byte(`{"event":"user.created","id":"kid-eve","role":"admin"}`)},
	} {
		if err := d.client.HandleSyncWebhook(context.Background(), tc.h, tc.body); !errors.Is(err, sso.ErrSyncUnauthorized) {
			t.Errorf("%s: got %v, want ErrSyncUnauthorized", name, err)
		}
	}
	for name, body := range map[string][]byte{
		"no revision": []byte(`{"id":"kid-eve","userName":"eve","active":true,"roles":[{"value":"admin","primary":true}]}`),
		"bad version": []byte(`{"id":"kid-eve","active":true,"meta":{"version":"1"}}`),
		"no id":       []byte(`{"active":true,"meta":{"version":"W/\"1\""}}`),
	} {
		if err := d.send("user.created", body); !errors.Is(err, sso.ErrSyncMalformed) {
			t.Errorf("%s: got %v, want ErrSyncMalformed", name, err)
		}
	}
	if d.user("kid-eve") != nil {
		t.Fatal("a refused event created a user")
	}
	unconfigured := sso.NewKyIdentityClient(config.SSOConfig{}, d.st)
	if err := unconfigured.HandleSyncWebhook(context.Background(), h, body); !errors.Is(err, sso.ErrSyncUnauthorized) {
		t.Fatalf("no secret: got %v", err)
	}
}

func signAt(t *testing.T, at time.Time, body []byte) syncauth.Headers {
	h, err := syncauth.Sign([]byte(webhookSecret), at, "user.created", uuid.NewString(), body)
	if err != nil {
		t.Fatal(err)
	}
	return h
}

// KyIdentity's outbox retries with new signatures, so the same revision can arrive twice
// and older revisions can arrive late. Neither may undo a newer state, including after a
// restart; the order is the per-user revision, not arrival or timestamp.
func TestDirectoryWebhookOrdersByRevision(t *testing.T) {
	t.Parallel()
	d := newDirectory(t)
	d.must("user.created", scimUser("kid-carol", "admin", true, 1))
	d.must("user.updated", scimUser("kid-carol", "user", true, 2))
	d.restart()
	d.must("user.updated", scimUser("kid-carol", "admin", true, 1)) // delayed older revision
	d.must("user.updated", scimUser("kid-carol", "admin", true, 2)) // same revision, different body
	if u := d.user("kid-carol"); u.Role != "user" {
		t.Fatalf("an old or duplicate revision changed the role: %+v", u)
	}
	d.must("user.updated", scimUser("kid-carol", "admin", true, 3))
	if u := d.user("kid-carol"); u.Role != "admin" {
		t.Fatalf("a newer revision was refused: %+v", u)
	}
	// After its own restore KyIdentity resends state at -1 and counts up from there.
	d.must("user.updated", scimUser("kid-carol", "user", true, -1))
	d.must("user.updated", scimUser("kid-carol", "admin", true, 1))
	if u := d.user("kid-carol"); u.Role != "admin" {
		t.Fatalf("revisions after a -1 resend did not apply: %+v", u)
	}
}

// The order record outlives the account, so a superseded creation cannot resurrect it.
func TestDirectoryWebhookCannotResurrectDeletedSubject(t *testing.T) {
	t.Parallel()
	d := newDirectory(t)
	d.must("user.created", scimUser("kid-erin", "admin", true, 1))
	d.must("user.deleted", scimUser("kid-erin", "", false, 3))
	d.restart()
	d.must("user.created", scimUser("kid-erin", "admin", true, 1))
	d.must("user.updated", scimUser("kid-erin", "admin", true, 2))
	d.must("user.created", scimUser("kid-erin", "admin", true, 3))
	if d.user("kid-erin") != nil {
		t.Fatal("a superseded event recreated a deleted subject")
	}
	// KyIdentity deletes a never-delivered user at revision 0; that still blocks nothing newer.
	d.must("user.deleted", scimUser("kid-frank", "", false, 0))
	d.must("user.created", scimUser("kid-frank", "user", true, 1))
	if d.user("kid-frank") == nil {
		t.Fatal("a newer creation after a revision-0 deletion was refused")
	}
	d.must("user.created", scimUser("kid-erin", "user", true, 4))
	if d.user("kid-erin") == nil {
		t.Fatal("a newer creation after deletion was refused")
	}
}

// A -1 resend resets the order, so a redelivered copy after a later demotion must not restore
// the old role, including after a restart. A different restore event still applies.
func TestDirectoryWebhookAppliesEachRestoreEventOnce(t *testing.T) {
	t.Parallel()
	d := newDirectory(t)
	d.must("user.created", scimUser("kid-gail", "user", true, 5))
	restore := uuid.NewString()
	if err := d.sendID(restore, "user.updated", scimUser("kid-gail", "admin", true, -1)); err != nil {
		t.Fatal(err)
	}
	d.must("user.updated", scimUser("kid-gail", "user", true, 1)) // demotion after the restore
	d.restart()
	if err := d.sendID(restore, "user.updated", scimUser("kid-gail", "admin", true, -1)); err != nil {
		t.Fatalf("a duplicate must still be acknowledged: %v", err)
	}
	if u := d.user("kid-gail"); u.Role != "user" {
		t.Fatalf("a redelivered restore event undid the demotion: %+v", u)
	}
	if err := d.sendID(uuid.NewString(), "user.updated", scimUser("kid-gail", "admin", true, -1)); err != nil {
		t.Fatal(err)
	}
	if u := d.user("kid-gail"); u.Role != "admin" {
		t.Fatalf("a new restore event was refused: %+v", u)
	}
}

// A -1 reset lowers the stored revision, so revision order alone would let an earlier event
// apply again. Every delivered event ID stays spent: one applied before the reset, and one
// refused as stale before it, both remain ineffective across the reset and a restart.
func TestDirectoryWebhookEventsStaySpentAcrossRevisionReset(t *testing.T) {
	t.Parallel()
	d := newDirectory(t)
	promote, stale := uuid.NewString(), uuid.NewString()
	d.must("user.created", scimUser("kid-hana", "user", true, 1))
	if err := d.sendID(promote, "user.updated", scimUser("kid-hana", "admin", true, 3)); err != nil {
		t.Fatal(err)
	}
	d.must("user.updated", scimUser("kid-hana", "user", true, 4))
	if err := d.sendID(stale, "user.updated", scimUser("kid-hana", "admin", true, 2)); err != nil {
		t.Fatal(err)
	}
	d.must("user.updated", scimUser("kid-hana", "user", true, -1)) // KyIdentity restored
	d.restart()
	for _, id := range []string{promote, stale} {
		if err := d.sendID(id, "user.updated", scimUser("kid-hana", "admin", true, map[string]int64{promote: 3, stale: 2}[id])); err != nil {
			t.Fatalf("a spent event must still be acknowledged: %v", err)
		}
	}
	if u := d.user("kid-hana"); u.Role != "user" {
		t.Fatalf("an event from before the reset applied again: %+v", u)
	}
	d.must("user.updated", scimUser("kid-hana", "admin", true, 1)) // new events still apply
	if u := d.user("kid-hana"); u.Role != "admin" {
		t.Fatalf("a new event after the reset was refused: %+v", u)
	}
}

// Within its time a repeat is recognised by its ID, also across a -1 reset. Afterwards the order
// record alone still keeps an old message from bringing a removed person back, in each organisation.
func TestDirectoryMessagesAfterTheCleanUp(t *testing.T) {
	t.Parallel()
	d := newDirectory(t)
	d.client.SetTenancy(config.TenancyConfig{Mode: config.TenancyMulti, StaffOrgID: "00000000-0000-4000-8000-000000000009"})
	ctx := context.Background()
	inOrg := func(org, subject string, active bool, revision int64) []byte {
		var m map[string]any
		if revision > 0 {
			revision += 1_800_000_000_000 // KyIdentity's revisions are times in milliseconds
		}
		_ = json.Unmarshal(scimUser(subject, "user", active, revision), &m)
		m["org_id"] = org
		body, _ := json.Marshal(m)
		return body
	}
	repeat := func(id, kind string, body []byte) {
		t.Helper()
		if err := d.sendID(id, kind, body); err != nil {
			t.Fatalf("a repeat must still be acknowledged: %v", err)
		}
	}
	people := []struct{ org, removed, back string }{
		{"00000000-0000-4000-8000-000000000001", "kid-ada", "kid-ben"},
		{"00000000-0000-4000-8000-000000000002", "kid-cleo", "kid-dan"},
	}
	const keep = 1000
	sweep := func(now int64) {
		t.Helper()
		if _, err := d.st.SuiteReplay().SweepDirectoryEvents(ctx, now, keep); err != nil {
			t.Fatal(err)
		}
		d.restart()
		d.client.SetTenancy(config.TenancyConfig{Mode: config.TenancyMulti, StaffOrgID: "00000000-0000-4000-8000-000000000009"})
	}
	active := func(subject string) bool {
		u := d.user(subject)
		return u != nil && u.Status == "active"
	}
	created, late, before, restored := map[string]string{}, map[string]string{}, map[string]string{}, map[string]string{}
	for _, p := range people {
		if _, err := d.st.Chat().EnsureTenant(ctx, p.org); err != nil {
			t.Fatal(err)
		}
		created[p.org], late[p.org], before[p.org], restored[p.org] = uuid.NewString(), uuid.NewString(), uuid.NewString(), uuid.NewString()
		d.must("user.created", inOrg(p.org, p.back, true, 1))
	}
	sweep(0) // what is there by now stays
	for _, p := range people {
		repeat(created[p.org], "user.created", inOrg(p.org, p.removed, true, 1))
		if !active(p.removed) {
			t.Fatal("no account was created")
		}
		d.must("user.deleted", inOrg(p.org, p.removed, false, 3))
		repeat(late[p.org], "user.updated", inOrg(p.org, p.removed, true, 2))
	}
	check := func(when string) {
		t.Helper()
		for _, p := range people {
			repeat(created[p.org], "user.created", inOrg(p.org, p.removed, true, 1))
			repeat(uuid.NewString(), "user.updated", inOrg(p.org, p.removed, true, 2))
			if d.user(p.removed) != nil {
				t.Fatalf("%s: an old message brought %s back", when, p.removed)
			}
		}
	}
	sweep(1)
	sweep(keep)
	for _, p := range people {
		// Within its time the ID alone refuses a repeat, whatever it says.
		repeat(late[p.org], "user.created", inOrg(p.org, p.removed, true, 4))
	}
	check("within the time")
	sweep(keep + 1)
	check("after the clean-up")

	// A -1 always applies and lowers the revision: only their IDs stop it and what came before it.
	for _, p := range people {
		repeat(before[p.org], "user.updated", inOrg(p.org, p.back, false, 5))
		repeat(restored[p.org], "user.updated", inOrg(p.org, p.back, true, -1))
	}
	for _, now := range []int64{2 * keep, 20 * keep} {
		sweep(now)
		for _, p := range people {
			repeat(before[p.org], "user.updated", inOrg(p.org, p.back, false, 5))
			if !active(p.back) {
				t.Fatalf("at %d: a message from before the restore applied again", now)
			}
		}
	}
	for _, p := range people {
		d.must("user.updated", inOrg(p.org, p.back, false, 2))
		repeat(restored[p.org], "user.updated", inOrg(p.org, p.back, true, -1))
		if active(p.back) {
			t.Fatal("a restore's message applied again")
		}
		// Its ID is gone, so a newer revision decides.
		repeat(late[p.org], "user.created", inOrg(p.org, p.removed, true, 4))
		if !active(p.removed) {
			t.Fatal("an ID was still there after the clean-up")
		}
	}
}

// named is scimUser with a userName other than the subject.
func named(subject, userName, role string, revision int64) []byte {
	var m map[string]any
	_ = json.Unmarshal(scimUser(subject, role, true, revision), &m)
	m["userName"] = userName
	body, _ := json.Marshal(m)
	return body
}

// KyIdentity's own admin is called admin and cannot be renamed. A directory user named like a
// local account must be refused, never merged into it, and the refusal must be visible.
func TestDirectoryWebhookRefusesUsernameHeldByLocalAccount(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	d := newDirectory(t)
	local := &store.User{ID: "usr_local_admin", Username: "admin", PasswordHash: "hash", Role: "admin", Status: "active", SSOProvider: "local"}
	if err := d.st.Users().CreateUser(ctx, local); err != nil {
		t.Fatal(err)
	}
	created := uuid.NewString()
	err := d.sendID(created, "user.created", named("kid-root", "admin", "user", 1))
	if !errors.Is(err, sso.ErrSyncUsernameConflict) || !strings.Contains(err.Error(), `"admin"`) {
		t.Fatalf("clash: got %v, want ErrSyncUsernameConflict naming the username", err)
	}
	if u := d.user("kid-root"); u != nil {
		t.Fatalf("a directory row was created: %+v", u)
	}
	got, err := d.st.Users().GetUserByID(ctx, local.ID)
	if err != nil || got.Username != "admin" || got.SSOProvider != "local" || got.SSOSubject != "" || got.Role != "admin" || got.PasswordHash != "hash" {
		t.Fatalf("local admin changed: %v %+v", err, got)
	}
	if r := d.client.Rejections(); r.Count != 1 || r.LastReason != sso.RejectUsernameConflict {
		t.Fatalf("rejections: %+v", r)
	}
	recs, _, err := d.st.Audit().ListAuditRecords(ctx, 0, 10, "sso.")
	if err != nil || len(recs) != 1 || recs[0].Action != "sso.sync_conflict" || recs[0].Resource != "kid-root" || !strings.Contains(recs[0].Details, `"kid-root"`) {
		t.Fatalf("audit: %v %+v", err, recs)
	}
	if strings.Contains(recs[0].Resource, "admin") || strings.Contains(recs[0].Details, "admin") {
		t.Fatalf("sso.sync_conflict audit leaked username: %+v", recs[0])
	}
	if _, err := d.st.Settings().GetSetting(ctx, sso.WebhookRecordKey); err == nil {
		t.Fatal("a refused delivery was recorded as accepted")
	}

	// KyIdentity does not repeat an event refused with 409. The operator
	// renames the local account and presses Resync, which sends the user again as a new event;
	// the refused create advanced no revision, so it applies.
	local.Username = "kymessages-admin"
	if err := d.st.Users().UpdateProfile(ctx, local); err != nil {
		t.Fatal(err)
	}
	if err := d.send("user.created", named("kid-root", "admin", "user", 1)); err != nil {
		t.Fatalf("resync after the rename: %v", err)
	}
	if u := d.user("kid-root"); u == nil || u.Username != "admin" || u.ID == local.ID {
		t.Fatalf("directory user after the rename: %+v", u)
	}
}

// An update that renames a directory user onto a local account's name keeps the old username
// and applies everything else: a deactivation or downgrade carried with it must never be lost.
// It is acknowledged, so KyIdentity does not retry it, and the refused rename is audited once.
func TestDirectoryWebhookRenameOntoLocalAccountKeepsUsernameAppliesTheRest(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	d := newDirectory(t)
	if err := d.st.Users().CreateUser(ctx, &store.User{ID: "usr_local_ops", Username: "ops", Role: "admin", Status: "active", SSOProvider: "local"}); err != nil {
		t.Fatal(err)
	}
	session := func(subject string) {
		t.Helper()
		now := time.Now().UTC()
		if err := d.st.Sessions().CreateSession(ctx, &store.Session{TokenHash: "tok-" + subject, UserID: d.user(subject).ID, CreatedAt: now, ExpiresAt: now.Add(time.Hour)}, ""); err != nil {
			t.Fatal(err)
		}
	}
	sessionGone := func(subject string) bool {
		_, err := d.st.Sessions().GetSession(ctx, "tok-"+subject)
		return errors.Is(err, store.ErrNotFound)
	}
	conflicts := func() int {
		recs, _, err := d.st.Audit().ListAuditRecords(ctx, 0, 10, "sso.sync_conflict")
		if err != nil {
			t.Fatal(err)
		}
		return len(recs)
	}

	// Rename plus deactivation in one event.
	d.must("user.created", named("kid-eve", "eve", "admin", 1))
	session("kid-eve")
	deactivate := named("kid-eve", "ops", "admin", 2)
	var m map[string]any
	_ = json.Unmarshal(deactivate, &m)
	m["active"] = false
	deactivate, _ = json.Marshal(m)
	if err := d.send("user.updated", deactivate); err != nil {
		t.Fatalf("rename onto a local account with deactivation: %v", err)
	}
	if u := d.user("kid-eve"); u.Username != "eve" || u.Status != "inactive" {
		t.Fatalf("want username kept and status applied: %+v", u)
	}
	if !sessionGone("kid-eve") {
		t.Fatal("deactivation did not revoke the session")
	}
	if n := conflicts(); n != 1 {
		t.Fatalf("sso.sync_conflict rows: %d, want 1", n)
	}

	// Rename plus role downgrade in one event.
	d.must("user.created", named("kid-ann", "ann", "admin", 1))
	session("kid-ann")
	if err := d.send("user.updated", named("kid-ann", "ops", "user", 2)); err != nil {
		t.Fatalf("rename onto a local account with downgrade: %v", err)
	}
	if u := d.user("kid-ann"); u.Username != "ann" || u.Role != "user" || u.Status != "active" {
		t.Fatalf("want username kept and role applied: %+v", u)
	}
	if _, err := d.st.Sessions().GetSession(ctx, "tok-kid-ann"); !errors.Is(err, store.ErrSessionExpired) {
		t.Fatalf("session after the downgrade: %v, want it expired", err)
	}
	if got, _ := d.st.Users().GetUserByID(ctx, "usr_local_ops"); got.SSOProvider != "local" || got.Role != "admin" {
		t.Fatalf("local account changed: %+v", got)
	}
	if r := d.client.Rejections(); r.Count != 0 {
		t.Fatalf("an applied update was counted as refused: %+v", r)
	}

	// Updates that keep the subject's own name apply as before.
	d.must("user.updated", named("kid-ann", "ann", "admin", 3))
	if u := d.user("kid-ann"); u.Username != "ann" || u.Role != "admin" {
		t.Fatalf("same-subject update: %+v", u)
	}
}

// Neither directory create conflicts nor rename conflicts may log or audit usernames.
func TestDirectoryWebhookConflictOmitsUsernamesFromLogsAndAudit(t *testing.T) {
	ctx := context.Background()
	d := newDirectory(t)
	if err := d.st.Users().CreateUser(ctx, &store.User{
		ID: "usr_local_canary", Username: "canary_held_name", Role: "admin", Status: "active", SSOProvider: "local",
	}); err != nil {
		t.Fatal(err)
	}
	d.must("user.created", named("kid-canary-upd", "canary_old_name", "user", 1))
	existing := d.user("kid-canary-upd")

	var buf bytes.Buffer
	origOut := log.Writer()
	log.SetOutput(&buf)
	t.Cleanup(func() { log.SetOutput(origOut) })

	if err := d.send("user.created", named("kid-canary-new", "canary_held_name", "user", 1)); !errors.Is(err, sso.ErrSyncUsernameConflict) {
		t.Fatalf("expected conflict on create, got %v", err)
	}
	if err := d.send("user.updated", named("kid-canary-upd", "canary_held_name", "user", 2)); err != nil {
		t.Fatalf("unexpected error on rename conflict: %v", err)
	}

	logged := buf.String()
	for _, secret := range []string{"canary_held_name", "canary_old_name"} {
		if strings.Contains(logged, secret) {
			t.Errorf("directory conflict log leaked username %q: %q", secret, logged)
		}
	}

	recs, _, err := d.st.Audit().ListAuditRecords(ctx, 0, 10, "sso.sync_conflict")
	if err != nil || len(recs) != 2 {
		t.Fatalf("sso.sync_conflict records: %v %+v", err, recs)
	}
	for _, r := range recs {
		for _, secret := range []string{"canary_held_name", "canary_old_name"} {
			if strings.Contains(r.Resource, secret) || strings.Contains(r.Details, secret) {
				t.Errorf("sso.sync_conflict audit leaked username %q: %+v", secret, r)
			}
		}
	}
	// Newest record is the rename conflict; its Resource is the opaque subject and Details holds the opaque local user ID.
	if recs[0].Resource != "kid-canary-upd" || !strings.Contains(recs[0].Details, existing.ID) {
		t.Errorf("rename conflict audit = %+v, want Resource=kid-canary-upd and user_id=%s", recs[0], existing.ID)
	}
}
