package main

import (
	"bytes"
	"context"
	"encoding/xml"
	"fmt"
	"io"
	"maps"
	"net/http"
	"net/http/httptest"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"

	"github.com/Busnes-app/ky-primitives/s3"
	"github.com/Busnes-app/ky_server_base/internal/api"
	"github.com/Busnes-app/ky_server_base/internal/blobs"
	"github.com/Busnes-app/ky_server_base/internal/config"
	"github.com/Busnes-app/ky_server_base/internal/store"
	"github.com/Busnes-app/ky_server_base/internal/testdb"
)

type bucketVersion struct {
	id   string
	body []byte // nil: a delete marker
}

// versionBucket is a versioned bucket in memory that lists two entries a page.
type versionBucket struct {
	mu   sync.Mutex
	name string
	seq  int
	keys map[string][]bucketVersion // oldest first
}

func (b *versionBucket) add(key string, body []byte) string {
	b.seq++
	id := fmt.Sprintf("%s-%d", b.name, b.seq)
	b.keys[key] = append(b.keys[key], bucketVersion{id, body})
	return id
}

func (b *versionBucket) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	b.mu.Lock()
	defer b.mu.Unlock()
	key, q := strings.TrimPrefix(strings.TrimPrefix(r.URL.Path, "/bucket"), "/"), r.URL.Query()
	versions := b.keys[key]
	switch {
	case r.Method == http.MethodGet && key == "" && q.Has("versions"):
		type entry struct {
			XMLName   xml.Name
			Key       string
			VersionId string
			IsLatest  bool
			Size      int
		}
		var all []entry
		for _, k := range slices.Sorted(maps.Keys(b.keys)) {
			if !strings.HasPrefix(k, q.Get("prefix")) {
				continue
			}
			for i, v := range slices.Backward(b.keys[k]) {
				e := entry{xml.Name{Local: "Version"}, k, v.id, i == len(b.keys[k])-1, len(v.body)}
				if v.body == nil {
					e.XMLName.Local = "DeleteMarker"
				}
				all = append(all, e)
			}
		}
		if at := q.Get("key-marker"); at != "" {
			i := slices.IndexFunc(all, func(e entry) bool { return e.Key == at && e.VersionId == q.Get("version-id-marker") })
			all = all[i+1:]
		}
		out := struct {
			XMLName             xml.Name `xml:"ListVersionsResult"`
			IsTruncated         bool
			NextKeyMarker       string
			NextVersionIdMarker string
			Entries             []entry
		}{Entries: all[:min(2, len(all))], IsTruncated: len(all) > 2}
		if out.IsTruncated {
			out.NextKeyMarker, out.NextVersionIdMarker = all[1].Key, all[1].VersionId
		}
		_ = xml.NewEncoder(w).Encode(out)
	case r.Method == http.MethodPut:
		body, _ := io.ReadAll(r.Body)
		w.Header().Set("X-Amz-Version-Id", b.add(key, body))
	case r.Method == http.MethodGet && len(versions) > 0 && versions[len(versions)-1].body != nil:
		v := versions[len(versions)-1]
		w.Header().Set("Content-Length", strconv.Itoa(len(v.body)))
		w.Header().Set("X-Amz-Version-Id", v.id)
		_, _ = w.Write(v.body)
	case r.Method == http.MethodDelete && !q.Has("versionId"):
		w.Header().Set("X-Amz-Version-Id", b.add(key, nil))
		w.Header().Set("X-Amz-Delete-Marker", "true")
		w.WriteHeader(http.StatusNoContent)
	default:
		http.NotFound(w, r)
	}
}

// After the files were copied into another bucket, the command records the new version numbers,
// hides what was deleted before, and names what is missing. It changes nothing without -confirm.
func TestAdoptAttachments(t *testing.T) {
	ctx := context.Background()
	const orgA, orgB = "0a000000-0000-4000-8000-000000000001", "0b000000-0000-4000-8000-000000000001"
	const seal = blobs.SealedOverhead
	dbCfg := testdb.Config(t)
	st, err := store.Open(ctx, dbCfg)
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
	cells := map[string]string{orgA: "us-east-2", orgB: "us-east-3"}
	for org, cell := range cells {
		_, err := st.Chat().EnsureTenant(ctx, org)
		must(err)
		must(st.Chat().ApplyTenantDirectory(ctx, store.TenantDirectoryEntry{TenantID: org, Revision: 1, Status: store.TenantStatusActive, Enabled: true, Valid: true, HomeRegion: cell}))
		must(st.Users().CreateUser(ctx, &store.User{ID: "u" + org[:2], Username: "u" + org[:2], OrgID: org, SSOProvider: "kyidentity", SSOSubject: org[:2], Role: "user", Status: "active"}))
		must(st.Chat().CreateRoom(ctx, &store.Room{ID: "r" + org[:2], TenantID: org, Kind: store.RoomKindChannel, Name: "r", CreatedBy: "u" + org[:2]}, nil))
	}
	open := func(name string, sealKey byte) (*versionBucket, *blobs.S3Store) {
		b := &versionBucket{name: name, keys: map[string][]bucketVersion{}}
		server := httptest.NewTLSServer(b)
		t.Cleanup(server.Close)
		cfg := &config.Config{Attachments: config.AttachmentsConfig{MaxUploadBytes: 1 << 20, ObjectStore: &config.ObjectStoreConfig{
			S3:      s3.Config{Endpoint: server.URL, Bucket: "bucket", AccessKey: "a", SecretKey: "s", HTTP: server.Client()},
			SealKey: bytes.Repeat([]byte{sealKey}, 32), Prefix: "kymessages", LifecycleErasure: true}}}
		files, err := api.OpenObjectStore(cfg, st, t.TempDir())
		must(err)
		return b, files
	}
	old, oldFiles := open("old", 1)
	path := func(org, key string) string { return "kymessages/cells/" + cells[org] + "/orgs/" + org + "/att/" + key }
	upload := func(org, key string) {
		t.Helper()
		put, err := oldFiles.Put(ctx, org, key, strings.NewReader("content of "+key), 1<<20, blobs.PutOptions{Opaque: true})
		must(err)
		user, room := "u"+org[:2], "r"+org[:2]
		must(st.Chat().CreateAttachment(ctx, &store.Attachment{ID: key, TenantID: org, RoomID: room, UploaderID: user, BlobKey: key, Filename: "f", MimeType: "x", SizeBytes: put.SizeBytes, SHA256Hex: put.SHA256Hex, VersionID: put.VersionID}))
		_, _, err = st.Chat().CreateMessage(ctx, store.CreateMessageParams{ID: "msg_" + key, TenantID: org, RoomID: room, SenderID: user, Body: "x", Encoding: store.MessageEncodingPlainV1, AttachmentIDs: []string{key}})
		must(err)
	}
	remove := func(org, key string) {
		t.Helper()
		_, err := st.Chat().DeleteMessage(ctx, org, "r"+org[:2], "msg_"+key, "u"+org[:2], false)
		must(err)
	}
	for _, key := range []string{"file_one", "file_two", "file_deleted", "file_missing"} {
		upload(orgA, key)
	}
	upload(orgB, "file_other")
	upload(orgB, "file_deleted_gone")
	remove(orgA, "file_deleted")
	remove(orgB, "file_deleted_gone")

	// The copy: every file under a new version, one not there, a deleted one visible again.
	fresh, files := open("new", 1)
	early := path(orgA, "file_one") // copied once before versioning was on, and again after
	fresh.keys[early] = []bucketVersion{{"null", old.keys[early][0].body}}
	for key, versions := range old.keys {
		if !strings.HasSuffix(key, "_missing") && !strings.HasSuffix(key, "_gone") {
			fresh.add(key, versions[0].body)
		}
	}
	fresh.add(path(orgA, "file_after_backup"), bytes.Repeat([]byte{1}, seal+5))
	fresh.add(path(orgA, "file_two_"), nil) // only a marker: nothing there
	fresh.add("kymessages/cells/us-east-9/orgs/"+orgB+"/att/file_other", bytes.Repeat([]byte{1}, seal+5))
	fresh.add("kymessages/cells/us-east-2/orgs/"+orgA+"/notes.txt", []byte("x"))
	at := func(org, key string) string {
		t.Helper()
		a, err := st.Chat().GetAttachment(ctx, org, key)
		must(err)
		return a.VersionID
	}
	adopt := func(files *blobs.S3Store, verify, confirm bool, hide int) (string, error) {
		var out bytes.Buffer
		err := adoptAttachments(ctx, st, files, &out, verify, confirm, hide)
		return strings.Join(strings.Fields(out.String()), " "), err
	}
	count := func(renumbered, deleted, without int) string {
		return fmt.Sprintf("Organizations: 2 Files found: 3 Version numbers to record: %d Files of deleted messages, to hide: %d Files missing in the bucket: 1 Files there but hidden: 0 Files of another size than recorded: 0 Files that could not be read or differ: 0 Files the database does not know: %d Objects that are no attachment's: 2", renumbered, deleted, without)
	}
	want := func(when, got string, err error, text, reason string) {
		t.Helper()
		if !strings.HasPrefix(got, text) || err == nil || !strings.Contains(err.Error(), reason) {
			t.Fatalf("%s:\n got %s\nwant %s\nerror %v, want %q", when, got, text, err, reason)
		}
	}

	got, err := adopt(files, true, false, -1)
	want("only compared", got, err, count(4, 1, 1)+" Nothing changed", "1 files are not there as recorded")
	got, err = adopt(files, false, true, 2)
	want("another number of unknown files", got, err, count(4, 1, 1), "nothing changed: -hide-without-row 2")
	wrongKeyBucket, wrongKeyFiles := open("other-key", 2)
	wrongKeyBucket.keys = fresh.keys
	if _, err = adopt(wrongKeyFiles, false, true, -1); err == nil || !strings.Contains(err.Error(), "KY_ATTACHMENTS_S3_SEAL_KEY_FILE") {
		t.Fatalf("another seal key: %v", err)
	}
	_, empty := open("empty", 1)
	if _, err = adopt(empty, false, true, -1); err == nil || !strings.Contains(err.Error(), "none of the files") {
		t.Fatalf("an empty bucket: %v", err)
	}
	unversioned, unversionedFiles := open("unversioned", 1) // the last org's file was copied too early
	unversioned.keys = maps.Clone(fresh.keys)
	other := path(orgB, "file_other")
	unversioned.keys[other] = []bucketVersion{{"null", fresh.keys[other][0].body}}
	if _, err = adopt(unversionedFiles, false, true, 1); err == nil || !strings.Contains(err.Error(), "versioning was off") {
		t.Fatalf("a bucket without versions: %v", err)
	}
	if unversioned.seq != 0 {
		t.Fatal("a bucket without versions: a file was hidden")
	}
	if v := at(orgA, "file_one"); !strings.HasPrefix(v, "old-") {
		t.Fatalf("changed without -confirm: %s", v)
	}
	if n := len(fresh.keys[path(orgA, "file_deleted")]); n != 1 {
		t.Fatalf("hidden without -confirm: %d versions", n)
	}

	got, err = adopt(files, false, true, -1)
	want("recorded", got, err, count(4, 1, 1)+" Recorded.", "1 files are not there as recorded")
	for _, f := range []struct{ org, key string }{{orgA, "file_one"}, {orgA, "file_two"}, {orgB, "file_other"}} {
		if s, err := files.VersionState(ctx, f.org, f.key, at(f.org, f.key)); err != nil || !s.RecordedCurrent {
			t.Errorf("%s of %s: %+v %v", f.key, f.org, s, err)
		}
	}
	if v := at(orgA, "file_missing"); !strings.HasPrefix(v, "old-") {
		t.Errorf("the missing file has version %s", v)
	}
	kept, err := st.Chat().RetainedAttachmentVersions(ctx, orgA, "u0a")
	if err != nil || len(kept) != 1 {
		t.Fatalf("deleted files of A: %+v %v", kept, err)
	}
	if s, err := files.VersionState(ctx, orgA, "file_deleted", kept[0].VersionID); err != nil || !s.RecordedPresent || s.RecordedCurrent || s.OtherVersions != 0 {
		t.Errorf("the deleted file: %+v %v; want its recorded version hidden", s, err)
	}
	if n := len(fresh.keys[path(orgA, "file_after_backup")]); n != 1 {
		t.Error("a file without a row was hidden without -hide-without-row")
	}

	got, err = adopt(files, true, true, 1) // again, now with the files the database does not know
	want("again", got, err, count(0, 0, 1)+" Recorded.", "1 files are not there")
	got, err = adopt(files, true, false, -1)
	want("afterwards", got, err, count(0, 0, 0), "1 files are not there")
	if rec, err := st.Audit().LatestAuditRecord(ctx, "restore.attachments_adopted"); err != nil || !strings.Contains(rec.Details, "without_row_hidden=true") {
		t.Errorf("audit: %+v %v", rec, err)
	}
}

func TestAdoptAttachmentsArguments(t *testing.T) {
	for _, args := range [][]string{nil, {"-confirm"}, {"-replicas-stopped", "org"}, {"-replicas-stopped", "-hide-without-row", "3"}, {"-h"}} {
		if err := runAdoptAttachments(args, io.Discard); err == nil || !strings.Contains(err.Error(), "Usage: kymessages adopt-attachments") {
			t.Errorf("%q: %v", args, err)
		}
	}
	dbCfg := testdb.Config(t)
	t.Setenv("KY_DATA_DIR", t.TempDir())
	t.Setenv("KY_DB_DRIVER", dbCfg.Driver)
	t.Setenv("KY_DB_DSN", dbCfg.DSN)
	t.Setenv("KY_APP_URL", "http://127.0.0.1:8080")
	if err := runAdoptAttachments([]string{"-replicas-stopped"}, io.Discard); err == nil || !strings.Contains(err.Error(), "is for multi mode") {
		t.Errorf("single mode: %v", err)
	}
}
