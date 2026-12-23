package store

import (
	"context"
	"slices"
	"testing"
	"time"

	"github.com/Busnes-app/ky_server_base/internal/testdb"
)

func auditTestStore(t *testing.T) *SQLStore {
	t.Helper()
	opened, err := Open(context.Background(), testdb.Config(t))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = opened.Close() })
	return opened.(*SQLStore)
}

// auditLeft lists who and what the remaining audit rows name, oldest first.
func auditLeft(t *testing.T, s *SQLStore) []string {
	t.Helper()
	recs, _, err := s.Audit().ListAuditRecords(context.Background(), 0, 5000)
	if err != nil {
		t.Fatal(err)
	}
	var left []string
	for _, r := range recs {
		left = append(left, r.Action+" "+r.UserID+" "+r.Resource)
	}
	slices.Reverse(left)
	return left
}

// An org's audit rows go with its data: those of its members, erased members and bots, and those
// that name them or the org. Another org's stay, and so does the record of the purge.
func TestOrgPurgeDeletesItsAuditRows(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	s := auditTestStore(t)
	const target = "00000000-0000-4000-8000-0000000000e1"
	const other = "00000000-0000-4000-8000-0000000000e2"
	var kept []string
	for _, org := range []string{target, other} {
		if _, err := s.Chat().EnsureTenant(ctx, org); err != nil {
			t.Fatal(err)
		}
		for _, id := range []string{"member", "bot"} {
			if err := s.Users().CreateUser(ctx, &User{ID: id + org, Username: id + org, Role: "user", Status: "active", OrgID: org}); err != nil {
				t.Fatal(err)
			}
		}
		for _, q := range []struct {
			sql  string
			args []any
		}{
			{`INSERT INTO agents(id,user_id,username,owner_user_id,token_state,created_by,created_at) VALUES (?,?,?,?,'active','x',?)`, []any{"agt" + org, "bot" + org, "bot" + org, "member" + org, time.Now()}},
			{`INSERT INTO user_subjects(provider,subject,user_id,org_id) VALUES ('kyidentity',?,?,?)`, []any{"sub" + org, "member" + org, org}},
			{`INSERT INTO user_erasure_actors(owner_user_id,tenant_id,user_id) VALUES (?,?,?)`, []any{"erased" + org, org, "erased" + org}},
		} {
			if _, err := s.db.ExecContext(ctx, s.rebind(q.sql), q.args...); err != nil {
				t.Fatal(err)
			}
		}
		for _, r := range []AuditRecord{
			{UserID: "member" + org, Resource: "session"},
			{UserID: "bot" + org, Resource: "x"},
			{UserID: "erased" + org, Resource: "session"},
			{UserID: "system", Resource: "sub" + org},
			{UserID: "system", Resource: "agt" + org},
			{UserID: "staff", Resource: "member" + org},
			{Resource: "user:erased" + org},
			{Resource: "tenant:" + org},
		} {
			r.Action, r.CreatedAt = "test", time.Now()
			if err := s.Audit().LogAudit(ctx, &r); err != nil {
				t.Fatal(err)
			}
			if org == other {
				kept = append(kept, "test "+r.UserID+" "+r.Resource)
			}
		}
	}
	if err := s.Audit().LogAudit(ctx, &AuditRecord{UserID: "staff", Action: "test", Resource: "session"}); err != nil {
		t.Fatal(err)
	}
	kept = append(kept, "test staff session", "tenancy.org_purged  tenant:"+target)

	if _, err := s.Chat().ApplyTenantLifecycle(ctx, target, TenantStatusDeleted, 1); err != nil {
		t.Fatal(err)
	}
	if err := s.Chat().CompleteTenantRevocation(ctx, target, true); err != nil {
		t.Fatal(err)
	}
	if err := s.Chat().PurgeTenantRows(ctx, target); err != nil {
		t.Fatal(err)
	}
	// One more refused sign-in before the purge is done.
	if err := s.Audit().LogAudit(ctx, &AuditRecord{Action: "test", Resource: "tenant:" + target}); err != nil {
		t.Fatal(err)
	}
	if err := s.Chat().MarkTenantPurged(ctx, target); err != nil {
		t.Fatal(err)
	}
	if left := auditLeft(t, s); !slices.Equal(left, kept) {
		t.Fatalf("audit rows after the purge:\n%q\nwant\n%q", left, kept)
	}
}

func TestPruneAudit(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	s := auditTestStore(t)
	if _, err := s.db.ExecContext(ctx, `DELETE FROM audit_records`); err != nil {
		t.Fatal(err)
	}
	limit := time.Now().UTC().Add(-24 * time.Hour)
	old, recent := limit.Add(-time.Minute), limit.Add(time.Minute)
	for _, r := range []AuditRecord{
		{Action: "admin.backup_run", Resource: "first", CreatedAt: old},
		{Action: "test", Resource: "old", CreatedAt: old},
		{Action: "admin.backup_run", Resource: "last", CreatedAt: old},
		{Action: "test", Resource: "recent", CreatedAt: recent},
	} {
		if err := s.Audit().LogAudit(ctx, &r); err != nil {
			t.Fatal(err)
		}
	}
	if n, err := s.Audit().PruneAudit(ctx, limit); err != nil || n != 2 {
		t.Fatalf("pruned %d rows: %v, want 2", n, err)
	}
	// The console still knows when the last backup ran.
	if left, want := auditLeft(t, s), []string{"admin.backup_run  last", "test  recent"}; !slices.Equal(left, want) {
		t.Fatalf("left %q, want %q", left, want)
	}
	if n, err := s.Audit().PruneAudit(ctx, limit); err != nil || n != 0 {
		t.Fatalf("pruned %d more rows: %v", n, err)
	}
}
