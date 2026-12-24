package api

import (
	"context"
	"github.com/Busnes-app/ky_server_base/internal/blobs"
	"github.com/Busnes-app/ky_server_base/internal/chat"
	"github.com/Busnes-app/ky_server_base/internal/push"
	"time"

	"github.com/Busnes-app/ky_server_base/internal/store"
)

// ChatHubForTest is the server's live socket hub. Test-only.
func ChatHubForTest(s *Server) *chat.Hub { return s.chatHub }

// SetChatHubForTest replaces the hub the handlers publish on, and returns the one before.
func SetChatHubForTest(s *Server, h *chat.Hub) *chat.Hub {
	before := s.chatHub
	s.chatHub = h
	return before
}

// RoutePatternsForTest is every pattern the server registered. Test-only.
func RoutePatternsForTest(s *Server) []string { return s.mux.patterns }

// ReconcileCallsForTest runs one call reconciliation tick now. Test-only.
func ReconcileCallsForTest(s *Server, ctx context.Context) { s.calls.ReconcileTenants(ctx) }

// MeetingGuestsAllowedForTest is the meeting guest policy check. Test-only.
func MeetingGuestsAllowedForTest(s *Server, ctx context.Context, tenantID string) (bool, error) {
	return s.isMeetingGuestsAllowed(ctx, tenantID)
}

// CallStateForTest is the call this replica holds in roomID, or nil. Test-only.
func CallStateForTest(s *Server, roomID string) *chat.CallStatePayload {
	return s.calls.GetState(roomID)
}

// LogoutSlotsForTest are the places in which logout tokens are checked.
func LogoutSlotsForTest(s *Server) chan struct{} { return s.logoutVerifies }

// SetLogoutKeysIntervalForTest sets the least time between two reads of KyIdentity's keys.
func SetLogoutKeysIntervalForTest(s *Server, d time.Duration) { s.logoutKeysEvery = d }

// OnPauseForTest runs before ahead of every pause of a person's live state; its error is the pause's.
func OnPauseForTest(s *Server, before func() error) {
	pause := s.pauseLive
	s.pauseLive = func(ctx context.Context, userID string) error {
		if err := before(); err != nil {
			return err
		}
		return pause(ctx, userID)
	}
}

// OnRevokeForTest runs before ahead of every end of a person's live connections after a removal; its
// error is that step's.
func OnRevokeForTest(s *Server, before func() error) {
	revoke := s.revokeLive
	s.revokeLive = func(ctx context.Context, userID string) error {
		if err := before(); err != nil {
			return err
		}
		return revoke(ctx, userID)
	}
}

// RevokeLiveForTest ends a person's live connections as every removal does.
func RevokeLiveForTest(s *Server, ctx context.Context, userID string) error {
	return s.revokeLive(ctx, userID)
}

// PauseUserForTest is the notice every route sends about a person the app was turned off for.
func PauseUserForTest(s *Server, ctx context.Context, userID string) error {
	return s.pauseUser(ctx, userID)
}

// SetRecoveryClientForTest replaces the KyRecovery pairing client. Test-only: this file is not
// part of the package build.
func SetRecoveryClientForTest(s *Server, p recoveryClient) { s.recovery = p }

// SetStoreForTest replaces the handlers' store, so a test can break one write. Test-only.
func SetStoreForTest(s *Server, st store.Store) { s.store = st }

// ExpireTenancyFreshnessCacheForTest makes the next freshness check re-read the sync time.
func ExpireTenancyFreshnessCacheForTest(s *Server) { s.noteTenancySynced() }

// IsTenantActiveForTest is the sockets' and pushes' org check.
func IsTenantActiveForTest(s *Server, ctx context.Context, orgID string) (bool, error) {
	return s.isTenantActive(ctx, orgID)
}

// AttemptsCapForTest is the limiter's hard bound on distinct keys.
const AttemptsCapForTest = attemptsCap

// AttemptKeysForTest returns the client limiter's live keys. Test-only: this file is not part of the
// package build.
func AttemptKeysForTest(s *Server) []string {
	s.clientAttempts.mu.Lock()
	defer s.clientAttempts.mu.Unlock()
	keys := make([]string, 0, len(s.clientAttempts.m))
	for k := range s.clientAttempts.m {
		keys = append(keys, k)
	}
	return keys
}

// AllowAttemptForTest drives the client limiter directly so a test can fill it without paying
// for 10 000 HTTP requests. Test-only.
func AllowAttemptForTest(s *Server, key string, limit int, window time.Duration) bool {
	return s.clientAttempts.allow(key, limit, window)
}

// RegisterDetachedForTest registers one detached handler and returns its unregister func, so a
// test can drive the counter without an HTTP request. Test-only.
func RegisterDetachedForTest(s *Server) func() {
	s.detached.add()
	return s.detached.done
}

// DetailOutcomeForTest exposes the audit view's outcome parser. Test-only.
func DetailOutcomeForTest(details string) string { return detailOutcome(details) }

// BlobsForTest and SetBlobsForTest let a test wrap the attachment blob backend.
func BlobsForTest(s *Server) blobs.Backend       { return s.blobs }
func SetBlobsForTest(s *Server, b blobs.Backend) { s.blobs = b }

// ChatSessionCheckForTest runs the live socket's per-ping session check. Test-only.
func ChatSessionCheckForTest(s *Server, ctx context.Context, userID, sessionHash string) (bool, error) {
	return s.chatSessionCheck(ctx, userID, sessionHash)
}

// DispatchMessagePushForTest fans out one message's Web Push synchronously. Test-only.
func DispatchMessagePushForTest(s *Server, ctx context.Context, tenantID, roomID string, msg *store.Message) {
	s.dispatchMessagePush(ctx, tenantID, roomID, msg)
}

// DispatchCallPushForTest fans out one call's Web Push synchronously. Test-only.
func DispatchCallPushForTest(s *Server, ctx context.Context, tenantID, roomID, starterUserID, starterName string) {
	s.dispatchCallPush(ctx, tenantID, roomID, starterUserID, starterName)
}

// PushPayloadsForTest returns the message and call notifications for room. Test-only.
func PushPayloadsForTest(room *store.Room, sender string) (push.Payload, push.Payload) {
	return messagePushPayload(room, sender), callPushPayload(room, sender)
}

// FCMFunc stands in for the FCM sender (a fake endpoint, never real credentials). Test-only.
type FCMFunc func(ctx context.Context, token, wake string, ttl time.Duration, high bool) error

func (f FCMFunc) Send(ctx context.Context, token, wake string, ttl time.Duration, high bool) error {
	return f(ctx, token, wake, ttl, high)
}

// SetFCMForTest installs the FCM sender the ring worker uses. Test-only.
func SetFCMForTest(s *Server, f FCMFunc) {
	if f == nil {
		s.fcm = nil // no FCM sender configured
		return
	}
	s.fcm = f
}

// RingTickForTest runs one pass of the ring loop's 1 s tick (expiry, then the outbox) and
// SweepRingsForTest its 30 s sweep, synchronously. Test-only.
func RingTickForTest(s *Server, ctx context.Context) { s.ringTick(ctx); s.wakeSends.Wait() }

// RingTickNoWaitForTest is one tick that leaves its sends running; WaitWakeSendsForTest waits.
func RingTickNoWaitForTest(s *Server, ctx context.Context) { s.ringTick(ctx) }
func WaitWakeSendsForTest(s *Server)                       { s.wakeSends.Wait() }
func SweepRingsForTest(s *Server, ctx context.Context)     { s.sweepRings(ctx) }

// DrainPendingBlobDeletesForTest runs one drain of the blob-delete queue. Test-only.
func DrainPendingBlobDeletesForTest(s *Server, ctx context.Context, now time.Time) (drainRun, error) {
	return s.drainPendingBlobDeletes(ctx, now)
}

// SetRetainedExpiryLimitsForTest shortens one version's read deadline and a run's budget.
func SetRetainedExpiryLimitsForTest(s *Server, read, budget time.Duration) {
	s.retainedReadLimit, s.retainedBudget = read, budget
}

// SetPurgeSettleForTest shortens the org purge's upload settle window. It takes a millisecond off:
// the purge's start is stored in whole milliseconds, so a purge at that very instant would still wait.
func SetPurgeSettleForTest(s *Server, d time.Duration) { s.purgeSettle = d - time.Millisecond }

// TenantCellResolverForTest is the object store's real org-to-cell lookup.
func TenantCellResolverForTest(st store.Store) blobs.CellFunc { return tenantCellResolver(st) }

// SetBlobEraseLimitForTest shortens the queued-delete sweep's per-object deadline.
func SetBlobEraseLimitForTest(s *Server, d time.Duration) { s.blobEraseLimit = d }

// CallsForTest is the server's call manager.
func CallsForTest(s *Server) *chat.CallManager { return s.calls }

// GuestDisconnectedForTest runs the hub's disconnect handler for a guest's last socket.
func GuestDisconnectedForTest(s *Server, guestID string, unavailable bool) {
	s.chatDisconnected(guestID, true, 0, unavailable)
}

// GuestHeldForTest reports whether the lobby holds guestID.
func GuestHeldForTest(s *Server, guestID string) bool { return s.lobby.HeldForTest(guestID) }

// AgeGuestsUnservedForTest moves the last failed guest check back by d.
func AgeGuestsUnservedForTest(s *Server, d time.Duration) {
	s.freshness.guestsUnservedAt.Add(-int64(d))
}

const GuestKeepAfterOutageForTest = guestKeepAfterOutage

// SetPoolBatchLimitForTest replaces the time limit of a storage report batch. Test-only.
func SetPoolBatchLimitForTest(s *Server, d time.Duration) { s.poolBatchLimit = d }

// RefreshPoolEarly is RefreshPool six minutes before a fresh grant would be due.
func (s *Server) RefreshPoolEarly(ctx context.Context) error {
	_, err := s.refreshPool(ctx, time.Now(), poolRefreshBefore+6*time.Minute)
	return err
}
