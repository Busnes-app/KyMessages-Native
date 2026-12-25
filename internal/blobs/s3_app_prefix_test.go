package blobs

import (
	"bytes"
	"context"
	"net"
	"net/http/httptest"
	"net/http/httputil"
	"net/url"
	"os"
	"testing"

	"github.com/Busnes-app/ky-primitives/s3"
	"github.com/google/uuid"
)

// Two apps keep the same org and cell in one bucket. Erasing the org in KyMessages must leave
// the other app's objects, and a pre-prefix app's unprefixed keys, untouched.
func TestS3StorePurgeLeavesAnotherAppsObjectsInASharedBucket(t *testing.T) {
	t.Run("fixture", func(t *testing.T) {
		st, _, _ := s3Fixture(t)
		sharedBucketPurge(t, st.client, objectOrgA, fixtureCell)
	})
	t.Run("versioned S3", func(t *testing.T) {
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
		sharedBucketPurge(t, client, uuid.NewString(), func(context.Context, string) (string, error) { return "us-east-2", nil })
	})
}

func sharedBucketPurge(t *testing.T, client *s3.Client, org string, cellOf CellFunc) {
	t.Helper()
	open := func(app string) *S3Store {
		st, err := NewS3Store(client, app, bytes.Repeat([]byte{1}, 32), cellOf, t.TempDir(), 1024)
		if err != nil {
			t.Fatal(err)
		}
		return st
	}
	messages, drive := open("kymessages"), open("kydrive")
	cell, _ := cellOf(context.Background(), org)
	legacy := "cells/" + cell + "/orgs/" + org + "/att/att_shared"
	t.Cleanup(func() {
		_ = drive.DeletePrefix(org)
		_ = messages.DeletePrefix(org)
		_ = client.DeleteAllVersions(context.Background(), legacy)
	})
	body := []byte("opaque attachment")
	for _, st := range []*S3Store{messages, drive} {
		if _, err := st.Put(context.Background(), org, "att_shared", bytes.NewReader(body), 1024, PutOptions{}); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := client.Put(t.Context(), legacy, bytes.NewReader(body), int64(len(body))); err != nil {
		t.Fatal(err)
	}
	if err := messages.DeletePrefix(org); err != nil {
		t.Fatal(err)
	}
	if r, _, err := messages.Open(context.Background(), org, "att_shared", int64(len(body)), "reader"); err == nil {
		r.Close()
		t.Fatal("erasure kept KyMessages' own attachment")
	}
	r, _, err := drive.Open(context.Background(), org, "att_shared", int64(len(body)), "reader")
	if err != nil {
		t.Fatal("KyMessages' erasure deleted another app's object", err)
	}
	r.Close()
	raw, _, err := client.Get(t.Context(), legacy, "")
	if err != nil {
		t.Fatal("KyMessages' erasure deleted an unprefixed key", err)
	}
	raw.Close()
}

func TestNewS3StoreRefusesAnInvalidAppPrefix(t *testing.T) {
	st, _, _ := s3Fixture(t)
	for _, bad := range []string{"", "/kymessages", "kymessages/", "ky/messages", "..", "ky..messages", "KyMessages"} {
		if _, err := NewS3Store(st.client, bad, bytes.Repeat([]byte{1}, 32), fixtureCell, t.TempDir(), 1024); err == nil {
			t.Errorf("accepted prefix %q", bad)
		}
	}
}
