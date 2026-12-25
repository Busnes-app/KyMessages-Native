package blobs

import (
	"bytes"
	"context"
	"errors"
	"testing"
)

// VersionState reads where a recorded version stands, read-only, through a failed hide, a hide,
// the lifecycle's removal and a restored replacement, ignoring a longer key with the same prefix.
func TestS3StoreVersionState(t *testing.T) {
	st, bucket, _ := s3Fixture(t)
	ctx := context.Background()
	res, err := st.Put(context.Background(), objectOrgA, "att_state", bytes.NewReader([]byte("retained")), 1<<20, PutOptions{})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := st.Put(context.Background(), objectOrgA, "att_state_longer", bytes.NewReader([]byte("other")), 1<<20, PutOptions{}); err != nil {
		t.Fatal(err)
	}
	state := func() VersionState {
		t.Helper()
		got, err := st.VersionState(ctx, objectOrgA, "att_state", res.VersionID)
		if err != nil {
			t.Fatal(err)
		}
		return got
	}
	writes := bucket.puts
	if got := state(); got != (VersionState{RecordedPresent: true, RecordedCurrent: true}) {
		t.Fatalf("current (hide failed): %+v", got)
	}
	if err := st.Delete(objectOrgA, "att_state"); err != nil {
		t.Fatal(err)
	}
	if got := state(); got != (VersionState{RecordedPresent: true}) {
		t.Fatalf("hidden: %+v", got)
	}
	// The lifecycle removes the noncurrent version and then the lone marker.
	key := cellPath(objectOrgA + "/att/att_state")
	bucket.mu.Lock()
	bucket.keys[key] = bucket.keys[key][1:]
	bucket.mu.Unlock()
	if got := state(); got != (VersionState{}) {
		t.Fatalf("after the lifecycle: %+v", got)
	}
	// A restore puts a new current version under the key.
	bucket.mu.Lock()
	bucket.keys[key] = append(bucket.keys[key], fakeVersion{id: "restored", body: []byte("x")})
	bucket.mu.Unlock()
	if got := state(); got != (VersionState{OtherVersions: 1, OtherCurrent: true}) {
		t.Fatalf("restored: %+v", got)
	}
	if bucket.puts != writes { // the fake counts object writes; reads add none
		t.Fatalf("reading state wrote to the bucket: %d", bucket.puts-writes)
	}
	if _, err := st.VersionState(ctx, objectOrgA, "att_state", ""); !errors.Is(err, ErrInvalidKey) {
		t.Fatalf("empty version: %v", err)
	}
	if _, err := st.VersionState(ctx, objectOrgA, "../att_state", res.VersionID); !errors.Is(err, ErrInvalidKey) {
		t.Fatalf("invalid key: %v", err)
	}
}
