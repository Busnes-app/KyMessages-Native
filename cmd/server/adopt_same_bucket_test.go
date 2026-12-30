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

	// Everything the database knows was deleted since: a file it does not know has to show the seal key.
	must(files.Hide(ctx, org, "file_known"))
	put("file_sent_later")
	if err := adoptAttachments(ctx, st, files, at, &bytes.Buffer{}, false, true, 1); err == nil || !strings.Contains(err.Error(), "2 ") || visible("file_sent_later") {
		t.Fatalf("with no known file left: %v, visible: %v", err, visible("file_sent_later"))
	}
	// Later the bucket's rule removes them, and the database's files are missing.
	delete(bucket.keys, "kymessages/cells/"+cell+"/orgs/"+org+"/att/file_known")
	delete(bucket.keys, "kymessages/cells/"+cell+"/orgs/"+org+"/att/file_deleted_since")
	put("file_sent_last")
	at.SealKey = bytes.Repeat([]byte{2}, 32)
	otherKey, err := api.OpenObjectStore(&config.Config{Attachments: config.AttachmentsConfig{MaxUploadBytes: 1 << 20, ObjectStore: at}}, st, t.TempDir())
	must(err)
	if err := adoptAttachments(ctx, st, otherKey, at, &bytes.Buffer{}, false, true, 1); err == nil || !strings.Contains(err.Error(), "can't be opened") || !visible("file_sent_last") {
		t.Fatalf("another seal key: %v, visible: %v", err, visible("file_sent_last"))
	}
	if err := adoptAttachments(ctx, st, files, at, &bytes.Buffer{}, false, true, 1); err == nil || !strings.Contains(err.Error(), "2 files are not there") || visible("file_sent_last") {
		t.Fatalf("with every known file gone: %v, visible: %v", err, visible("file_sent_last"))
	}
}

// A backup from before anybody sent a file: no known file shows that the bucket is the right one, so a
// file without a row has to open. An organization that is newer than the backup is counted apart, and
// its files are hidden once the directory has brought it back.
func TestAdoptAttachmentsAfterARestoreFromBeforeTheFirstFile(t *testing.T) {
	ctx := context.Background()
	const org, newer, cell = "0a000000-0000-4000-8000-000000000001", "0b000000-0000-4000-8000-000000000001", "us-east-2"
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
	know := func(org string) {
		t.Helper()
		_, err := st.Chat().EnsureTenant(ctx, org)
		must(err)
		must(st.Chat().ApplyTenantDirectory(ctx, store.TenantDirectoryEntry{TenantID: org, Revision: 1, Status: store.TenantStatusActive, Enabled: true, Valid: true, HomeRegion: cell}))
	}
	know(org)
	bucket := &versionBucket{name: "same", keys: map[string][]bucketVersion{}}
	server := httptest.NewTLSServer(bucket)
	defer server.Close()
	open := func(st store.Store, key byte) (*blobs.S3Store, *config.ObjectStoreConfig) {
		t.Helper()
		at := &config.ObjectStoreConfig{
			S3:      s3.Config{Endpoint: server.URL, Bucket: "bucket", AccessKey: "a", SecretKey: "s", HTTP: server.Client()},
			SealKey: bytes.Repeat([]byte{key}, 32), Prefix: "kymessages", LifecycleErasure: true}
		files, err := api.OpenObjectStore(&config.Config{Attachments: config.AttachmentsConfig{MaxUploadBytes: 1 << 20, ObjectStore: at}}, st, t.TempDir())
		must(err)
		return files, at
	}
	files, at := open(st, 1)
	// The replaced database knew both organizations.
	object := func(org string) string {
		return "kymessages/cells/" + cell + "/orgs/" + org + "/att/file_of_" + org[:2]
	}
	_, err = files.Put(ctx, org, "file_of_0a", strings.NewReader("content"), 1<<20, blobs.PutOptions{Opaque: true})
	must(err)
	bucket.add(object(newer), bytes.Repeat([]byte{1}, blobs.SealedOverhead+5))

	hidden := func(org string) bool {
		v := bucket.keys[object(org)]
		return v[len(v)-1].body == nil
	}
	run := func(files *blobs.S3Store, confirm bool, hide int) (string, error) {
		var out bytes.Buffer
		err := adoptAttachments(ctx, st, files, at, &out, false, confirm, hide)
		return strings.Join(strings.Fields(out.String()), " "), err
	}
	want := func(got string, err error, without, others string) {
		t.Helper()
		if text := "Files the database does not know: " + without + " Files of organizations it does not know: " + others + " Objects that are no attachment's: 0"; err != nil || !strings.Contains(got, text) {
			t.Fatalf("want %q in %s; error %v", text, got, err)
		}
	}
	got, err := run(files, false, -1)
	want(got, err, "1", "1")
	otherKey, _ := open(st, 2)
	if _, err := run(otherKey, true, 1); err == nil || !strings.Contains(err.Error(), "nothing changed") || hidden(org) {
		t.Fatalf("another seal key: %v, hidden: %v", err, hidden(org))
	}
	got, err = run(files, true, 1)
	want(got, err, "1", "1")
	if !hidden(org) || hidden(newer) {
		t.Fatal("want the file without a row hidden, and the one of an unknown organization untouched")
	}
	know(newer)
	got, err = run(files, false, -1)
	want(got, err, "1", "0")
}
