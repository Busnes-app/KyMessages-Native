package store

import (
	"context"
	"fmt"
	"sync"
	"sync/atomic"
	"testing"
)

func directoryEventRows(t *testing.T, s *SQLStore) (waiting, kept int) {
	t.Helper()
	if err := s.db.QueryRowContext(context.Background(), `SELECT (SELECT COUNT(*) FROM directory_sync_events), (SELECT COUNT(*) FROM suite_replay_events)`).Scan(&waiting, &kept); err != nil {
		t.Fatal(err)
	}
	return waiting, kept
}

// spend uses id as a delivery does: a used one writes nothing.
func spend(s *SQLStore, provider, id string) (bool, error) {
	ctx := context.Background()
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return false, err
	}
	defer tx.Rollback()
	fresh, err := spendDirectoryEvent(ctx, s, tx, provider, id)
	if err != nil || !fresh {
		return false, err
	}
	return true, tx.Commit()
}

func TestKeepDirectoryEvents(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	s := auditTestStore(t)
	for i := range DirectoryEventBatch + 1 {
		if _, err := s.db.ExecContext(ctx, s.rebind(`INSERT INTO directory_sync_events (provider, event_id) VALUES ('kyidentity', ?)`), fmt.Sprintf("evt-%05d", i)); err != nil {
			t.Fatal(err)
		}
	}
	// Another sender's ID of the same name is another event.
	if fresh, err := s.SuiteReplay().Record(ctx, "evt-00000", 1, 50); err != nil || !fresh {
		t.Fatal(fresh, err)
	}
	keep := func(expires int64, waiting, kept int) {
		t.Helper()
		if err := s.SuiteReplay().KeepDirectoryEvents(ctx, 1, expires); err != nil {
			t.Fatal(err)
		}
		if w, k := directoryEventRows(t, s); w != waiting || k != kept {
			t.Fatalf("%d wait and %d are kept, want %d and %d", w, k, waiting, kept)
		}
	}
	keep(100, 1, DirectoryEventBatch+1)
	keep(200, 0, DirectoryEventBatch+2)
	for _, id := range []string{"evt-00000", fmt.Sprintf("evt-%05d", DirectoryEventBatch)} {
		if fresh, err := spend(s, "kyidentity", id); err != nil || fresh {
			t.Fatalf("%s is unused: %v %v", id, fresh, err)
		}
	}
	if fresh, err := spend(s, "other", "evt-00001"); err != nil || !fresh {
		t.Fatalf("another provider's event was refused: %v", err)
	}
	// An older version, which reads one table only, may use a moved ID again: its end stays.
	if _, err := s.db.ExecContext(ctx, `INSERT INTO directory_sync_events (provider, event_id) VALUES ('kyidentity', 'evt-00002')`); err != nil {
		t.Fatal(err)
	}
	keep(300, 0, DirectoryEventBatch+3)
	if err := s.SuiteReplay().Prune(ctx, 100); err != nil {
		t.Fatal(err)
	}
	if w, k := directoryEventRows(t, s); w != 0 || k != 2 {
		t.Fatalf("after the first end %d wait and %d are kept, want 0 and 2", w, k)
	}
}

// Whatever two sweeping servers do meanwhile, an ID is used once.
func TestDirectoryEventMovedWhileItIsRepeated(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	s := auditTestStore(t)
	stop := make(chan struct{})
	var sweeps, senders sync.WaitGroup
	for range 2 {
		sweeps.Go(func() {
			for {
				select {
				case <-stop:
					return
				default:
				}
				if err := s.SuiteReplay().KeepDirectoryEvents(ctx, 1, 100); err != nil {
					t.Error(err)
					return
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
					fresh, err := spend(s, "kyidentity", fmt.Sprint("evt-", i))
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
			t.Errorf("event %d was used %d times", i, n)
		}
	}
}
