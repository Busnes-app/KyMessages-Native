package api

import (
	"context"
	"time"
)

// Meeting guests are never departed while the server cannot answer them (chat/lobby_hold.go).

// chatDisconnected is the hub's disconnect handler. A guest whose socket closed because the
// server could not answer is held, not departed.
func (s *Server) chatDisconnected(userID string, isGuest bool, remainingConns int, unavailable bool) {
	if !s.config.Tenancy.IsMultiTenant() {
		s.calls.HandleDisconnect(userID, remainingConns)
	}
	if isGuest && unavailable {
		s.lobby.HoldDisconnect(userID, remainingConns)
	} else if isGuest {
		s.lobby.HandleDisconnect(userID, remainingConns)
	}
}

// guestKeepAfterOutage is how long after the last failed guestsServed the shared sweep still
// keeps idle guest sessions, so each replica's held guests are refreshed before it prunes.
const guestKeepAfterOutage = 2 * time.Minute

// guestsServed reports whether guests can be answered now: the org directory is fresh (multi
// mode) and the database answers.
func (s *Server) guestsServed(ctx context.Context) bool {
	ok := !s.tenancyStale(ctx) && (s.store == nil || s.store.Ping(ctx) == nil)
	if !ok {
		s.freshness.guestsUnservedAt.Store(time.Now().UnixNano())
	}
	return ok
}

// KeepIdleGuests reports whether the shared sweep must keep guest sessions no replica refreshed:
// while guests cannot be answered, and for guestKeepAfterOutage after.
func (s *Server) KeepIdleGuests(ctx context.Context) bool {
	if !s.guestsServed(ctx) {
		return true
	}
	at := s.freshness.guestsUnservedAt.Load()
	return at != 0 && time.Since(time.Unix(0, at)) < guestKeepAfterOutage
}
