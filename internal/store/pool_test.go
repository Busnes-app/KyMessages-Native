package store_test

import (
	"context"
	"slices"
	"sync"
	"testing"
	"time"

	"github.com/Busnes-app/ky_server_base/internal/store"
)

// Each report's sequence and usage come from one transaction, so concurrent reports for one
// org get distinct, rising sequences, and a later report never carries an older total.
func TestNextPoolReportOrdersSnapshots(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	st := newTestStore(t)
	const org = "00000000-0000-4000-8000-0000000000c1"
	if _, err := st.Chat().EnsureTenant(ctx, org); err != nil {
		t.Fatal(err)
	}
	if _, err := st.Chat().ReserveAttachmentQuota(ctx, org, "u", 1000, store.AttachmentQuotaLimits{}, 0); err != nil {
		t.Fatal(err)
	}
	s1, u1, err := st.Chat().NextPoolReport(ctx, org)
	if err != nil || s1 != 1 || u1 != 1000 {
		t.Fatalf("first report: seq %d used %d %v", s1, u1, err)
	}
	var wg sync.WaitGroup
	seqs := make(chan int64, 8)
	for range 8 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			if s, _, err := st.Chat().NextPoolReport(ctx, org); err == nil {
				seqs <- s
			} else {
				t.Error(err)
			}
		}()
	}
	wg.Wait()
	close(seqs)
	seen := map[int64]bool{}
	for s := range seqs {
		if s <= s1 || seen[s] {
			t.Fatalf("sequence %d repeated or not rising", s)
		}
		seen[s] = true
	}
	if _, _, err := st.Chat().NextPoolReport(ctx, "00000000-0000-4000-8000-0000000000c9"); err != store.ErrNotFound {
		t.Fatalf("unknown org: %v", err)
	}
}

// A batch takes only free, expired or already-held leases and releases only its own; its
// grants land only on orgs whose sequence is still the reported one, and a fenced org is
// numbered nothing.
func TestPoolReportBatches(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	st := newTestStore(t)
	const a, b, c = "00000000-0000-4000-8000-0000000000d1", "00000000-0000-4000-8000-0000000000d2", "00000000-0000-4000-8000-0000000000d3"
	for _, org := range []string{a, b, c} {
		if _, err := st.Chat().EnsureTenant(ctx, org); err != nil {
			t.Fatal(err)
		}
		if err := st.Chat().ApplyTenantDirectory(ctx, store.TenantDirectoryEntry{TenantID: org, Status: store.TenantStatusActive, Enabled: true, Valid: true}); err != nil {
			t.Fatal(err)
		}
	}
	if ok, err := st.AcquireLease(ctx, "pool-report:"+b, "other", time.Minute); err != nil || !ok {
		t.Fatalf("other holder: %v %v", ok, err)
	}
	held, err := st.AcquireLeases(ctx, []store.Lease{{Name: "pool-report:" + c, Holder: "me"}, {Name: "pool-report:" + b, Holder: "me"}, {Name: "pool-report:" + a, Holder: "me"}}, time.Minute)
	if err != nil || len(held) != 2 || slices.Contains(held, "pool-report:"+b) {
		t.Fatalf("held %v %v", held, err)
	}
	if err := st.ReleaseLeases(ctx, []store.Lease{{Name: "pool-report:" + a, Holder: "me"}, {Name: "pool-report:" + b, Holder: "me"}}); err != nil {
		t.Fatal(err)
	}
	if ok, _ := st.AcquireLease(ctx, "pool-report:"+a, "next", time.Minute); !ok {
		t.Fatal("own lease not released")
	}
	if ok, _ := st.AcquireLease(ctx, "pool-report:"+b, "next", time.Minute); ok {
		t.Fatal("another holder's lease released")
	}

	first, fenced, err := st.Chat().NextPoolReports(ctx, []string{a, b, "00000000-0000-4000-8000-0000000000d9"})
	if err != nil || len(first) != 2 || len(fenced) != 0 {
		t.Fatalf("numbered %v fenced %v %v", first, fenced, err)
	}
	if err := st.Chat().RecordStalePoolReport(ctx, c, 0, 5); err != nil {
		t.Fatal(err)
	}
	if n, fenced, err := st.Chat().NextPoolReports(ctx, []string{c}); err != nil || len(n) != 0 || len(fenced) != 1 {
		t.Fatalf("fenced org numbered %v %v %v", n, fenced, err)
	}
	// b is numbered again before its first answer lands: that answer is no longer current.
	if _, _, err := st.Chat().NextPoolReport(ctx, b); err != nil {
		t.Fatal(err)
	}
	var grants []store.PoolGrant
	for _, n := range first {
		grants = append(grants, store.PoolGrant{TenantID: n.TenantID, Seq: n.Seq, ReportedBytes: 7, CeilingBytes: 99, ExpiresAtMs: time.Now().Add(10 * time.Minute).UnixMilli()})
	}
	// An org that is gone is not busy: there is nothing left to store for it.
	grants = append(grants, store.PoolGrant{TenantID: "00000000-0000-4000-8000-0000000000d9", Seq: 1})
	if stored, busy, err := st.Chat().SetPoolGrants(ctx, grants); err != nil || stored != 1 || len(busy) != 0 {
		t.Fatalf("stored %d, busy %v, %v, want only a's", stored, busy, err)
	}
	for org, want := range map[string]bool{a: true, b: false} {
		u, err := st.Chat().PoolUsages(ctx, time.Now().UnixMilli(), org)
		if err != nil {
			t.Fatal(err)
		}
		if got := len(u) == 1 && u[0].CeilingBytes != nil && *u[0].CeilingBytes == 99; got != want {
			t.Fatalf("%s granted %v, want %v", org, got, want)
		}
	}
}
