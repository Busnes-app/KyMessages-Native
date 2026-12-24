package chat

import (
	"context"
	"log"
	"time"

	"github.com/Busnes-app/ky_server_base/internal/store"
)

const (
	// blockedAfter is the least time between an answer and a link given up: the app waits longer.
	blockedAfter = 4 * time.Second
	// blockedPerDay is how many blocked pairs of one person, and of one room, count per day.
	blockedPerDay = 5
)

// directPair is what this server has seen of the direct link between two people of a call.
type directPair struct {
	offeredBy string
	answered  time.Time // when the other one answered that offer
	blocked   bool      // counted
}

func pairOf(a, b string) [2]string { return [2]string{min(a, b), max(a, b)} }

// noteSignalLocked remembers that from answered an offer of to. The caller holds the manager's mu.
func (c *activeCall) noteSignalLocked(from, to, kind string) {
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
}

// blockedToday counts a day's blocked pairs per person and room, in memory only.
type blockedToday struct {
	day string
	n   map[string]int
}

// take reports whether every one of ids has a count left today, and then uses one of each.
func (b *blockedToday) take(now time.Time, ids ...string) bool {
	if day := now.UTC().Format(time.DateOnly); b.day != day {
		b.day, b.n = day, make(map[string]int)
	}
	for _, id := range ids {
		if b.n[id] >= blockedPerDay {
			return false
		}
	}
	for _, id := range ids {
		b.n[id]++
	}
	return true
}

// countBlockedPair adds a pair of people whose direct link never worked to the day's count, once
// per call. It counts only a link both sides negotiated through this server, and only so many a
// day per person and room. The count is all that is stored: no names, addresses, rooms or orgs.
func (m *CallManager) countBlockedPair(ctx context.Context, userID string, frame ClientFrame) {
	now := time.Now()
	m.mu.Lock()
	c := m.calls[frame.RoomID]
	if c == nil || c.session.ID != frame.CallID || c.session.Mode != store.CallModeP2PMesh {
		m.mu.Unlock()
		return
	}
	to := c.peers[frame.ToPeerID]
	inCall := false
	for _, p := range c.peers {
		inCall = inCall || p.UserID == userID
	}
	if !inCall || to == nil || to.UserID == userID {
		m.mu.Unlock()
		return
	}
	pair := c.pairs[pairOf(userID, to.UserID)]
	if pair == nil || pair.blocked || pair.answered.IsZero() || now.Sub(pair.answered) < blockedAfter || !m.blocked.take(now, frame.RoomID, userID, to.UserID) {
		m.mu.Unlock()
		return
	}
	first := true
	for _, other := range c.pairs {
		first = first && !other.blocked
	}
	pair.blocked = true
	m.mu.Unlock()
	if err := m.chatStore.CountBlockedPair(ctx, now, first); err != nil {
		log.Printf("[CALL] a pair without a direct link was not counted: %v", err)
	}
}
