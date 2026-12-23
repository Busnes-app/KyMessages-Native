package api_test

import (
	"context"
	"encoding/json"
	"net/http"
	"testing"
	"time"

	"github.com/Busnes-app/ky_server_base/internal/api"
	"github.com/Busnes-app/ky_server_base/internal/store"
)

// postOneFile uploads and posts a file, leaving it live.
func postOneFile(t *testing.T, f *expiryFixture) string {
	t.Helper()
	room := roomOf(t, doBearerJSON(t, f.srv, http.MethodPost, "/api/v1/rooms", f.tok, map[string]any{"kind": store.RoomKindChannel, "name": "live"}, nil))
	rec := doMultipartUpload(t, f.srv, "/api/v1/rooms/"+room+"/attachments", f.tok, "file", "b.txt", []byte("still posted"))
	var up struct {
		Attachment store.Attachment `json:"attachment"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &up); err != nil || rec.Code != http.StatusCreated {
		t.Fatalf("upload: %d %s", rec.Code, rec.Body.String())
	}
	if r := doBearerJSON(t, f.srv, http.MethodPost, "/api/v1/rooms/"+room+"/messages", f.tok, sealed("file", map[string]any{"attachment_ids": []string{up.Attachment.ID}}), nil); r.Code != http.StatusCreated {
		t.Fatalf("send: %d %s", r.Code, r.Body.String())
	}
	a, err := f.st.Chat().GetAttachment(context.Background(), replicaOrgA, up.Attachment.ID)
	if err != nil {
		t.Fatal(err)
	}
	return a.BlobKey
}

func lifecycleFixture(t *testing.T) *expiryFixture {
	t.Helper()
	f := newExpiryFixture(t, 0, false) // one retained (deleted) file
	f.bucket.mu.Lock()
	f.bucket.lifecycleMode = true
	f.bucket.mu.Unlock()
	return f
}

func erasureAudits(t *testing.T, st store.Store) int {
	t.Helper()
	_, n, err := st.Audit().ListAuditRecords(context.Background(), 0, 10, "sso.user_erased")
	if err != nil {
		t.Fatal(err)
	}
	return n
}

func pendingDeletes(t *testing.T, st store.Store) int {
	t.Helper()
	p, err := st.Chat().PendingBlobDeletes(context.Background(), 100)
	if err != nil {
		t.Fatal(err)
	}
	return len(p)
}

// Under lifecycle erasure a person's erasure is accepted at once and hides every object, but it
// is recorded complete only after the bucket's lifecycle has removed them, and until then the
// retained charge and the queued work stay. No version delete is attempted.
func TestLifecycleUserErasurePendingUntilTheBucketRemovesIt(t *testing.T) {
	t.Parallel()
	f := lifecycleFixture(t)
	live := postOneFile(t, f)
	if rec := postErased(t, f.srv, f.alice.SSOSubject, replicaOrgA); rec.Code != http.StatusOK {
		t.Fatalf("user.erased = %d: %s", rec.Code, rec.Body.String())
	}
	for _, key := range []string{live, f.file.BlobKey} {
		if f.bucket.current(key) {
			t.Fatalf("erasure left %s current", key)
		}
	}
	if erasureAudits(t, f.st) != 0 || pendingDeletes(t, f.st) != 2 {
		t.Fatalf("erasure reported complete before the lifecycle: %d audits, %d pending", erasureAudits(t, f.st), pendingDeletes(t, f.st))
	}
	f.sweep(t) // the lifecycle has not run: still pending, rechecked later
	if erasureAudits(t, f.st) != 0 || pendingDeletes(t, f.st) != 2 {
		t.Fatal("erasure completed while data versions remained")
	}
	if n, _ := f.charged(t); n != 1 {
		t.Fatal("the retained charge went before its object")
	}
	f.bucket.lifecycle()
	f.sweep(t)
	if erasureAudits(t, f.st) != 1 || pendingDeletes(t, f.st) != 0 {
		t.Fatalf("after the lifecycle: %d audits, %d pending", erasureAudits(t, f.st), pendingDeletes(t, f.st))
	}
	if n, used := f.charged(t); n != 0 || used != 0 {
		t.Fatalf("after the lifecycle: %d rows, %d bytes", n, used)
	}
}

// An org purge keeps the org unpurged, with its retained charges, until the whole prefix is
// confirmed empty: an invalid address and data awaiting the lifecycle both defer it.
func TestLifecycleOrgPurgeWaitsForTheBucket(t *testing.T) {
	t.Parallel()
	f := lifecycleFixture(t)
	postOneFile(t, f)
	ctx := context.Background()
	if _, err := f.st.Chat().ApplyTenantLifecycle(ctx, replicaOrgA, store.TenantStatusDeleted, 99); err != nil {
		t.Fatal(err)
	}
	if _, _, err := f.st.Chat().StartTenantPurge(ctx, replicaOrgA, time.Now()); err != nil { // its first purge run
		t.Fatal(err)
	}
	if err := f.st.Chat().CompleteTenantRevocation(ctx, replicaOrgA, true); err != nil { // its sessions have ended
		t.Fatal(err)
	}
	api.SetPurgeSettleForTest(f.srv, time.Nanosecond)
	purge := func() {
		t.Helper()
		if err := f.srv.PurgeDeletedOrgs(ctx, func() bool { return true }); err != nil {
			t.Fatal(err)
		}
	}
	unpurged := func() bool {
		t.Helper()
		ids, err := f.st.Chat().DeletedUnpurgedTenants(ctx)
		if err != nil {
			t.Fatal(err)
		}
		for _, id := range ids {
			if id == replicaOrgA {
				return true
			}
		}
		return false
	}
	makeDue := func() {
		t.Helper()
		if err := f.st.Chat().DeferTenantPurge(ctx, replicaOrgA, time.UnixMilli(0)); err != nil {
			t.Fatal(err)
		}
	}
	f.bucket.mu.Lock()
	f.bucket.badPrefix = true
	f.bucket.mu.Unlock()
	purge()
	if !unpurged() {
		t.Fatal("purged an org whose object address is invalid")
	}
	if due, err := f.st.Chat().DuePurgeTenants(ctx, time.Now()); err != nil || len(due) != 0 {
		t.Fatalf("a deferred purge is due at once: %v %v", due, err)
	}
	f.bucket.mu.Lock()
	f.bucket.badPrefix = false
	f.bucket.mu.Unlock()
	makeDue()
	purge()
	if !unpurged() {
		t.Fatal("purged before the lifecycle removed the objects")
	}
	if n, _ := f.charged(t); n != 1 {
		t.Fatal("the retained charge went before the prefix was confirmed empty")
	}
	f.bucket.lifecycle()
	makeDue()
	purge()
	if unpurged() {
		t.Fatal("not purged after the lifecycle")
	}
	if n, used := f.charged(t); n != 0 || used != 0 {
		t.Fatalf("after the purge: %d rows, %d bytes", n, used)
	}
	if pendingDeletes(t, f.st) != 0 {
		t.Fatal("queued deletes outlived the purge")
	}
}

// Staged-upload cleanup hides the blob (a delete marker, no version delete), keeps its queued
// delete without re-reading it before the recheck interval, and finishes after the lifecycle.
func TestLifecycleStagedCleanupWaitsForTheBucket(t *testing.T) {
	t.Parallel()
	f := lifecycleFixture(t)
	room := roomOf(t, doBearerJSON(t, f.srv, http.MethodPost, "/api/v1/rooms", f.tok, map[string]any{"kind": store.RoomKindChannel, "name": "staged"}, nil))
	rec := doMultipartUpload(t, f.srv, "/api/v1/rooms/"+room+"/attachments", f.tok, "file", "s.txt", []byte("never sent"))
	var up struct {
		Attachment store.Attachment `json:"attachment"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &up); err != nil || rec.Code != http.StatusCreated {
		t.Fatalf("upload: %d %s", rec.Code, rec.Body.String())
	}
	key := up.Attachment.ID
	at := time.Now().Add(48 * time.Hour)
	if _, err := f.srv.SweepOrphanAttachments(context.Background(), at); err != nil {
		t.Fatal(err)
	}
	if f.bucket.current(key) || pendingDeletes(t, f.st) != 1 {
		t.Fatal("staged cleanup did not hide the blob and keep its delete queued")
	}
	hides, erases := f.counts()
	// Before the recheck interval: the queued delete is not even read again.
	if _, err := f.srv.SweepOrphanAttachments(context.Background(), at.Add(time.Hour)); err != nil {
		t.Fatal(err)
	}
	if d, e := f.counts(); d != hides || e != erases || pendingDeletes(t, f.st) != 1 {
		t.Fatalf("rechecked early: %d hides, %d erases", d-hides, e-erases)
	}
	f.bucket.lifecycle()
	if _, err := f.srv.SweepOrphanAttachments(context.Background(), at.Add(7*time.Hour)); err != nil {
		t.Fatal(err)
	}
	if pendingDeletes(t, f.st) != 0 {
		t.Fatal("staged cleanup not finished after the lifecycle")
	}
	if d, _ := f.counts(); d != hides {
		t.Fatal("a removed object was hidden again")
	}
}
