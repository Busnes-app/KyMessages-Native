package blobs

import (
	"bytes"
	"context"
	"errors"
	"net"
	"net/http/httptest"
	"net/http/httputil"
	"net/url"
	"os"
	"testing"

	"github.com/Busnes-app/ky-primitives/s3"
	"github.com/google/uuid"
)

// TestS3StoreHostedPolicyIntegration runs lifecycle erasure against a disposable loopback
// versioned store whose app key has the hosted policy (ky-kubernetes cell/backup/policies/
// app.json: object reads and writes, version listing, s3:DeleteObjectVersion denied). The admin
// key stands in for the bucket's lifecycle rule. CI and Major use MinIO.
func TestS3StoreHostedPolicyIntegration(t *testing.T) {
	endpoint := os.Getenv("KY_TEST_S3_HOSTED_ENDPOINT")
	if endpoint == "" {
		t.Skip("set KY_TEST_S3_HOSTED_* for the disposable store with the hosted app policy")
	}
	u, err := url.Parse(endpoint)
	if err != nil || u.Scheme != "http" || !net.ParseIP(u.Hostname()).IsLoopback() {
		t.Fatal("integration fixture must be loopback HTTP, never a live store")
	}
	proxy := httptest.NewTLSServer(httputil.NewSingleHostReverseProxy(u))
	defer proxy.Close()
	client := func(access, secret string) *s3.Client {
		c, err := s3.New(s3.Config{Endpoint: proxy.URL, Bucket: os.Getenv("KY_TEST_S3_HOSTED_BUCKET"), Region: "us-east-1", AccessKey: access, SecretKey: secret, HTTP: proxy.Client()})
		if err != nil {
			t.Fatal(err)
		}
		return c
	}
	app := client(os.Getenv("KY_TEST_S3_HOSTED_APP_ACCESS_KEY"), os.Getenv("KY_TEST_S3_HOSTED_APP_SECRET_KEY"))
	admin := client(os.Getenv("KY_TEST_S3_HOSTED_ADMIN_ACCESS_KEY"), os.Getenv("KY_TEST_S3_HOSTED_ADMIN_SECRET_KEY"))
	org := uuid.NewString()
	cellOf := func(context.Context, string) (string, error) { return "us-east-2", nil }
	prefix := "kymessages/cells/us-east-2/orgs/" + org + "/"
	path := func(key string) string { return prefix + "att/" + key }
	t.Cleanup(func() { _ = admin.DeletePrefix(context.Background(), prefix) })
	ctx := t.Context()
	seal := bytes.Repeat([]byte{7}, 32)
	hosted, err := NewS3Store(app, "kymessages", seal, cellOf, t.TempDir(), 1<<20, WithLifecycleErasure())
	if err != nil {
		t.Fatal(err)
	}
	plain, err := NewS3Store(app, "kymessages", seal, cellOf, t.TempDir(), 1<<20)
	if err != nil {
		t.Fatal(err)
	}
	for _, k := range []string{"att_hosted_one", "att_hosted_two"} {
		if _, err := hosted.Put(context.Background(), org, k, bytes.NewReader([]byte("member file")), 1<<20, PutOptions{}); err != nil {
			t.Fatal(err)
		}
	}
	dataVersions := func(key string) (data int, currentMarker bool) {
		t.Helper()
		page, err := admin.ListObjectVersions(ctx, path(key), s3.VersionCursor{})
		if err != nil {
			t.Fatal(err)
		}
		for _, v := range page.Objects {
			if v.Key != path(key) {
				continue
			}
			if v.DeleteMarker {
				currentMarker = currentMarker || v.IsLatest
				continue
			}
			data++
		}
		return data, currentMarker
	}
	// The step after a restore (adopt-attachments) lists and hides with the same rights.
	listed := func() map[string]FileVersion {
		t.Helper()
		var files map[string]FileVersion
		if _, err := hosted.EachOrg(ctx, func(o OrgFiles) error {
			if o.TenantID == org { // the bucket may hold other tests' orgs
				files = o.Files
			}
			return nil
		}); err != nil {
			t.Fatalf("listing under the hosted policy: %v", err)
		}
		return files
	}
	if _, err := hosted.Put(context.Background(), org, "att_hosted_left", bytes.NewReader([]byte("member file")), 1<<20, PutOptions{}); err != nil {
		t.Fatal(err)
	}
	if files := listed(); len(files) != 3 || files["att_hosted_left"].VersionID == "" {
		t.Fatalf("listed files: %+v", files)
	}
	if err := hosted.Hide(ctx, org, "att_hosted_left"); err != nil {
		t.Fatalf("hide under the hosted policy: %v", err)
	}
	if files := listed(); len(files) != 3 || files["att_hosted_left"].VersionID != "" || files["att_hosted_one"].VersionID == "" || files["att_hosted_two"].VersionID == "" {
		t.Fatalf("listed files after a hide: %+v", files)
	}
	if data, hidden := dataVersions("att_hosted_left"); data != 1 || !hidden {
		t.Fatalf("not hidden: %d data versions, hidden=%v", data, hidden)
	}
	// The policy holds: the app key cannot delete a version, so delete-mode erasure fails.
	if err := app.DeleteAllVersions(ctx, path("att_hosted_one")); err == nil {
		t.Fatal("the app key deleted a version: the fixture lacks the hosted deny")
	}
	if err := plain.Erase(org, "att_hosted_one"); err == nil || errors.Is(err, ErrErasurePending) {
		t.Fatalf("delete-mode erase under the hosted policy: %v", err)
	}
	if data, _ := dataVersions("att_hosted_one"); data != 1 {
		t.Fatalf("a denied erase changed the object: %d data versions", data)
	}
	// Lifecycle erasure hides it and stays pending while data remains.
	if err := hosted.Erase(org, "att_hosted_one"); !errors.Is(err, ErrErasurePending) {
		t.Fatalf("erase: %v", err)
	}
	if data, hidden := dataVersions("att_hosted_one"); data != 1 || !hidden {
		t.Fatalf("not hidden: %d data versions, hidden=%v", data, hidden)
	}
	if err := hosted.Erase(org, "att_hosted_one"); !errors.Is(err, ErrErasurePending) {
		t.Fatalf("erase before the lifecycle: %v", err)
	}
	if err := admin.DeleteAllVersions(ctx, path("att_hosted_one")); err != nil { // the lifecycle
		t.Fatal(err)
	}
	if err := hosted.Erase(org, "att_hosted_one"); err != nil {
		t.Fatalf("erase after the lifecycle: %v", err)
	}
	// The org purge: hide the rest of the prefix, pending until the lifecycle has emptied it.
	if err := hosted.DeletePrefix(org); !errors.Is(err, ErrErasurePending) {
		t.Fatalf("purge: %v", err)
	}
	if data, hidden := dataVersions("att_hosted_two"); data != 1 || !hidden {
		t.Fatalf("purge did not hide: %d data versions, hidden=%v", data, hidden)
	}
	if err := admin.DeletePrefix(ctx, prefix); err != nil {
		t.Fatal(err)
	}
	if err := hosted.DeletePrefix(org); err != nil {
		t.Fatalf("purge after the lifecycle: %v", err)
	}
}
