package store

import (
	"context"
	"database/sql"
	"errors"
	"slices"
	"testing"
	"time"

	"github.com/Busnes-app/ky_server_base/internal/testdb"
)

// A lower ceiling is stored at once, also while an upload holds its org's quota lock: the next
// upload is refused, and so is the commit of one admitted before. An org's row held by a
// foreign-key check does not stop it; one locked otherwise is skipped without waiting, and only its
// org is left for later, for a grant and for a batch of report numbers alike.
func TestLowerPoolCeilingIsStoredDuringAnUpload(t *testing.T) {
	t.Parallel()
	cfg := testdb.Config(t)
	if cfg.Driver != "postgres" {
		t.Skip("PostgreSQL only: SQLite has one writer")
	}
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	t.Cleanup(cancel)
	opened, err := Open(ctx, cfg)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { opened.Close() })
	s := opened.(*SQLStore)
	c := s.chat
	const org, other = "00000000-0000-4000-8000-0000000000e1", "00000000-0000-4000-8000-0000000000e2"
	for _, id := range []string{org, other} {
		if _, err := c.EnsureTenant(ctx, id); err != nil {
			t.Fatal(err)
		}
		if err := c.ApplyTenantDirectory(ctx, TenantDirectoryEntry{TenantID: id, Status: TenantStatusActive, Enabled: true, Valid: true}); err != nil {
			t.Fatal(err)
		}
	}
	number := func(id string) int64 {
		t.Helper()
		seq, _, err := c.NextPoolReport(ctx, id)
		if err != nil {
			t.Fatal(err)
		}
		return seq
	}
	grant := func(id string, seq, ceiling int64) PoolGrant {
		return PoolGrant{TenantID: id, Seq: seq, CeilingBytes: ceiling, ExpiresAtMs: time.Now().Add(10 * time.Minute).UnixMilli()}
	}
	set := func(what string, grants ...PoolGrant) {
		t.Helper()
		if _, busy, err := c.SetPoolGrants(ctx, grants); err != nil || len(busy) > 0 {
			t.Fatalf("%s: busy %v, %v", what, busy, err)
		}
	}
	want := func(what, id string, ceiling int64) {
		t.Helper()
		u, err := c.PoolUsages(ctx, time.Now().UnixMilli(), id)
		if err != nil || len(u) != 1 || u[0].CeilingBytes == nil || *u[0].CeilingBytes != ceiling {
			t.Fatalf("%s: %+v %v, want ceiling %d", what, u, err, ceiling)
		}
	}
	hold := func(query string) *sql.Tx {
		t.Helper()
		tx, err := s.db.BeginTx(ctx, nil)
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = tx.Rollback() })
		if _, err := tx.ExecContext(ctx, query, org); err != nil {
			t.Fatal(err)
		}
		return tx
	}
	set("first grants", grant(org, number(org), 1000), grant(other, number(other), 1000))
	limits := AttachmentQuotaLimits{Pool: true}
	admitted, err := c.ReserveAttachmentQuota(ctx, org, "usr_upload", 500, limits, time.Hour)
	if err != nil {
		t.Fatal(err)
	}

	upload := hold(`SELECT pg_advisory_xact_lock(hashtext('kymessages:attachment-quota:' || current_schema()), hashtext($1))`)
	set("lower ceiling during an upload", grant(org, number(org), 100))
	want("lower ceiling during an upload", org, 100)
	_ = upload.Rollback()
	if _, err := c.ReserveAttachmentQuota(ctx, org, "usr_upload", 1, limits, time.Hour); !errors.Is(err, ErrPoolFull) {
		t.Fatalf("next upload = %v, want ErrPoolFull", err)
	}
	if err := c.CommitAttachmentWithQuota(ctx, admitted.ID, &Attachment{TenantID: org, UploaderID: "usr_upload", SizeBytes: 500}, limits); !errors.Is(err, ErrPoolFull) {
		t.Fatalf("commit of an upload admitted before = %v, want ErrPoolFull", err)
	}

	child := hold(`SELECT 1 FROM tenants WHERE id = $1 FOR KEY SHARE`)
	set("row held by a foreign-key check", grant(org, number(org), 90))
	want("row held by a foreign-key check", org, 90)
	_ = child.Rollback()

	seq, otherSeq := number(org), number(other)
	locked := hold(`SELECT 1 FROM tenants WHERE id = $1 FOR UPDATE`)
	if _, busy, err := c.SetPoolGrants(ctx, []PoolGrant{grant(org, seq, 80), grant(other, otherSeq, 80)}); err != nil || !slices.Equal(busy, []string{org}) {
		t.Fatalf("row locked: busy %v, %v; want only the locked org", busy, err)
	}
	want("row locked", org, 90)
	want("row locked", other, 80)
	numbered, skipped, err := c.NextPoolReports(ctx, []string{org, other})
	if err != nil || len(numbered) != 1 || numbered[0].TenantID != other || !slices.Equal(skipped, []string{org}) {
		t.Fatalf("row locked: numbered %v, skipped %v, %v; want only the locked org skipped", numbered, skipped, err)
	}
	// A single org's report (an upload waits for it) has no other org to hold up: it waits.
	single := make(chan error, 1)
	go func() {
		var err error
		seq, _, err = c.NextPoolReport(ctx, org)
		single <- err
	}()
	select {
	case err := <-single:
		t.Fatalf("single report did not wait for the locked row: %v", err)
	case <-time.After(200 * time.Millisecond):
	}
	_ = locked.Rollback()
	if err := <-single; err != nil {
		t.Fatalf("single report once the row is free: %v", err)
	}
	set("row free again", grant(org, seq, 80))
	want("row free again", org, 80)

	// An older, higher answer never replaces the newer one.
	newer := number(org)
	set("newer answer", grant(org, newer, 70))
	set("older answer", grant(org, seq, 1000))
	want("older answer", org, 70)
}

// Lease calls for many names, the prune of ended leases and an org's stale-report fence leave out a
// row another transaction has locked: they do not wait for it, and do the rest at once.
func TestLockedLeaseHoldsUpNoOther(t *testing.T) {
	t.Parallel()
	cfg := testdb.Config(t)
	if cfg.Driver != "postgres" {
		t.Skip("PostgreSQL only: SQLite has no row locks")
	}
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	t.Cleanup(cancel)
	opened, err := Open(ctx, cfg)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { opened.Close() })
	s := opened.(*SQLStore)
	lock := func(query, id string) (release func()) {
		t.Helper()
		tx, err := s.db.BeginTx(ctx, nil)
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = tx.Rollback() })
		if _, err := tx.ExecContext(ctx, query, id); err != nil {
			t.Fatal(err)
		}
		return func() { _ = tx.Rollback() }
	}
	const lease = `SELECT 1 FROM job_leases WHERE name = $1 FOR UPDATE`
	left := func(what string, want ...string) {
		t.Helper()
		var got []string
		rows, err := s.db.QueryContext(ctx, `SELECT name FROM job_leases ORDER BY name`)
		if err != nil {
			t.Fatal(err)
		}
		defer rows.Close()
		for rows.Next() {
			var name string
			if err := rows.Scan(&name); err != nil {
				t.Fatal(err)
			}
			got = append(got, name)
		}
		if rows.Err() != nil || !slices.Equal(got, want) {
			t.Fatalf("%s: leases %v %v, want %v", what, got, rows.Err(), want)
		}
	}
	// step runs f with a deadline a wait for a locked row would exceed.
	step := func(what string, f func(context.Context) error) {
		t.Helper()
		ctx, cancel := context.WithTimeout(ctx, 2*time.Second)
		defer cancel()
		if err := f(ctx); err != nil {
			t.Fatalf("%s: %v", what, err)
		}
	}
	acquire := func(what string, ttl time.Duration, leases []Lease, want ...string) {
		t.Helper()
		step(what, func(ctx context.Context) error {
			held, err := s.AcquireLeases(ctx, leases, ttl)
			slices.Sort(held)
			if err == nil && !slices.Equal(held, want) {
				t.Fatalf("%s: held %v, want %v", what, held, want)
			}
			return err
		})
	}
	// Each lease has a holder of its own, as grants held from different reports do.
	leases := []Lease{{"a", "h1"}, {"b", "h2"}, {"c", "h3"}}
	acquire("new", time.Minute, leases, "a", "b", "c")
	acquire("another holder", time.Minute, []Lease{{"a", "h2"}, {"d", "h2"}}, "d")

	release := lock(lease, "b")
	acquire("renewal beside a locked lease", time.Minute, leases, "a", "c")
	step("release beside a locked lease", func(ctx context.Context) error {
		return s.ReleaseLeases(ctx, append(leases, Lease{"d", "h1"}))
	})
	left("released", "b", "d")
	// A lease locked only for a moment is not left out.
	time.AfterFunc(leaseLockWait, release)
	acquire("briefly locked lease", time.Minute, leases[1:2], "b")

	acquire("ended leases", -time.Second, leases, "a", "b", "c")
	release = lock(lease, "b")
	step("prune beside a locked lease", func(ctx context.Context) error { return s.PruneShared(ctx, false) })
	left("pruned", "b", "d")
	release()

	const org = "00000000-0000-4000-8000-0000000000e3"
	if _, err := s.chat.EnsureTenant(ctx, org); err != nil {
		t.Fatal(err)
	}
	release = lock(`SELECT 1 FROM tenants WHERE id = $1 FOR UPDATE`, org)
	step("stale fence of a locked org", func(ctx context.Context) error {
		if err := s.chat.RecordStalePoolReport(ctx, org, 0, 7); !errors.Is(err, ErrPoolUnavailable) {
			t.Fatalf("stale fence of a locked org = %v, want ErrPoolUnavailable", err)
		}
		return nil
	})
	release()
	// An open transaction that inserted a row referencing the org, as every message does, is no such lock.
	release = lock(`INSERT INTO tenant_pending_revocations (tenant_id) VALUES ($1)`, org)
	step("stale fence beside an insert for the org", func(ctx context.Context) error {
		return s.chat.RecordStalePoolReport(ctx, org, 0, 7)
	})
	release()
	// A report that is no longer the latest fences nothing.
	if err := s.chat.RecordStalePoolReport(ctx, org, 5, 9); err != nil {
		t.Fatal(err)
	}
	var required int64
	if err := s.db.QueryRowContext(ctx, `SELECT pool_required_seq FROM tenants WHERE id = $1`, org).Scan(&required); err != nil || required != 7 {
		t.Fatalf("fence = %d %v, want 7", required, err)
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
