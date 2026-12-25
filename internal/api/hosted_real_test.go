package api_test

import (
	"bytes"
	"context"
	"io"
	"net"
	"net/http/httptest"
	"net/http/httputil"
	"net/url"
	"os"
	"strings"
	"testing"

	"github.com/Busnes-app/ky-primitives/s3"
	"github.com/Busnes-app/ky_server_base/internal/blobs"
	"github.com/Busnes-app/ky_server_base/internal/config"
	"github.com/google/uuid"
)

// attachRealHostedStore backs b with a real lifecycle-erasure S3Store on the disposable versioned
// store whose app key has the hosted policy (KY_TEST_S3_HOSTED_*, CI job s3; version deletes
// denied), so the hosted-erasure tests run against it instead of the in-memory model. The admin
// key stands in for the bucket's lifecycle rule. Each fixture gets its own cell, so parallel
// tests never share a prefix. It reports false (in-memory model) when the store is not set up.
func attachRealHostedStore(t *testing.T, b *hostedBucket) bool {
	t.Helper()
	endpoint := os.Getenv("KY_TEST_S3_HOSTED_ENDPOINT")
	if endpoint == "" {
		return false
	}
	u, err := url.Parse(endpoint)
	if err != nil || u.Scheme != "http" || !net.ParseIP(u.Hostname()).IsLoopback() {
		t.Fatal("hosted fixture must be loopback HTTP, never a live store")
	}
	proxy := httptest.NewTLSServer(httputil.NewSingleHostReverseProxy(u))
	t.Cleanup(proxy.Close)
	client := func(access, secret string) *s3.Client {
		c, err := s3.New(s3.Config{Endpoint: proxy.URL, Bucket: os.Getenv("KY_TEST_S3_HOSTED_BUCKET"), Region: "us-east-1", AccessKey: access, SecretKey: secret, HTTP: proxy.Client()})
		if err != nil {
			t.Fatal(err)
		}
		return c
	}
	app := client(os.Getenv("KY_TEST_S3_HOSTED_APP_ACCESS_KEY"), os.Getenv("KY_TEST_S3_HOSTED_APP_SECRET_KEY"))
	admin := client(os.Getenv("KY_TEST_S3_HOSTED_ADMIN_ACCESS_KEY"), os.Getenv("KY_TEST_S3_HOSTED_ADMIN_SECRET_KEY"))
	cell := "t" + strings.ReplaceAll(uuid.NewString(), "-", "")[:20]
	cellOf := func(ctx context.Context, tenantID string) (string, error) {
		b.mu.Lock()
		cells := b.cells
		b.mu.Unlock()
		if cells != nil {
			return cells(ctx, tenantID)
		}
		return cell, nil
	}
	real, err := blobs.NewS3Store(app, "kymessages", bytes.Repeat([]byte{9}, 32), cellOf, t.TempDir(), config.DefaultMaxUploadBytes, blobs.WithLifecycleErasure())
	if err != nil {
		t.Fatal(err)
	}
	b.real, b.admin, b.cell = real, admin, cell
	t.Cleanup(func() { _ = admin.DeletePrefix(context.Background(), "kymessages/cells/"+cell+"/") })
	return true
}

func (b *hostedBucket) realPath(key string) string {
	return "kymessages/cells/" + b.cell + "/orgs/" + replicaOrgA + "/att/" + key
}

// realCurrent reports whether key's current version (read with the admin key) holds data.
func (b *hostedBucket) realCurrent(key string) bool {
	page, err := b.admin.ListObjectVersions(context.Background(), b.realPath(key), s3.VersionCursor{})
	if err != nil {
		panic(err)
	}
	for _, v := range page.Objects {
		if v.Key == b.realPath(key) && v.IsLatest {
			return !v.DeleteMarker
		}
	}
	return false
}

// realLifecycle is the bucket's lifecycle rule, applied at once with the admin key: noncurrent
// versions go, then any key left with only a delete marker.
func (b *hostedBucket) realLifecycle() {
	ctx := context.Background()
	prefix := "kymessages/cells/" + b.cell + "/"
	var all []s3.Object
	cursor := s3.VersionCursor{}
	for {
		page, err := b.admin.ListObjectVersions(ctx, prefix, cursor)
		if err != nil {
			panic(err)
		}
		all = append(all, page.Objects...)
		if page.Next == (s3.VersionCursor{}) {
			break
		}
		cursor = page.Next
	}
	markerCurrent := map[string]bool{}
	for _, v := range all {
		if v.IsLatest {
			markerCurrent[v.Key] = v.DeleteMarker
		}
	}
	for _, v := range all {
		if !v.IsLatest || markerCurrent[v.Key] {
			if _, err := b.admin.Delete(ctx, v.Key, v.VersionID); err != nil {
				panic(err)
			}
		}
	}
}

// realPut publishes through the real store.
func (b *hostedBucket) realPut(ctx context.Context, tenantID, key string, r io.Reader, maxBytes int64, opts blobs.PutOptions) (blobs.PutResult, error) {
	return b.real.Put(ctx, tenantID, key, r, maxBytes, opts)
}
