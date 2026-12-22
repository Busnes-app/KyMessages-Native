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
	// grant stores a 15-minute grant whose report was sent sent ago, then lets passed go by.
	grant := func(sent, passed time.Duration) {
		t.Helper()
		at := time.Now().Add(-sent)
		if busy, err := c.SetPoolGrants(ctx, []PoolGrant{{TenantID: org, Seq: number(), CeilingBytes: 1000, ExpiresAtMs: at.Add(15 * time.Minute).UnixMilli(), SentAt: at}}); err != nil || len(busy) > 0 {
			t.Fatal(busy, err)
		}
		if _, err := s.db.ExecContext(ctx, s.rebind(`UPDATE tenants SET pool_answered_at = pool_answered_at - ?, pool_expires_at = pool_expires_at - ? WHERE id = ?`), passed.Milliseconds(), passed.Milliseconds(), org); err != nil {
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
	grow("report sent 25 hours ago, stored 23 hours ago", 1, ErrPoolUnavailable)

	grant(0, 10*time.Minute)
	if err := c.EndPoolOutageGrace(ctx, []string{org}); err != nil {
		t.Fatal(err)
	}
	grow("answered without a grant, within its lifetime", 1000, nil)
	grant(0, 20*time.Minute)
	grow("no answer after 20 minutes", 1000, nil)
	if err := c.EndPoolOutageGrace(ctx, []string{org}); err != nil {
		t.Fatal(err)
	}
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

	if s.driver != "postgres" {
		return // SQLite has no row locks
	}
	// Another org's locked row does not keep this one's grace.
	const stuck = "00000000-0000-4000-8000-0000000000f2"
	if _, err := c.EnsureTenant(ctx, stuck); err != nil {
		t.Fatal(err)
	}
	grant(0, 20*time.Minute)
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
	if err := c.EndPoolOutageGrace(short, []string{org, stuck}); !errors.Is(err, ErrPoolUnavailable) {
		t.Fatalf("one of two rows locked = %v, want ErrPoolUnavailable", err)
	}
	if at := answered(); at.Valid {
		t.Fatal("another org's locked row kept this org's grace")
	}
	if err := c.EndPoolOutageGrace(short, []string{stuck}); !errors.Is(err, ErrPoolUnavailable) {
		t.Fatalf("only row locked = %v, want ErrPoolUnavailable", err)
	}
}
