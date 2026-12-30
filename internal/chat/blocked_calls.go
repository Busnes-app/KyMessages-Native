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
// exchanged both. The caller holds the manager's mu.
func (c *activeCall) noteSignalLocked(from, to, kind string) bool {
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
// counted it, and this one adds nothing.
type directCount struct {
	decided bool // whether this call counts, once two people have tried
	counts  bool
	day     time.Time              // when they first did: all its numbers go to that day
	blocked map[[2]string]struct{} // the pairs counted, also after someone left and came back
	due     store.DirectCalls      // not stored yet
	storing bool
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
		d.decided, d.day = true, time.Now()
		if d.counts = m.takeCountedLocked(d.day, c.session.RoomID, a, b); d.counts {
			d.due.Tried = 1
			m.storeCountLocked(d)
		}
	}
	return d.counts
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
	if d.blocked == nil {
		d.blocked = make(map[[2]string]struct{})
		d.due.Blocked = 1
	}
	d.blocked[who] = struct{}{}
	d.due.Pairs++
	m.storeCountLocked(d)
}

// storeCountLocked stores what is due of d in the background: no signal waits for it. What fails is
// tried again after each of countRetry, and then with the call's next number. The caller holds m.mu.
func (m *CallManager) storeCountLocked(d *directCount) {
	if d.storing {
		return
	}
	d.storing = true
	m.counting.Go(func() {
		m.mu.Lock()
		defer m.mu.Unlock()
		defer func() { d.storing = false }()
		for failed := 0; d.due != (store.DirectCalls{}); {
			n := d.due
			d.due = store.DirectCalls{}
			m.mu.Unlock()
			ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
			err := m.chatStore.CountDirectCalls(ctx, d.day, n)
			cancel()
			if err != nil {
				log.Printf("[CALL] a direct call was not counted: %v", err)
			}
			m.mu.Lock()
			if err == nil {
				continue
			}
			if errors.Is(err, store.ErrCountUnknown) {
				// Adding more could count a call as blocked that is not among the tried.
				d.counts, d.due = false, store.DirectCalls{}
				return
			}
			d.due = store.DirectCalls{Tried: n.Tried + d.due.Tried, Blocked: n.Blocked + d.due.Blocked, Pairs: n.Pairs + d.due.Pairs}
			if failed == len(m.countRetry) {
				return
			}
			pause := m.countRetry[failed]
			failed++
			m.mu.Unlock()
			time.Sleep(pause)
			m.mu.Lock()
		}
	})
}
