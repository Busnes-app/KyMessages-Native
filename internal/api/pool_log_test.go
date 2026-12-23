package api_test

import (
	"bytes"
	"fmt"
	"log"
	"regexp"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/Busnes-app/ky_server_base/internal/store"
)

// A run logs one line of counts and times, however many orgs it skips, and what failed once:
// never an org's ID. Not parallel: it reads the process's log.
func TestPoolRunLogsOneLineOfCounts(t *testing.T) {
	const leased, unnumbered, stale = "00000000-0000-4000-8000-0000000000a5", "00000000-0000-4000-8000-0000000000a6", "00000000-0000-4000-8000-0000000000a7"
	ctx := t.Context()
	pool, fail := &fakePool{headroom: 4096, staleOrg: stale, staleSeq: 1000}, new(atomic.Bool)
	a, _, st, _ := newReplicasWithStore(t, func(s store.Store) store.Store { return failPoolStore{Store: s, fail: fail} }, withPool(t, pool))
	for i, org := range []string{replicaOrgA, replicaOrgB, leased, unnumbered, stale} {
		createOrgUser(t, st, fmt.Sprintf("usr_poollog_%d", i), fmt.Sprintf("poollog%d", i), "user", org)
	}
	if ok, err := st.AcquireLease(ctx, "pool-report:"+leased, "another replica", time.Minute); err != nil || !ok {
		t.Fatal(ok, err)
	}
	seq, _, err := st.Chat().NextPoolReport(ctx, unnumbered)
	if err != nil {
		t.Fatal(err)
	}
	if err := st.Chat().RecordStalePoolReport(ctx, unnumbered, seq, 1000); err != nil {
		t.Fatal(err)
	}

	var logs bytes.Buffer
	orig := log.Writer()
	log.SetOutput(&logs)
	t.Cleanup(func() { log.SetOutput(orig) })
	refresh := func() []string { // the [POOL] lines of one run, times as T, without the date
		t.Helper()
		logs.Reset()
		_ = a.RefreshPool(ctx, time.Now())
		var lines []string
		for line := range strings.Lines(logs.String()) {
			if _, line, ok := strings.Cut(strings.TrimSpace(line), "[POOL] storage report"); ok {
				lines = append(lines, regexp.MustCompile(`=[0-9.]+(ms|s|m[0-9.]+s)\b`).ReplaceAllString(line, "=T"))
			}
		}
		if strings.Contains(logs.String(), "00000000-0000-4000-8000") {
			t.Fatalf("an org ID was logged:\n%s", logs.String())
		}
		return lines
	}
	const times = " list=T number=T kyidentity=T store=T"
	want := func(when string, got []string, lines ...string) {
		t.Helper()
		if strings.Join(got, "\n") != strings.Join(lines, "\n") {
			t.Fatalf("%s:\n%s\nwant\n%s", when, strings.Join(got, "\n"), strings.Join(lines, "\n"))
		}
	}
	want("two stored, one failed", refresh(), ": due=5 stored=2 skipped=2 (held=0 leased=1 unnumbered=1) failed=1"+times)

	pool.set("down", 0)
	if err := st.ReleaseLease(ctx, "pool-report:"+leased, "another replica"); err != nil {
		t.Fatal(err)
	}
	got := refresh()
	if len(got) != 2 || !strings.HasPrefix(got[1], " incomplete (retrying in a minute): ") {
		t.Fatalf("KyIdentity down: %q", got)
	}
	want("KyIdentity down", got[:1], ": due=3 stored=0 skipped=2 (held=0 leased=0 unnumbered=2) failed=1"+times)

	pool.set("", 4096)
	fail.Store(true)
	want("grants not stored", refresh(), ": due=3 stored=0 skipped=2 (held=0 leased=0 unnumbered=2) failed=1"+times, " incomplete (retrying in a minute): grant write failed")
	want("grants still held", refresh(), ": due=3 stored=0 skipped=3 (held=1 leased=0 unnumbered=2) failed=0"+times, " incomplete (retrying in a minute): grant write failed")
	reconcile := func(org string) {
		t.Helper()
		if err := st.Chat().RaisePoolSeq(ctx, org, 1000); err != nil {
			t.Fatal(err)
		}
	}
	reconcile(unnumbered)
	want("two writes failed alike", refresh(), ": due=3 stored=0 skipped=2 (held=1 leased=0 unnumbered=1) failed=1"+times, " incomplete (retrying in a minute): grant write failed")
	fail.Store(false)
	want("only a skipped org left", refresh(), ": due=1 stored=0 skipped=1 (held=0 leased=0 unnumbered=1) failed=0"+times)

	// The reconciled org reports again; then no org is due and nothing is logged.
	reconcile(stale)
	pool.mu.Lock()
	pool.staleOrg = ""
	pool.mu.Unlock()
	pool.beforeReply = func(int64) { _ = st.Chat().RaisePoolSeq(ctx, stale, 2000) }
	want("reconciled again during the report", refresh(), ": due=1 stored=0 skipped=0 (held=0 leased=0 unnumbered=0) failed=1"+times)
	pool.beforeReply = nil
	want("reconciled", refresh(), ": due=1 stored=1 skipped=0 (held=0 leased=0 unnumbered=0) failed=0"+times)
	want("nothing due", refresh())
}
