package chat

import (
	"context"
	"errors"
	"log"
	"maps"
	"slices"
	"time"

	"github.com/Busnes-app/ky_server_base/internal/store"
)

const (
	// blockedAfter is the least time between an answer and a link given up: the app waits longer.
	blockedAfter = 4 * time.Second
	// countedPerDay is how many direct calls of one person, and of one room, this server counts per
	// day, so that nobody can move the numbers much. A call over it is in neither number. Another server
	// has its own limit: a shared one would have to store who called.
	countedPerDay = 20
	// blockedPairsPerCall is how many pairs one call counts: as many as six people make.
	blockedPairsPerCall = 15
)

// directPair is what this server has seen of the direct link between two people of a call.
type directPair struct {
	offeredBy string
	answered  time.Time // when the other one answered that offer
}

func pairOf(a, b string) [2]string { return [2]string{min(a, b), max(a, b)} }

// noteSignalLocked remembers that from answered an offer of to, and reports whether the two have
// exchanged both. Signals of one person to themselves are no direct call. The caller holds the
// manager's mu.
func (c *activeCall) noteSignalLocked(from, to, kind string) bool {
	if from == to {
		return false
	}
	pair := c.pairs[pairOf(from, to)]
	switch {
	case kind == "offer" && pair == nil:
		if c.pairs == nil {
			c.pairs = make(map[[2]string]*directPair)
		}
		c.pairs[pairOf(from, to)] = &directPair{offeredBy: from}
	case kind == "offer" && pair.answered.IsZero():
		pair.offeredBy = from
	case kind == "answer" && pair != nil && pair.offeredBy == to && pair.answered.IsZero():
		pair.answered = time.Now()
	}
	pair = c.pairs[pairOf(from, to)]
	return pair != nil && !pair.answered.IsZero()
}

// forgetPairsLocked drops the links of someone who left. The caller holds the manager's mu.
func (c *activeCall) forgetPairsLocked(user string) {
	maps.DeleteFunc(c.pairs, func(pair [2]string, _ *directPair) bool { return slices.Contains(pair[:], user) })
}

// directCount is what this server counts of one call. It is in memory only, so nothing stored says
// which call was blocked. A call taken over from another server starts out decided: that one may have
// counted it, and nobody can tell, so this one adds nothing, also if nobody had tried yet.
type directCount struct {
	decided bool // whether this call counts, once two people have tried
	counts  bool
	day     string                 // when they first did: all its numbers go to that day
	lost    int                    // CallManager.countsLost then
	blocked map[[2]string]struct{} // the pairs counted, also after someone left and came back
}

// countedToday counts a day's calls per person and room, in memory only.
type countedToday struct {
	day string
	n   map[string]int
}

// takeCountedLocked reports whether every one of ids has a call left today, and then uses one of
// each. It drops the day's counts once the day is over. The caller holds m.mu.
func (m *CallManager) takeCountedLocked(now time.Time, ids ...string) bool {
	if day := now.UTC().Format(time.DateOnly); m.counted.day != day {
		m.counted = countedToday{day: day, n: make(map[string]int)}
		time.AfterFunc(now.Truncate(24*time.Hour).Add(24*time.Hour).Sub(now), func() {
			m.mu.Lock()
			defer m.mu.Unlock()
			if m.counted.day != time.Now().UTC().Format(time.DateOnly) {
				m.counted = countedToday{}
			}
		})
	}
	for _, id := range ids {
		if m.counted.n[id] >= countedPerDay {
			return false
		}
	}
	for _, id := range ids {
		m.counted.n[id]++
	}
	return true
}

// countTriedLocked adds a direct call to the day's count once two of its people, a and b, have
// exchanged an offer and its answer, and reports whether the call counts. The limit decides about
// the whole call, so the blocked calls are always some of the tried ones. The caller holds m.mu.
func (m *CallManager) countTriedLocked(c *activeCall, a, b string) bool {
	if c.session.Mode != store.CallModeP2PMesh {
		return false
	}
	d := &c.direct
	if !d.decided {
		now := time.Now()
		d.decided, d.day, d.lost = true, now.UTC().Format(time.DateOnly), m.countsLost
		if d.counts = m.takeCountedLocked(now, c.session.RoomID, a, b); d.counts {
			m.addCountLocked(d.day, store.DirectCalls{Tried: 1})
		}
	}
	return d.counts && d.lost == m.countsLost
}

// countBlockedPair adds a pair of people whose direct link never worked to the day's count, once
// per call. It counts only a link both sides negotiated through this server. The numbers per day are
// all that is stored: no names, addresses, rooms or orgs.
func (m *CallManager) countBlockedPair(userID string, frame ClientFrame) {
	m.mu.Lock()
	defer m.mu.Unlock()
	c := m.calls[frame.RoomID]
	if c == nil || c.session.ID != frame.CallID {
		return
	}
	to := c.peers[frame.ToPeerID]
	inCall := false
	for _, p := range c.peers {
		inCall = inCall || p.UserID == userID
	}
	if !inCall || to == nil || to.UserID == userID {
		return
	}
	who := pairOf(userID, to.UserID)
	pair := c.pairs[who]
	if pair == nil || pair.answered.IsZero() || time.Since(pair.answered) < blockedAfter || !m.countTriedLocked(c, userID, to.UserID) {
		return
	}
	d := &c.direct
	if _, done := d.blocked[who]; done || len(d.blocked) >= blockedPairsPerCall {
		return
	}
	n := store.DirectCalls{Pairs: 1}
	if d.blocked == nil {
		d.blocked = make(map[[2]string]struct{})
		n.Blocked = 1
	}
	d.blocked[who] = struct{}{}
	m.addCountLocked(d.day, n)
}

// addCountLocked adds n to a day and stores it in the background: no signal waits for it. What fails
// stays due, with what comes meanwhile, until it is stored or the server stops. The caller holds m.mu.
func (m *CallManager) addCountLocked(day string, n store.DirectCalls) {
	if m.countsClosed {
		return
	}
	if m.countsDue == nil {
		m.countsDue = make(map[string]store.DirectCalls)
	}
	due := m.countsDue[day]
	m.countsDue[day] = store.DirectCalls{Tried: due.Tried + n.Tried, Blocked: due.Blocked + n.Blocked, Pairs: due.Pairs + n.Pairs}
	if !m.countsStoring {
		m.countsStoring = true
		m.counting.Go(m.storeCounts)
	}
}

// FinishCounts stores what is due before the store closes, and counts nothing from then on. What
// cannot be stored before ctx ends is given up, and logged. When it returns, nothing is being stored.
func (m *CallManager) FinishCounts(ctx context.Context) {
	m.mu.Lock()
	if !m.countsClosed {
		m.countsClosed = true
		close(m.countsClosing)
	}
	m.mu.Unlock()
	defer m.endCounts()
	defer context.AfterFunc(ctx, m.endCounts)()
	m.counting.Wait()
}

// storeCounts stores what is due, one day at a time, so a call is never stored as blocked before it
// is stored as tried.
func (m *CallManager) storeCounts() {
	pause, closing := m.countRetry, m.countsClosing
	for {
		m.mu.Lock()
		var day string
		for day = range m.countsDue {
			break
		}
		if day == "" {
			m.countsStoring = false
			m.mu.Unlock()
			return
		}
		if m.countsCtx.Err() != nil {
			var calls int64
			for _, n := range m.countsDue {
				calls += n.Tried
			}
			m.countsDue, m.countsStoring = nil, false
			m.mu.Unlock()
			log.Printf("[CALL] the server stops before %d direct calls, or whether they were blocked, could be counted", calls)
			return
		}
		n := m.countsDue[day]
		delete(m.countsDue, day)
		m.mu.Unlock()

		ctx, cancel := context.WithTimeout(m.countsCtx, 10*time.Second)
		err := m.chatStore.CountDirectCalls(ctx, day, n)
		cancel()
		if err == nil {
			pause = m.countRetry
			continue
		}
		log.Printf("[CALL] direct calls were not counted: %v", err)
		m.mu.Lock()
		if errors.Is(err, store.ErrCountUnknown) {
			// Stored or not, it is not added again. The calls so far may be missing from the tried
			// ones, so none of them counts as blocked: not what came meanwhile, nor from now on.
			m.countsLost++
			delete(m.countsDue, day)
			m.mu.Unlock()
			continue
		}
		due := m.countsDue[day]
		m.countsDue[day] = store.DirectCalls{Tried: n.Tried + due.Tried, Blocked: n.Blocked + due.Blocked, Pairs: n.Pairs + due.Pairs}
		m.mu.Unlock()
		select {
		case <-time.After(pause):
			pause = min(2*pause, time.Minute)
		case <-closing: // try at once, and then often: there is little time left
			closing, pause = nil, m.countRetry/4
		case <-m.countsCtx.Done():
		}
	}
}
