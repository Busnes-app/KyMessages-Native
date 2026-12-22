package chat

import (
	"context"
	"log"
	"sort"
	"sync"
	"time"
)

// While the server cannot decide who may be served, every call on this pod ends. One pass
// clears rooms in parallel, unavailableWorkers at a time and each within the room timeout
// (defaultUnavailableRoomTimeout). Rooms whose last attempt failed on their own (an error or
// the room timeout while the pass was still running) go last; the others go first, the ones
// tried longest ago (never tried first) ahead. A pass inside the 10 s reconciliation timeout
// therefore spends at most 8 x 3 s on rooms known to fail only after every other room started,
// and a slow or failing room holds up only its own worker.
const (
	unavailableWorkers            = 8
	defaultUnavailableRoomTimeout = 3 * time.Second
)

// evictAllUnavailable takes every peer, members and guests alike (LiveKit participants
// included), out of every call on this pod: the same seat eviction as a revocation and nothing
// else. It logs only counts. more reports that a room other than those that failed on their own
// was not finished in this pass (not started, or cut off when ctx ended): the caller then runs
// the next pass at once instead of after its interval. Rooms that failed on their own wait for
// the regular pass, so a failing store is not retried back to back.
func (m *CallManager) evictAllUnavailable(ctx context.Context) (more bool) {
	m.mu.Lock()
	if m.unavailableTried == nil {
		m.unavailableTried = map[string]int64{}
		m.unavailableFailed = map[string]bool{}
	}
	m.unavailablePass++
	pass := m.unavailablePass
	roomTimeout := m.unavailableRoomTimeout
	if roomTimeout <= 0 {
		roomTimeout = defaultUnavailableRoomTimeout
	}
	seats := make(map[string][]string, len(m.calls))
	rooms := make([]string, 0, len(m.calls))
	for roomID, c := range m.calls {
		rooms = append(rooms, roomID)
		for _, p := range c.peers {
			seats[roomID] = append(seats[roomID], p.UserID)
		}
	}
	for roomID := range m.unavailableTried {
		if m.calls[roomID] == nil {
			delete(m.unavailableTried, roomID)
			delete(m.unavailableFailed, roomID)
		}
	}
	tried := make(map[string]int64, len(m.unavailableTried))
	for roomID, p := range m.unavailableTried {
		tried[roomID] = p
	}
	failedBefore := make(map[string]bool, len(m.unavailableFailed))
	for roomID := range m.unavailableFailed {
		failedBefore[roomID] = true
	}
	m.mu.Unlock()
	if len(rooms) == 0 {
		return false
	}
	sort.Slice(rooms, func(i, j int) bool {
		a, b := rooms[i], rooms[j]
		if failedBefore[a] != failedBefore[b] {
			return !failedBefore[a]
		}
		if tried[a] != tried[b] {
			return tried[a] < tried[b]
		}
		return a < b
	})

	var (
		mu             sync.Mutex
		next           int
		started, fails int
		done           = make(map[string]bool, len(rooms))
		wg             sync.WaitGroup
	)
	take := func() (string, bool) {
		mu.Lock()
		defer mu.Unlock()
		if next == len(rooms) || ctx.Err() != nil {
			return "", false
		}
		roomID := rooms[next]
		next++
		started++
		m.mu.Lock()
		m.unavailableTried[roomID] = pass
		m.mu.Unlock()
		return roomID, true
	}
	for w := 0; w < min(unavailableWorkers, len(rooms)); w++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for {
				roomID, ok := take()
				if !ok {
					return
				}
				rctx, cancel := context.WithTimeout(ctx, roomTimeout)
				var failed bool
				for _, userID := range seats[roomID] {
					if err := m.leave(rctx, roomID, userID); err != nil {
						failed = true
					}
				}
				cancel()
				// A failure after the pass ended says nothing about the room.
				finished := !failed || ctx.Err() == nil
				m.mu.Lock()
				if !failed {
					delete(m.unavailableFailed, roomID)
				} else if finished {
					m.unavailableFailed[roomID] = true
				}
				m.mu.Unlock()
				mu.Lock()
				done[roomID] = finished
				if failed {
					fails++
				}
				mu.Unlock()
			}
		}()
	}
	wg.Wait()
	for _, roomID := range rooms {
		if !done[roomID] && !failedBefore[roomID] {
			more = true
			break
		}
	}
	if fails > 0 || started < len(rooms) {
		log.Printf("[CALL] unavailable: %d of %d calls ended, %d failed, %d left for the next pass",
			started-fails, len(rooms), fails, len(rooms)-started)
	}
	return more
}
