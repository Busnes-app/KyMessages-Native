package chat

import (
	"context"
	"errors"
)

// SetCleanupLease elects one multi-mode replica to reconcile opaque call cleanup.
func (m *CallManager) SetCleanupLease(fn func(context.Context) (bool, error)) { m.cleanupLease = fn }

// DrainCleanup keeps failed SFU work durable. Targeted erasure/purge drains its complete
// queue before acknowledging; the leased shared sweep takes one bounded fair batch.
func (m *CallManager) DrainCleanup(ctx context.Context, tenantID, userID string) error {
	return m.drainCleanup(ctx, tenantID, userID, tenantID != "" || userID != "")
}

// DrainAllCleanup synchronously drains every queued SFU call eviction across all
// tenants before returning, failing closed if LiveKit is unavailable or any
// retirement fails. Used during startup so migration-queued rooms are retired
// before the server begins serving traffic.
func (m *CallManager) DrainAllCleanup(ctx context.Context) error {
	return m.drainCleanup(ctx, "", "", true)
}

func (m *CallManager) drainCleanup(ctx context.Context, tenantID, userID string, drainAll bool) error {
	if m.chatStore == nil {
		return nil
	}
	for {
		pending, err := m.chatStore.PendingCallEvictions(ctx, tenantID, userID, 200)
		if err != nil {
			return err
		}
		if len(pending) == 0 {
			if m.routing != nil {
				return m.chatStore.ClearPendingBlobDeletes(ctx, nil)
			}
			return nil
		}
		if m.livekit == nil {
			return ErrSFUUnavailable
		}
		var failed []error
		for _, e := range pending {
			if err := ctx.Err(); err != nil {
				failed = append(failed, err)
				break
			}
			if m.routing == nil && e.PeerID != "" {
				// Single-tenant participant departure: evict the departed participant
				// without terminating surviving members' ongoing media.
				err = m.livekit.RemoveParticipant(ctx, e.LiveKitRoom, e.PeerID)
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
				err = m.livekit.DeleteRoom(ctx, e.LiveKitRoom)
				if err == nil {
					m.forgetIssued(e.LiveKitRoom) // a deleted room admits no kept token
				}
			}
			if err == nil {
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
