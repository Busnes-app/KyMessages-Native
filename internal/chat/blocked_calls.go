package chat

import (
	"context"
	"log"
	"maps"
	"slices"
	"time"

	"github.com/Busnes-app/ky_server_base/internal/store"
)

// blockedAfter is the least time between an answer and a link given up: the app waits longer.
const blockedAfter = 4 * time.Second

// directPair is what this server has seen of the direct link between two people of a call.
type directPair struct {
	offeredBy string
	answered  time.Time // when the other one answered that offer
	blocked   bool      // counted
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

// countTriedCall adds a call in which two people exchanged an offer and its answer to the day's
// direct calls, once per call: the store knows it, also after another replica took the call over.
func (m *CallManager) countTriedCall(ctx context.Context, c *activeCall) {
	m.mu.Lock()
	tenant, call := c.session.TenantID, c.session.ID
	due := !c.tried && c.session.Mode == store.CallModeP2PMesh
	c.tried = c.tried || due
	m.mu.Unlock()
	if !due {
		return
	}
	if err := m.chatStore.CountDirectCall(ctx, tenant, call, false); err != nil {
		log.Printf("[CALL] a direct call was not counted: %v", err)
		m.mu.Lock()
		c.tried = false // tried again with the next signal
		m.mu.Unlock()
	}
}

// countBlockedPair adds a pair of people whose direct link never worked to the day's count, once
// for as long as both stay in the call. It counts only a link both sides negotiated through this
// server, so its call is one of those countTriedCall counts; the store adds it there if that failed.
// The counts are all that is stored: no names, addresses, rooms or orgs.
func (m *CallManager) countBlockedPair(ctx context.Context, userID string, frame ClientFrame) {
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
	if pair == nil || pair.blocked || pair.answered.IsZero() || time.Since(pair.answered) < blockedAfter {
		m.mu.Unlock()
		return
	}
	pair.blocked = true
	tenant := c.session.TenantID
	m.mu.Unlock()
	if err := m.chatStore.CountDirectCall(ctx, tenant, frame.CallID, true); err != nil {
		log.Printf("[CALL] a pair without a direct link was not counted: %v", err)
	}
}
