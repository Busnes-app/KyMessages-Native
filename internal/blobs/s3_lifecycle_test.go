package blobs

import (
	"bytes"
	"context"
	"errors"
	"testing"
)

func lifecycleFixture(t *testing.T) (*S3Store, *versionedBucket) {
	t.Helper()
	st, bucket, _ := s3Fixture(t)
	bucket.denyVersionDelete = true // the hosted app policy
	lc, err := NewS3Store(st.client, "kymessages", bytes.Repeat([]byte{1}, 32), fixtureCell, t.TempDir(), 1024, WithLifecycleErasure())
	if err != nil || !lc.LifecycleErasure() {
		t.Fatal(err)
	}
	return lc, bucket
}

// expire is the bucket's lifecycle rule: noncurrent versions go, then a marker left alone.
func (b *versionedBucket) expire() {
	b.mu.Lock()
	defer b.mu.Unlock()
	for key, vs := range b.keys {
		cur := vs[len(vs)-1]
		if cur.marker {
			delete(b.keys, key)
			continue
		}
		b.keys[key] = []fakeVersion{cur}
	}
}

// Under lifecycle erasure an erase hides the object and stays pending until the lifecycle has
// removed every data version; it never asks for a version delete (which the policy denies).
func TestS3StoreLifecycleErase(t *testing.T) {
	st, bucket := lifecycleFixture(t)
	if _, err := st.Put(context.Background(), objectOrgA, "att_life", bytes.NewReader([]byte("gone later")), 1<<20, PutOptions{}); err != nil {
		t.Fatal(err)
	}
	if _, err := st.Put(context.Background(), objectOrgA, "att_life_longer", bytes.NewReader([]byte("kept")), 1<<20, PutOptions{}); err != nil {
		t.Fatal(err)
	}
	if err := st.Erase(objectOrgA, "att_life"); !errors.Is(err, ErrErasurePending) {
		t.Fatalf("first erase: %v", err)
	}
	if vs := bucket.versions(objectOrgA + "/att/att_life"); len(vs) != 2 || !vs[1].marker {
		t.Fatalf("erase did not hide the current version: %+v", vs)
	}
	if err := st.Erase(objectOrgA, "att_life"); !errors.Is(err, ErrErasurePending) {
		t.Fatalf("erase before the lifecycle: %v", err)
	}
	if vs := bucket.versions(objectOrgA + "/att/att_life"); len(vs) != 2 {
		t.Fatalf("a hidden object was hidden again: %+v", vs)
	}
	bucket.expire()
	if err := st.Erase(objectOrgA, "att_life"); err != nil {
		t.Fatalf("erase after the lifecycle: %v", err)
	}
	if vs := bucket.versions(objectOrgA + "/att/att_life_longer"); len(vs) != 1 || vs[0].marker {
		t.Fatalf("a longer key sharing the prefix was touched: %+v", vs)
	}
	if bucket.versionDeletes != 0 {
		t.Fatalf("%d version delete(s) attempted", bucket.versionDeletes)
	}
}

// An org purge hides every current object under the org's prefix, leaves other orgs alone, and
// stays pending until the lifecycle has removed them all.
func TestS3StoreLifecycleDeletePrefix(t *testing.T) {
	st, bucket := lifecycleFixture(t)
	for _, k := range []struct{ org, key string }{{objectOrgA, "att_prefix1"}, {objectOrgA, "att_prefix2"}, {objectOrgB, "att_prefix1"}} {
		if _, err := st.Put(context.Background(), k.org, k.key, bytes.NewReader([]byte("x")), 1<<20, PutOptions{}); err != nil {
			t.Fatal(err)
		}
	}
	if err := st.Delete(objectOrgA, "att_prefix2"); err != nil { // already hidden: no second marker
		t.Fatal(err)
	}
	if err := st.DeletePrefix(objectOrgA); !errors.Is(err, ErrErasurePending) {
		t.Fatalf("purge: %v", err)
	}
	for _, k := range []string{"att_prefix1", "att_prefix2"} {
		if vs := bucket.versions(objectOrgA + "/att/" + k); len(vs) != 2 || !vs[1].marker {
			t.Fatalf("%s not hidden once: %+v", k, vs)
		}
	}
	if vs := bucket.versions(objectOrgB + "/att/att_prefix1"); len(vs) != 1 || vs[0].marker {
		t.Fatalf("another org was touched: %+v", vs)
	}
	bucket.expire()
	if err := st.DeletePrefix(objectOrgA); err != nil {
		t.Fatalf("purge after the lifecycle: %v", err)
	}
	if bucket.versionDeletes != 0 {
		t.Fatalf("%d version delete(s) attempted", bucket.versionDeletes)
	}
}

// A write that may have landed without a version receipt is hidden, not version-deleted.
func TestS3StoreLifecycleHidesAWriteWithoutVersion(t *testing.T) {
	st, bucket := lifecycleFixture(t)
	bucket.omitVersion = true
	if _, err := st.Put(context.Background(), objectOrgA, "att_noreceipt", bytes.NewReader([]byte("x")), 1<<20, PutOptions{}); !errors.Is(err, errObjectReceipt) {
		t.Fatalf("put: %v", err)
	}
	if vs := bucket.versions(objectOrgA + "/att/att_noreceipt"); len(vs) != 2 || !vs[1].marker || bucket.versionDeletes != 0 {
		t.Fatalf("not hidden: %+v (%d version deletes)", vs, bucket.versionDeletes)
	}
}

// Delete mode is unchanged: it removes every version, and on a store that denies version
// deletes it fails, which is why hosted cells use lifecycle erasure.
func TestS3StoreDeleteModeUnchanged(t *testing.T) {
	st, bucket, _ := s3Fixture(t)
	if st.LifecycleErasure() {
		t.Fatal("lifecycle erasure is on by default")
	}
	if _, err := st.Put(context.Background(), objectOrgA, "att_delete", bytes.NewReader([]byte("x")), 1<<20, PutOptions{}); err != nil {
		t.Fatal(err)
	}
	bucket.mu.Lock()
	bucket.denyVersionDelete = true
	bucket.mu.Unlock()
	if err := st.Erase(objectOrgA, "att_delete"); err == nil || errors.Is(err, ErrErasurePending) {
		t.Fatalf("delete mode under a deny policy: %v", err)
	}
	bucket.mu.Lock()
	bucket.denyVersionDelete = false
	bucket.mu.Unlock()
	if err := st.Erase(objectOrgA, "att_delete"); err != nil || len(bucket.versions(objectOrgA+"/att/att_delete")) != 0 {
		t.Fatalf("delete mode erase: %v", err)
	}
}
