package store

import (
	"testing"
	"time"
)

// An org is open for export only on its current snapshot's word: a newer lifecycle event, a newer
// snapshot (also one stored by a replica that does not know the column), a deletion and another
// cell close it. GetTenant and the statement that fences a new session agree on every step.
func TestExportOpenFollowsTheCurrentSnapshot(t *testing.T) {
	t.Parallel()
	f, _ := newMultiRingFix(t, "usr_a")
	apply := func(e TenantDirectoryEntry) {
		t.Helper()
		e.TenantID, e.Enabled, e.Valid = "org-a", true, true
		f.must(f.s.Chat().ApplyTenantDirectory(f.ctx, e))
	}
	n := 0
	expect := func(step string, want bool) {
		t.Helper()
		tenant, err := f.s.Chat().GetTenant(f.ctx, "org-a")
		f.must(err)
		if tenant.ExportOpen != want {
			t.Errorf("%s: open for export = %v, want %v", step, tenant.ExportOpen, want)
		}
		n++
		tok := ExportSessionPrefix + string(rune('a'+n))
		err = f.s.Sessions().CreateSession(f.ctx, &Session{TokenHash: tok, UserID: "usr_a", ExpiresAt: time.Now().Add(time.Hour), SSOSession: SSOSession{ExportOnly: true}}, "")
		if (err == nil) != want {
			t.Errorf("%s: export-only session: %v, want one: %v", step, err, want)
		}
		if err == nil {
			if got, err := f.s.Sessions().GetSession(f.ctx, tok); err != nil || !got.ExportOnly {
				t.Errorf("%s: stored session %+v %v", step, got, err)
			}
		}
	}
	expect("active", false)
	apply(TenantDirectoryEntry{Revision: 20, Status: TenantStatusSuspended})
	expect("suspended", false)
	apply(TenantDirectoryEntry{Revision: 20, Status: TenantStatusSuspended, Export: true})
	expect("the same snapshot, first read by this version", true)
	if err := f.s.Sessions().CreateSession(f.ctx, &Session{TokenHash: "full", UserID: "usr_a", ExpiresAt: time.Now().Add(time.Hour)}, ""); err == nil {
		t.Error("a full session was issued while only the export is open")
	}
	for _, sess := range []Session{{TokenHash: "plain", SSOSession: SSOSession{ExportOnly: true}}, {TokenHash: ExportSessionPrefix + "full"}} {
		sess.UserID, sess.ExpiresAt = "usr_a", time.Now().Add(time.Hour)
		if err := f.s.Sessions().CreateSession(f.ctx, &sess, ""); err == nil {
			t.Errorf("a session was stored under a hash of the other form: %+v", sess)
		}
	}
	if _, err := f.s.Chat().ApplyTenantLifecycle(f.ctx, "org-a", TenantStatusSuspended, 21); err != nil {
		t.Fatal(err)
	}
	expect("a newer lifecycle event", false)
	apply(TenantDirectoryEntry{Revision: 21, Status: TenantStatusSuspended, Export: true})
	expect("its snapshot", true)
	f.exec(`UPDATE tenant_directory SET revision = 22 WHERE tenant_id = 'org-a'`)
	expect("a newer snapshot stored by an older version", false)
	apply(TenantDirectoryEntry{Revision: 23, Status: TenantStatusSuspended, Export: true})
	f.must(f.s.Chat().SetServedCells(f.ctx, []string{"elsewhere"}))
	expect("an org of another cell", false)
	f.exec(`DELETE FROM served_cells`)
	expect("served here again", true)
	apply(TenantDirectoryEntry{Revision: 24, Status: TenantStatusSuspended})
	expect("no longer allowed", false)
	apply(TenantDirectoryEntry{Revision: 25, Status: TenantStatusDeleted, Export: true})
	expect("deleted", false)
	f.exec(`UPDATE tenant_directory SET export_revision = revision WHERE tenant_id = 'org-a'`)
	expect("deleted, whatever the snapshot says", false)
}
