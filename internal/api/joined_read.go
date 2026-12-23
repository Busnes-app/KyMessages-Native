package api

import (
	"context"
	"sync"
	"time"
)

// joinedRead runs one read at a time for all its callers. A caller shares a read only if that
// read begins after it asked: a read already running may have been answered before the change the
// caller wants to see.
type joinedRead struct {
	mu   sync.Mutex
	next *readRun // accepts callers; nil when no read is waiting to begin
	last *readRun // the newest one, for the next to wait for
}

type readRun struct {
	done chan struct{}
	err  error
}

// do returns the shared read's error, or ctx's when the caller stops waiting. The read goes on
// for the others: it does not end with ctx, only with timeout.
func (j *joinedRead) do(ctx context.Context, timeout time.Duration, read func(context.Context) error) error {
	j.mu.Lock()
	run := j.next
	if run == nil {
		run = &readRun{done: make(chan struct{})}
		before := j.last
		j.next, j.last = run, run
		go func() {
			if before != nil {
				<-before.done
			}
			j.mu.Lock()
			j.next = nil
			j.mu.Unlock()
			rctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), timeout)
			defer cancel()
			defer close(run.done)
			run.err = read(rctx)
		}()
	}
	j.mu.Unlock()
	select {
	case <-run.done:
		return run.err
	case <-ctx.Done():
		return ctx.Err()
	}
}
