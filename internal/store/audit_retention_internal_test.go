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
	// A whole batch written with a clock that was ahead does not keep an older row behind it.
	if _, err := s.db.ExecContext(ctx, s.rebind(`INSERT INTO audit_records (action, created_at)
 WITH RECURSIVE n(i) AS (SELECT 1 UNION ALL SELECT i+1 FROM n WHERE i < ?) SELECT 'test.ahead', CAST(? AS `+map[bool]string{true: "TIMESTAMPTZ", false: "TEXT"}[s.driver == "postgres"]+`) FROM n`),
		AuditPruneBatch, time.Now().UTC().AddDate(1, 0, 0)); err != nil {
		t.Fatal(err)
	}
	if err := s.Audit().LogAudit(ctx, &AuditRecord{Action: "test", Resource: "behind", CreatedAt: old}); err != nil {
		t.Fatal(err)
	}
	if n, err := s.Audit().PruneAudit(ctx, limit); err != nil || n != 1 {
		t.Fatalf("pruned %d rows behind a full batch: %v, want 1", n, err)
	}
	if left := auditLeft(t, s); slices.Contains(left, "test  behind") || len(left) != AuditPruneBatch+2 {
		t.Fatalf("%d rows left", len(left))
	}
}
