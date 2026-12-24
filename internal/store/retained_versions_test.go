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
	if err := s.Chat().SetPoolGrant(ctx, retainedOrg, seq, used, used, time.Now().Add(10*time.Minute).UnixMilli()); err != nil {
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

// A deletion moves a file's bytes from the live rows to the retained ones without the quota lock.
// Admission counts them once also when it commits while admission reads the usage.
func TestQuotaAdmissionCountsAFileDeletedMeanwhile(t *testing.T) {
	t.Parallel()
	s, _, u, a := retainedFixture(t)
	if s.driver != "postgres" {
		t.Skip("PostgreSQL only: SQLite has one writer")
	}
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = tx.Rollback() }()
	if _, err := tx.ExecContext(ctx, `LOCK TABLE attachments IN ACCESS EXCLUSIVE MODE`); err != nil {
		t.Fatal(err)
	}
	admitted := make(chan error, 1)
	go func() {
		_, err := s.chat.ReserveAttachmentQuota(ctx, retainedOrg, u.ID, 1, AttachmentQuotaLimits{MaxTotalBytes: a.SizeBytes}, time.Minute)
		admitted <- err
	}()
	for waiting := false; !waiting; time.Sleep(10 * time.Millisecond) { // until admission reaches the live rows
		if err := tx.QueryRowContext(ctx, `SELECT EXISTS (SELECT 1 FROM pg_locks WHERE relation = 'attachments'::regclass AND NOT granted)`).Scan(&waiting); err != nil {
			t.Fatal(err)
		}
	}
	if err := s.chat.retainVersionsTx(ctx, tx, `a.id = ?`, a.ID); err != nil {
		t.Fatal(err)
	}
	if _, err := tx.ExecContext(ctx, `DELETE FROM attachments WHERE id = $1`, a.ID); err != nil {
		t.Fatal(err)
	}
	if err := tx.Commit(); err != nil {
		t.Fatal(err)
	}
	if err := <-admitted; !errors.Is(err, ErrAttachmentTenantQuotaExceeded) {
		t.Fatalf("one more byte in a full org = %v, want ErrAttachmentTenantQuotaExceeded", err)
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
	if err := s.Chat().AddRoomMember(ctx, &RoomMember{TenantID: retainedOrg, RoomID: a.RoomID, UserID: other.ID, Role: "member"}, ""); err != nil {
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
	if err := s.Chat().CompleteTenantRevocation(ctx, retainedOrg, true); err != nil { // its sessions have ended
		t.Fatal(err)
	}
	if err := s.Chat().PurgeTenantRows(ctx, retainedOrg); err != nil {
		t.Fatal(err)
	}
	// The charge outlives the row purge; the last step, after the caller confirmed the prefix
	// empty, drops it.
	if v, err := s.Chat().RetainedAttachmentVersions(ctx, retainedOrg, other.ID); err != nil || len(v) != 1 {
		t.Fatalf("row purge dropped a retained charge before its objects went: %+v %v", v, err)
	}
	if err := s.Chat().MarkTenantPurged(ctx, retainedOrg); err != nil {
		t.Fatal(err)
	}
	if v, err := s.Chat().RetainedAttachmentVersions(ctx, retainedOrg, other.ID); err != nil || len(v) != 0 {
		t.Fatalf("purge kept a retained charge: %+v %v", v, err)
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

// Eligibility is inclusive at the retention age, excludes recently checked rows, reports a live
// row under the key, and is bounded. Releasing lowers the pool by exactly the released bytes;
// stamping keeps the charge and defers the next check. Repeated or concurrent records change
// nothing more.
func TestRetainedVersionChecks(t *testing.T) {
	t.Parallel()
	s, replica, u, a := retainedFixture(t)
	ctx := context.Background()
	deleteRetainedMessage(t, s, a) // "retained-key", 700 bytes
	now := time.UnixMilli(time.Now().UnixMilli())
	cutoff := now.Add(-35 * 24 * time.Hour)
	at := cutoff.UnixMilli()
	backdateRetained(t, s, a.BlobKey, at)                // exactly the retention age
	insertRetained(t, s, "younger-key", "v1", 300, at+1) // 1 ms short of it
	insertRetained(t, s, "live-key", "old", 40, at-1000) // eligible; a live row uses the key
	live := *a
	live.ID, live.BlobKey, live.MessageID, live.VersionID = "live-file", "live-key", "", "live-version"
	if err := s.Chat().CreateAttachment(ctx, &live); err != nil {
		t.Fatal(err)
	}
	if used := poolUsed(t, s); used != 700+300+40+live.SizeBytes {
		t.Fatalf("pool before: %d", used)
	}
	recheck := now.Add(-6 * time.Hour)
	due, err := replica.Chat().DueRetainedVersions(ctx, cutoff, recheck, 10)
	if err != nil {
		t.Fatal(err)
	}
	byKey := map[string]RetainedVersionRef{}
	for _, d := range due {
		byKey[d.BlobKey] = d
	}
	if len(due) != 2 || byKey[a.BlobKey].VersionID != retainedVersion || byKey[a.BlobKey].Referenced || !byKey["live-key"].Referenced {
		t.Fatalf("due: %+v", due)
	}
	if one, err := s.Chat().DueRetainedVersions(ctx, cutoff, recheck, 1); err != nil || len(one) != 1 {
		t.Fatalf("limit ignored: %+v %v", one, err)
	}
	if used := poolUsed(t, s); used != 700+300+40+live.SizeBytes {
		t.Fatalf("listing changed the pool: %d", used)
	}

	// The bucket confirmed retained-key gone; live-key was checked and kept.
	release := []RetainedVersionRef{byKey[a.BlobKey]}
	keep := []RetainedVersionRef{byKey["live-key"]}
	start := make(chan struct{})
	errs := make(chan error, 4)
	var wg sync.WaitGroup
	var serial sync.Mutex
	var releasedTotal int
	var tally sync.Mutex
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
			n, err := st.Chat().RecordRetainedVersionChecks(ctx, release, keep, now)
			tally.Lock()
			releasedTotal += n
			tally.Unlock()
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
	if releasedTotal != 1 { // counts are committed changes: one charge, released once
		t.Fatalf("concurrent records released %d charges, want 1", releasedTotal)
	}
	if used := poolUsed(t, replica); used != 300+40+live.SizeBytes {
		t.Fatalf("pool after release: %d", used)
	}
	if usages, err := s.Chat().PoolUsages(ctx, time.Now().UnixMilli(), retainedOrg); err != nil || len(usages) != 1 || usages[0].UsedBytes != 300+40+live.SizeBytes {
		t.Fatalf("reporter disagrees: %+v %v", usages, err)
	}
	// Checked rows wait for the recheck interval, then come back.
	if again, err := s.Chat().DueRetainedVersions(ctx, cutoff, recheck, 10); err != nil || len(again) != 0 {
		t.Fatalf("checked row due again at once: %+v %v", again, err)
	}
	if later, err := s.Chat().DueRetainedVersions(ctx, cutoff, now, 10); err != nil || len(later) != 1 || later[0].BlobKey != "live-key" {
		t.Fatalf("checked row not due after the interval: %+v %v", later, err)
	}
	if pending := pendingKeys(t, s); len(pending) != 0 {
		t.Fatalf("checks queued erasure work: %v", pending)
	}
	if v, err := s.Chat().RetainedAttachmentVersions(ctx, retainedOrg, u.ID); err != nil || len(v) != 2 {
		t.Fatalf("wrong versions kept: %+v %v", v, err)
	}
}

// A version whose release is not confirmed keeps its uploader's provenance, so that person's
// erasure still finds the object and does not complete until it is erased.
func TestUnreleasedVersionStaysErasable(t *testing.T) {
	t.Parallel()
	s, _, u, a := retainedFixture(t)
	ctx := context.Background()
	deleteRetainedMessage(t, s, a)
	now := time.Now()
	backdateRetained(t, s, a.BlobKey, now.Add(-36*24*time.Hour).UnixMilli())
	due, err := s.Chat().DueRetainedVersions(ctx, now.Add(-35*24*time.Hour), now, 10)
	if err != nil || len(due) != 1 {
		t.Fatalf("due: %+v %v", due, err)
	}
	if _, err := s.Chat().RecordRetainedVersionChecks(ctx, nil, due, now); err != nil { // e.g. the read failed
		t.Fatal(err)
	}
	if err := s.Chat().RememberErasedSubject(ctx, u.SSOSubject, retainedOrg); err != nil {
		t.Fatal(err)
	}
	if err := s.Chat().DeactivateForErasure(ctx, retainedOrg, u.ID); err != nil {
		t.Fatal(err)
	}
	refs, err := s.Chat().ErasureBlobs(ctx, retainedOrg, u.ID)
	if err != nil || !slices.ContainsFunc(refs, func(r BlobRef) bool { return r.Key == a.BlobKey }) {
		t.Fatalf("erasure lost the object: %+v %v", refs, err)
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
}

// An upload publishes only after AdmitUpload: once its person (or bot) is being erased, or its
// reservation is gone, it is refused before writing anything; before that, its intent is queued
// with its uploader in the same transaction, so the erasure waits for the blob.
func TestAdmitUploadSerializesWithErasure(t *testing.T) {
	t.Parallel()
	s, _, u, _ := retainedFixture(t)
	ctx := context.Background()
	bot := &User{ID: "uploader-bot", Username: "uploader-bot", OrgID: retainedOrg, SSOProvider: "bot", Role: "bot", Status: "active"}
	if err := s.Users().CreateUser(ctx, bot); err != nil {
		t.Fatal(err)
	}
	if err := s.Agents().CreateAgent(ctx, &Agent{ID: "agt_uploader", UserID: bot.ID, Username: bot.Username, DisplayName: "Uploader", OwnerUserID: u.ID, TokenHash: "uploader-hash", TokenState: AgentTokenActive, CreatedBy: "admin"}); err != nil {
		t.Fatal(err)
	}
	reserve := func(uploader string) string {
		t.Helper()
		r, err := s.Chat().ReserveAttachmentQuota(ctx, retainedOrg, uploader, 10, AttachmentQuotaLimits{}, time.Minute)
		if err != nil {
			t.Fatal(err)
		}
		return r.ID
	}
	early := reserve(u.ID)
	if err := s.Chat().AdmitUpload(ctx, retainedOrg, early, "att_admitted_early", u.ID, true, time.Now().Add(time.Minute).UnixMilli()); err != nil {
		t.Fatal(err)
	}
	lateHuman, lateBot := reserve(u.ID), reserve(bot.ID)
	if err := s.Chat().DeactivateForErasure(ctx, retainedOrg, u.ID); err != nil {
		t.Fatal(err)
	}
	for uploader, res := range map[string]string{u.ID: lateHuman, bot.ID: lateBot} {
		if err := s.Chat().AdmitUpload(ctx, retainedOrg, res, "att_late_"+uploader, uploader, true, time.Now().Add(time.Minute).UnixMilli()); !errors.Is(err, ErrForbidden) {
			t.Fatalf("%s admitted after its erasure began: %v", uploader, err)
		}
	}
	if _, err := s.Chat().EraseUser(ctx, retainedOrg, u); err != nil {
		t.Fatal(err)
	}
	if err := s.Chat().ClearPendingBlobDeletes(ctx, nil); err != nil {
		t.Fatal(err)
	}
	if _, n, err := s.Audit().ListAuditRecords(ctx, 0, 10, "sso.user_erased"); err != nil || n != 0 {
		t.Fatalf("erasure completed with an admitted upload's intent queued: %d %v", n, err)
	}
	// Single mode keeps admitting on the reservation alone.
	single := reserve(u.ID)
	if err := s.Chat().AdmitUpload(ctx, retainedOrg, single, "att_single", u.ID, false, time.Now().UnixMilli()); err != nil {
		t.Fatalf("reservation-only admission: %v", err)
	}
}

// A queued delete whose uploader is unknown (from before migration 83, or an older replica)
// blocks every erasure completion in its org until it is confirmed gone.
func TestUnknownUploaderBlocksErasureCompletion(t *testing.T) {
	t.Parallel()
	s, _, u, a := retainedFixture(t)
	ctx := context.Background()
	if _, err := s.db.ExecContext(ctx, s.rebind(`INSERT INTO pending_blob_deletes (tenant_id, blob_key, user_id, uploader_id) VALUES (?, 'legacy-key', '', '')`), retainedOrg); err != nil {
		t.Fatal(err)
	}
	if err := s.Chat().DeactivateForErasure(ctx, retainedOrg, u.ID); err != nil {
		t.Fatal(err)
	}
	if _, err := s.Chat().EraseUser(ctx, retainedOrg, u); err != nil {
		t.Fatal(err)
	}
	if err := s.Chat().ClearPendingBlobDeletes(ctx, nil); err != nil {
		t.Fatal(err)
	}
	// The person's own file is confirmed gone; only the unknown entry remains.
	if err := s.Chat().ClearPendingBlobDeletes(ctx, []BlobRef{{TenantID: retainedOrg, Key: a.BlobKey}}); err != nil {
		t.Fatal(err)
	}
	if _, n, _ := s.Audit().ListAuditRecords(ctx, 0, 10, "sso.user_erased"); n != 0 {
		t.Fatal("erasure completed with a queued delete of unknown uploader in its org")
	}
	if err := s.Chat().ClearPendingBlobDeletes(ctx, []BlobRef{{TenantID: retainedOrg, Key: "legacy-key"}}); err != nil {
		t.Fatal(err)
	}
	if _, n, _ := s.Audit().ListAuditRecords(ctx, 0, 10, "sso.user_erased"); n != 1 {
		t.Fatal("erasure not completed once the unknown entry was confirmed gone")
	}
}
