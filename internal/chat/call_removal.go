package chat

import (
	"context"
	"errors"
	"log"
	"time"

	"github.com/Busnes-app/ky_server_base/internal/rtc"
	"github.com/Busnes-app/ky_server_base/internal/store"
)

// Call key rotation v2, owner decision Q4: in single mode a removal (a room moderator or an
// account admin removing a member, or an account revocation) retires every LiveKit room the
// removed user can still reach and advances the call's epoch; a voluntary leave keeps the room.
//
// LiveKit join tokens cannot be revoked, only made useless by deleting their room. A user
// keeps a token after leaving a call, so the peer map alone does not say which rooms a removal
// must retire. Every token this process hands out is recorded as a grant, per user and LiveKit
// room, until the token expires or, while the call that issued it is still running, longer
// (LiveKit refreshes a connected participant's token). A removal retires every room the user
// holds a live grant for in that chat room, seated or not.

// mediaGrant is one LiveKit join token handed to a user.
type mediaGrant struct {
	tenantID, roomID, callID string
	expires                  time.Time
}

// grantTTL outlives the token's own validity by a margin for clock skew.
const grantTTL = rtc.DefaultTokenTTL + time.Minute

// recordGrantLocked records that userID holds a token for lkRoom, issued by session's call in
// roomID, and drops the user's grants that can no longer reach anything.
func (m *CallManager) recordGrantLocked(userID, roomID, lkRoom string, session store.CallSession) {
	if userID == "" || lkRoom == "" {
		return
	}
	now := time.Now()
	if m.grants == nil {
		m.grants = make(map[string]map[string]mediaGrant)
	}
	g := m.grants[userID]
	if g == nil {
		g = make(map[string]mediaGrant)
		m.grants[userID] = g
	}
	for room, old := range g {
		if !m.grantLiveLocked(old, now) {
			delete(g, room)
		}
	}
	g[lkRoom] = mediaGrant{tenantID: session.TenantID, roomID: roomID, callID: session.ID, expires: now.Add(grantTTL)}
}

// grantLiveLocked reports whether g may still reach its room: the token has not expired, or
// the call that issued it is still running.
func (m *CallManager) grantLiveLocked(g mediaGrant, now time.Time) bool {
	if now.Before(g.expires) {
		return true
	}
	c := m.calls[g.roomID]
	return c != nil && c.session.ID == g.callID
}

// forgetRoomGrants drops every grant for a LiveKit room that has been deleted.
func (m *CallManager) forgetRoomGrants(lkRoom string) {
	m.mu.Lock()
	defer m.mu.Unlock()
	for uid, g := range m.grants {
		delete(g, lkRoom)
		if len(g) == 0 {
			delete(m.grants, uid)
		}
	}
	delete(m.heldRetire, lkRoom)
}

// pruneGrantsLocked drops grants that can no longer reach anything.
func (m *CallManager) pruneGrantsLocked() {
	now := time.Now()
	for uid, g := range m.grants {
		for room, grant := range g {
			if !m.grantLiveLocked(grant, now) {
				delete(g, room)
			}
		}
		if len(g) == 0 {
			delete(m.grants, uid)
		}
	}
}

// fenceLocked marks userID as being removed from roomID ("" for every room). While fenced the
// user cannot be seated, admitted with a token, or named in a migration.
func (m *CallManager) fenceLocked(roomID, userID string) {
	if m.removing == nil {
		m.removing = make(map[string]map[string]int)
	}
	if m.removing[roomID] == nil {
		m.removing[roomID] = make(map[string]int)
	}
	m.removing[roomID][userID]++
}

func (m *CallManager) unfence(roomID, userID string) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.removing[roomID][userID]--; m.removing[roomID][userID] <= 0 {
		delete(m.removing[roomID], userID)
		if len(m.removing[roomID]) == 0 {
			delete(m.removing, roomID)
		}
	}
}

func (m *CallManager) fencedLocked(roomID, userID string) bool {
	return m.removing[roomID][userID] > 0 || m.removing[""][userID] > 0
}

// admitSeat is the last step of a single-mode join: the peer must still hold its seat and its
// user must not be under removal. When the join minted a token for lkRoom, the grant is
// recorded in the same critical section, so a removal either sees it or has taken the seat.
func (m *CallManager) admitSeat(roomID, peerID, userID, lkRoom string) bool {
	m.mu.Lock()
	defer m.mu.Unlock()
	c := m.calls[roomID]
	if c == nil || c.peers[peerID] == nil || m.fencedLocked(roomID, userID) {
		return false
	}
	if lkRoom != "" {
		m.recordGrantLocked(userID, roomID, lkRoom, c.session)
	}
	return true
}

// Remove takes userID out of the call in roomID because someone else removed them (a room
// moderator or account admin, or an account revocation), not because they left. In single mode
// it also retires every LiveKit room the user holds a live grant for in roomID, seated or not:
// the epoch advances, the survivors move to a new room and the old one is deleted, so a token
// the user kept (or one from LiveKit's refresh) reaches no live room. A voluntary leave (Leave,
// LeaveCall, a closed socket) keeps the room. Multi mode already retires on every departure.
//
// Order: the user is fenced (no seat, token or migration from here on), each room's retirement
// is queued in pending_call_evictions, the peer is taken out of the call, and each room is
// rotated and deleted. The room is deleted even when moving the survivors failed. A non-nil
// error means some step failed: a queued retirement is retried by the drain, an unqueued one
// by ReconcileTenants, and the caller should report it rather than claim success.
func (m *CallManager) Remove(ctx context.Context, roomID, userID string) error {
	if m.routing != nil {
		return m.leaveOwned(ctx, roomID, userID, "", false)
	}
	return m.removeSingle(ctx, roomID, userID)
}

// RemoveUser is Remove for every call userID is in or holds a live grant for (an account
// revocation). The user stays fenced from every room until all of them are done.
func (m *CallManager) RemoveUser(ctx context.Context, userID string) error {
	if m.routing != nil {
		m.HandleDisconnect(userID, 0)
		return nil
	}
	m.mu.Lock()
	m.fenceLocked("", userID)
	rooms := map[string]struct{}{}
	for rid := range m.userCalls[userID] {
		rooms[rid] = struct{}{}
	}
	now := time.Now()
	for _, g := range m.grants[userID] {
		if m.grantLiveLocked(g, now) {
			rooms[g.roomID] = struct{}{}
		}
	}
	m.mu.Unlock()
	defer m.unfence("", userID)
	var errs []error
	for rid := range rooms {
		errs = append(errs, m.removeSingle(ctx, rid, userID))
	}
	return errors.Join(errs...)
}

func (m *CallManager) removeSingle(ctx context.Context, roomID, userID string) error {
	m.mu.Lock()
	m.fenceLocked(roomID, userID)
	retire := map[string]string{} // LiveKit room -> tenant
	if c := m.calls[roomID]; c != nil && c.session.Mode == store.CallModeSFULiveKit && c.session.LiveKitRoom != "" {
		for _, p := range c.peers {
			if p.UserID == userID {
				retire[c.session.LiveKitRoom] = c.session.TenantID
				break
			}
		}
	}
	now := time.Now()
	for lk, g := range m.grants[userID] {
		if g.roomID == roomID && m.grantLiveLocked(g, now) {
			retire[lk] = g.tenantID
		}
	}
	m.mu.Unlock()
	defer m.unfence(roomID, userID)

	if len(retire) == 0 || m.livekit == nil {
		// No LiveKit access to retire (a P2P call, or no call): an ordinary departure.
		return m.leaveSingle(ctx, roomID, userID, nil)
	}

	var errs []error
	queued := map[string]bool{}
	for lk, tenantID := range retire {
		ev := store.CallEviction{TenantID: tenantID, LiveKitRoom: lk}
		if m.chatStore != nil {
			if err := m.chatStore.QueueCallEviction(ctx, ev); err != nil {
				errs = append(errs, err)
				m.holdRetirement(ev)
				continue
			}
			queued[lk] = true
		} else {
			m.holdRetirement(ev)
		}
	}

	m.dropPeerSingle(ctx, roomID, userID)

	for lk, tenantID := range retire {
		if err := m.retireRoomSingle(ctx, tenantID, lk, queued[lk]); err != nil {
			errs = append(errs, err)
		}
	}
	return errors.Join(errs...)
}

// dropPeerSingle takes userID's peer out of roomID's call without waiting on LiveKit: the room
// it was in is retired next, which disconnects it whatever RemoveParticipant answers.
func (m *CallManager) dropPeerSingle(ctx context.Context, roomID, userID string) {
	m.mu.Lock()
	if rooms := m.userCalls[userID]; rooms != nil {
		delete(rooms, roomID)
		if len(rooms) == 0 {
			delete(m.userCalls, userID)
		}
	}
	c := m.calls[roomID]
	var target *callPeer
	if c != nil {
		for _, p := range c.peers {
			if p.UserID == userID {
				target = p
				break
			}
		}
	}
	if target == nil {
		m.mu.Unlock()
		return
	}
	delete(c.peers, target.PeerID)
	lkRoom := c.session.LiveKitRoom
	sessionCopy := c.session
	ended := len(c.peers) == 0
	var payload CallStatePayload
	if ended {
		c.stopStepDownLocked()
		delete(m.calls, roomID)
		payload = m.buildStateLocked(c, false)
	} else {
		m.maybeScheduleStepDownLocked(roomID, c)
		payload = m.buildStateLocked(c, true)
	}
	m.mu.Unlock()

	if m.chatStore != nil {
		if ended {
			_ = m.chatStore.EndCallSession(ctx, sessionCopy.TenantID, sessionCopy.ID, time.Now().UTC().UnixMilli())
		} else if userID == sessionCopy.StartedBy {
			if err := m.chatStore.CancelCallRings(ctx, &sessionCopy, userID); err != nil {
				log.Printf("[CALL] cancelling rings of call %s failed", sessionCopy.ID)
			}
		}
	}
	if lkRoom != "" && m.livekit != nil {
		// Disconnects the live session at once; the room's deletion is what retires its tokens.
		_ = m.livekit.RemoveParticipant(ctx, lkRoom, target.PeerID)
	}
	m.broadcastState(ctx, roomID, payload)
}

// retireRoomSingle moves any call still on lkRoom to a new epoch and room, then deletes lkRoom
// even if that move failed, and clears its queue entry.
func (m *CallManager) retireRoomSingle(ctx context.Context, tenantID, lkRoom string, queued bool) error {
	prepErr := m.prepareSingleRoomRetirement(ctx, tenantID, lkRoom, "member_removed")
	if err := m.livekit.DeleteRoom(ctx, lkRoom); err != nil {
		if !queued {
			m.holdRetirement(store.CallEviction{TenantID: tenantID, LiveKitRoom: lkRoom})
		}
		return errors.Join(prepErr, err)
	}
	m.forgetRoomGrants(lkRoom)
	if queued && m.chatStore != nil {
		if err := m.chatStore.ClearCallEviction(ctx, store.CallEviction{TenantID: tenantID, LiveKitRoom: lkRoom}); err != nil {
			// The room is gone; a leftover entry only deletes it again.
			log.Printf("[CALL] clearing a completed SFU room retirement failed")
		}
	}
	return prepErr
}

// holdRetirement keeps in memory a retirement that could not be queued durably, for
// ReconcileTenants to retry.
func (m *CallManager) holdRetirement(ev store.CallEviction) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.heldRetire == nil {
		m.heldRetire = make(map[string]store.CallEviction)
	}
	m.heldRetire[ev.LiveKitRoom] = ev
}

// retryHeldRetirements retries the retirements holdRetirement kept, and prunes dead grants.
func (m *CallManager) retryHeldRetirements(ctx context.Context) {
	m.mu.Lock()
	m.pruneGrantsLocked()
	held := make([]store.CallEviction, 0, len(m.heldRetire))
	for _, ev := range m.heldRetire {
		held = append(held, ev)
	}
	m.mu.Unlock()
	if m.livekit == nil {
		return
	}
	for _, ev := range held {
		if err := m.retireRoomSingle(ctx, ev.TenantID, ev.LiveKitRoom, false); err != nil {
			log.Printf("[CALL] SFU room retirement after a removal remains pending")
		}
	}
}
