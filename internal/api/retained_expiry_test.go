package api_test

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"sync"
	"testing"
	"time"

	"github.com/Busnes-app/ky-primitives/s3"
	"github.com/Busnes-app/ky_server_base/internal/api"
	"github.com/Busnes-app/ky_server_base/internal/blobs"
	"github.com/Busnes-app/ky_server_base/internal/config"
	"github.com/Busnes-app/ky_server_base/internal/store"
	"github.com/google/uuid"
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
	// slow names a key whose read waits for its deadline; afterRead runs after a read returns.
	slow      string
	afterRead func(key string, st blobs.VersionState)
	reads     map[string]int
	// lifecycleMode makes Erase and DeletePrefix follow the hosted erasure contract (hide, then
	// pending until lifecycle() removed the data); badPrefix makes DeletePrefix see no address.
	lifecycleMode bool
	badPrefix     bool
	// putHold, when set, makes Put announce itself on putStarted and wait before publishing;
	// lastPut is the key it wrote. cells, when set, resolves the org's address first (the real
	// resolver in the address tests). slowErase makes a bounded erase wait for its deadline.
	putHold    chan struct{}
	putStarted chan string
	lastPut    string
	cells      blobs.CellFunc
	slowErase  int
	onSlow     func() // runs when a slow erase starts (the caller gives up then)
	// real, when set (attachRealHostedStore), is a lifecycle-erasure S3Store on a store with the
	// hosted app policy; the bucket then delegates storage to it and admin stands in for the
	// lifecycle rule.
	real  *blobs.S3Store
	admin *s3.Client
	cell  string
	// ambiguousPut makes the next Put fail at the client while its write is still in flight;
	// landLate then commits that write, as a store may after the client gave up.
	ambiguousPut bool
	landLate     func()
}

func (b *hostedBucket) addVersion(key string) string {
	b.next++
	id := fmt.Sprintf("v%d", b.next)
	b.versions[key] = append(b.versions[key], fakeVersion{id: id})
	return id
}

func (b *hostedBucket) Put(ctx context.Context, tenantID, key string, r io.Reader, maxBytes int64, opts blobs.PutOptions) (blobs.PutResult, error) {
	b.mu.Lock()
	hold, started := b.putHold, b.putStarted
	b.mu.Unlock()
	if hold != nil {
		started <- key
		<-hold
	}
	b.mu.Lock()
	ambiguous := b.ambiguousPut
	b.ambiguousPut = false
	b.mu.Unlock()
	if ambiguous {
		body, err := io.ReadAll(r)
		if err != nil {
			return blobs.PutResult{}, err
		}
		b.mu.Lock()
		b.landLate = func() {
			if b.real != nil {
				if _, err := b.realPut(ctx, tenantID, key, bytes.NewReader(body), maxBytes, opts); err != nil {
					panic(err)
				}
				return
			}
			b.mu.Lock()
			defer b.mu.Unlock()
			b.addVersion(key)
		}
		b.lastPut = key
		b.mu.Unlock()
		return blobs.PutResult{}, errors.New("s3: PUT failed (timeout)")
	}
	if b.real != nil {
		res, err := b.realPut(ctx, tenantID, key, r, maxBytes, opts)
		b.mu.Lock()
		b.lastPut = key
		b.mu.Unlock()
		return res, err
	}
	res, err := b.Backend.Put(ctx, tenantID, key, r, maxBytes, opts)
	if err != nil {
		return res, err
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	res.VersionID = b.addVersion(key)
	b.lastPut = key
	return res, nil
}

func (b *hostedBucket) Open(ctx context.Context, tenantID, key string, sizeBytes int64, person string) (io.ReadSeekCloser, int64, error) {
	if b.real != nil {
		return b.real.Open(ctx, tenantID, key, sizeBytes, person)
	}
	return b.Backend.Open(ctx, tenantID, key, sizeBytes, person)
}

func (b *hostedBucket) resolve(ctx context.Context, tenantID string) error {
	b.mu.Lock()
	cells := b.cells
	b.mu.Unlock()
	if cells == nil {
		return nil
	}
	_, err := cells(ctx, tenantID)
	return err
}

// EraseContext is Erase bounded by ctx; with slowErase set, that many calls wait for ctx to end.
func (b *hostedBucket) EraseContext(ctx context.Context, tenantID, key string) error {
	b.mu.Lock()
	slow, onSlow := b.slowErase > 0, b.onSlow
	if slow {
		b.slowErase--
		b.erases++
	}
	b.mu.Unlock()
	if slow {
		if onSlow != nil {
			onSlow()
		}
		if ctx.Done() == nil {
			return errors.New("fixture: a slow erase without a deadline would never end")
		}
		<-ctx.Done()
		return ctx.Err()
	}
	if b.real != nil {
		b.mu.Lock()
		b.erases++
		b.mu.Unlock()
		return b.real.EraseContext(ctx, tenantID, key)
	}
	if err := b.resolve(ctx, tenantID); err != nil {
		return err
	}
	return b.Erase(tenantID, key)
}

// DeletePrefixContext is DeletePrefix after the org's address resolves.
func (b *hostedBucket) DeletePrefixContext(ctx context.Context, tenantID string) error {
	if b.real != nil {
		return b.real.DeletePrefixContext(ctx, tenantID)
	}
	if err := b.resolve(ctx, tenantID); err != nil {
		return err
	}
	return b.DeletePrefix(tenantID)
}

func (b *hostedBucket) Delete(tenantID, key string) error {
	return b.Hide(context.Background(), tenantID, key)
}

// Hide writes a delete marker, like S3Store, and never starts after ctx has ended.
func (b *hostedBucket) Hide(ctx context.Context, tenantID, key string) error {
	b.mu.Lock()
	b.deletes++ // counts attempts, so a test sees a hide started after cancellation
	real := b.real
	b.mu.Unlock()
	if real != nil { // unlocked: the real store's cell lookup reads b.cells
		return real.Hide(ctx, tenantID, key)
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	if err := ctx.Err(); err != nil {
		return err
	}
	if b.failHide {
		return errors.New("hide failed")
	}
	b.next++
	b.versions[key] = append(b.versions[key], fakeVersion{id: fmt.Sprintf("m%d", b.next), marker: true})
	return nil
}

// Erase is a permanent version delete, which the hosted app key may not do. In lifecycleMode it
// is S3Store's hosted contract instead: hide what is current, pending while data is left.
func (b *hostedBucket) Erase(tenantID, key string) error {
	b.mu.Lock()
	b.erases++
	real := b.real
	b.mu.Unlock()
	if real != nil {
		return real.Erase(tenantID, key)
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	if !b.lifecycleMode {
		return errors.New("s3: DELETE failed (HTTP 403)")
	}
	return b.hideLocked(key)
}

func (b *hostedBucket) hideLocked(key string) error {
	h := b.versions[key]
	data := 0
	for _, v := range h {
		if !v.marker {
			data++
		}
	}
	if data == 0 {
		return nil
	}
	if !h[len(h)-1].marker {
		b.deletes++
		b.next++
		b.versions[key] = append(h, fakeVersion{id: fmt.Sprintf("m%d", b.next), marker: true})
	}
	return blobs.ErrErasurePending
}

// DeletePrefix is the org purge's prefix delete (one org per fixture).
func (b *hostedBucket) DeletePrefix(tenantID string) error {
	if b.real != nil {
		return b.real.DeletePrefix(tenantID)
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.badPrefix {
		return blobs.ErrInvalidKey
	}
	if !b.lifecycleMode {
		return errors.New("s3: DELETE failed (HTTP 403)")
	}
	var pending error
	for key := range b.versions {
		if err := b.hideLocked(key); err != nil {
			pending = err
		}
	}
	return pending
}

// current reports whether key has a data version that is current.
func (b *hostedBucket) current(key string) bool {
	if b.real != nil {
		return b.realCurrent(key)
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	h := b.versions[key]
	return len(h) > 0 && !h[len(h)-1].marker
}

func (b *hostedBucket) VersionState(ctx context.Context, tenantID string, key, versionID string) (blobs.VersionState, error) {
	if b.real != nil {
		return b.real.VersionState(ctx, tenantID, key, versionID)
	}
	b.mu.Lock()
	if b.reads == nil {
		b.reads = map[string]int{}
	}
	b.reads[key]++
	slow, after := b.slow == key, b.afterRead
	b.mu.Unlock()
	if slow {
		<-ctx.Done()
		return blobs.VersionState{}, ctx.Err()
	}
	st := b.state(key, versionID)
	if after != nil {
		after(key, st)
	}
	return st, nil
}

func (b *hostedBucket) state(key, versionID string) blobs.VersionState {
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
	return st
}

// lifecycle removes every noncurrent version, then a marker left alone (the bucket's rule).
func (b *hostedBucket) lifecycle() {
	if b.real != nil {
		b.realLifecycle()
		return
	}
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
	room := roomOf(t, doBearerJSON(t, srv, http.MethodPost, "/api/v1/rooms", tok, map[string]any{"kind": store.RoomKindChannel, "name": "rvx-" + uuid.NewString()[:8]}, nil))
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
	tok    string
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
	f := &expiryFixture{srv: srv, st: st, bucket: b, alice: alice, tok: tok}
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
		if err := st.Chat().QueueUploadIntent(ctx, replicaOrgA, fmt.Sprintf("att_drain_%02d", i), "", 0); err != nil {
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

// Cancelling the sweep just as the listing shows the recorded version still current starts no
// delete marker: the run ends there and the version stays charged.
func TestRetainedExpiryStopsAtTheListToHideBoundary(t *testing.T) {
	t.Parallel()
	f := newExpiryFixture(t, config.HostedRetainedVersionTTL, true) // hide failed: still current
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	f.bucket.mu.Lock()
	f.bucket.afterRead = func(_ string, st blobs.VersionState) {
		if st.RecordedCurrent {
			cancel()
		}
	}
	f.bucket.mu.Unlock()
	hides, _ := f.counts()
	if _, err := f.srv.SweepOrphanAttachments(ctx, f.at); err != nil {
		t.Fatal(err)
	}
	if d, _ := f.counts(); d != hides {
		t.Fatalf("a delete marker was written after cancellation (%d)", d-hides)
	}
	if n, _ := f.charged(t); n != 1 {
		t.Fatal("an unhidden version was released")
	}
}

// A slow first key whose read uses up the run is recorded as attempted, so later runs move past
// it: a healthy key behind it is released on the next run while the slow one stays charged.
func TestRetainedExpiryRotatesPastASlowKey(t *testing.T) {
	t.Parallel()
	f := newExpiryFixture(t, config.HostedRetainedVersionTTL, false)
	second := retainOneFile(t, f.srv, f.tok)
	f.bucket.lifecycle() // both versions are gone from the bucket
	ctx := context.Background()
	due, err := f.st.Chat().DueRetainedVersions(ctx, f.at.Add(-config.HostedRetainedVersionTTL), f.at, 10)
	if err != nil || len(due) != 2 {
		t.Fatalf("due: %+v %v", due, err)
	}
	slow, healthy := due[0].BlobKey, due[1].BlobKey
	f.bucket.mu.Lock()
	f.bucket.slow = slow
	f.bucket.mu.Unlock()
	// One read may use the whole run: the slow key is attempted, the healthy one never starts.
	api.SetRetainedExpiryLimitsForTest(f.srv, 100*time.Millisecond, 100*time.Millisecond)
	run := func(at time.Time) {
		t.Helper()
		if _, err := f.srv.SweepOrphanAttachments(ctx, at); err != nil {
			t.Fatal(err)
		}
	}
	run(f.at)
	if n, _ := f.charged(t); n != 1+1 {
		t.Fatalf("first run changed charges: %d rows", n)
	}
	run(f.at.Add(15 * time.Minute)) // the next sweep moves past the slow key
	remaining, err := f.st.Chat().RetainedAttachmentVersions(ctx, replicaOrgA, f.alice.ID)
	if err != nil || len(remaining) != 1 || remaining[0].BlobKey != slow {
		t.Fatalf("healthy key not released behind a slow one: %+v %v (healthy %s, second %s)", remaining, err, healthy, second.ID)
	}
	run(f.at.Add(7 * time.Hour)) // the slow key is retried after the recheck interval, still charged
	f.bucket.mu.Lock()
	reads := f.bucket.reads[slow]
	f.bucket.mu.Unlock()
	if n, used := f.charged(t); n != 1 || used != int64(len("expire me")) || reads != 2 {
		t.Fatalf("slow key: %d rows, %d bytes, %d reads", n, used, reads)
	}
}

// cancelOnErase ends the sweep's context during its first erase, which still succeeds.
type cancelOnErase struct {
	blobs.Backend
	mu     sync.Mutex
	cancel context.CancelFunc
	calls  int
}

func (b *cancelOnErase) Erase(tenantID, key string) error {
	b.mu.Lock()
	b.calls++
	b.mu.Unlock()
	b.cancel()
	return b.Backend.Erase(tenantID, key)
}

// Cancelling the sweep during its first staged-file erase starts no further erase, records the
// finished one, and leaves the rest queued for the next sweep.
func TestStagedCleanupStopsAfterCancellation(t *testing.T) {
	t.Parallel()
	srv, _, st, _ := newReplicas(t, withPool(t, &fakePool{headroom: 1 << 20}))
	_, tok := createOrgUser(t, st, "usr_stg_alice", "stgalice", "user", replicaOrgA)
	room := roomOf(t, doBearerJSON(t, srv, http.MethodPost, "/api/v1/rooms", tok, map[string]any{"kind": store.RoomKindChannel, "name": "stg"}, nil))
	for i := range 3 {
		if rec := doMultipartUpload(t, srv, "/api/v1/rooms/"+room+"/attachments", tok, "file", fmt.Sprintf("s%d.txt", i), []byte("staged")); rec.Code != http.StatusCreated {
			t.Fatalf("upload: %d %s", rec.Code, rec.Body.String())
		}
	}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	b := &cancelOnErase{Backend: api.BlobsForTest(srv), cancel: cancel}
	api.SetBlobsForTest(srv, b)
	if _, err := srv.SweepOrphanAttachments(ctx, time.Now().Add(48*time.Hour)); err != nil {
		t.Fatal(err)
	}
	b.mu.Lock()
	calls := b.calls
	b.mu.Unlock()
	pending, err := st.Chat().PendingBlobDeletes(context.Background(), 10)
	if err != nil || calls != 1 || len(pending) != 2 {
		t.Fatalf("after cancellation: %d erase(s), %d pending (%v)", calls, len(pending), err)
	}
	// The next sweep finishes the rest.
	b.cancel = func() {}
	if _, err := srv.SweepOrphanAttachments(context.Background(), time.Now().Add(49*time.Hour)); err != nil {
		t.Fatal(err)
	}
	if pending, err := st.Chat().PendingBlobDeletes(context.Background(), 10); err != nil || len(pending) != 0 {
		t.Fatalf("next sweep left %d pending (%v)", len(pending), err)
	}
}
