package store

import (
	"context"
	"database/sql"
	"errors"
	"testing"
	"time"

	"github.com/Busnes-app/ky_server_base/internal/testdb"
)

// While KyIdentity gives no answer, an org's last ceiling counts for 24 hours after the report
// that got it was sent, on the database clock, and never beyond the ceiling. An answer without a
// grant, or a clock set back, leaves the grant its own lifetime only.
func TestPoolCeilingOutlastsAnOutageByADay(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	opened, err := Open(ctx, testdb.Config(t))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { opened.Close() })
	s := opened.(*SQLStore)
	c := s.chat
	const org = "00000000-0000-4000-8000-0000000000f1"
	if _, err := c.EnsureTenant(ctx, org); err != nil {
		t.Fatal(err)
	}
	number := func() int64 {
		t.Helper()
		seq, _, err := c.NextPoolReport(ctx, org)
		if err != nil {
			t.Fatal(err)
		}
		return seq
	}
	// grant stores a 15-minute grant whose report was numbered before ago, then lets passed go by.
	grant := func(before, passed time.Duration) (seq int64) {
		t.Helper()
		n, _, err := c.NextPoolReports(ctx, []string{org})
		if err != nil || len(n) != 1 || time.Since(time.UnixMilli(n[0].AtMs)).Abs() > time.Minute {
			t.Fatalf("numbered %+v %v", n, err)
		}
		at := n[0].AtMs - before.Milliseconds()
		if _, busy, err := c.SetPoolGrants(ctx, []PoolGrant{{TenantID: org, Seq: n[0].Seq, CeilingBytes: 1000, ExpiresAtMs: at + (15 * time.Minute).Milliseconds(), NumberedAtMs: at}}); err != nil || len(busy) > 0 {
			t.Fatal(busy, err)
		}
		if _, err := s.db.ExecContext(ctx, s.rebind(`UPDATE tenants SET pool_answered_at = pool_answered_at - ?, pool_expires_at = pool_expires_at - ? WHERE id = ?`), passed.Milliseconds(), passed.Milliseconds(), org); err != nil {
			t.Fatal(err)
		}
		return n[0].Seq
	}
	end := func(seq int64) {
		t.Helper()
		if err := c.EndPoolOutageGrace(ctx, []PoolReportNumber{{TenantID: org, Seq: seq}}); err != nil {
			t.Fatal(err)
		}
	}
	grow := func(what string, bytes int64, want error) {
		t.Helper()
		err = c.CommitAttachmentWithQuota(ctx, "", &Attachment{TenantID: org, UploaderID: "nobody", SizeBytes: bytes}, AttachmentQuotaLimits{Pool: true})
		// Without the upload's own rows a commit that passes the pool fails after it.
		if want == nil && (errors.Is(err, ErrPoolFull) || errors.Is(err, ErrPoolUnavailable)) || want != nil && !errors.Is(err, want) {
			t.Fatalf("%s: %d bytes = %v, want pool answer %v", what, bytes, err, want)
		}
	}

	grant(0, 23*time.Hour)
	grow("after 23 hours", 1000, nil)
	grow("after 23 hours", 1001, ErrPoolFull)
	number() // a report that gets no answer
	grow("after 23 hours and a failed report", 1000, nil)
	grant(0, 25*time.Hour)
	grow("after 25 hours", 1, ErrPoolUnavailable)
	grant(2*time.Hour, 23*time.Hour)
	grow("report numbered 25 hours ago, stored 23 hours ago", 1, ErrPoolUnavailable)

	end(grant(0, 10*time.Minute))
	grow("answered without a grant, within its lifetime", 1000, nil)
	older := number()
	latest := grant(0, 20*time.Minute)
	end(older) // a refusal that comes after the newer report's grant
	grow("no answer after 20 minutes", 1000, nil)
	end(latest)
	grow("answered without a grant after 20 minutes", 1, ErrPoolUnavailable)

	// The database clock is set back: the answer seems to come from the future.
	ahead := func(by time.Duration) {
		t.Helper()
		grant(0, 20*time.Minute)
		if _, err := s.db.ExecContext(ctx, s.rebind(`UPDATE tenants SET pool_answered_at = `+s.dbNowMillis()+` + ? WHERE id = ?`), by.Milliseconds(), org); err != nil {
			t.Fatal(err)
		}
	}
	answered := func() (at sql.NullInt64) {
		t.Helper()
		if err := s.db.QueryRowContext(ctx, s.rebind(`SELECT pool_answered_at FROM tenants WHERE id = ?`), org).Scan(&at); err != nil {
			t.Fatal(err)
		}
		return at
	}
	ahead(4 * time.Minute)
	number()
	grow("4 minutes ahead", 1000, nil)
	ahead(6 * time.Minute)
	grow("6 minutes ahead", 1, ErrPoolUnavailable)
	number()
	if at := answered(); at.Valid {
		t.Fatalf("an answer 6 minutes ahead (%d) counts again once the clock gets there", at.Int64)
	}

	// A grant dated by a wrong clock counts as expired, now and when the clock gets there.
	expires := func(in time.Duration) {
		t.Helper()
		end(grant(0, 0))
		if _, err := s.db.ExecContext(ctx, s.rebind(`UPDATE tenants SET pool_expires_at = `+s.dbNowMillis()+` + ? WHERE id = ?`), in.Milliseconds(), org); err != nil {
			t.Fatal(err)
		}
	}
	expires(19 * time.Minute)
	number()
	grow("expires in 19 minutes", 1000, nil)
	expires(21 * time.Minute)
	grow("expires in 21 minutes", 1, ErrPoolUnavailable)
	number()
	var at sql.NullInt64
	if err := s.db.QueryRowContext(ctx, s.rebind(`SELECT pool_expires_at FROM tenants WHERE id = ?`), org).Scan(&at); err != nil || at.Valid {
		t.Fatalf("an expiry 21 minutes ahead (%d) counts again once the clock gets there (%v)", at.Int64, err)
	}

	if s.driver != "postgres" {
		return // SQLite has no row locks
	}
	// Another org's locked row does not keep this one's grace.
	const stuck = "00000000-0000-4000-8000-0000000000f2"
	if _, err := c.EnsureTenant(ctx, stuck); err != nil {
		t.Fatal(err)
	}
	latest = grant(0, 20*time.Minute)
	locked, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = locked.Rollback() }()
	if _, err := locked.ExecContext(ctx, `SELECT 1 FROM tenants WHERE id = $1 FOR UPDATE`, stuck); err != nil {
		t.Fatal(err)
	}
	short, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	if err := c.EndPoolOutageGrace(short, []PoolReportNumber{{TenantID: org, Seq: latest}, {TenantID: stuck}}); !errors.Is(err, ErrPoolUnavailable) {
		t.Fatalf("one of two rows locked = %v, want ErrPoolUnavailable", err)
	}
	if at := answered(); at.Valid {
		t.Fatal("another org's locked row kept this org's grace")
	}
	if err := c.EndPoolOutageGrace(short, []PoolReportNumber{{TenantID: stuck}}); !errors.Is(err, ErrPoolUnavailable) {
		t.Fatalf("only row locked = %v, want ErrPoolUnavailable", err)
	}
}

// Only the database clock decides whether a grant still counts, not the replica's.
func TestPoolCeilingEndsByTheDatabaseClock(t *testing.T) {
	t.Parallel()
	cfg := testdb.Config(t)
	if cfg.Driver != "postgres" {
		t.Skip("PostgreSQL only: SQLite's clock is the replica's")
	}
	advance := testdb.MovableClock(t, cfg)
	ctx := context.Background()
	opened, err := Open(ctx, cfg)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { opened.Close() })
	c := opened.(*SQLStore).chat
	const org = "00000000-0000-4000-8000-0000000000f3"
	if _, err := c.EnsureTenant(ctx, org); err != nil {
		t.Fatal(err)
	}
	usable := func(what string, want bool) {
		t.Helper()
		err := c.CommitAttachmentWithQuota(ctx, "", &Attachment{TenantID: org, UploaderID: "nobody", SizeBytes: 1}, AttachmentQuotaLimits{Pool: true})
		if errors.Is(err, ErrPoolUnavailable) == want {
			t.Fatalf("%s: %v, want a usable ceiling: %v", what, err, want)
		}
	}
	grant := func(grace bool) {
		t.Helper()
		n, _, err := c.NextPoolReports(ctx, []string{org})
		if err != nil || len(n) != 1 {
			t.Fatal(n, err)
		}
		g := PoolGrant{TenantID: org, Seq: n[0].Seq, CeilingBytes: 1000, ExpiresAtMs: n[0].AtMs + (15 * time.Minute).Milliseconds()}
		if grace {
			g.NumberedAtMs = n[0].AtMs
		}
		if _, busy, err := c.SetPoolGrants(ctx, []PoolGrant{g}); err != nil || len(busy) > 0 {
			t.Fatal(busy, err)
		}
	}
	advance(48 * time.Hour)
	grant(false)
	usable("a new grant", true)
	advance(14 * time.Minute)
	usable("after 14 minutes", true)
	advance(2 * time.Minute)
	usable("after 16 minutes", false)
	grant(true)
	advance(23 * time.Hour)
	usable("no answer for 23 hours", true)
	advance(2 * time.Hour)
	usable("no answer for 25 hours", false)
}
