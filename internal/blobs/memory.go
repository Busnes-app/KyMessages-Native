package blobs

import (
	"context"
	"errors"
	"slices"
	"sync"
	"time"
)

// ErrBusy: the server handles as many files as its memory allows; the caller may try again.
var ErrBusy = errors.New("blobs: too many files at once")

const (
	// memoryTotal bounds the files S3Store holds in memory at once, whatever their number: a
	// sealed file is one block that can be read only as a whole. A larger file goes alone.
	memoryTotal = 64 << 20
	// memoryPerson is one person's share of it. A larger file is that person's only one.
	memoryPerson = memoryTotal / 2
	// memoryWait is how long a file waits for its room. It is held only while the file is fetched
	// and opened or sealed and stored, never while a client sends or receives it.
	memoryWait = 10 * time.Second
	// memoryWaiting is how many files of one person may wait; one more is refused at once.
	memoryWaiting = 32
)

// memoryGate hands out memoryTotal bytes in the order asked, but whoever just had room waits behind
// everyone else, so nobody can hold it alone. Someone at their own share is passed over; a file that
// waits for the server's room is not, so small ones can't starve a large one.
type memoryGate struct {
	mu      sync.Mutex
	used    int64
	persons map[string]int64
	queue   []*memoryWaiter
	wait    time.Duration
}

type memoryWaiter struct {
	person string
	bytes  int64
	ready  chan struct{}
}

func newMemoryGate() *memoryGate {
	return &memoryGate{persons: map[string]int64{}, wait: memoryWait}
}

// acquire waits for room for a file of person's and returns its release, or ErrBusy after the
// gate's wait, or ctx's error.
func (g *memoryGate) acquire(ctx context.Context, person string, bytes int64) (func(), error) {
	w := &memoryWaiter{person: person, bytes: min(bytes, memoryTotal), ready: make(chan struct{})}
	g.mu.Lock()
	waiting := 0
	for _, q := range g.queue {
		if q.person == person {
			waiting++
		}
	}
	if waiting >= memoryWaiting {
		g.mu.Unlock()
		return nil, ErrBusy
	}
	g.queue = append(g.queue, w)
	g.admit()
	g.mu.Unlock()

	timer := time.NewTimer(g.wait)
	defer timer.Stop()
	var err error
	select {
	case <-w.ready:
		return func() { g.release(w) }, nil
	case <-ctx.Done():
		err = ctx.Err()
	case <-timer.C:
		err = ErrBusy
	}
	g.mu.Lock()
	defer g.mu.Unlock()
	if i := slices.Index(g.queue, w); i >= 0 {
		g.queue = slices.Delete(g.queue, i, i+1)
	} else {
		g.free(w) // admitted at the same moment
	}
	g.admit() // it may have held up the others
	return nil, err
}

func (g *memoryGate) release(w *memoryWaiter) {
	g.mu.Lock()
	defer g.mu.Unlock()
	g.free(w)
	g.admit()
}

func (g *memoryGate) free(w *memoryWaiter) {
	g.used -= w.bytes
	if g.persons[w.person] -= w.bytes; g.persons[w.person] == 0 {
		delete(g.persons, w.person)
	}
	// Everyone else first; each person's files keep their order.
	slices.SortStableFunc(g.queue, func(a, b *memoryWaiter) int {
		switch {
		case (a.person == w.person) == (b.person == w.person):
			return 0
		case b.person == w.person:
			return -1
		}
		return 1
	})
}

func (g *memoryGate) admit() {
	waiting := g.queue[:0]
	full := false
	for _, w := range g.queue {
		held := g.persons[w.person]
		if full || held > 0 && held+w.bytes > memoryPerson {
			waiting = append(waiting, w)
			continue
		}
		if g.used+w.bytes > memoryTotal {
			full = true
			waiting = append(waiting, w)
			continue
		}
		g.used += w.bytes
		g.persons[w.person] += w.bytes
		close(w.ready)
	}
	clear(g.queue[len(waiting):])
	g.queue = waiting
}
