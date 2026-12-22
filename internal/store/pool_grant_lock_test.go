package store

import (
	"context"
	"testing"
	"time"

	"github.com/Busnes-app/ky_server_base/internal/testdb"
)

// An upload holds its org's quota lock from reading the pool ceiling to its commit, so a lower
// ceiling is stored only under that lock. A batch of grants never waits for one busy org: the
// others are stored at once, a raise needs no lock at all, and the busy org's lower ceiling is
// returned to be installed later, never stored under an upload admitted under the old one.
func TestPoolGrantsDoNotWaitForABusyOrg(t *testing.T) {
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
	const (
		held      = "00000000-0000-4000-8000-0000000000e1" // lowered while an upload is in flight
		lowered   = "00000000-0000-4000-8000-0000000000e2"
		withdrawn = "00000000-0000-4000-8000-0000000000e3" // unknown to KyIdentity: ceiling 0
		raised    = "00000000-0000-4000-8000-0000000000e4" // raised while an upload is in flight
	)
	orgs := []string{held, lowered, withdrawn, raised}
	for _, org := range orgs {
		if _, err := c.EnsureTenant(ctx, org); err != nil {
			t.Fatal(err)
		}
		if err := c.ApplyTenantDirectory(ctx, TenantDirectoryEntry{TenantID: org, Status: TenantStatusActive, Enabled: true, Valid: true}); err != nil {
			t.Fatal(err)
		}
	}
	expires := time.Now().Add(time.Hour).UnixMilli()
	seqs := map[string]int64{}
	number := func(ids ...string) {
		t.Helper()
		numbered, _, err := c.NextPoolReports(ctx, ids)
		if err != nil || len(numbered) != len(ids) {
			t.Fatalf("numbered %v %v", numbered, err)
		}
		for _, n := range numbered {
			seqs[n.TenantID] = n.Seq
		}
	}
	grant := func(org string, ceiling int64) PoolGrant {
		return PoolGrant{TenantID: org, Seq: seqs[org], CeilingBytes: ceiling, ExpiresAtMs: expires}
	}
	ceiling := func(org string) int64 {
		t.Helper()
		u, err := c.PoolUsages(ctx, time.Now().UnixMilli(), org)
		if err != nil || len(u) != 1 || u[0].CeilingBytes == nil {
			t.Fatalf("%s: %+v %v", org, u, err)
		}
		return *u[0].CeilingBytes
	}
	number(orgs...)
	var first []PoolGrant
	for _, org := range orgs {
		first = append(first, grant(org, 1000))
	}
	if busy, err := c.SetPoolGrants(ctx, first); err != nil || len(busy) != 0 {
		t.Fatalf("first grants: busy %v %v", busy, err)
	}

	// Uploads in flight in two orgs: each holds its quota lock and admitted under ceiling 1000.
	// Neither lock is let go before the grants below return (at most 10 s).
	uploads := map[string]interface {
		Commit() error
		Rollback() error
	}{}
	for _, org := range []string{held, raised} {
		upload, err := s.db.BeginTx(ctx, nil)
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = upload.Rollback() })
		time.AfterFunc(10*time.Second, func() { _ = upload.Rollback() })
		if err := c.lockAttachmentQuotaTx(ctx, upload, org); err != nil {
			t.Fatal(err)
		}
		if got, err := c.poolCeilingTx(ctx, upload, org, time.Now().UnixMilli()); err != nil || got != 1000 {
			t.Fatalf("%s admitted under %d %v", org, got, err)
		}
		uploads[org] = upload
	}

	number(orgs...)
	start := time.Now()
	busy, err := c.SetPoolGrants(ctx, []PoolGrant{grant(held, 100), grant(lowered, 100), grant(withdrawn, 0), grant(raised, 2000)})
	if took := time.Since(start); took > time.Second {
		t.Fatalf("the grants waited %v for an org's upload", took)
	}
	if err != nil {
		t.Fatal(err)
	}
	if len(busy) != 1 || busy[0] != grant(held, 100) {
		t.Fatalf("busy %+v, want only the held org's lower grant", busy)
	}
	for org, want := range map[string]int64{held: 1000, lowered: 100, withdrawn: 0, raised: 2000} {
		if got := ceiling(org); got != want {
			t.Fatalf("%s ceiling %d, want %d", org, got, want)
		}
	}
	// The other orgs' uploads go on at once, under their new ceilings.
	for org, want := range map[string]int64{lowered: 100, withdrawn: 0} {
		upload, err := s.db.BeginTx(ctx, nil)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := upload.ExecContext(ctx, `SET LOCAL lock_timeout = 1000`); err != nil {
			t.Fatal(err)
		}
		if err := c.lockAttachmentQuotaTx(ctx, upload, org); err != nil {
			t.Fatalf("%s upload: %v", org, err)
		}
		if got, err := c.poolCeilingTx(ctx, upload, org, time.Now().UnixMilli()); err != nil || got != want {
			t.Fatalf("%s upload admitted under %d %v", org, got, err)
		}
		if err := upload.Commit(); err != nil {
			t.Fatal(err)
		}
	}

	// Once the upload commits, the held lower ceiling lands.
	if err := uploads[held].Commit(); err != nil {
		t.Fatal(err)
	}
	if again, err := c.SetPoolGrants(ctx, busy); err != nil || len(again) != 0 {
		t.Fatalf("held grant again: busy %v %v", again, err)
	}
	if got := ceiling(held); got != 100 {
		t.Fatalf("held ceiling %d after the upload, want 100", got)
	}

	// A held grant a later report superseded is dropped, never stored over the newer one.
	number(held)
	stale := grant(held, 50)
	number(held)
	if busy, err := c.SetPoolGrants(ctx, []PoolGrant{grant(held, 500)}); err != nil || len(busy) != 0 {
		t.Fatalf("newer grant: busy %v %v", busy, err)
	}
	if busy, err := c.SetPoolGrants(ctx, []PoolGrant{stale}); err != nil || len(busy) != 0 {
		t.Fatalf("superseded grant: busy %v %v", busy, err)
	}
	// The same when the newer report was numbered while the older grant waited for the lock.
	if err := c.lowerPoolGrants(ctx, []PoolGrant{stale}, time.Second); err != nil {
		t.Fatal(err)
	}
	if got := ceiling(held); got != 500 {
		t.Fatalf("held ceiling %d after a superseded grant, want 500", got)
	}
	// Nor is one of a busy org handed back to be retried.
	stale = grant(raised, 50)
	number(raised)
	if busy, err := c.SetPoolGrants(ctx, []PoolGrant{stale}); err != nil || len(busy) != 0 {
		t.Fatalf("superseded grant of a busy org: busy %v %v", busy, err)
	}
	if err := uploads[raised].Commit(); err != nil {
		t.Fatalf("the raised org's upload did not hold its lock throughout: %v", err)
	}
}

// Whoever takes several orgs' quota locks takes them in the order of the lock key (hashtext),
// not of the org ID: while the first key is taken, nothing behind it is held.
func TestQuotaLocksAreTakenInKeyOrder(t *testing.T) {
	t.Parallel()
	cfg := testdb.Config(t)
	if cfg.Driver != "postgres" {
		t.Skip("PostgreSQL only: SQLite takes no lock per org")
	}
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	t.Cleanup(cancel)
	opened, err := Open(ctx, cfg)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { opened.Close() })
	s := opened.(*SQLStore)
	c := s.chat
	// Two orgs whose keys sort the other way round than their IDs.
	var byID, byKey string
	if err := s.db.QueryRowContext(ctx, `WITH o AS (SELECT '00000000-0000-4000-8000-' || lpad(n::text, 12, '0') AS id FROM generate_series(1, 50) n)
SELECT a.id, b.id FROM o a JOIN o b ON a.id < b.id AND hashtext(a.id) > hashtext(b.id) ORDER BY 1, 2 LIMIT 1`).Scan(&byID, &byKey); err != nil {
		t.Fatal(err)
	}
	for name, take := range map[string]func() error{
		"batch": func() error {
			tx, err := s.db.BeginTx(ctx, nil)
			if err != nil {
				return err
			}
			defer func() { _ = tx.Rollback() }()
			return c.lockAttachmentQuotasTx(ctx, tx, []string{byID, byKey})
		},
		"blob cleanup": func() error {
			return c.ClearPendingBlobDeletes(ctx, []BlobRef{{TenantID: byID, Key: "a"}, {TenantID: byKey, Key: "b"}})
		},
	} {
		first, err := s.db.BeginTx(ctx, nil)
		if err != nil {
			t.Fatal(err)
		}
		if err := c.lockAttachmentQuotaTx(ctx, first, byKey); err != nil {
			t.Fatal(err)
		}
		var pid int
		if err := first.QueryRowContext(ctx, `SELECT pg_backend_pid()`).Scan(&pid); err != nil {
			t.Fatal(err)
		}
		done := make(chan error, 1)
		go func() { done <- take() }()
		for waiting := false; !waiting; time.Sleep(5 * time.Millisecond) {
			if err := s.db.QueryRowContext(ctx, `SELECT EXISTS (SELECT 1 FROM pg_stat_activity WHERE $1 = ANY (pg_blocking_pids(pid)))`, pid).Scan(&waiting); err != nil {
				t.Fatalf("%s never waited for the first key: %v", name, err)
			}
		}
		var free bool
		if err := first.QueryRowContext(ctx, `SELECT pg_try_advisory_xact_lock(hashtext('kymessages:attachment-quota:' || current_schema()), hashtext($1))`, byID).Scan(&free); err != nil {
			t.Fatal(err)
		}
		_ = first.Rollback()
		if err := <-done; err != nil {
			t.Fatalf("%s: %v", name, err)
		}
		if !free {
			t.Fatalf("%s held the later key while waiting for the first", name)
		}
	}
}
