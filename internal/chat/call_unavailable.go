package chat

import (
	"context"
	"log"
	"sort"
	"sync"
	"time"
)

// While the server cannot decide who may be served, every call on this pod ends. One pass
// clears rooms in parallel, unavailableWorkers at a time and each within unavailableRoomTimeout,
// starting with the rooms tried longest ago (never tried first). A pass inside the 10 s
// reconciliation timeout therefore starts at least 8 x 3 = 24 rooms, a failing or slow room
// holds up only its own worker, and every room is tried again within ceil(rooms / 24) passes.
const (
	unavailableWorkers     = 8
	unavailableRoomTimeout = 3 * time.Second
)

// evictAllUnavailable takes every peer, members and guests alike (LiveKit participants
// included), out of every call on this pod: the same seat eviction as a revocation and nothing
// else. It logs only counts.
func (m *CallManager) evictAllUnavailable(ctx context.Context) {
	m.mu.Lock()
	if m.unavailableTried == nil {
		m.unavailableTried = map[string]int64{}
	}
	m.unavailablePass++
	pass := m.unavailablePass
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
		}
	}
	tried := make(map[string]int64, len(m.unavailableTried))
	for roomID, p := range m.unavailableTried {
		tried[roomID] = p
	}
	m.mu.Unlock()
	if len(rooms) == 0 {
		return
	}
	sort.Slice(rooms, func(i, j int) bool {
		if a, b := tried[rooms[i]], tried[rooms[j]]; a != b {
			return a < b
		}
		return rooms[i] < rooms[j]
	})

	var (
		mu             sync.Mutex
		next           int
		started, fails int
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
				m.mu.Lock()
				m.unavailableTried[roomID] = pass
				m.mu.Unlock()
				rctx, cancel := context.WithTimeout(ctx, unavailableRoomTimeout)
				var failed bool
				for _, userID := range seats[roomID] {
					if err := m.leave(rctx, roomID, userID); err != nil {
						failed = true
					}
				}
				cancel()
				if failed {
					mu.Lock()
					fails++
					mu.Unlock()
				}
			}
		}()
	}
	wg.Wait()
	if fails > 0 || started < len(rooms) {
		log.Printf("[CALL] unavailable: %d of %d calls ended, %d failed, %d left for the next pass",
			started-fails, len(rooms), fails, len(rooms)-started)
	}
}
