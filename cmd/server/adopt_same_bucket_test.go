package main

import (
	"bytes"
	"context"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/Busnes-app/ky-primitives/s3"
	"github.com/Busnes-app/ky_server_base/internal/api"
	"github.com/Busnes-app/ky_server_base/internal/blobs"
	"github.com/Busnes-app/ky_server_base/internal/config"
	"github.com/Busnes-app/ky_server_base/internal/store"
	"github.com/Busnes-app/ky_server_base/internal/testdb"
)

// A database restored to an earlier moment, with the bucket as it was: the files sent since have no
// row. The command counts them, hides them only when told to, and touches no file the database knows.
func TestAdoptAttachmentsAfterARestoreWithTheSameBucket(t *testing.T) {
	ctx := context.Background()
	const org, cell = "0a000000-0000-4000-8000-000000000001", "us-east-2"
	st, err := store.Open(ctx, testdb.Config(t))
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	must := func(err error) {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
	}
	_, err = st.Chat().EnsureTenant(ctx, org)
	must(err)
	must(st.Chat().ApplyTenantDirectory(ctx, store.TenantDirectoryEntry{TenantID: org, Revision: 1, Status: store.TenantStatusActive, Enabled: true, Valid: true, HomeRegion: cell}))
	must(st.Users().CreateUser(ctx, &store.User{ID: "u", Username: "u", OrgID: org, SSOProvider: "kyidentity", SSOSubject: "u", Role: "user", Status: "active"}))
	must(st.Chat().CreateRoom(ctx, &store.Room{ID: "r", TenantID: org, Kind: store.RoomKindChannel, Name: "r", CreatedBy: "u"}, nil))

	bucket := &versionBucket{name: "same", keys: map[string][]bucketVersion{}}
	server := httptest.NewTLSServer(bucket)
	defer server.Close()
	at := &config.ObjectStoreConfig{
		S3:      s3.Config{Endpoint: server.URL, Bucket: "bucket", AccessKey: "a", SecretKey: "s", HTTP: server.Client()},
		SealKey: bytes.Repeat([]byte{1}, 32), Prefix: "kymessages", LifecycleErasure: true}
	files, err := api.OpenObjectStore(&config.Config{Attachments: config.AttachmentsConfig{MaxUploadBytes: 1 << 20, ObjectStore: at}}, st, t.TempDir())
	must(err)
	put := func(key string) blobs.PutResult {
		t.Helper()
		res, err := files.Put(ctx, org, key, strings.NewReader("content of "+key), 1<<20, blobs.PutOptions{Opaque: true})
		must(err)
		return res
	}
	for _, key := range []string{"file_known", "file_deleted_since"} {
		res := put(key)
		must(st.Chat().CreateAttachment(ctx, &store.Attachment{ID: key, TenantID: org, RoomID: "r", UploaderID: "u", BlobKey: key, Filename: "f", MimeType: "x", SizeBytes: res.SizeBytes, SHA256Hex: res.SHA256Hex, VersionID: res.VersionID}))
	}
	// After the moment the database went back to: one file was sent, another deleted.
	put("file_sent_since")
	must(files.Hide(ctx, org, "file_deleted_since"))

	visible := func(key string) bool {
		v := bucket.keys["kymessages/cells/"+cell+"/orgs/"+org+"/att/"+key]
		return len(v) > 0 && v[len(v)-1].body != nil
	}
	run := func(confirm bool, hide int, without string) {
		t.Helper()
		var out bytes.Buffer
		err := adoptAttachments(ctx, st, files, at, &out, false, confirm, hide)
		got := strings.Join(strings.Fields(out.String()), " ")
		for _, want := range []string{"Files found: 1 ", "Version numbers to record: 0 ", "Files there but hidden: 1 ", "Files the database does not know: " + without + " "} {
			if !strings.Contains(got, want) {
				t.Fatalf("want %q in: %s", want, got)
			}
		}
		if err == nil || !strings.Contains(err.Error(), "1 files are not there as recorded") {
			t.Fatalf("the file deleted since is not reported: %v", err)
		}
	}
	run(false, -1, "1")
	run(true, -1, "1")
	if !visible("file_sent_since") {
		t.Fatal("a file was hidden without -hide-without-row")
	}
	for _, wrong := range []int{0, 2} {
		var out bytes.Buffer
		if err := adoptAttachments(ctx, st, files, at, &out, false, true, wrong); err == nil || !strings.HasPrefix(err.Error(), "nothing changed: ") {
			t.Fatalf("-hide-without-row %d was not refused: %v", wrong, err)
		}
		if !visible("file_sent_since") || !visible("file_known") {
			t.Fatalf("-hide-without-row %d hid a file", wrong)
		}
	}
	run(true, 1, "1")
	if visible("file_sent_since") {
		t.Fatal("the file without a row is still visible")
	}
	if !visible("file_known") {
		t.Fatal("a file that the database knows was hidden")
	}
	run(false, -1, "0")
}
