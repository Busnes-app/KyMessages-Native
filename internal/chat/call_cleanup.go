package chat

import (
	"context"
	"errors"
	"log"

	"github.com/Busnes-app/ky_server_base/internal/rtc"
	"github.com/Busnes-app/ky_server_base/internal/store"
)

// SetCleanupLease elects one multi-mode replica to reconcile opaque call cleanup.
func (m *CallManager) SetCleanupLease(fn func(context.Context) (bool, error)) { m.cleanupLease = fn }

// DrainCleanup keeps failed SFU work durable. Targeted erasure/purge drains its complete
// queue before acknowledging; the leased shared sweep takes one bounded fair batch. In single
// mode a retirement only another LiveKit server can confirm is not done: once the rest is,
// ErrCallRetirementHeld.
func (m *CallManager) DrainCleanup(ctx context.Context, tenantID, userID string) error {
	return m.drainCleanup(ctx, tenantID, userID, tenantID != "" || userID != "", false)
}

// DrainAllCleanup synchronously drains every queued SFU call eviction across all
// tenants before returning, failing closed if LiveKit is unavailable or any
// retirement fails. Used during startup so migration-queued rooms are retired
// before the server begins serving traffic. In single mode, rooms only another LiveKit server
// can retire (LiveKit switched off, or pointed elsewhere) stay queued with a warning instead:
// startup no longer waits for a server that may never come back, and removals touching those
// rooms report pending. A room on the configured server that cannot be retired still fails
// startup.
func (m *CallManager) DrainAllCleanup(ctx context.Context) error {
	return m.drainCleanup(ctx, "", "", true, true)
}

func (m *CallManager) drainCleanup(ctx context.Context, tenantID, userID string, drainAll, startup bool) error {
	if m.chatStore == nil {
		return nil
	}
	for {
		var queue store.CallEvictionQueue
		var err error
		if m.routing != nil {
			queue.Work, err = m.chatStore.PendingCallEvictions(ctx, tenantID, userID, 200)
		} else {
			queue, err = m.chatStore.PendingCallEvictionsOn(ctx, m.sfuServer(), tenantID, userID, 200, unknownServerWait)
		}
		if err != nil {
			return err
		}
		if len(queue.Work) == 0 {
			if m.routing != nil {
				return m.chatStore.ClearPendingBlobDeletes(ctx, nil)
			}
			if queue.Held == 0 {
				return nil
			}
			if !startup {
				return ErrCallRetirementHeld
			}
			if other := queue.Held - queue.Waiting; other > 0 {
				log.Printf("[CALL] WARNING: %d queued call room retirements wait for the LiveKit server that issued them (KY_LIVEKIT_URL is unset or names another server); removals from those calls report pending until it is configured again or `kymessages forget-call-server` drops a server shut down for good", other)
			}
			if queue.Waiting > 0 {
				log.Printf("[CALL] WARNING: %d queued call rooms were recorded by an older version without their LiveKit server, and the configured server does not have them; each is cleared %s after that answer, when no token for it can still be valid. If KY_LIVEKIT_URL was changed in the same step as the upgrade, someone still connected to the old server may stay connected until then or longer", queue.Waiting, unknownServerWait)
			}
			return nil
		}
		if m.livekit == nil {
			return ErrSFUUnavailable // multi mode: single mode without LiveKit has no work, only held rows
		}
		var failed []error
		for _, e := range queue.Work {
			if err := ctx.Err(); err != nil {
				failed = append(failed, err)
				break
			}
			var found bool
			if m.routing == nil && e.PeerID != "" {
				// Single-tenant participant departure: evict the departed participant
				// without terminating surviving members' ongoing media.
				found, err = m.livekit.RemoveParticipantFound(ctx, e.LiveKitRoom, e.PeerID)
			} else {
				if m.routing == nil {
					// The room is deleted even when moving its survivors failed: retirement
					// fails closed, and the survivors' setup is retried on its own.
					reason := "guest_revoked"
					if e.UserID != "" {
						reason = "member_removed" // a removal's retirement (call_removal.go)
					}
					if perr := m.prepareSingleRoomRetirement(ctx, e.TenantID, e.LiveKitRoom, reason, ""); perr != nil {
						failed = append(failed, perr)
					}
				}
				// Revocation retires the old media epoch, not only one current connection.
				found, err = m.livekit.DeleteRoomFound(ctx, e.LiveKitRoom)
			}
			clear := err == nil
			if clear && !found && m.routing == nil && e.Server == "" {
				// Nobody knows this room's server: "not found" may be another server's answer.
				clear, err = m.chatStore.GoneFromUnknownServer(ctx, e, unknownServerWait)
			}
			if clear {
				err = m.chatStore.ClearCallEviction(ctx, e)
			}
			if err != nil {
				failed = append(failed, err)
			}
		}
		if err := errors.Join(failed...); err != nil {
			return err
		}
		if !drainAll {
			if m.routing != nil {
				return m.chatStore.ClearPendingBlobDeletes(ctx, nil)
			}
			return nil
		}
	}
}

// unknownServerWait is how long a room whose LiveKit server nobody knows (an older version
// recorded it) stays queued after the configured server first answers that it does not have it:
// every join token lasts rtc.DefaultTokenTTL, so none minted before that answer is still valid
// then, whichever server issued it. A participant still connected to another server keeps its
// connection (LiveKit refreshes connected participants' tokens): the operator rule "upgrade
// first, then change the server" covers that.
const unknownServerWait = rtc.DefaultTokenTTL
