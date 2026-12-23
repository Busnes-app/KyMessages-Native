package api

import (
	"context"
	"errors"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"
)

// Callers that ask while a read runs share one later read, never the running one, and each gets
// its error. A caller that gives up takes no one else's read with it.
func TestJoinedReadSharesOneReadAtATime(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		var j joinedRead
		var reads, running atomic.Int32
		second := errors.New("second read")
		read := func(ctx context.Context) error {
			if running.Add(1) != 1 {
				t.Error("two reads at a time")
			}
			defer running.Add(-1)
			n := reads.Add(1)
			select {
			case <-time.After(time.Second):
			case <-ctx.Done():
				return ctx.Err()
			}
			if n == 2 {
				return second
			}
			return nil
		}
		var wg sync.WaitGroup
		ask := func(ctx context.Context, want error) {
			wg.Go(func() {
				if err := j.do(ctx, time.Minute, read); !errors.Is(err, want) {
					t.Errorf("do = %v, want %v", err, want)
				}
			})
		}
		first, leave := context.WithCancel(t.Context())
		ask(first, context.Canceled)
		synctest.Wait() // the first read runs
		leave()
		synctest.Wait()
		for range 50 {
			ask(t.Context(), second)
		}
		wg.Wait()
		if n := reads.Load(); n != 2 {
			t.Fatalf("%d reads, want 2", n)
		}
		if err := j.do(t.Context(), time.Minute, read); err != nil || reads.Load() != 3 {
			t.Fatalf("a later call: %v after %d reads, want its own", err, reads.Load())
		}
		if err := j.do(t.Context(), time.Millisecond, read); !errors.Is(err, context.DeadlineExceeded) {
			t.Fatalf("a read past its timeout: %v", err)
		}
	})
}
