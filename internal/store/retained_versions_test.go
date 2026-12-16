package store

import (
	"context"
	"errors"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/Busnes-app/ky_server_base/internal/testdb"
)

const retainedOrg = "00000000-0000-4000-8000-000000000071"
const retainedOtherOrg = "00000000-0000-4000-8000-000000000072"

const retainedVersion = "opaque/+&= original version"

// retainedFixture posts one object-store file (a version) in a message.
func retainedFixture(t *testing.T) (*SQLStore, Store, *User, *Attachment) {
	t.Helper()
	ctx := context.Background()
	cfg := testdb.Config(t)
	first, err := Open(ctx, cfg)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { first.Close() })
	second, err := Open(ctx, cfg)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { second.Close() })
	s := first.(*SQLStore)
	for _, org := range []string{retainedOrg, retainedOtherOrg} {
		if _, err := s.Chat().EnsureTenant(ctx, org); err != nil {
			t.Fatal(err)
		}
		if err := s.Chat().ApplyTenantDirectory(ctx, TenantDirectoryEntry{TenantID: org, Status: TenantStatusActive, Enabled: true, Valid: true}); err != nil {
			t.Fatal(err)
		}
	}
	u := &User{ID: "original-uploader", Username: "original-uploader", OrgID: retainedOrg, SSOProvider: "kyidentity", SSOSubject: "immutable-original-subject", Role: "user", Status: "active"}
	if err := s.Users().CreateUser(ctx, u); err != nil {
		t.Fatal(err)
	}
	room := &Room{TenantID: retainedOrg, Kind: RoomKindChannel, CreatedBy: u.ID, Name: "shared"}
	if err := s.Chat().CreateRoom(ctx, room, nil); err != nil {
		t.Fatal(err)
	}
	a := &Attachment{ID: "retained-file", TenantID: retainedOrg, RoomID: room.ID, UploaderID: u.ID, BlobKey: "retained-key", Filename: "opaque.bin", MimeType: "application/octet-stream", SizeBytes: 700, SHA256Hex: strings.Repeat("a", 64), VersionID: retainedVersion}
	if err := s.Chat().CreateAttachment(ctx, a); err != nil {
		t.Fatal(err)
	}
	m, _, err := s.Chat().CreateMessage(ctx, CreateMessageParams{ID: "retained-msg", TenantID: retainedOrg, RoomID: room.ID, SenderID: u.ID, Body: "file", Encoding: MessageEncodingPlainV1, AttachmentIDs: []string{a.ID}})
	if err != nil {
		t.Fatal(err)
	}
	a.MessageID = m.ID
	return s, second, u, a
}

func deleteRetainedMessage(t *testing.T, st Store, a *Attachment) {
	t.Helper()
	if _, err := st.Chat().DeleteMessage(context.Background(), retainedOrg, a.RoomID, a.MessageID, a.UploaderID, false); err != nil {
		t.Fatal(err)
	}
}

func TestMessageDeleteRetainsVersionQuotaAndProvenance(t *testing.T) {
	t.Parallel()
	s, replica, u, a := retainedFixture(t)
	ctx := context.Background()
	// A disk file (no version) in the same org retains nothing.
	disk := *a
	disk.ID, disk.BlobKey, disk.VersionID, disk.MessageID = "disk-file", "disk-key", "", ""
	if err := s.Chat().CreateAttachment(ctx, &disk); err != nil {
		t.Fatal(err)
	}
	dm, _, err := s.Chat().CreateMessage(ctx, CreateMessageParams{TenantID: retainedOrg, RoomID: a.RoomID, SenderID: u.ID, Body: "disk", Encoding: MessageEncodingPlainV1, AttachmentIDs: []string{disk.ID}})
	if err != nil {
		t.Fatal(err)
	}
	disk.MessageID = dm.ID
	deleteRetainedMessage(t, s, &disk)
	// Real shared DB connections, simultaneous duplicate deletes, no polling/sleep. SQLite has
	// one writer (single mode), so there the duplicates run in turn.
	start := make(chan struct{})
	errs := make(chan error, 8)
	var wg sync.WaitGroup
	var serial sync.Mutex
	for i := range 8 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			<-start
			if s.driver != "postgres" {
				serial.Lock()
				defer serial.Unlock()
			}
			st := Store(s)
			if i%2 == 1 {
				st = replica
			}
			_, err := st.Chat().DeleteMessage(ctx, retainedOrg, a.RoomID, a.MessageID, u.ID, false)
			errs <- err
		}()
	}
	close(start)
	wg.Wait()
	close(errs)
	for err := range errs {
		if err != nil {
			t.Fatal(err)
		}
	}
	if _, err := s.Chat().GetAttachment(ctx, retainedOrg, a.ID); !errors.Is(err, ErrNotFound) {
		t.Fatalf("live row survived: %v", err)
	}
	versions, err := replica.Chat().RetainedAttachmentVersions(ctx, retainedOrg, u.ID)
	if err != nil || len(versions) != 1 {
		t.Fatalf("replay inventory: %+v %v", versions, err)
	}
	v := versions[0]
	if v.UploaderID != u.ID || v.UploaderSubject != u.SSOSubject || v.UploaderProvider != "kyidentity" || v.VersionID != retainedVersion || v.SizeBytes != a.SizeBytes || v.SHA256Hex != a.SHA256Hex {
		t.Fatalf("lost immutable provenance/receipt: %+v", v)
	}
	if other, err := s.Chat().RetainedAttachmentVersions(ctx, retainedOtherOrg, u.ID); err != nil || len(other) != 0 {
		t.Fatalf("foreign inventory leaked: %+v %v", other, err)
	}
	seq, used, err := s.Chat().NextPoolReport(ctx, retainedOrg)
	if err != nil || used != a.SizeBytes {
		t.Fatalf("retention freed/doubled pool: %d %v", used, err)
	}
	usages, err := s.Chat().PoolUsages(ctx, time.Now().UnixMilli(), retainedOrg)
	if err != nil || len(usages) != 1 || usages[0].UsedBytes != used {
		t.Fatalf("reporter disagrees: %+v %v", usages, err)
	}
	if err := s.Chat().SetPoolGrant(ctx, retainedOrg, seq, used, used, time.Now().Add(time.Hour).UnixMilli()); err != nil {
		t.Fatal(err)
	}
	if _, err := replica.Chat().ReserveAttachmentQuota(ctx, retainedOrg, u.ID, 1, AttachmentQuotaLimits{Pool: true}, time.Minute); !errors.Is(err, ErrPoolFull) {
		t.Fatalf("retained bytes admitted new growth: %v", err)
	}
	// Retained files consume total storage, not the uploader's staged-file budget.
	if pending, err := s.Chat().SumPendingAttachmentBytesByUploader(ctx, retainedOrg, u.ID); err != nil || pending != 0 {
		t.Fatalf("retained file remained staged: %d %v", pending, err)
	}
}

// A retained file stays findable by erasure after its message and the account are gone, and
// erasure or purge (which erase every version first) clear its charge.
func TestRetainedVersionIsErasedAndPurged(t *testing.T) {
	t.Parallel()
	s, _, u, a := retainedFixture(t)
	ctx := context.Background()
	other := &User{ID: "other-member", Username: "other-member", OrgID: retainedOrg, SSOProvider: "kyidentity", SSOSubject: "other-subject", Role: "user", Status: "active"}
	if err := s.Users().CreateUser(ctx, other); err != nil {
		t.Fatal(err)
	}
	if err := s.Chat().AddRoomMember(ctx, &RoomMember{TenantID: retainedOrg, RoomID: a.RoomID, UserID: other.ID, Role: "member"}); err != nil {
		t.Fatal(err)
	}
	otherFile := *a
	otherFile.ID, otherFile.BlobKey, otherFile.UploaderID, otherFile.MessageID = "other-file", "other-key", other.ID, ""
	if err := s.Chat().CreateAttachment(ctx, &otherFile); err != nil {
		t.Fatal(err)
	}
	deleteRetainedMessage(t, s, a)
	if err := s.Chat().RememberErasedSubject(ctx, u.SSOSubject, retainedOrg); err != nil {
		t.Fatal(err)
	}
	if err := s.Chat().DeactivateForErasure(ctx, retainedOrg, u.ID); err != nil {
		t.Fatal(err)
	}
	refs, err := s.Chat().ErasureBlobs(ctx, retainedOrg, u.ID)
	if err != nil || len(refs) != 1 || refs[0].Key != a.BlobKey {
		t.Fatalf("deleted file lost erasure discovery: %+v %v", refs, err)
	}
	late, err := s.Chat().EraseUser(ctx, retainedOrg, u)
	if err != nil || len(late) != 1 || late[0].Key != a.BlobKey {
		t.Fatalf("retained cleanup was not queued: %+v %v", late, err)
	}
	if _, err := s.Users().GetUserByID(ctx, u.ID); !errors.Is(err, ErrNotFound) {
		t.Fatalf("account not erased: %v", err)
	}
	versions, err := s.Chat().RetainedAttachmentVersions(ctx, retainedOrg, u.ID)
	if err != nil || len(versions) != 1 || versions[0].UploaderSubject != u.SSOSubject {
		t.Fatalf("account deletion lost uploader provenance: %+v %v", versions, err)
	}
	if _, n, err := s.Audit().ListAuditRecords(ctx, 0, 10, "sso.user_erased"); err != nil || n != 0 {
		t.Fatalf("erasure completed before its objects were erased: %d %v", n, err)
	}
	// The caller has erased every version: the charge, the queue entry and the erasure end.
	if err := s.Chat().ClearPendingBlobDeletes(ctx, late); err != nil {
		t.Fatal(err)
	}
	if versions, err := s.Chat().RetainedAttachmentVersions(ctx, retainedOrg, u.ID); err != nil || len(versions) != 0 {
		t.Fatalf("erased file still charged: %+v %v", versions, err)
	}
	if _, n, err := s.Audit().ListAuditRecords(ctx, 0, 10, "sso.user_erased"); err != nil || n != 1 {
		t.Fatalf("erasure did not complete once: %d %v", n, err)
	}
	if got, err := s.Chat().GetAttachment(ctx, retainedOrg, otherFile.ID); err != nil || got.UploaderID != other.ID {
		t.Fatalf("other member content changed: %+v %v", got, err)
	}
	// Purge: the other member's posted file is retained, then the purge clears it with the org.
	om, _, err := s.Chat().CreateMessage(ctx, CreateMessageParams{TenantID: retainedOrg, RoomID: a.RoomID, SenderID: other.ID, Body: "f", Encoding: MessageEncodingPlainV1, AttachmentIDs: []string{otherFile.ID}})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := s.Chat().DeleteMessage(ctx, retainedOrg, a.RoomID, om.ID, other.ID, false); err != nil {
		t.Fatal(err)
	}
	if v, err := s.Chat().RetainedAttachmentVersions(ctx, retainedOrg, other.ID); err != nil || len(v) != 1 {
		t.Fatalf("other member's file not retained: %+v %v", v, err)
	}
	if _, err := s.Chat().ApplyTenantLifecycle(ctx, retainedOrg, TenantStatusDeleted, 1); err != nil {
		t.Fatal(err)
	}
	if err := s.Chat().PurgeTenantRows(ctx, retainedOrg); err != nil {
		t.Fatal(err)
	}
	if v, err := s.Chat().RetainedAttachmentVersions(ctx, retainedOrg, other.ID); err != nil || len(v) != 0 {
		t.Fatalf("purge kept a retained charge: %+v %v", v, err)
	}
	if err := s.Chat().MarkTenantPurged(ctx, retainedOrg); err != nil {
		t.Fatal(err)
	}
}

// insertRetained adds one retained version directly, with a chosen retention time.
func insertRetained(t *testing.T, s *SQLStore, key, version string, size, retainedAt int64) {
	t.Helper()
	if _, err := s.db.ExecContext(context.Background(), s.rebind(`INSERT INTO retained_attachment_versions
 (tenant_id,attachment_id,blob_key,version_id,uploader_id,uploader_provider,uploader_subject,size_bytes,sha256_hex,retained_at)
 VALUES (?,?,?,?,'original-uploader','kyidentity','immutable-original-subject',?,?,?)`), retainedOrg, "att-"+key, key, version, size, strings.Repeat("b", 64), retainedAt); err != nil {
		t.Fatal(err)
	}
}

func pendingKeys(t *testing.T, s *SQLStore) map[string]string {
	t.Helper()
	rows, err := s.db.QueryContext(context.Background(), `SELECT blob_key, user_id FROM pending_blob_deletes`)
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	out := map[string]string{}
	for rows.Next() {
		var k, u string
		if err := rows.Scan(&k, &u); err != nil {
			t.Fatal(err)
		}
		out[k] = u
	}
	return out
}

// backdateRetained moves every retained version of key to retainedAt.
func backdateRetained(t *testing.T, s *SQLStore, key string, retainedAt int64) {
	t.Helper()
	if _, err := s.db.ExecContext(context.Background(), s.rebind(`UPDATE retained_attachment_versions SET retained_at = ? WHERE blob_key = ?`), retainedAt, key); err != nil {
		t.Fatal(err)
	}
}

func poolUsed(t *testing.T, st Store) int64 {
	t.Helper()
	_, used, err := st.Chat().NextPoolReport(context.Background(), retainedOrg)
	if err != nil {
		t.Fatal(err)
	}
	return used
}

// Versions retained at or before the cutoff stop counting in the pool; younger ones stay. A key
// still found another way drops at once; any other key is queued for Erase in its uploader's
// name and keeps its rows until that Erase completes. Repeated or concurrent sweeps change
// nothing more.
func TestExpireRetainedVersions(t *testing.T) {
	t.Parallel()
	s, replica, u, a := retainedFixture(t)
	ctx := context.Background()
	deleteRetainedMessage(t, s, a) // "retained-key", 700 bytes, retained now
	cutoff := time.UnixMilli(time.Now().Add(-35 * 24 * time.Hour).UnixMilli())
	at := cutoff.UnixMilli()
	backdateRetained(t, s, a.BlobKey, at)                  // exactly the retention age
	insertRetained(t, s, "younger-key", "v1", 300, at+1)   // 1 ms short of it
	insertRetained(t, s, "shared-key", "old", 50, at-1000) // expired, but a younger version of
	insertRetained(t, s, "shared-key", "new", 60, at+1000) // the key keeps it findable
	insertRetained(t, s, "live-key", "old", 40, at-1000)   // expired, but a live row uses the key
	live := *a
	live.ID, live.BlobKey, live.MessageID, live.VersionID = "live-file", "live-key", "", "live-version"
	if err := s.Chat().CreateAttachment(ctx, &live); err != nil {
		t.Fatal(err)
	}
	if before := poolUsed(t, s); before != 700+300+50+60+40+live.SizeBytes {
		t.Fatalf("pool before: %d", before)
	}

	// Drops shared-key/old and live-key/old, queues retained-key.
	if dropped, queued, err := s.Chat().ExpireRetainedVersions(ctx, cutoff); err != nil || dropped != 2 || queued != 1 {
		t.Fatalf("dropped %d queued %d %v, want 2 and 1", dropped, queued, err)
	}
	if after := poolUsed(t, replica); after != 700+300+60+live.SizeBytes {
		t.Fatalf("pool after the sweep: %d", after)
	}
	if q := pendingKeys(t, s); len(q) != 1 || q[a.BlobKey] != u.ID {
		t.Fatalf("queued erases: %v", q)
	}

	// Idempotent, also from another connection at once.
	start := make(chan struct{})
	errs := make(chan error, 4)
	var wg sync.WaitGroup
	var serial sync.Mutex
	for i := range 4 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			<-start
			if s.driver != "postgres" {
				serial.Lock()
				defer serial.Unlock()
			}
			st := Store(s)
			if i%2 == 1 {
				st = replica
			}
			dropped, queued, err := st.Chat().ExpireRetainedVersions(ctx, cutoff)
			if err == nil && dropped+queued != 0 {
				err = errors.New("a repeated sweep expired more")
			}
			errs <- err
		}()
	}
	close(start)
	wg.Wait()
	close(errs)
	for err := range errs {
		if err != nil {
			t.Fatal(err)
		}
	}
	if q := pendingKeys(t, s); len(q) != 1 {
		t.Fatalf("repeat sweeps queued more: %v", q)
	}

	// The queued erase is an attributed entry (never leased); its completion ends the charge.
	due, err := s.Chat().DuePendingBlobDeletes(ctx, 10, time.Now(), time.Minute)
	if err != nil || len(due) != 1 || due[0].Key != a.BlobKey {
		t.Fatalf("queued erase not due: %+v %v", due, err)
	}
	if err := s.Chat().ClearPendingBlobDeletes(ctx, due); err != nil {
		t.Fatal(err)
	}
	if q := pendingKeys(t, s); len(q) != 0 {
		t.Fatalf("cleanup left: %v", q)
	}
	if used := poolUsed(t, s); used != 300+60+live.SizeBytes {
		t.Fatalf("pool after the erase: %d", used)
	}
	versions, err := s.Chat().RetainedAttachmentVersions(ctx, retainedOrg, u.ID)
	if err != nil {
		t.Fatal(err)
	}
	left := map[string]bool{}
	for _, v := range versions {
		left[v.BlobKey+"/"+v.VersionID] = true
	}
	if len(left) != 2 || !left["younger-key/v1"] || !left["shared-key/new"] {
		t.Fatalf("wrong versions kept: %v", left)
	}
}

// An expired version whose Erase has not succeeded keeps its uploader's provenance, so that
// person's erasure still finds the object and does not complete until the object is gone.
func TestExpiredVersionStaysErasableUntilErased(t *testing.T) {
	t.Parallel()
	s, _, u, a := retainedFixture(t)
	ctx := context.Background()
	deleteRetainedMessage(t, s, a)
	cutoff := time.Now().Add(-35 * 24 * time.Hour)
	backdateRetained(t, s, a.BlobKey, cutoff.UnixMilli()-1)
	if dropped, queued, err := s.Chat().ExpireRetainedVersions(ctx, cutoff); err != nil || dropped != 0 || queued != 1 {
		t.Fatalf("dropped %d queued %d %v", dropped, queued, err)
	}
	// The sweep's Erase fails: nothing is cleared. Then the uploader is erased.
	if err := s.Chat().RememberErasedSubject(ctx, u.SSOSubject, retainedOrg); err != nil {
		t.Fatal(err)
	}
	if err := s.Chat().DeactivateForErasure(ctx, retainedOrg, u.ID); err != nil {
		t.Fatal(err)
	}
	refs, err := s.Chat().ErasureBlobs(ctx, retainedOrg, u.ID)
	if err != nil || !slices.ContainsFunc(refs, func(r BlobRef) bool { return r.Key == a.BlobKey }) {
		t.Fatalf("erasure lost the expired object: %+v %v", refs, err)
	}
	late, err := s.Chat().EraseUser(ctx, retainedOrg, u)
	if err != nil {
		t.Fatal(err)
	}
	if _, n, err := s.Audit().ListAuditRecords(ctx, 0, 10, "sso.user_erased"); err != nil || n != 0 {
		t.Fatalf("erasure completed while the object may remain: %d %v", n, err)
	}
	if err := s.Chat().ClearPendingBlobDeletes(ctx, append(refs, late...)); err != nil {
		t.Fatal(err)
	}
	if _, n, err := s.Audit().ListAuditRecords(ctx, 0, 10, "sso.user_erased"); err != nil || n != 1 {
		t.Fatalf("erasure did not complete once the object was erased: %d %v", n, err)
	}
	if v, err := s.Chat().RetainedAttachmentVersions(ctx, retainedOrg, u.ID); err != nil || len(v) != 0 {
		t.Fatalf("erased object still charged: %+v %v", v, err)
	}
}
