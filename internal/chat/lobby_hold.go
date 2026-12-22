package chat

import "context"

// A guest session ends when its leave grace runs out, but never while the server cannot answer
// (the org directory is stale or the database does not answer): the guest could not have come
// back. Such a guest is held instead. Held guests are re-checked every quarter grace; once the
// server answers again each gets a full leave grace, counted from then. A real end (removal,
// revoked link, closed meeting, expiry) still deletes at once.

// SetAvailability sets the check for whether the server can answer guests. Nil means always.
// Call it before serving.
func (l *LobbyManager) SetAvailability(available func(ctx context.Context) bool) {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.available = available
}

// availableNow runs the availability check. Never call it holding l.mu.
func (l *LobbyManager) availableNow() bool {
	l.mu.Lock()
	available := l.available
	l.mu.Unlock()
	if available == nil {
		return true
	}
	ctx, cancel := context.WithTimeout(context.Background(), sharedLobbyTimeout)
	defer cancel()
	return available(ctx)
}

// HoldDisconnect is HandleDisconnect for a guest whose socket closed because the server could
// not answer: no leave grace starts until the server answers again.
func (l *LobbyManager) HoldDisconnect(guestID string, remainingConns int) {
	if remainingConns > 0 {
		return
	}
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.db != nil {
		delete(l.live, guestID)
		if t := l.timers[guestID]; t != nil {
			t.Stop()
			delete(l.timers, guestID)
		}
		l.holdLocked(guestID)
		return
	}
	s := l.byGuestID[guestID]
	if s == nil {
		return
	}
	if s.leaveTimer != nil {
		s.leaveTimer.Stop()
		s.leaveTimer = nil
	}
	l.holdLocked(guestID)
}

func (l *LobbyManager) holdLocked(guestID string) {
	if l.held == nil {
		l.held = make(map[string]struct{})
	}
	l.held[guestID] = struct{}{}
	if l.holdTimer == nil {
		l.holdTimer = l.afterFunc(l.leaveGrace/4, l.holdTick)
	}
}

// holdTick keeps held sessions present (multi mode) and, once the server answers, starts each
// held guest's full leave grace.
func (l *LobbyManager) holdTick() {
	l.mu.Lock()
	l.holdTimer = nil
	ids := make([]string, 0, len(l.held))
	for id := range l.held {
		ids = append(ids, id)
	}
	l.mu.Unlock()
	if len(ids) == 0 {
		return
	}
	ok := l.availableNow()
	if l.db != nil {
		ctx, cancel := context.WithTimeout(context.Background(), sharedLobbyTimeout)
		if err := l.db.Touch(ctx, ids...); err != nil {
			ok = false
		}
		cancel()
	}
	l.mu.Lock()
	defer l.mu.Unlock()
	if ok {
		for _, id := range ids {
			if _, still := l.held[id]; !still {
				continue // reconnected or ended meanwhile
			}
			delete(l.held, id)
			if l.db != nil {
				if _, connected := l.live[id]; !connected && l.timers[id] == nil {
					l.armDepartureLocked(id)
				}
			} else if s := l.byGuestID[id]; s != nil && s.leaveTimer == nil {
				l.armLeaveLocked(s)
			}
		}
	}
	if len(l.held) > 0 && l.holdTimer == nil {
		l.holdTimer = l.afterFunc(l.leaveGrace/4, l.holdTick)
	}
}

// HeldForTest reports whether guestID is held on this replica.
func (l *LobbyManager) HeldForTest(guestID string) bool {
	l.mu.Lock()
	defer l.mu.Unlock()
	_, ok := l.held[guestID]
	return ok
}
