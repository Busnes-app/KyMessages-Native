package main

import (
	"context"
	"errors"
	"fmt"
	"path/filepath"
	"slices"
	"testing"
	"testing/synctest"
	"time"

	"github.com/Busnes-app/ky_server_base/internal/config"
	"github.com/Busnes-app/ky_server_base/internal/store"
	"github.com/Busnes-app/ky_server_base/internal/store/migrations"
)

// A sweep deletes expired pairings and leaves live ones.
func TestSweepPairingsDropsOnlyExpired(t *testing.T) {
	ctx := context.Background()
	st, err := store.Open(ctx, config.DatabaseConfig{Driver: "sqlite", DSN: filepath.Join(t.TempDir(), "t.db")})
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	if err := st.Users().CreateUser(ctx, &store.User{ID: "u", Username: "u", PasswordHash: "h", Role: "user", Status: "active", SSOProvider: "local"}); err != nil {
		t.Fatal(err)
	}
	now := time.Now().UTC()
	for secret, expires := range map[string]time.Time{"old": now.Add(-time.Minute), "live": now.Add(time.Minute)} {
		if err := st.Devices().CreatePairing(ctx, &store.DevicePairing{Secret: secret, UserID: "u", Status: "pending", CreatedAt: now, ExpiresAt: expires}, "h"); err != nil {
			t.Fatal(err)
		}
	}
	sweepPairings(ctx, st)
	if _, err := st.Devices().GetPairingBySecret(ctx, "old"); !errors.Is(err, store.ErrNotFound) {
		t.Fatal("expired pairing survived", err)
	}
	if _, err := st.Devices().GetPairingBySecret(ctx, "live"); err != nil {
		t.Fatal("live pairing swept", err)
	}
}

// Shutdown waits on done before the store closes, so the loop must close it on cancel.
func TestMaintenanceLoopClosesDoneOnCancel(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	done := make(chan struct{})
	go maintenanceLoop(ctx, nil, everyReplica, 0, nil, done)
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("maintenanceLoop did not close done after its context was cancelled")
	}
}

// Expiry runs at start under a deadline, survives a failure, and closes done on cancel.
func TestAgentExpiryLoopRunsAtStartAndStops(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	called := make(chan struct{}, 1)
	done := make(chan struct{})
	go agentExpiryLoop(ctx, func(ctx context.Context, now time.Time) error {
		if _, ok := ctx.Deadline(); !ok || now.IsZero() {
			t.Error("expiry runs without a deadline or a time")
		}
		called <- struct{}{}
		return errors.New("store unavailable")
	}, everyReplica, done)
	select {
	case <-called:
	case <-time.After(5 * time.Second):
		t.Fatal("expiry did not run at start")
	}
	cancel()
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("agentExpiryLoop did not close done after cancel")
	}
}

func TestAttachmentSweepLoopRunsAtStartAndStops(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	called := make(chan struct{}, 1)
	done := make(chan struct{})
	go attachmentSweepLoop(ctx, func(ctx context.Context, now time.Time) (int, error) {
		if _, ok := ctx.Deadline(); !ok || now.IsZero() {
			t.Error("attachment sweep runs without a deadline or a time")
		}
		called <- struct{}{}
		return 1, nil
	}, everyReplica, done)
	select {
	case <-called:
	case <-time.After(5 * time.Second):
		t.Fatal("attachment sweep did not run at start")
	}
	cancel()
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("attachmentSweepLoop did not close done after cancel")
	}
}

// Two replicas on one database: only the lease holder runs a tick, per job.
func TestLeasedJobsRunOnOneReplica(t *testing.T) {
	ctx := context.Background()
	st, err := store.Open(ctx, config.DatabaseConfig{Driver: "sqlite", DSN: filepath.Join(t.TempDir(), "t.db")})
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	a, b := leasedJobs(st), leasedJobs(st)
	if !a(ctx, "agent_expiry", time.Hour) || b(ctx, "agent_expiry", time.Hour) {
		t.Fatal("agent_expiry must run on exactly one replica")
	}
	if !a(ctx, "agent_expiry", time.Hour) {
		t.Fatal("the holder must keep its lease from tick to tick")
	}
	if !b(ctx, "maintenance", time.Minute) || a(ctx, "maintenance", time.Minute) {
		t.Fatal("each job has its own lease")
	}
}

// A replica without the lease skips the work and still stops cleanly.
func TestLoopsSkipWithoutTheLease(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	never := func(context.Context, string, time.Duration) bool { return false }
	done1, done2 := make(chan struct{}), make(chan struct{})
	go agentExpiryLoop(ctx, func(context.Context, time.Time) error { t.Error("expiry ran without the lease"); return nil }, never, done1)
	go attachmentSweepLoop(ctx, func(context.Context, time.Time) (int, error) { t.Error("sweep ran without the lease"); return 0, nil }, never, done2)
	time.Sleep(50 * time.Millisecond)
	cancel()
	<-done1
	<-done2
}

func TestPoolLoopRunsUnderItsLease(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	called := make(chan string, 1)
	done := make(chan struct{})
	gate := func(_ context.Context, job string, every time.Duration) bool {
		called <- job
		return false
	}
	go poolLoop(ctx, func(context.Context, time.Time) error { t.Error("report ran without the lease"); return nil }, gate, done)
	if job := <-called; job != "pool_report" {
		t.Fatalf("lease %q", job)
	}
	cancel()
	<-done
}

// leasedLoop runs only under its lease, and the held func it passes renews that lease.
func TestLeasedLoopHeldRenewsTheLease(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	calls := make(chan string, 4)
	gate := func(_ context.Context, job string, _ time.Duration) bool { calls <- job; return true }
	done := make(chan struct{})
	ran := make(chan bool, 1)
	go leasedLoop(ctx, "org_purge", time.Hour, gate, func(ctx context.Context, held func() bool) error {
		ran <- held()
		return nil
	}, done)
	if !<-ran {
		t.Fatal("held reported a lost lease")
	}
	if a, b := <-calls, <-calls; a != "org_purge" || b != "org_purge" {
		t.Fatalf("lease calls %q %q", a, b)
	}
	cancel()
	<-done
}

// The index build is tried again until every index is there: each minute while another replica
// builds, after a failure with a wait that doubles up to an hour. Stopping the server ends it too.
func TestIndexLoopRetriesUntilBuilt(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		broken, busy := errors.New("disk full"), migrations.ErrIndexBuildBusy
		results := []error{broken, busy, broken, busy, broken, broken, broken, broken, broken, broken, broken, nil}
		want := []time.Duration{1, 1, 2, 1, 4, 8, 16, 32, 60, 60, 60}
		var waits []time.Duration
		last := time.Now()
		indexLoop(t.Context(), func(context.Context) ([]string, error) {
			if waited := time.Since(last); waited > 0 {
				waits = append(waits, waited/time.Minute)
			}
			last = time.Now()
			return nil, results[len(waits)]
		}, make(chan struct{}))
		if !slices.Equal(waits, want) {
			t.Fatalf("minutes between builds: %d, want %d", waits, want)
		}

		ctx, cancel := context.WithCancel(t.Context())
		done := make(chan struct{})
		stopped := time.Now()
		go indexLoop(ctx, func(context.Context) ([]string, error) { return nil, busy }, done)
		synctest.Wait()
		cancel()
		<-done
		if time.Since(stopped) != 0 {
			t.Fatal("the loop outlived the server")
		}
	})
}

func TestAuditSweep(t *testing.T) {
	ctx := context.Background()
	st, err := store.Open(ctx, config.DatabaseConfig{Driver: "sqlite", DSN: filepath.Join(t.TempDir(), "t.db")})
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	now := time.Now().UTC()
	add := func(n int) {
		t.Helper()
		for range n {
			if err := st.Audit().LogAudit(ctx, &store.AuditRecord{Action: "test.old", CreatedAt: now.AddDate(0, 0, -31)}); err != nil {
				t.Fatal(err)
			}
		}
	}
	left := func(want int, when string) {
		t.Helper()
		if _, n, err := st.Audit().ListAuditRecords(ctx, 0, 1, "test.old"); err != nil || n != want {
			t.Fatalf("%s: %d rows are left: %v, want %d", when, n, err, want)
		}
	}
	add(store.AuditPruneBatch + 1)
	for _, days := range []int{0, 32} {
		(&auditSweep{days: days}).run(ctx, st, now)
		left(store.AuditPruneBatch+1, fmt.Sprint(days, " days"))
	}
	a := auditSweep{days: 30}
	a.run(ctx, st, now)
	left(1, "first run")
	a.run(ctx, st, now.Add(time.Minute))
	left(0, "a minute after a full batch")
	add(1)
	a.run(ctx, st, now.Add(time.Hour))
	left(1, "within an hour of a batch that was not full")
	a.run(ctx, st, now.Add(time.Hour+time.Minute))
	left(0, "an hour after it")
}

// The ID of a directory message goes 14 days after the clean-up first saw it, not before.
func TestDirectoryEventSweep(t *testing.T) {
	ctx := context.Background()
	st, err := store.Open(ctx, config.DatabaseConfig{Driver: "sqlite", DSN: filepath.Join(t.TempDir(), "t.db")})
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	person := &store.User{SSOProvider: "kyidentity", SSOSubject: "kid-a"}
	now := time.Now()
	// Each time with a newer revision, so only the ID refuses it.
	revision := now.UnixMilli()
	send := func() bool {
		t.Helper()
		revision++
		applied, err := st.Users().FenceDirectorySubject(ctx, person, "https://id.example", store.DirectoryEvent{ID: "evt-1", Revision: revision})
		if err != nil {
			t.Fatal(err)
		}
		return applied
	}
	// What is there at the first sweep stays, so that comes before the message.
	if _, err := st.Users().FenceDirectorySubject(ctx, person, "https://id.example", store.DirectoryEvent{ID: "evt-0", Revision: revision}); err != nil {
		t.Fatal(err)
	}
	new(directorySweep).run(ctx, st, now.Add(-time.Minute))
	if !send() {
		t.Fatal("the first delivery was refused")
	}
	var sweep directorySweep
	sweep.run(ctx, st, now)
	if sweep.next != now.Add(time.Hour) {
		t.Fatal("without a backlog the next run is due after an hour")
	}
	for _, step := range []struct {
		at      time.Duration
		applies bool
	}{{14*24*time.Hour - time.Minute, false}, {14*24*time.Hour + time.Hour, true}} {
		sweep.run(ctx, st, now.Add(step.at))
		if got := send(); got != step.applies {
			t.Fatalf("after %s: applied = %v", step.at, got)
		}
	}
}

func TestSessionSweep(t *testing.T) {
	ctx := context.Background()
	st, err := store.Open(ctx, config.DatabaseConfig{Driver: "sqlite", DSN: filepath.Join(t.TempDir(), "t.db")})
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	if err := st.Users().CreateUser(ctx, &store.User{ID: "usr_a", Username: "a", PasswordHash: "h", Role: "user", Status: "active", SSOProvider: "local"}); err != nil {
		t.Fatal(err)
	}
	now := time.Now().UTC()
	add := func(hash string, ttl time.Duration) {
		t.Helper()
		if err := st.Sessions().CreateSession(ctx, &store.Session{TokenHash: hash, UserID: "usr_a", CreatedAt: now, ExpiresAt: now.Add(ttl)}, "h"); err != nil {
			t.Fatal(err)
		}
	}
	add("live", time.Hour)
	for i := range store.ExpiredSessionBatch + 1 {
		add(fmt.Sprint("old-", i), -time.Second)
	}
	// SessionEndReason knows a session only once it was taken away.
	swept := func() (n int) {
		t.Helper()
		for i := range store.ExpiredSessionBatch + 1 {
			reason, err := st.Sessions().SessionEndReason(ctx, fmt.Sprint("old-", i))
			if err != nil {
				t.Fatal(err)
			}
			if reason == store.SessionRanOut {
				n++
			}
		}
		return n
	}
	var s sessionSweep
	for i, step := range []struct {
		at   time.Duration
		want int
	}{{0, store.ExpiredSessionBatch}, {time.Minute, store.ExpiredSessionBatch + 1}, {2 * time.Minute, store.ExpiredSessionBatch + 1}} {
		s.run(ctx, st, now.Add(step.at))
		if n := swept(); n != step.want {
			t.Fatalf("run %d: %d of the expired sessions are gone, want %d", i, n, step.want)
		}
	}
	if s.next != now.Add(2*time.Minute+time.Hour) {
		t.Errorf("next run = %v", s.next)
	}
	if _, err := st.Sessions().GetSession(ctx, "live"); err != nil {
		t.Errorf("the live session: %v", err)
	}
}
