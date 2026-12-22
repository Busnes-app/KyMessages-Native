package store

import (
	"context"
	"testing"
	"time"

	"github.com/Busnes-app/ky_server_base/internal/testdb"
)

// An upload holds its org's quota lock from reading the pool ceiling to its commit. A grant that
// lowers the ceiling meanwhile must wait for that commit, or the upload commits above it.
func TestPoolGrantWaitsForAnUploadInFlight(t *testing.T) {
	t.Parallel()
	cfg := testdb.Config(t)
	if cfg.Driver != "postgres" {
		t.Skip("PostgreSQL only: SQLite's one writer already orders them")
	}
	ctx := context.Background()
	opened, err := Open(ctx, cfg)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { opened.Close() })
	s := opened.(*SQLStore)
	c := s.chat
	const uploading, other = "00000000-0000-4000-8000-0000000000e2", "00000000-0000-4000-8000-0000000000e1"
	for _, org := range []string{uploading, other} {
		if _, err := c.EnsureTenant(ctx, org); err != nil {
			t.Fatal(err)
		}
		if err := c.ApplyTenantDirectory(ctx, TenantDirectoryEntry{TenantID: org, Status: TenantStatusActive, Enabled: true, Valid: true}); err != nil {
			t.Fatal(err)
		}
	}
	numbered, _, err := c.NextPoolReports(ctx, []string{uploading, other})
	if err != nil || len(numbered) != 2 {
		t.Fatalf("numbered %v %v", numbered, err)
	}
	expires := time.Now().Add(time.Hour).UnixMilli()
	grants := func(ceiling int64) []PoolGrant {
		var g []PoolGrant
		for _, n := range numbered {
			g = append(g, PoolGrant{TenantID: n.TenantID, Seq: n.Seq, CeilingBytes: ceiling, ExpiresAtMs: expires})
		}
		return g
	}
	if err := c.SetPoolGrants(ctx, grants(1000)); err != nil {
		t.Fatal(err)
	}

	// The upload's own first steps: its quota lock, then the ceiling it admits against.
	upload, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = upload.Rollback() }()
	if err := c.lockAttachmentQuotaTx(ctx, upload, uploading); err != nil {
		t.Fatal(err)
	}
	var uploadPID int
	if err := upload.QueryRowContext(ctx, `SELECT pg_backend_pid()`).Scan(&uploadPID); err != nil {
		t.Fatal(err)
	}
	if ceiling, err := c.poolCeilingTx(ctx, upload, uploading, time.Now().UnixMilli()); err != nil || ceiling != 1000 {
		t.Fatalf("ceiling %d %v", ceiling, err)
	}

	granted := make(chan error, 1)
	go func() { granted <- c.SetPoolGrants(ctx, grants(100)) }()
	deadline := time.Now().Add(10 * time.Second)
	for waiting := false; !waiting; {
		select {
		case err := <-granted:
			t.Fatalf("a lower ceiling landed while an upload admitted under the old one was in flight (%v)", err)
		case <-time.After(20 * time.Millisecond):
		}
		if time.Now().After(deadline) {
			t.Fatal("the grant neither waited for the upload nor finished")
		}
		if err := s.db.QueryRowContext(ctx, `SELECT EXISTS (SELECT 1 FROM pg_stat_activity WHERE $1 = ANY (pg_blocking_pids(pid)))`, uploadPID).Scan(&waiting); err != nil {
			t.Fatal(err)
		}
	}
	if err := upload.Commit(); err != nil {
		t.Fatal(err)
	}
	select {
	case err := <-granted:
		if err != nil {
			t.Fatal(err)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("the grant did not finish after the upload committed")
	}
	for _, org := range []string{uploading, other} {
		u, err := c.PoolUsages(ctx, time.Now().UnixMilli(), org)
		if err != nil || len(u) != 1 || u[0].CeilingBytes == nil || *u[0].CeilingBytes != 100 {
			t.Fatalf("%s after the grant: %+v %v", org, u, err)
		}
	}
}
