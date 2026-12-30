package api_test

import (
	"context"
	"io"
	"net/http"
	"testing"
	"time"

	"github.com/Busnes-app/ky_server_base/internal/api"
	"github.com/Busnes-app/ky_server_base/internal/blobs"
)

// stoppedAfterPut stores the file and then never returns: for everybody else, its server has
// stopped between storing the file and writing the attachment's row.
type stoppedAfterPut struct {
	blobs.Backend
	stored chan string
	end    chan struct{}
}

func (b stoppedAfterPut) Put(ctx context.Context, tenantID, key string, r io.Reader, maxBytes int64, opts blobs.PutOptions) (blobs.PutResult, error) {
	res, err := b.Backend.Put(ctx, tenantID, key, r, maxBytes, opts)
	b.stored <- key
	<-b.end
	return res, err
}

// A server that stops between storing a file and writing its row leaves nothing for good: another
// replica hides the file once the upload's time is over, not before, and the deletion of the
// person who sent it is complete only when the bucket has removed it.
func TestHostedErasureOfAStoppedServersFile(t *testing.T) {
	t.Parallel()
	f := newHostedFixture(t)
	ctx := context.Background()
	stop := stoppedAfterPut{Backend: f.bucket, stored: make(chan string, 1), end: make(chan struct{})}
	api.SetBlobsForTest(f.srv, stop)
	answered := make(chan int, 1)
	go func() {
		answered <- doMultipartUpload(t, f.srv, "/api/v1/rooms/"+f.room+"/attachments", f.tok, "file", "f", []byte("ciphertext")).Code
	}()
	t.Cleanup(func() { // before the database closes
		close(stop.end)
		if code := <-answered; code == http.StatusCreated {
			t.Error("the upload got its row after its file was erased")
		}
	})
	key := <-stop.stored
	began := time.Now()

	if _, err := f.st.Chat().GetAttachment(ctx, replicaOrgA, key); err == nil {
		t.Fatal("fixture: the attachment has a row")
	}
	sweep := func(at time.Time) {
		t.Helper()
		if _, err := f.srv2.SweepOrphanAttachments(ctx, at); err != nil {
			t.Fatal(err)
		}
	}
	sweep(began.Add(5 * time.Minute))
	if !f.bucket.current(key) {
		t.Fatal("a file was hidden while its upload could still go on")
	}
	if rec := postErased(t, f.srv2, f.alice.SSOSubject, replicaOrgA); rec.Code != http.StatusOK {
		t.Fatalf("erasure: %d %s", rec.Code, rec.Body.String())
	}
	sweep(began.Add(time.Hour))
	if f.bucket.current(key) {
		t.Fatal("the file without a row is still there")
	}
	if f.audits(t, "sso.user_erased") != 0 {
		t.Fatal("the erasure is complete with a file of the person still in the bucket")
	}
	f.bucket.lifecycle()
	sweep(began.Add(8 * time.Hour))
	if f.audits(t, "sso.user_erased") != 1 {
		t.Fatal("the erasure is not complete once the bucket removed the file")
	}
	if n, err := f.st.Chat().TenantQueuedBlobDeletes(ctx, replicaOrgA); err != nil || n != 0 {
		t.Fatalf("%d deletes still queued, %v", n, err)
	}
}
