package chat

import (
	"context"
	"errors"
	"log"
	"time"

	"github.com/Busnes-app/ky_server_base/internal/store"
)

// SetCleanupLease elects one multi-mode replica to reconcile opaque call cleanup.
func (m *CallManager) SetCleanupLease(fn func(context.Context) (bool, error)) { m.cleanupLease = fn }

// DrainCleanup keeps failed SFU work durable. Targeted erasure/purge drains its complete
// queue before acknowledging; the leased shared sweep takes one bounded fair batch. In single
// mode a retirement only another LiveKit server can confirm is not done: once the rest is,
// ErrCallRetirementHeld.
func (m *CallManager) DrainCleanup(ctx context.Context, tenantID, userID string) error {
	return m.drainCleanup(ctx, tenantID, userID, nil, tenantID != "" || userID != "", false, false, nil)
}

// DrainRoomCleanup is DrainCleanup for a change to chat rooms roomIDs of tenantID (a meeting
// closed, a guest link revoked or issued): in single mode it retires, and waits for, only the
// queued rooms of those chat rooms' calls, so a room held elsewhere in the org does not hold it
// up; with no rooms nothing waits. Multi mode drains the org's queue as DrainCleanup does.
func (m *CallManager) DrainRoomCleanup(ctx context.Context, tenantID string, roomIDs ...string) error {
	if m.routing != nil {
		return m.DrainCleanup(ctx, tenantID, "")
	}
	if len(roomIDs) == 0 {
		return nil
	}
	return m.drainCleanup(ctx, tenantID, "", roomIDs, true, false, false, nil)
}

// DrainAllCleanup synchronously drains every queued SFU call eviction across all
// tenants before returning, failing closed if LiveKit is unavailable or any
// retirement fails. Used during startup so migration-queued rooms are retired
// before the server begins serving traffic. In single mode, rooms only another LiveKit server
// can retire (LiveKit switched off, or pointed elsewhere), and rooms an older version recorded
// without their server that the configured one does not have, stay queued with a warning
// instead: startup does not wait for a server that may never come back, and removals touching
// those rooms report pending. A room on the configured server that cannot be retired still fails
// startup.
func (m *CallManager) DrainAllCleanup(ctx context.Context) error {
	return m.drainCleanup(ctx, "", "", nil, true, true, m.servers != nil, nil)
}

// errSFUNoAnswer marks a clean-up that ran out of time while it waited for one answer of the SFU,
// as opposed to one with a long queue or a slow database.
var errSFUNoAnswer = errors.New("the SFU does not answer")

// silent names the call servers (with one configured LiveKit: "") that did not answer before and are
// not asked again; nil starts afresh.
func (m *CallManager) drainCleanup(ctx context.Context, tenantID, userID string, roomIDs []string, drainAll, startup, openOnly bool, silent map[string]bool) error {
	if m.chatStore == nil {
		return nil
	}
	if silent == nil && m.servers != nil {
		silent = map[string]bool{}
	}
	for {
		var queue store.CallEvictionQueue
		var err error
		switch {
		case openOnly:
			place, perr := m.callPlace(ctx)
			if perr != nil {
				return perr
			}
			server := ""
			if place.ok {
				server = place.server
			}
			queue.Work, err = m.chatStore.PendingCallEvictionsOf(ctx, server, tenantID, 200)
		case m.routing != nil:
			queue.Work, err = m.chatStore.PendingCallEvictions(ctx, tenantID, userID, 200)
		default:
			queue, err = m.chatStore.PendingCallEvictionsOn(ctx, m.sfuServer(), tenantID, userID, 200, roomIDs...)
		}
		if err != nil {
			return err
		}
		if len(queue.Work) == 0 {
			if m.routing != nil {
				if userID != "" {
					return nil // each row that went did it (ClearCallEviction), and an erasure does it itself
				}
				return m.chatStore.ClearPendingBlobDeletes(ctx, nil)
			}
			if queue.Held() == 0 {
				return nil
			}
			if !startup {
				return ErrCallRetirementHeld
			}
			if queue.Other > 0 {
				log.Printf("[CALL] WARNING: %d queued call room retirements wait for the LiveKit server that issued them (KY_LIVEKIT_URL is unset or names another server); removals from those calls report pending until it is configured again or `kymessages forget-call-server -url <that server> -confirm` drops a server shut down for good", queue.Other)
			}
			if queue.Unrecorded > 0 {
				log.Printf("[CALL] WARNING: %d queued call room retirements were recorded by an older version without their LiveKit server, and no configured server has confirmed them; they stay queued, retried with a growing pause, and removals from those calls report pending. Once every LiveKit server this install used before the configured one is shut down for good, stop KyMessages and run `kymessages forget-call-server -unrecorded -earlier-servers-shut-down -confirm`", queue.Unrecorded)
			}
			return nil
		}
		if m.livekit == nil && m.servers == nil {
			return ErrSFUUnavailable // multi mode: single mode without LiveKit has no work, only held rows
		}
		var failed []error
		for _, e := range queue.Work {
			if err := ctx.Err(); err != nil {
				failed = append(failed, err)
				break
			}
			var found bool
			asked := time.Now()
			if m.servers != nil {
				err = m.retireOnServer(ctx, e, silent)
			} else if silent[""] {
				err = errSFUNoAnswer
			} else if m.routing == nil && e.PeerID != "" {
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
				if silent != nil && sfuSilent(ctx, err) {
					silent[""] = true
				}
			}
			if err != nil && ctx.Err() != nil && time.Since(asked) > m.reconcileTimeout/8 {
				err = errors.Join(errSFUNoAnswer, err)
			}
			clear := err == nil
			if clear && !found && m.routing == nil && e.Server == "" {
				// Nobody knows this room's server: "not found" may be another server's answer.
				clear, err = false, m.chatStore.DeferUnrecordedCallRoom(ctx, e)
			}
			if clear {
				err = m.chatStore.ClearCallEviction(ctx, e)
			}
			if err != nil {
				failed = append(failed, err)
			}
		}
		if err := errors.Join(failed...); err != nil {
			if m.routing != nil && userID == "" {
				// An erasure may wait for nothing any more, whatever other rows failed.
				cctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
				defer cancel()
				if err := m.chatStore.ClearPendingBlobDeletes(cctx, nil); err != nil {
					log.Printf("[CALL] completing erasures failed, the next clean-up does it: %v", err)
				}
			}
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
