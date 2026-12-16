package api_test

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"sync"
	"testing"
	"time"

	"github.com/Busnes-app/ky_server_base/internal/api"
	"github.com/Busnes-app/ky_server_base/internal/blobs"
	"github.com/Busnes-app/ky_server_base/internal/config"
	"github.com/Busnes-app/ky_server_base/internal/store"
)

type fakeVersion struct {
	id     string
	marker bool
}

// hostedBucket models a hosted versioned bucket over the disk store: the app key may write
// objects and delete markers, but deleting a version is denied (HOSTED-BACKUPS.md section 2);
// only lifecycle() removes noncurrent versions.
type hostedBucket struct {
	blobs.Backend
	mu       sync.Mutex
	versions map[string][]fakeVersion // key -> history, last is current
	next     int
	failHide bool
	erases   int
	deletes  int
}

func (b *hostedBucket) addVersion(key string) string {
	b.next++
	id := fmt.Sprintf("v%d", b.next)
	b.versions[key] = append(b.versions[key], fakeVersion{id: id})
	return id
}

func (b *hostedBucket) Put(tenantID, key string, r io.Reader, maxBytes int64, opts blobs.PutOptions) (blobs.PutResult, error) {
	res, err := b.Backend.Put(tenantID, key, r, maxBytes, opts)
	if err != nil {
		return res, err
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	res.VersionID = b.addVersion(key)
	return res, nil
}

func (b *hostedBucket) Delete(_, key string) error {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.deletes++
	if b.failHide {
		return errors.New("hide failed")
	}
	b.next++
	b.versions[key] = append(b.versions[key], fakeVersion{id: fmt.Sprintf("m%d", b.next), marker: true})
	return nil
}

// Erase is a permanent version delete, which the hosted app key may not do.
func (b *hostedBucket) Erase(string, string) error {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.erases++
	return errors.New("s3: DELETE failed (HTTP 403)")
}

func (b *hostedBucket) VersionState(_ context.Context, _ string, key, versionID string) (blobs.VersionState, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	var st blobs.VersionState
	h := b.versions[key]
	for i, v := range h {
		if v.marker {
			continue
		}
		latest := i == len(h)-1
		if v.id == versionID {
			st.RecordedPresent, st.RecordedCurrent = true, latest
			continue
		}
		st.OtherVersions++
		st.OtherCurrent = st.OtherCurrent || latest
	}
	return st, nil
}

// lifecycle removes every noncurrent version, then a marker left alone (the bucket's rule).
func (b *hostedBucket) lifecycle() {
	b.mu.Lock()
	defer b.mu.Unlock()
	for key, h := range b.versions {
		if len(h) == 0 {
			continue
		}
		cur := h[len(h)-1]
		if cur.marker {
			delete(b.versions, key)
			continue
		}
		b.versions[key] = []fakeVersion{cur}
	}
}

// retainOneFile uploads, posts and deletes one file, leaving one retained version.
func retainOneFile(t *testing.T, srv *api.Server, tok string) store.Attachment {
	t.Helper()
	room := roomOf(t, doBearerJSON(t, srv, http.MethodPost, "/api/v1/rooms", tok, map[string]any{"kind": store.RoomKindChannel, "name": "rvx"}, nil))
	rec := doMultipartUpload(t, srv, "/api/v1/rooms/"+room+"/attachments", tok, "file", "a.txt", []byte("expire me"))
	var up struct {
		Attachment store.Attachment `json:"attachment"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &up); err != nil || rec.Code != http.StatusCreated {
		t.Fatalf("upload: %d %s", rec.Code, rec.Body.String())
	}
	var msg struct {
		Message store.Message `json:"message"`
	}
	sent := doBearerJSON(t, srv, http.MethodPost, "/api/v1/rooms/"+room+"/messages", tok, sealed("file", map[string]any{"attachment_ids": []string{up.Attachment.ID}}), nil)
	if err := json.Unmarshal(sent.Body.Bytes(), &msg); err != nil || sent.Code != http.StatusCreated {
		t.Fatalf("send: %d %s", sent.Code, sent.Body.String())
	}
	if rec := doBearerJSON(t, srv, http.MethodDelete, "/api/v1/rooms/"+room+"/messages/"+msg.Message.ID, tok, nil, nil); rec.Code/100 != 2 {
		t.Fatalf("delete: %d %s", rec.Code, rec.Body.String())
	}
	return up.Attachment
}

type expiryFixture struct {
	srv    *api.Server
	st     store.Store
	bucket *hostedBucket
	alice  *store.User
	file   store.Attachment
	at     time.Time // the next sweep's clock
}

func newExpiryFixture(t *testing.T, ttl time.Duration, failHide bool) *expiryFixture {
	t.Helper()
	srv, _, st, _ := newReplicas(t, withPool(t, &fakePool{headroom: 1 << 20}), func(cfg *config.Config) {
		cfg.Attachments.RetainedVersionTTL = ttl
	})
	alice, tok := createOrgUser(t, st, "usr_rvx_alice", "rvxalice", "user", replicaOrgA)
	b := &hostedBucket{Backend: api.BlobsForTest(srv), versions: map[string][]fakeVersion{}, failHide: failHide}
	api.SetBlobsForTest(srv, b)
	f := &expiryFixture{srv: srv, st: st, bucket: b, alice: alice}
	f.file = retainOneFile(t, srv, tok)
	// The API never returns the blob key or version; take them from the retained row.
	v, err := st.Chat().RetainedAttachmentVersions(context.Background(), replicaOrgA, alice.ID)
	if err != nil || len(v) != 1 {
		t.Fatalf("fixture: %+v %v", v, err)
	}
	f.file.BlobKey, f.file.VersionID = v[0].BlobKey, v[0].VersionID
	b.mu.Lock()
	b.failHide = false
	b.mu.Unlock()
	f.at = time.Now().Add(config.HostedRetainedVersionTTL + time.Hour)
	return f
}

// sweep runs one attachment sweep, then moves the clock past the recheck interval.
func (f *expiryFixture) sweep(t *testing.T) {
	t.Helper()
	if _, err := f.srv.SweepOrphanAttachments(context.Background(), f.at); err != nil {
		t.Fatal(err)
	}
	f.at = f.at.Add(7 * time.Hour)
}

func (f *expiryFixture) charged(t *testing.T) (int, int64) {
	t.Helper()
	ctx := context.Background()
	v, err := f.st.Chat().RetainedAttachmentVersions(ctx, replicaOrgA, f.alice.ID)
	if err != nil {
		t.Fatal(err)
	}
	_, used, err := f.st.Chat().NextPoolReport(ctx, replicaOrgA)
	if err != nil {
		t.Fatal(err)
	}
	return len(v), used
}

func (f *expiryFixture) counts() (deletes, erases int) {
	f.bucket.mu.Lock()
	defer f.bucket.mu.Unlock()
	return f.bucket.deletes, f.bucket.erases
}

// The charge ends only once the bucket's lifecycle has removed the version, however late, and
// expiry never asks the hosted bucket for a (denied) version delete or queues erasure work.
func TestRetainedExpiryWaitsForTheLifecycle(t *testing.T) {
	t.Parallel()
	f := newExpiryFixture(t, config.HostedRetainedVersionTTL, false)
	for range 3 { // the lifecycle is late: nothing is released meanwhile
		f.sweep(t)
		if n, used := f.charged(t); n != 1 || used != int64(len("expire me")) {
			t.Fatalf("released before the lifecycle: %d rows, %d bytes", n, used)
		}
	}
	f.bucket.lifecycle()
	f.sweep(t)
	if n, used := f.charged(t); n != 0 || used != 0 {
		t.Fatalf("not released after the lifecycle: %d rows, %d bytes", n, used)
	}
	if _, erases := f.counts(); erases != 0 {
		t.Fatalf("expiry asked the hosted bucket to delete a version %d time(s)", erases)
	}
	if pending, err := f.st.Chat().PendingBlobDeletes(context.Background(), 10); err != nil || len(pending) != 0 {
		t.Fatalf("expiry queued erasure work: %+v %v", pending, err)
	}
}

// A member's delete whose hide failed leaves the object current, so the lifecycle clock never
// starts: expiry hides it again, keeps charging, and releases only after the lifecycle.
func TestRetainedExpiryRetriesAFailedHide(t *testing.T) {
	t.Parallel()
	f := newExpiryFixture(t, config.HostedRetainedVersionTTL, true)
	if st, _ := f.bucket.VersionState(context.Background(), "", f.file.BlobKey, f.file.VersionID); !st.RecordedCurrent {
		t.Fatalf("fixture: hide did not fail: %+v", st)
	}
	f.bucket.lifecycle() // a current object survives the lifecycle
	hides, _ := f.counts()
	f.sweep(t)
	if d, _ := f.counts(); d != hides+1 {
		t.Fatal("the failed hide was not retried")
	}
	if n, _ := f.charged(t); n != 1 {
		t.Fatal("a re-hidden version was released before the lifecycle removed it")
	}
	f.sweep(t) // now noncurrent: waiting, not hidden again
	if d, _ := f.counts(); d != hides+1 {
		t.Fatal("a hidden version was hidden again")
	}
	f.bucket.lifecycle()
	f.sweep(t)
	if n, used := f.charged(t); n != 0 || used != 0 {
		t.Fatalf("after the lifecycle: %d rows, %d bytes", n, used)
	}
	if _, erases := f.counts(); erases != 0 {
		t.Fatalf("%d version delete(s) attempted", erases)
	}
}

// A restore that made a different version current is not expiry's to resolve: the retained
// version stays charged and findable by erasure, and nothing is hidden or deleted.
func TestRetainedExpiryLeavesARestoredReplacement(t *testing.T) {
	t.Parallel()
	f := newExpiryFixture(t, config.HostedRetainedVersionTTL, false)
	f.bucket.mu.Lock()
	f.bucket.addVersion(f.file.BlobKey) // restored over the delete marker
	f.bucket.mu.Unlock()
	f.bucket.lifecycle() // removes the recorded, now noncurrent, version
	hides, _ := f.counts()
	f.sweep(t)
	if n, _ := f.charged(t); n != 1 {
		t.Fatal("a key with a restored current version was released")
	}
	if d, erases := f.counts(); d != hides || erases != 0 {
		t.Fatalf("expiry touched a restored object: %d hides, %d erases", d-hides, erases)
	}
	if refs, err := f.st.Chat().ErasureBlobs(context.Background(), replicaOrgA, f.alice.ID); err != nil || len(refs) != 1 || refs[0].Key != f.file.BlobKey {
		t.Fatalf("restored key lost erasure discovery: %+v %v", refs, err)
	}
}

// With no TTL (the self-hosted default) nothing is read, hidden or released, however old.
func TestRetainedExpiryOffByDefault(t *testing.T) {
	t.Parallel()
	f := newExpiryFixture(t, 0, false)
	f.bucket.lifecycle()
	hides, _ := f.counts()
	f.sweep(t)
	if n, used := f.charged(t); n != 1 || used != int64(len("expire me")) {
		t.Fatalf("no TTL changed retention: %d rows, %d bytes", n, used)
	}
	if d, _ := f.counts(); d != hides {
		t.Fatal("no TTL still hid an object")
	}
}

// slowAfter erases n refs, then the next one outlasts the run (its context is cancelled); one
// key has an invalid address.
type slowAfter struct {
	blobs.Backend
	mu      sync.Mutex
	n       int
	cancel  context.CancelFunc
	invalid string
	erased  []string
}

func (b *slowAfter) Erase(_, key string) error {
	b.mu.Lock()
	defer b.mu.Unlock()
	if key == b.invalid {
		return blobs.ErrInvalidKey
	}
	if len(b.erased) == b.n {
		b.cancel()
		return context.DeadlineExceeded
	}
	b.erased = append(b.erased, key)
	return nil
}

// A slow erase after successful ones neither discards the successes nor lets later erases start,
// and an invalid address stays queued instead of counting as erased.
func TestDrainCheckpointsBeforeASlowErase(t *testing.T) {
	t.Parallel()
	srv, _, st, _ := newReplicas(t)
	ctx := context.Background()
	const total = 40
	for i := range total {
		if err := st.Chat().QueueUploadIntent(ctx, replicaOrgA, fmt.Sprintf("att_drain_%02d", i), 0); err != nil {
			t.Fatal(err)
		}
	}
	run, cancel := context.WithCancel(ctx)
	defer cancel()
	b := &slowAfter{Backend: api.BlobsForTest(srv), n: 25, cancel: cancel, invalid: "att_drain_00"}
	api.SetBlobsForTest(srv, b)
	drained, err := api.DrainPendingBlobDeletesForTest(srv, run, time.Now())
	if err == nil {
		t.Fatal("an interrupted drain reported success")
	}
	invalid := 0
	if drained.Invalid > 0 {
		invalid = 1
	}
	if drained.Erased != 25 || drained.Failed != 1 || drained.Unstarted != total-25-1-invalid {
		t.Fatalf("drain counts: %+v", drained)
	}
	pending, err := st.Chat().PendingBlobDeletes(ctx, 100)
	if err != nil {
		t.Fatal(err)
	}
	if len(pending) != total-25 {
		t.Fatalf("finished erases not recorded: %d pending of %d", len(pending), total)
	}
	for _, p := range pending {
		for _, k := range b.erased {
			if p.Key == k {
				t.Fatalf("erased %s still queued", k)
			}
		}
	}
	// Run again without the interruption: everything goes but the invalid address.
	b.mu.Lock()
	b.n, b.cancel = total, func() {}
	b.mu.Unlock()
	if _, err := api.DrainPendingBlobDeletesForTest(srv, ctx, time.Now().Add(time.Hour)); err != nil {
		t.Fatal(err)
	}
	pending, err = st.Chat().PendingBlobDeletes(ctx, 100)
	if err != nil || len(pending) != 1 || pending[0].Key != b.invalid {
		t.Fatalf("invalid address not kept queued alone: %+v %v", pending, err)
	}
}
