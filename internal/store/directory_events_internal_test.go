package store

import (
	"context"
	"fmt"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
)

func directoryEventRows(t *testing.T, s *SQLStore) (events, others int) {
	t.Helper()
	if err := s.db.QueryRowContext(context.Background(), `SELECT (SELECT COUNT(*) FROM directory_sync_events), (SELECT COUNT(*) FROM suite_replay_events)`).Scan(&events, &others); err != nil {
		t.Fatal(err)
	}
	return events, others
}

var lastRevision atomic.Int64

// deliver sends one message with a newer revision each time, so that only its ID can refuse it.
func deliver(s *SQLStore, id string) (bool, error) { return deliverTo(s, "kyidentity", id) }

func deliverTo(s *SQLStore, provider, id string) (bool, error) {
	return s.Users().FenceDirectorySubject(context.Background(), &User{SSOProvider: provider, SSOSubject: "kid-" + id}, "https://id.example", DirectoryEvent{ID: id, Revision: lastRevision.Add(1)})
}

// begin makes the first sweep, at 0, whose event "first" stays for good.
func begin(t *testing.T, s *SQLStore, providers ...string) {
	t.Helper()
	for _, provider := range providers {
		if _, err := deliverTo(s, provider, "first"); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := s.SuiteReplay().SweepDirectoryEvents(context.Background(), 0, 100); err != nil {
		t.Fatal(err)
	}
}

func TestSweepDirectoryEvents(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	s := auditTestStore(t)
	begin(t, s, "kyidentity", "other")
	base, notes := directoryEventRows(t, s)
	add := func(provider, id string) {
		t.Helper()
		if _, err := s.db.ExecContext(ctx, s.rebind(`INSERT INTO directory_sync_events (provider, event_id) VALUES (?, ?)`), provider, id); err != nil {
			t.Fatal(err)
		}
	}
	for i := range DirectoryEventBatch + 1 {
		add("kyidentity", fmt.Sprintf("evt-%05d", i))
	}
	const keep = 100
	sweep := func(now int64, more bool, events, times int) {
		t.Helper()
		got, err := s.SuiteReplay().SweepDirectoryEvents(ctx, now, keep)
		if err != nil {
			t.Fatal(err)
		}
		if e, n := directoryEventRows(t, s); got != more || e-base != events || n-notes != times {
			t.Fatalf("at %d: more %v, %d events, %d times; want %v, %d, %d", now, got, e-base, n-notes, more, events, times)
		}
	}
	sweep(1, true, DirectoryEventBatch+1, DirectoryEventBatch)
	sweep(2, false, DirectoryEventBatch+1, DirectoryEventBatch+1)
	// The time noted first stays, and the batch goes with its end.
	sweep(100, false, DirectoryEventBatch+1, DirectoryEventBatch+1)
	if fresh, err := deliver(s, "evt-00000"); err != nil || fresh {
		t.Fatalf("a repeat within its time applied: %v", err)
	}
	add("other", "evt-00000")
	sweep(101, true, 2, 2)
	sweep(102, false, 1, 1)
	// A time goes only with its event: no server's Prune takes it.
	if err := s.SuiteReplay().Prune(ctx, 1<<62); err != nil {
		t.Fatal(err)
	}
	sweep(200, false, 1, 1)
	sweep(201, false, 0, 0)
}

// Only its ID stops a -1 message and those before it from applying again, so these IDs stay for good.
func TestSweepKeepsDirectoryEventsUpToARestore(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	s := auditTestStore(t)
	const keep = 100
	sweep := func(now int64) {
		t.Helper()
		if _, err := s.SuiteReplay().SweepDirectoryEvents(ctx, now, keep); err != nil {
			t.Fatal(err)
		}
	}
	send := func(provider, id string, revision int64) {
		t.Helper()
		if _, err := s.Users().FenceDirectorySubject(ctx, &User{SSOProvider: provider, SSOSubject: "kid-" + id}, "https://id.example", DirectoryEvent{ID: id, Revision: revision}); err != nil {
			t.Fatal(err)
		}
	}
	left := func(when, want string) {
		t.Helper()
		rows, err := s.db.QueryContext(ctx, `SELECT provider, event_id FROM directory_sync_events`)
		if err != nil {
			t.Fatal(err)
		}
		defer rows.Close()
		var got []string
		for rows.Next() {
			var provider, id string
			if err := rows.Scan(&provider, &id); err != nil {
				t.Fatal(err)
			}
			if len(id) < 8 { // not the backlog
				got = append(got, provider+"/"+id)
			}
		}
		slices.Sort(got)
		if strings.Join(got, " ") != want {
			t.Fatalf("%s: %v are left, want %s", when, got, want)
		}
	}
	begin(t, s, "a", "b")
	send("a", "one", 1)
	send("b", "one", 1)
	sweep(1000) // by a server whose clock is ahead
	send("a", "two", -1)
	// More IDs than one batch: the last ones get their time after the restore was there to see.
	backlog := func(name string) {
		t.Helper()
		for i := range DirectoryEventBatch {
			if _, err := s.db.ExecContext(ctx, s.rebind(`INSERT INTO directory_sync_events (provider, event_id) VALUES ('a', ?)`), fmt.Sprintf("%s-%05d", name, i)); err != nil {
				t.Fatal(err)
			}
		}
	}
	backlog("backlog")
	sweep(10)
	sweep(70)
	send("a", "three", 2)
	sweep(1001)
	left("before the time", "a/first a/one a/three a/two b/first b/one")
	sweep(1100)
	left("after 100 s", "a/first a/one a/three a/two b/first")
	sweep(1101)
	left("after the restore's time", "a/first a/one a/two b/first")
	if e, _ := directoryEventRows(t, s); e != DirectoryEventBatch+4 {
		t.Fatalf("%d events are left, want the %d from up to the restore", e, DirectoryEventBatch+4)
	}
	// The next restore protects what is there by then; an older one's note no longer counts.
	send("a", "four", 3)
	sweep(1200)
	send("a", "five", -1)
	backlog("another")
	sweep(1300)
	sweep(1310)
	send("a", "six", 4)
	sweep(1311)
	sweep(5000)
	left("after a second restore", "a/first a/five a/four a/one a/two b/first")
	if e, _ := directoryEventRows(t, s); e != 2*DirectoryEventBatch+6 {
		t.Fatalf("%d events are left, want the %d from up to the second restore", e, 2*DirectoryEventBatch+6)
	}
	if fresh, err := deliverTo(s, "a", "five"); err != nil || fresh {
		t.Fatalf("a restore's message applied twice: %v", err)
	}
}

// A suite partner's event ID has no effect on directory messages, whatever it says.
func TestSuiteEventIDsLeaveDirectoryEventsAlone(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	s := auditTestStore(t)
	for _, id := range []string{"evt-1", "directory:kyidentity:evt-1", "directorykyidentityevt-1", "directory kyidentity evt-1"} {
		if fresh, err := s.SuiteReplay().Record(ctx, id, 1, 2); err != nil || !fresh {
			t.Fatal(fresh, err)
		}
	}
	if fresh, err := deliver(s, "evt-1"); err != nil || !fresh {
		t.Fatalf("a new message was taken for a repeat: %v", err)
	}
	if _, err := s.SuiteReplay().SweepDirectoryEvents(ctx, 200, 100); err != nil {
		t.Fatal(err)
	}
	if fresh, err := deliver(s, "evt-1"); err != nil || fresh {
		t.Fatalf("a repeat applied: %v", err)
	}
}

// Whatever two sweeping servers do meanwhile, a message within its time applies once.
func TestDirectoryEventsAreSweptWhileTheyRepeat(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	s := auditTestStore(t)
	begin(t, s, "kyidentity")
	const old = 200
	for i := range old {
		if _, err := s.db.ExecContext(ctx, s.rebind(`INSERT INTO directory_sync_events (provider, event_id) VALUES ('kyidentity', ?)`), fmt.Sprint("old-", i)); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := s.SuiteReplay().SweepDirectoryEvents(ctx, 1, 100); err != nil {
		t.Fatal(err)
	}
	var sweeps, senders sync.WaitGroup
	stop := make(chan struct{})
	for range 2 {
		sweeps.Go(func() {
			for {
				if _, err := s.SuiteReplay().SweepDirectoryEvents(ctx, 150, 100); err != nil {
					t.Error(err)
					return
				}
				select {
				case <-stop:
					return
				default:
				}
			}
		})
	}
	const ids = 40
	var used [ids]atomic.Int32
	for range 4 {
		senders.Go(func() {
			for range 3 {
				for i := range ids {
					fresh, err := deliver(s, fmt.Sprint("evt-", i))
					if err != nil {
						t.Error(err)
						return
					}
					if fresh {
						used[i].Add(1)
					}
				}
			}
		})
	}
	senders.Wait()
	close(stop)
	sweeps.Wait()
	for i := range used {
		if n := used[i].Load(); n != 1 {
			t.Errorf("event %d applied %d times", i, n)
		}
	}
	if e, _ := directoryEventRows(t, s); e != ids+1 {
		t.Errorf("%d events are left, want the first and the %d new ones", e, ids)
	}
}
