package blobs

import (
	"bytes"
	"context"
	"errors"
	"io"
	"net"
	"net/http/httptest"
	"net/http/httputil"
	"net/url"
	"os"
	"testing"

	"github.com/Busnes-app/ky-primitives/s3"
	"github.com/google/uuid"
)

// TestS3StoreVersionedIntegration runs the backend against a disposable loopback S3 server
// with versioning on (CI: the pinned SeaweedFS fixture). A verified TLS proxy keeps the
// client on HTTPS while the server checks the real request signatures.
func TestS3StoreVersionedIntegration(t *testing.T) {
	endpoint := os.Getenv("KY_TEST_S3_ENDPOINT")
	if endpoint == "" {
		t.Skip("set KY_TEST_S3_* for the disposable versioned S3 fixture")
	}
	u, err := url.Parse(endpoint)
	if err != nil || u.Scheme != "http" || !net.ParseIP(u.Hostname()).IsLoopback() {
		t.Fatal("integration fixture must be loopback HTTP, never a live store")
	}
	proxy := httptest.NewTLSServer(httputil.NewSingleHostReverseProxy(u))
	defer proxy.Close()
	client, err := s3.New(s3.Config{Endpoint: proxy.URL, Bucket: os.Getenv("KY_TEST_S3_BUCKET"), Region: "us-east-1", AccessKey: os.Getenv("KY_TEST_S3_ACCESS_KEY"), SecretKey: os.Getenv("KY_TEST_S3_SECRET_KEY"), HTTP: proxy.Client()})
	if err != nil {
		t.Fatal(err)
	}
	orgA, orgB := uuid.NewString(), uuid.NewString()
	cells := map[string]string{orgA: "us-east-2", orgB: "us-east-3"}
	cellOf := func(_ context.Context, id string) (string, error) { return cells[id], nil }
	path := func(org, key string) string { return "kymessages/cells/" + cells[org] + "/orgs/" + org + "/att/" + key }
	st, err := NewS3Store(client, "kymessages", bytes.Repeat([]byte{7}, 32), cellOf, t.TempDir(), 1<<20)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = st.DeletePrefix(orgA); _ = st.DeletePrefix(orgB) })
	versions := func(org, key string) []s3.Object {
		t.Helper()
		page, err := client.ListObjectVersions(t.Context(), path(org, key), s3.VersionCursor{})
		if err != nil {
			t.Fatal(err)
		}
		return page.Objects
	}
	png := []byte("\x89PNG\r\n\x1a\nnot really an image")
	var firstVersion string
	for _, k := range []struct{ org, key string }{{orgA, "att_first"}, {orgA, "att_second"}, {orgB, "att_first"}} {
		res, err := st.Put(context.Background(), k.org, k.key, bytes.NewReader(png), 1<<20, PutOptions{})
		if err != nil || res.VersionID == "" || res.MimeType != "application/octet-stream" {
			t.Fatalf("put %v: %+v %v", k, res, err)
		}
		if k.org == orgA && k.key == "att_first" {
			firstVersion = res.VersionID
		}
	}
	listed := map[string]int{}
	if _, err := st.EachOrg(t.Context(), func(o OrgFiles) error {
		if o.TenantID == orgA && o.Files["att_first"] != (FileVersion{VersionID: firstVersion, SizeBytes: int64(len(png))}) {
			t.Errorf("listed files of org A: %+v", o)
		}
		if o.Known { // the bucket may hold other tests' orgs
			listed[o.TenantID] += len(o.Files)
		}
		return nil
	}); err != nil || listed[orgA] != 2 || listed[orgB] != 1 {
		t.Fatalf("listed files: %v %v", listed, err)
	}
	if vs, err := st.VersionState(t.Context(), orgA, "att_first", firstVersion); err != nil || vs != (VersionState{RecordedPresent: true, RecordedCurrent: true}) {
		t.Fatalf("current version state: %+v %v", vs, err)
	}
	if _, err := st.Put(context.Background(), orgA, "att_first", bytes.NewReader(png), 1<<20, PutOptions{}); !errors.Is(err, s3.ErrAlreadyExists) {
		t.Fatal("a key was written twice", err)
	}
	body, _, err := client.Get(t.Context(), path(orgA, "att_first"), "")
	if err != nil {
		t.Fatal(err)
	}
	raw, _ := io.ReadAll(body)
	body.Close()
	if bytes.Contains(raw, png[8:]) {
		t.Fatal("the provider holds plaintext")
	}
	f, size, err := st.Open(context.Background(), orgA, "att_first", int64(len(png)), "reader")
	if err != nil || size != int64(len(png)) {
		t.Fatal(size, err)
	}
	got, _ := io.ReadAll(f)
	f.Close()
	if !bytes.Equal(got, png) {
		t.Fatal("round trip changed the bytes")
	}
	// Org A's sealed bytes copied under org B's key never authenticate.
	if _, err := client.Put(t.Context(), path(orgB, "att_copied1"), bytes.NewReader(raw), int64(len(raw))); err != nil {
		t.Fatal(err)
	}
	if _, _, err := st.Open(context.Background(), orgB, "att_copied1", int64(len(png)), "reader"); !errors.Is(err, errObjectIntegrity) {
		t.Fatal("cross-org copy served", err)
	}
	// A member's delete keeps the data version; Erase removes it and the marker.
	if err := st.Delete(orgA, "att_first"); err != nil {
		t.Fatal(err)
	}
	if _, _, err := st.Open(context.Background(), orgA, "att_first", int64(len(png)), "reader"); !errors.Is(err, os.ErrNotExist) {
		t.Fatal("deleted file served", err)
	}
	if v := versions(orgA, "att_first"); len(v) != 2 {
		t.Fatalf("delete did not retain the version: %+v", v)
	}
	if vs, err := st.VersionState(t.Context(), orgA, "att_first", firstVersion); err != nil || vs != (VersionState{RecordedPresent: true}) {
		t.Fatalf("hidden version state: %+v %v", vs, err)
	}
	if err := st.Erase(orgA, "att_first"); err != nil {
		t.Fatal(err)
	}
	if v := versions(orgA, "att_first"); len(v) != 0 {
		t.Fatalf("erase left versions: %+v", v)
	}
	if vs, err := st.VersionState(t.Context(), orgA, "att_first", firstVersion); err != nil || vs != (VersionState{}) {
		t.Fatalf("erased version state: %+v %v", vs, err)
	}
	if err := st.Delete(orgA, "att_second"); err != nil {
		t.Fatal(err)
	}
	if err := st.DeletePrefix(orgA); err != nil {
		t.Fatal(err)
	}
	if v := versions(orgA, ""); len(v) != 0 {
		t.Fatalf("purge left versions: %+v", v)
	}
	if f, _, err := st.Open(context.Background(), orgB, "att_first", int64(len(png)), "reader"); err != nil {
		t.Fatal("purge reached another org", err)
	} else {
		f.Close()
	}
}
