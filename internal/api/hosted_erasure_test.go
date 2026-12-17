package api_test

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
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
	st     store.Store
	bucket *hostedBucket
	alice  *store.User
	tok    string
	room   string
}

func newHostedFixture(t *testing.T) *hostedFixture {
	t.Helper()
	srv, _, st, _ := newReplicas(t, withPool(t, &fakePool{headroom: 1 << 20}))
	alice, tok := createOrgUser(t, st, "usr_he_alice", "healice", "user", replicaOrgA)
	b := &hostedBucket{Backend: api.BlobsForTest(srv), versions: map[string][]fakeVersion{}, lifecycleMode: true}
	api.SetBlobsForTest(srv, b)
	api.SetPurgeSettleForTest(srv, time.Nanosecond)
	room := roomOf(t, doBearerJSON(t, srv, http.MethodPost, "/api/v1/rooms", tok, map[string]any{"kind": store.RoomKindChannel, "name": "he"}, nil))
	return &hostedFixture{srv: srv, st: st, bucket: b, alice: alice, tok: tok, room: room}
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
	_ = f.srv.PurgeDeletedOrgs(ctx, func() bool { return true })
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

// Finding 6: the erasure is accepted with its work durably queued even when the caller gives up
// during the first storage request; the sweep then finishes what the request could not.
func TestHostedErasureSurvivesTheCallersDeadline(t *testing.T) {
	t.Parallel()
	f := newHostedFixture(t)
	first, second := f.upload(t, f.tok, f.room), f.upload(t, f.tok, f.room)
	f.post(t, f.tok, f.room, first)
	f.post(t, f.tok, f.room, second)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	f.bucket.mu.Lock()
	f.bucket.slowErase, f.bucket.onSlow = 1, cancel // the caller gives up during the first erase
	f.bucket.mu.Unlock()
	if rec := postErasedCtx(t, ctx, f.srv, f.alice.SSOSubject, replicaOrgA); rec.Code != http.StatusOK {
		t.Fatalf("erasure not accepted when its caller gave up: %d %s", rec.Code, rec.Body.String())
	}
	if pending := pendingDeletes(t, f.st); pending != 2 || f.audits(t, "sso.user_erased") != 0 {
		t.Fatalf("%d queued, %d audits; want both files queued and no completion", pending, f.audits(t, "sso.user_erased"))
	}
	now := time.Now()
	f.sweep(t, now.Add(time.Hour))
	if f.bucket.current(first) || f.bucket.current(second) {
		t.Fatal("the sweep did not finish hiding the files")
	}
	f.bucket.lifecycle()
	f.sweep(t, now.Add(8*time.Hour))
	if f.audits(t, "sso.user_erased") != 1 || pendingDeletes(t, f.st) != 0 {
		t.Fatal("erasure not completed after the lifecycle")
	}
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
