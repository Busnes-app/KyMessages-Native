package api_test

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/Busnes-app/ky-primitives/syncauth"
	"github.com/Busnes-app/ky_server_base/internal/api"
	"github.com/Busnes-app/ky_server_base/internal/store"
	"github.com/google/uuid"
)

// hostedFixture is an org on a hosted (version-delete-denying, lifecycle-erasing) bucket with one
// member, alice, and nothing stored yet.
type hostedFixture struct {
	srv    *api.Server
	srv2   *api.Server // another replica on the same database and bucket (a restart)
	st     store.Store
	bucket *hostedBucket
	alice  *store.User
	tok    string
	room   string
}

func newHostedFixture(t *testing.T) *hostedFixture {
	t.Helper()
	srv, srv2, st, _ := newReplicas(t, withPool(t, &fakePool{headroom: 1 << 20}))
	alice, tok := createOrgUser(t, st, "usr_he_alice", "healice", "user", replicaOrgA)
	b := &hostedBucket{Backend: api.BlobsForTest(srv), versions: map[string][]fakeVersion{}, lifecycleMode: true}
	attachRealHostedStore(t, b) // the store with the hosted app policy, when it is set up
	api.SetBlobsForTest(srv, b)
	api.SetBlobsForTest(srv2, b)
	api.SetPurgeSettleForTest(srv, time.Nanosecond)
	api.SetPurgeSettleForTest(srv2, time.Nanosecond)
	room := roomOf(t, doBearerJSON(t, srv, http.MethodPost, "/api/v1/rooms", tok, map[string]any{"kind": store.RoomKindChannel, "name": "he"}, nil))
	return &hostedFixture{srv: srv, srv2: srv2, st: st, bucket: b, alice: alice, tok: tok, room: room}
}

func (f *hostedFixture) upload(t *testing.T, tok, room string) string {
	t.Helper()
	rec := doMultipartUpload(t, f.srv, "/api/v1/rooms/"+room+"/attachments", tok, "file", "f.txt", []byte("member bytes"))
	var up struct {
		Attachment store.Attachment `json:"attachment"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &up); err != nil || rec.Code != http.StatusCreated {
		t.Fatalf("upload: %d %s", rec.Code, rec.Body.String())
	}
	return up.Attachment.ID
}

func (f *hostedFixture) post(t *testing.T, tok, room, att string) {
	t.Helper()
	if r := doBearerJSON(t, f.srv, http.MethodPost, "/api/v1/rooms/"+room+"/messages", tok, sealed("file", map[string]any{"attachment_ids": []string{att}}), nil); r.Code != http.StatusCreated {
		t.Fatalf("send: %d %s", r.Code, r.Body.String())
	}
}

func (f *hostedFixture) sweep(t *testing.T, at time.Time) {
	t.Helper()
	if _, err := f.srv.SweepOrphanAttachments(context.Background(), at); err != nil {
		t.Fatal(err)
	}
}

func (f *hostedFixture) audits(t *testing.T, action string) int {
	t.Helper()
	_, n, err := f.st.Audit().ListAuditRecords(context.Background(), 0, 100, action)
	if err != nil {
		t.Fatal(err)
	}
	return n
}

func (f *hostedFixture) purge(t *testing.T, org string) bool {
	t.Helper()
	ctx := context.Background()
	if err := f.st.Chat().DeferTenantPurge(ctx, org, time.UnixMilli(0)); err != nil { // due now
		t.Fatal(err)
	}
	_ = f.srv.PurgeDeletedOrgs(ctx, func() bool { return true })
	ids, err := f.st.Chat().DeletedUnpurgedTenants(ctx)
	if err != nil {
		t.Fatal(err)
	}
	for _, id := range ids {
		if id == org {
			return false
		}
	}
	return true
}

func (f *hostedFixture) deleteOrg(t *testing.T, org string) {
	t.Helper()
	if _, err := f.st.Chat().ApplyTenantLifecycle(context.Background(), org, store.TenantStatusDeleted, 99); err != nil {
		t.Fatal(err)
	}
	if _, err := f.st.Chat().StartTenantPurge(context.Background(), org, time.Now()); err != nil { // its first purge run
		t.Fatal(err)
	}
	if err := f.st.Chat().CompleteTenantRevocation(context.Background(), org, true); err != nil { // its sessions have ended
		t.Fatal(err)
	}
}

// postErasedCtx is postErased within ctx (a request whose caller gives up).
func postErasedCtx(t *testing.T, ctx context.Context, srv http.Handler, sub, org string) *httptest.ResponseRecorder {
	t.Helper()
	body, _ := json.Marshal(map[string]any{"schemas": []string{"urn:ietf:params:scim:schemas:core:2.0:User"}, "id": sub, "externalId": sub, "active": false, "org_id": org})
	req := httptest.NewRequest(http.MethodPost, "/api/sso/kyidentity/sync", bytes.NewReader(body)).WithContext(ctx)
	req.Header.Set("Content-Type", "application/scim+json")
	h, err := syncauth.Sign([]byte(testMultiTenantHMAC), time.Now(), "user.erased", uuid.NewString(), body)
	if err != nil {
		t.Fatal(err)
	}
	h.Apply(req)
	rec := httptest.NewRecorder()
	srv.ServeHTTP(rec, req)
	return rec
}

// holdUploads makes the next upload stop inside Put, before its object is published, and
// returns a function that lets it finish and yields its response.
func (f *hostedFixture) holdUpload(t *testing.T) (key string, finish func() *httptest.ResponseRecorder) {
	t.Helper()
	hold, started := make(chan struct{}), make(chan string, 1)
	f.bucket.mu.Lock()
	f.bucket.putHold, f.bucket.putStarted = hold, started
	f.bucket.mu.Unlock()
	done := make(chan *httptest.ResponseRecorder, 1)
	go func() {
		done <- doMultipartUpload(t, f.srv, "/api/v1/rooms/"+f.room+"/attachments", f.tok, "file", "late.txt", []byte("late bytes"))
	}()
	key = <-started
	return key, func() *httptest.ResponseRecorder {
		f.bucket.mu.Lock()
		f.bucket.putHold = nil
		f.bucket.mu.Unlock()
		close(hold)
		return <-done
	}
}

// Finding 1: an upload that began before the org's deletion and publishes after the purge's
// listing keeps the org unpurged until its object is gone; nothing bulk-clears its cleanup.
func TestHostedPurgeWaitsForAnUploadPublishedLate(t *testing.T) {
	t.Parallel()
	f := newHostedFixture(t)
	key, finish := f.holdUpload(t)
	f.deleteOrg(t, replicaOrgA)
	if f.purge(t, replicaOrgA) {
		t.Fatal("purged while an upload begun before the deletion could still publish")
	}
	if rec := finish(); rec.Code == http.StatusCreated {
		t.Fatalf("an upload committed into a deleted org: %s", rec.Body.String())
	}
	if !f.bucket.current(key) {
		t.Fatal("fixture: the late upload did not publish")
	}
	if f.purge(t, replicaOrgA) {
		t.Fatal("purged with the late upload's object still current")
	}
	now := time.Now()
	f.sweep(t, now.Add(time.Hour)) // the intent's deadline passed: hidden, pending the lifecycle
	if f.bucket.current(key) {
		t.Fatal("the late upload's object was not hidden")
	}
	if f.purge(t, replicaOrgA) {
		t.Fatal("purged before the lifecycle removed the late upload")
	}
	f.bucket.lifecycle()
	f.sweep(t, now.Add(8*time.Hour))
	if !f.purge(t, replicaOrgA) {
		t.Fatal("not purged once every object was gone")
	}
	if n := f.audits(t, "tenancy.org_purged"); n != 1 {
		t.Fatalf("%d purge audits", n)
	}
}

// Finding 1: with the default settle window a purge does not trust a listing while an upload
// begun before the deletion may still publish, even after that upload's intent was swept.
func TestHostedPurgeWaitsOutTheUploadSettleWindow(t *testing.T) {
	t.Parallel()
	f := newHostedFixture(t)
	api.SetPurgeSettleForTest(f.srv, time.Hour)
	f.deleteOrg(t, replicaOrgA)
	if f.purge(t, replicaOrgA) {
		t.Fatal("purged inside the upload settle window")
	}
	due, err := f.st.Chat().DuePurgeTenants(context.Background(), time.Now().Add(50*time.Minute))
	if err != nil || len(due) != 0 {
		t.Fatalf("the settle window was not kept: %v %v", due, err)
	}
}

// Finding 2: a staged file swept before its uploader's erasure keeps that erasure incomplete
// until the bucket has removed it.
func TestHostedErasureWaitsForASweptStagedFile(t *testing.T) {
	t.Parallel()
	f := newHostedFixture(t)
	key := f.upload(t, f.tok, f.room)
	at := time.Now().Add(48 * time.Hour)
	f.sweep(t, at)
	if f.bucket.current(key) {
		t.Fatal("swept staged file not hidden")
	}
	if rec := postErased(t, f.srv, f.alice.SSOSubject, replicaOrgA); rec.Code != http.StatusOK {
		t.Fatalf("erasure: %d %s", rec.Code, rec.Body.String())
	}
	if f.audits(t, "sso.user_erased") != 0 {
		t.Fatal("erasure recorded complete with the uploader's staged file still stored")
	}
	f.bucket.lifecycle()
	f.sweep(t, at.Add(7*time.Hour))
	if f.audits(t, "sso.user_erased") != 1 {
		t.Fatal("erasure not completed once the file was gone")
	}
}

// Finding 2: an upload still publishing when its uploader is erased keeps the erasure
// incomplete until its object is gone.
func TestHostedErasureWaitsForAnUploadInFlight(t *testing.T) {
	t.Parallel()
	f := newHostedFixture(t)
	key, finish := f.holdUpload(t)
	if rec := postErased(t, f.srv, f.alice.SSOSubject, replicaOrgA); rec.Code != http.StatusOK {
		t.Fatalf("erasure: %d %s", rec.Code, rec.Body.String())
	}
	if f.audits(t, "sso.user_erased") != 0 {
		t.Fatal("erasure recorded complete with an upload still able to publish")
	}
	if rec := finish(); rec.Code == http.StatusCreated {
		t.Fatalf("an erased person's upload committed: %s", rec.Body.String())
	}
	now := time.Now()
	f.sweep(t, now.Add(time.Hour))
	if f.bucket.current(key) || f.audits(t, "sso.user_erased") != 0 {
		t.Fatal("late upload not hidden, or erasure completed before the lifecycle")
	}
	f.bucket.lifecycle()
	f.sweep(t, now.Add(8*time.Hour))
	if f.audits(t, "sso.user_erased") != 1 {
		t.Fatal("erasure not completed once the upload's object was gone")
	}
}

// Finding 2: Bob's file in a DM another person's erasure removed still keeps Bob's own erasure
// incomplete until the bucket has removed it.
func TestHostedErasureWaitsForAFileAnotherErasureQueued(t *testing.T) {
	t.Parallel()
	f := newHostedFixture(t)
	ctx := context.Background()
	bob, bobTok := createOrgUser(t, f.st, "usr_he_bob", "hebob", "user", replicaOrgA)
	dm := roomOf(t, doBearerJSON(t, f.srv, http.MethodPost, "/api/v1/rooms", bobTok, map[string]any{"kind": "dm", "dm_user_id": f.alice.ID}, nil))
	key := f.upload(t, bobTok, dm)
	f.post(t, bobTok, dm, key)
	// Bob's erasure has begun (his account stopped serving) when Alice's runs and removes the DM.
	if err := f.st.Chat().DeactivateForErasure(ctx, replicaOrgA, bob.ID); err != nil {
		t.Fatal(err)
	}
	if rec := postErased(t, f.srv, f.alice.SSOSubject, replicaOrgA); rec.Code != http.StatusOK {
		t.Fatalf("alice: %d %s", rec.Code, rec.Body.String())
	}
	if rec := postErased(t, f.srv, bob.SSOSubject, replicaOrgA); rec.Code != http.StatusOK {
		t.Fatalf("bob: %d %s", rec.Code, rec.Body.String())
	}
	if f.bucket.current(key) || f.audits(t, "sso.user_erased") != 0 {
		t.Fatalf("bob's file: current=%v, %d completion audits", f.bucket.current(key), f.audits(t, "sso.user_erased"))
	}
	f.bucket.lifecycle()
	f.sweep(t, time.Now().Add(7*time.Hour))
	if n := f.audits(t, "sso.user_erased"); n != 2 {
		t.Fatalf("%d completion audits after the lifecycle, want 2", n)
	}
}

// Finding 3: an org purge keeps an accepted erasure's state until its objects are gone, then
// records it complete exactly once; a replay after the purge recreates nothing.
func TestHostedPurgeKeepsPendingErasureState(t *testing.T) {
	t.Parallel()
	f := newHostedFixture(t)
	f.post(t, f.tok, f.room, f.upload(t, f.tok, f.room))
	if rec := postErased(t, f.srv, f.alice.SSOSubject, replicaOrgA); rec.Code != http.StatusOK {
		t.Fatalf("erasure: %d %s", rec.Code, rec.Body.String())
	}
	f.deleteOrg(t, replicaOrgA)
	if f.purge(t, replicaOrgA) {
		t.Fatal("purged with the erasure's object pending")
	}
	if f.audits(t, "sso.user_erased") != 0 {
		t.Fatal("erasure recorded complete during the purge")
	}
	// No replay arrives: the erasure's own state must survive the row purge.
	f.bucket.lifecycle()
	f.sweep(t, time.Now().Add(7*time.Hour))
	if !f.purge(t, replicaOrgA) {
		t.Fatal("not purged once every object was gone")
	}
	if u, o := f.audits(t, "sso.user_erased"), f.audits(t, "tenancy.org_purged"); u != 1 || o != 1 {
		t.Fatalf("audits: %d erasure, %d purge; want 1 and 1", u, o)
	}
	if rec := postErased(t, f.srv, f.alice.SSOSubject, replicaOrgA); rec.Code != http.StatusOK || f.audits(t, "sso.user_erased") != 1 {
		t.Fatalf("replay after the purge: %d, %d audits", rec.Code, f.audits(t, "sso.user_erased"))
	}
}

// Finding 4: through the real address lookup, an org with no recorded address (no snapshot, or
// an empty one) is deferred on its own while another deleted org is purged in the same run, and
// a later signed snapshot repairs the address without reactivating the org.
func TestHostedPurgeDefersOnlyAnOrgWithoutAnAddress(t *testing.T) {
	t.Parallel()
	f := newHostedFixture(t)
	ctx := context.Background()
	f.bucket.mu.Lock()
	f.bucket.cells = api.TenantCellResolverForTest(f.st)
	f.bucket.mu.Unlock()
	const missing, empty, healthy = "00000000-0000-4000-8000-0000000000c1", "00000000-0000-4000-8000-0000000000c2", "00000000-0000-4000-8000-0000000000c3"
	for _, org := range []string{missing, empty, healthy} {
		if _, err := f.st.Chat().EnsureTenant(ctx, org); err != nil {
			t.Fatal(err)
		}
	}
	for org, cell := range map[string]string{empty: "", healthy: "us-east-2"} {
		if err := f.st.Chat().ApplyTenantDirectory(ctx, store.TenantDirectoryEntry{TenantID: org, Revision: 1, Status: store.TenantStatusActive, Enabled: true, Valid: true, HomeRegion: cell}); err != nil {
			t.Fatal(err)
		}
	}
	for _, org := range []string{missing, empty, healthy} {
		f.deleteOrg(t, org)
	}
	if err := f.srv.PurgeDeletedOrgs(ctx, func() bool { return true }); err != nil {
		t.Fatalf("an unknown address failed the job instead of deferring its org: %v", err)
	}
	if due, err := f.st.Chat().DuePurgeTenants(ctx, time.Now().Add(time.Hour)); err != nil || len(due) != 0 {
		t.Fatalf("orgs without an address not deferred: %v %v", due, err)
	}
	ids, err := f.st.Chat().DeletedUnpurgedTenants(ctx)
	if err != nil {
		t.Fatal(err)
	}
	left := map[string]bool{}
	for _, id := range ids {
		left[id] = true
	}
	if !left[missing] || !left[empty] || left[healthy] {
		t.Fatalf("unpurged after one run: %v", ids)
	}
	// A later signed snapshot supplies the address of a deleted org that never had one.
	for _, org := range []string{missing, empty} {
		if err := f.st.Chat().ApplyTenantDirectory(ctx, store.TenantDirectoryEntry{TenantID: org, Revision: 5, Status: store.TenantStatusDeleted, HomeRegion: "us-east-3"}); err != nil {
			t.Fatal(err)
		}
		if cell, err := f.st.Chat().TenantHomeRegion(ctx, org); err != nil || cell != "us-east-3" {
			t.Fatalf("address not repaired: %q %v", cell, err)
		}
		if !f.purge(t, org) {
			t.Fatalf("repaired org %s not purged", org)
		}
	}
}

// Finding 4 (round 2): the erased-subject feed accepts each erasure without storage work, so a
// storage that never answers stalls neither the next subject nor the org list read in the same
// ten-second sync; the queued blobs wait for the sweep.
func TestErasedFeedDoesNoStorageWork(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	e := newSyncEnv(t)
	b := &hostedBucket{Backend: api.BlobsForTest(e.srv), versions: map[string][]fakeVersion{}, lifecycleMode: true, slowErase: 1 << 20}
	api.SetBlobsForTest(e.srv, b)
	org, other := syncOrgID(0), syncOrgID(1)
	e.dir.list(listedOrg{ID: org, Status: "active", Enabled: true, Revision: 1})
	if err := e.srv.SyncTenancy(ctx, true); err != nil {
		t.Fatal(err)
	}
	var subjects []erasedSubject
	for i, name := range []string{"feed_a", "feed_b"} {
		u, _ := createOrgUser(t, e.st, "usr_"+name, name, "user", org)
		room := &store.Room{TenantID: org, Kind: store.RoomKindChannel, CreatedBy: u.ID, Name: name}
		if err := e.st.Chat().CreateRoom(ctx, room, nil); err != nil {
			t.Fatal(err)
		}
		if err := e.st.Chat().CreateAttachment(ctx, &store.Attachment{ID: "att_" + name + "_0001", TenantID: org, RoomID: room.ID, UploaderID: u.ID, BlobKey: "att_" + name + "_0001", Filename: "f", MimeType: "application/octet-stream", SizeBytes: 5, SHA256Hex: strings.Repeat("c", 64), VersionID: "v-" + name}); err != nil {
			t.Fatal(err)
		}
		subjects = append(subjects, erasedSubject{Sub: u.SSOSubject, OrgID: org, Revision: int64(7 + i)})
	}
	e.dir.list(listedOrg{ID: org, Status: "active", Enabled: true, Revision: 1}, listedOrg{ID: other, Status: "active", Enabled: true, Revision: 2})
	e.dir.mu.Lock()
	e.dir.erased = subjects
	e.dir.mu.Unlock()
	sctx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	if err := e.srv.SyncTenancy(sctx, false); err != nil {
		t.Fatalf("sync stalled: %v", err)
	}
	for _, id := range []string{"usr_feed_a", "usr_feed_b"} {
		if _, err := e.st.Users().GetUserByID(ctx, id); err == nil {
			t.Fatalf("%s not erased", id)
		}
	}
	if e.status(t, other) != store.TenantStatusActive {
		t.Fatal("the org list behind the erasures was not applied")
	}
	// The feed only began them; the batches queue the files.
	if open, err := e.st.Chat().OpenErasures(ctx); err != nil || len(open) != 2 {
		t.Fatalf("open after the feed: %+v %v, want both", open, err)
	}
	noCalls := func(who string) {
		t.Helper()
		b.mu.Lock()
		defer b.mu.Unlock()
		if n := b.erases + b.deletes; n != 0 {
			t.Fatalf("%s made %d storage calls", who, n)
		}
	}
	noCalls("the feed")
	if err := e.srv.ContinueErasures(ctx, func() bool { return true }); err != nil {
		t.Fatal(err)
	}
	if n := pendingDeletes(t, e.st); n != 2 {
		t.Fatalf("%d queued blob deletes, want both files", n)
	}
	noCalls("the batches")
}

// Finding 6: a replayed erasure does not re-read objects already hidden and waiting for the
// lifecycle.
func TestHostedErasureReplayDoesNotReReadDeferredObjects(t *testing.T) {
	t.Parallel()
	f := newHostedFixture(t)
	f.post(t, f.tok, f.room, f.upload(t, f.tok, f.room))
	if rec := postErased(t, f.srv, f.alice.SSOSubject, replicaOrgA); rec.Code != http.StatusOK {
		t.Fatalf("erasure: %d %s", rec.Code, rec.Body.String())
	}
	_, before := f.counts()
	for range 3 {
		if rec := postErased(t, f.srv, f.alice.SSOSubject, replicaOrgA); rec.Code != http.StatusOK {
			t.Fatalf("replay: %d %s", rec.Code, rec.Body.String())
		}
	}
	if _, after := f.counts(); after != before {
		t.Fatalf("replays re-read deferred objects: %d storage erases", after-before)
	}
}

func (f *hostedFixture) counts() (deletes, erases int) {
	f.bucket.mu.Lock()
	defer f.bucket.mu.Unlock()
	return f.bucket.deletes, f.bucket.erases
}

// Finding 5 is TestHostedBuildLifecycleErasure in internal/config (the hosted build).

// Finding 1 (round 2): a purge finishes only right after its own confirmed listing. A lost lease
// renewal at any step ends that attempt, and a later healthy attempt does not finish without
// listing: with an object still stored, no interleaving of failed renewals purges the org.
func TestHostedPurgeNeverFinishesWithoutItsOwnListing(t *testing.T) {
	t.Parallel()
	f := newHostedFixture(t)
	key := f.upload(t, f.tok, f.room)
	f.post(t, f.tok, f.room, key)
	f.deleteOrg(t, replicaOrgA)
	ctx := context.Background()
	for failAt := 1; failAt <= 8; failAt++ {
		if err := f.st.Chat().DeferTenantPurge(ctx, replicaOrgA, time.UnixMilli(0)); err != nil {
			t.Fatal(err)
		}
		calls := 0
		_ = f.srv.PurgeDeletedOrgs(ctx, func() bool { calls++; return calls != failAt })
		if f.audits(t, "tenancy.org_purged") != 0 {
			t.Fatalf("purged with an object still stored (renewal %d failed)", failAt)
		}
	}
	if f.bucket.current(key) {
		t.Fatal("no attempt hid the org's object")
	}
	f.bucket.lifecycle()
	if !f.purge(t, replicaOrgA) {
		t.Fatal("not purged once the object was gone")
	}
}

// Finding 2 (round 2): an erasure in a deleted org completes only with the org's purge, after
// its whole prefix is confirmed empty, even when the purge already removed the person's rows.
func TestHostedErasureInADeletedOrgWaitsForThePurge(t *testing.T) {
	t.Parallel()
	f := newHostedFixture(t)
	key := f.upload(t, f.tok, f.room)
	f.post(t, f.tok, f.room, key)
	f.deleteOrg(t, replicaOrgA)
	ctx := context.Background()
	calls := 0 // the purge removes the attachment rows, then loses its lease
	_ = f.srv.PurgeDeletedOrgs(ctx, func() bool { calls++; return calls <= 2 })
	if rec := postErased(t, f.srv, f.alice.SSOSubject, replicaOrgA); rec.Code != http.StatusOK {
		t.Fatalf("erasure: %d %s", rec.Code, rec.Body.String())
	}
	if f.audits(t, "sso.user_erased") != 0 {
		t.Fatal("erasure in a deleted org completed before its prefix was confirmed empty")
	}
	if f.purge(t, replicaOrgA) || f.bucket.current(key) {
		t.Fatal("purge finished, or left the object current")
	}
	f.bucket.lifecycle()
	if !f.purge(t, replicaOrgA) {
		t.Fatal("not purged once every object was gone")
	}
	if n := f.audits(t, "sso.user_erased"); n != 1 {
		t.Fatalf("%d completion audits, want 1", n)
	}
}

// Finding 6 (round 2): once uploads have settled every purge attempt hides the org's current
// objects, even while an erasure's queued deletes still drain, so no member's file waits for them.
func TestHostedPurgeHidesWhileQueuedDeletesDrain(t *testing.T) {
	t.Parallel()
	f := newHostedFixture(t)
	bob, bobTok := createOrgUser(t, f.st, "usr_he_bob2", "hebob2", "user", replicaOrgA)
	if r := doBearerJSON(t, f.srv, http.MethodPost, "/api/v1/rooms/"+f.room+"/members", f.tok, map[string]any{"user_id": bob.ID}, nil); r.Code/100 != 2 {
		t.Fatalf("add member: %d %s", r.Code, r.Body.String())
	}
	mine := f.upload(t, f.tok, f.room)
	f.post(t, f.tok, f.room, mine)
	bobs := f.upload(t, bobTok, f.room)
	f.post(t, bobTok, f.room, bobs)
	if rec := postErasedOnly(t, f.srv, f.alice.SSOSubject, replicaOrgA); rec.Code != http.StatusOK {
		t.Fatalf("erasure: %d %s", rec.Code, rec.Body.String())
	}
	f.deleteOrg(t, replicaOrgA)
	if pendingDeletes(t, f.st) == 0 {
		t.Fatal("fixture: the erasure queued nothing")
	}
	if f.purge(t, replicaOrgA) {
		t.Fatal("purged with queued deletes")
	}
	if f.bucket.current(bobs) {
		t.Fatal("another member's file stayed current behind the queued deletes")
	}
}

// ambiguousUpload makes one upload's object write fail at the client while the write itself is
// still in flight, and returns the key and a function that lands that write later.
func (f *hostedFixture) ambiguousUpload(t *testing.T) (string, func()) {
	t.Helper()
	f.bucket.mu.Lock()
	f.bucket.ambiguousPut = true
	f.bucket.mu.Unlock()
	rec := doMultipartUpload(t, f.srv, "/api/v1/rooms/"+f.room+"/attachments", f.tok, "file", "lost.txt", []byte("written late"))
	if rec.Code == http.StatusCreated {
		t.Fatalf("fixture: the failed write was reported stored: %s", rec.Body.String())
	}
	f.bucket.mu.Lock()
	key, land := f.bucket.lastPut, f.bucket.landLate
	f.bucket.mu.Unlock()
	if key == "" || land == nil {
		t.Fatal("fixture: no write in flight")
	}
	return key, land
}

// Round 3: an object write that failed at the client may still land. Its intent stays queued, so
// the uploader's erasure completes only after an exact-key listing, made once no such write can
// still arrive (here on another replica, as after a restart), confirms the object gone.
func TestHostedErasureWaitsForAWriteThatFailedAtTheClient(t *testing.T) {
	t.Parallel()
	f := newHostedFixture(t)
	key, land := f.ambiguousUpload(t)
	if rec := postErased(t, f.srv, f.alice.SSOSubject, replicaOrgA); rec.Code != http.StatusOK {
		t.Fatalf("erasure: %d %s", rec.Code, rec.Body.String())
	}
	if f.audits(t, "sso.user_erased") != 0 || pendingDeletes(t, f.st) != 1 {
		t.Fatalf("after a failed write: %d audits, %d queued; want 0 and 1", f.audits(t, "sso.user_erased"), pendingDeletes(t, f.st))
	}
	land() // the store commits the write the client gave up on
	if !f.bucket.current(key) {
		t.Fatal("fixture: the late write did not land")
	}
	now := time.Now()
	if _, err := f.srv2.SweepOrphanAttachments(context.Background(), now.Add(time.Hour)); err != nil {
		t.Fatal(err)
	}
	if f.bucket.current(key) || f.audits(t, "sso.user_erased") != 0 {
		t.Fatal("the late write was not hidden, or the erasure completed before the lifecycle")
	}
	f.bucket.lifecycle()
	if _, err := f.srv2.SweepOrphanAttachments(context.Background(), now.Add(8*time.Hour)); err != nil {
		t.Fatal(err)
	}
	if f.audits(t, "sso.user_erased") != 1 || pendingDeletes(t, f.st) != 0 {
		t.Fatal("erasure not completed once the late write was gone")
	}
}

// Round 3: the same failed write keeps a deleted org unpurged until it is confirmed gone.
func TestHostedPurgeWaitsForAWriteThatFailedAtTheClient(t *testing.T) {
	t.Parallel()
	f := newHostedFixture(t)
	key, land := f.ambiguousUpload(t)
	f.deleteOrg(t, replicaOrgA)
	if f.purge(t, replicaOrgA) {
		t.Fatal("purged with a failed write's intent queued")
	}
	land()
	now := time.Now()
	if _, err := f.srv2.SweepOrphanAttachments(context.Background(), now.Add(time.Hour)); err != nil {
		t.Fatal(err)
	}
	if f.bucket.current(key) || f.purge(t, replicaOrgA) {
		t.Fatal("the late write stayed current, or the org was purged before the lifecycle")
	}
	f.bucket.lifecycle()
	if _, err := f.srv2.SweepOrphanAttachments(context.Background(), now.Add(8*time.Hour)); err != nil {
		t.Fatal(err)
	}
	if !f.purge(t, replicaOrgA) {
		t.Fatal("not purged once the late write was gone")
	}
}

// Round 3: each queued delete gets its own deadline, so one object that never answers costs one
// deadline of a sweep and the rest of the sample still finishes; the next sweep retries it.
func TestQueuedDeleteSweepRotatesPastASlowObject(t *testing.T) {
	t.Parallel()
	f := newHostedFixture(t)
	if f.bucket.real != nil {
		t.Skip("the slow object is modelled in memory")
	}
	var keys []string
	for range 3 {
		k := f.upload(t, f.tok, f.room)
		f.post(t, f.tok, f.room, k)
		keys = append(keys, k)
	}
	if rec := postErasedOnly(t, f.srv, f.alice.SSOSubject, replicaOrgA); rec.Code != http.StatusOK {
		t.Fatalf("erasure: %d %s", rec.Code, rec.Body.String())
	}
	f.bucket.mu.Lock()
	f.bucket.slowErase = 1
	f.bucket.mu.Unlock()
	api.SetBlobEraseLimitForTest(f.srv, 100*time.Millisecond)
	start := time.Now()
	sctx, cancel := context.WithTimeout(context.Background(), 3*time.Second) // a sweep's budget
	_, err := f.srv.SweepOrphanAttachments(sctx, time.Now())
	cancel()
	if err != nil {
		t.Fatal(err)
	}
	if took := time.Since(start); took > 2*time.Second {
		t.Fatalf("one slow object held the sweep for %s", took)
	}
	hidden := 0
	for _, k := range keys {
		if !f.bucket.current(k) {
			hidden++
		}
	}
	if hidden != 2 {
		t.Fatalf("%d of 3 objects hidden past one slow one, want 2", hidden)
	}
	f.sweep(t, time.Now())
	for _, k := range keys {
		if f.bucket.current(k) {
			t.Fatalf("%s still current after the next sweep", k)
		}
	}
}
