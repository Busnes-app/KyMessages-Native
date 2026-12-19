package chat

import (
	"context"
	"errors"
	"log"
	"slices"
	"sync"
	"time"

	"github.com/Busnes-app/ky_server_base/internal/store"
)

// Call key rotation v2, owner decision Q4: in single mode a removal (a room moderator or an
// account admin removing a member, or an account revocation) retires the current LiveKit room
// of the chat room's active call and advances its epoch; a voluntary leave keeps the room.
//
// LiveKit join tokens cannot be revoked, only made useless by deleting their room. A removal
// retires the call's current room (and a room still being retired) whether or not the removed
// user is seated, and every other room of the call the user was handed a token for, so a token
// they kept after leaving reaches no live room. Which rooms each user was handed tokens for is
// kept in memory (issued) from the mint until the room is deleted or its call ends, so an account
// revocation also reaches a call the user left after leaving its chat room. The room name and
// epoch live in the call's call_sessions row; single mode keeps active calls only in memory, so
// at startup EndOrphanedCalls ends every call session a restart left open and queues its room,
// and the startup drain deletes those rooms before serving. A token from before a restart
// therefore reaches no live room either.
//
// The retirement and a block keeping the removed user out of that chat room's calls are queued
// together in pending_call_evictions (store.QueueCallRemoval). Join and every token minted for
// the room refuse a blocked user (ErrCallRetirementPending) until the old room is deleted and the
// queue entry cleared; a failed deletion is retried promptly (retirementRetryMin, doubling to
// retirementRetryMax), as well as by the reconciliation drain and the startup drain.

// ErrCallRetirementPending refuses a join, or a token, to a user whose removal from the room is
// still retiring the call's old LiveKit room.
var ErrCallRetirementPending = errors.New("call retirement pending")

// Retry delays for a removal's room retirement that failed.
const (
	retirementRetryMin = time.Second
	retirementRetryMax = 10 * time.Second
)

// pendingRetirement is a removal's room retirement awaiting a retry.
type pendingRetirement struct {
	tenantID, roomID string
	// fenced lists users whose durable block could not be written: the retry holds one
	// in-memory fence on roomID for each until the room is retired.
	fenced []string
	delay  time.Duration
	timer  *time.Timer
}

// issuedRoom is a single-mode LiveKit room whose tokens were handed out: its call and the users
// who hold them. The entry goes when the room is deleted (forgetIssued) or its call ends
// (forgetCallIssuedLocked): every room name carries a call ID and epoch and is never created
// again, and an ended call's departed peers were evicted from it. Nothing persists it: a restart
// ends every call and deletes its room before serving (EndOrphanedCalls).
type issuedRoom struct {
	tenantID, roomID, callID string
	users                    map[string]struct{}
}

// recordIssuedLocked notes, under m.mu and before the token leaves, that userID holds a token
// for lkRoom of call c. Multi mode retires on every departure and records nothing.
func (m *CallManager) recordIssuedLocked(c *activeCall, lkRoom, userID string) {
	if m.routing != nil || lkRoom == "" {
		return
	}
	if m.issued == nil {
		m.issued = make(map[string]*issuedRoom)
		m.issuedByUser = make(map[string]map[string]struct{})
	}
	r := m.issued[lkRoom]
	if r == nil {
		r = &issuedRoom{tenantID: c.session.TenantID, roomID: c.session.RoomID, callID: c.session.ID, users: map[string]struct{}{}}
		m.issued[lkRoom] = r
	}
	r.users[userID] = struct{}{}
	if m.issuedByUser[userID] == nil {
		m.issuedByUser[userID] = make(map[string]struct{})
	}
	m.issuedByUser[userID][lkRoom] = struct{}{}
}

// forgetIssued drops lkRoom's token holders once the room is deleted.
func (m *CallManager) forgetIssued(lkRoom string) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.forgetIssuedLocked(lkRoom)
}

func (m *CallManager) forgetIssuedLocked(lkRoom string) {
	r := m.issued[lkRoom]
	if r == nil {
		return
	}
	delete(m.issued, lkRoom)
	for uid := range r.users {
		if rooms := m.issuedByUser[uid]; rooms != nil {
			delete(rooms, lkRoom)
			if len(rooms) == 0 {
				delete(m.issuedByUser, uid)
			}
		}
	}
}

// forgetCallIssuedLocked drops the token holders of every room of an ended call.
func (m *CallManager) forgetCallIssuedLocked(callID string) {
	for lk, r := range m.issued {
		if r.callID == callID {
			m.forgetIssuedLocked(lk)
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
	m.unfenceLocked(roomID, userID)
}

func (m *CallManager) unfenceLocked(roomID, userID string) {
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

// removalBlocked reports whether a pending removal keeps userID out of roomID's calls: being
// removed now, or a queued retirement of the room they were removed from. A store error blocks.
func (m *CallManager) removalBlocked(ctx context.Context, tenantID, roomID, userID string) bool {
	m.mu.Lock()
	fenced := m.fencedLocked(roomID, userID)
	m.mu.Unlock()
	if fenced {
		return true
	}
	if m.chatStore == nil || m.routing != nil {
		return false
	}
	pending, err := m.chatStore.CallRemovalsPending(ctx, tenantID, roomID, []string{userID})
	return err != nil || pending[userID]
}

// admitSeat is the last step of a single-mode join: the peer must still hold its seat, its user
// must not be under removal, this process must still serve calls (call_serving.go) and, when
// the join minted a token for tokenRoom, the call must still be on that room. A removal fences under this lock and then reads the call's room, so a join
// admitted here holds a token for the room that removal retires, or none. seated reports
// whether a refused peer still holds its seat (the caller takes it back out).
func (m *CallManager) admitSeat(roomID, peerID, userID, tokenRoom string) (seated, ok bool) {
	m.mu.Lock()
	defer m.mu.Unlock()
	c := m.calls[roomID]
	if c == nil || c.peers[peerID] == nil {
		return false, false
	}
	if m.fencedLocked(roomID, userID) || (tokenRoom != "" && c.session.LiveKitRoom != tokenRoom) || !m.servingNow() {
		return true, false
	}
	if tokenRoom != "" {
		m.recordIssuedLocked(c, tokenRoom, userID)
	}
	return true, true
}

// Remove takes userID out of the call in roomID because someone else removed them (a room
// moderator or account admin, or an account revocation), not because they left. In single mode
// it also retires the current LiveKit room of roomID's active call, seated or not: the epoch
// advances, the survivors move to a new room and the old one is deleted, so a token the user
// kept (or one from LiveKit's refresh) reaches no live room. A voluntary leave (Leave,
// LeaveCall, a closed socket) keeps the room. Multi mode already retires on every departure.
//
// Order: the user is fenced (no seat, token or migration from here on), the retirement and the
// user's block are queued in pending_call_evictions, the peer is taken out of the call, and the
// room is rotated and deleted, even when moving the survivors failed. A non-nil error means a
// step failed: the retirement is retried and the user stays blocked until the room is deleted,
// and the caller should report it rather than claim success.
func (m *CallManager) Remove(ctx context.Context, roomID, userID string) error {
	if m.routing != nil {
		return m.leaveOwned(ctx, roomID, userID, "", false)
	}
	return m.removeSingle(ctx, roomID, userID)
}

// RemoveUser is Remove for every chat room userID belongs to, is seated in, or holds a LiveKit
// token for (issued), that has an active call (an account revocation). The user stays fenced
// from every room until all of them are done.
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
	for lk := range m.issuedByUser[userID] {
		rooms[m.issued[lk].roomID] = struct{}{}
	}
	tenants := map[string]struct{}{}
	for _, c := range m.calls {
		tenants[c.session.TenantID] = struct{}{}
	}
	m.mu.Unlock()
	defer m.unfence("", userID)

	var errs []error
	if m.chatStore != nil {
		for tenantID := range tenants {
			ids, err := m.chatStore.ListUserRoomIDs(ctx, tenantID, userID)
			if err != nil {
				errs = append(errs, err)
				continue
			}
			for _, rid := range ids {
				rooms[rid] = struct{}{}
			}
		}
	}
	for rid := range rooms {
		errs = append(errs, m.removeSingle(ctx, rid, userID))
	}
	return errors.Join(errs...)
}

func (m *CallManager) removeSingle(ctx context.Context, roomID, userID string) error {
	m.mu.Lock()
	m.fenceLocked(roomID, userID) // at once: no seat, token or migration from here on
	m.mu.Unlock()
	defer m.unfence(roomID, userID)
	// One retirement of this call at a time: the room read below is the one this removal
	// retires, and no earlier retirement is still creating a room this one would miss.
	unlock := m.lockRetirement(roomID)
	defer unlock()

	m.mu.Lock()
	var tenantID string
	var retire []string
	add := func(lk string) {
		if lk != "" && !slices.Contains(retire, lk) {
			retire = append(retire, lk)
		}
	}
	if c := m.calls[roomID]; c != nil {
		tenantID = c.session.TenantID
		add(c.session.LiveKitRoom)
		add(c.retiringRoom)
	}
	// Any other room of this chat room's call the user holds a token for (an earlier epoch kept
	// over a step-down) is deleted too.
	for lk := range m.issuedByUser[userID] {
		if r := m.issued[lk]; r.roomID == roomID {
			if tenantID == "" {
				tenantID = r.tenantID
			}
			add(lk)
		}
	}
	m.mu.Unlock()
	if len(retire) == 0 || m.livekit == nil {
		// No LiveKit room to retire (a P2P call, or no call): an ordinary departure.
		return m.leaveSingle(ctx, roomID, userID, nil)
	}

	var errs []error
	queued := map[string]bool{}
	for _, lk := range retire {
		if m.chatStore == nil {
			continue
		}
		ev := store.CallEviction{TenantID: tenantID, LiveKitRoom: lk, UserID: userID}
		if err := m.chatStore.QueueCallRemoval(ctx, ev, roomID); err != nil {
			errs = append(errs, err)
			continue
		}
		queued[lk] = true
	}

	m.dropPeerSingle(ctx, roomID, userID)

	for _, lk := range retire {
		if err := m.retireRoomSingle(ctx, tenantID, roomID, lk); err != nil {
			errs = append(errs, err)
			// Without a durable block the retry holds an in-memory fence until it succeeds.
			m.scheduleRetirement(tenantID, roomID, lk, userID, !queued[lk])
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
		m.forgetCallIssuedLocked(c.session.ID)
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
// even if that move failed, and clears its queue entry with the removal blocks waiting on it.
// An error means the room may still be live or a block may remain: the caller retries. The
// caller holds roomID's retirement lock.
func (m *CallManager) retireRoomSingle(ctx context.Context, tenantID, roomID, lkRoom string) error {
	prepErr := m.prepareSingleRoomRetirement(ctx, tenantID, lkRoom, "member_removed", roomID)
	if err := m.livekit.DeleteRoom(ctx, lkRoom); err != nil {
		return errors.Join(prepErr, err)
	}
	m.forgetIssued(lkRoom)
	if m.chatStore != nil {
		if err := m.chatStore.ClearCallEviction(ctx, store.CallEviction{TenantID: tenantID, LiveKitRoom: lkRoom}); err != nil {
			// The room is gone, but the removed user stays blocked until the entry clears.
			return errors.Join(prepErr, err)
		}
	}
	return prepErr
}

// scheduleRetirement retries lkRoom's retirement after a bounded delay until it succeeds. With
// fenced, userID's in-memory fence on roomID is held by the retry and released on success.
func (m *CallManager) scheduleRetirement(tenantID, roomID, lkRoom, userID string, fenced bool) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.retiring == nil {
		m.retiring = make(map[string]*pendingRetirement)
	}
	p := m.retiring[lkRoom]
	if p == nil {
		p = &pendingRetirement{tenantID: tenantID, roomID: roomID, delay: retirementRetryMin}
		m.retiring[lkRoom] = p
		p.timer = time.AfterFunc(p.delay, func() { m.retryRetirement(lkRoom) })
	}
	if fenced {
		m.fenceLocked(roomID, userID)
		p.fenced = append(p.fenced, userID)
	}
}

// retryRetirement is one retry of a removal's room retirement.
func (m *CallManager) retryRetirement(lkRoom string) {
	m.mu.Lock()
	p := m.retiring[lkRoom]
	if p == nil {
		m.mu.Unlock()
		return
	}
	tenantID, roomID := p.tenantID, p.roomID
	m.mu.Unlock()

	unlock := m.lockRetirement(roomID)
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	err := m.retireRoomSingle(ctx, tenantID, roomID, lkRoom)
	cancel()
	unlock()

	m.mu.Lock()
	defer m.mu.Unlock()
	if m.retiring[lkRoom] != p {
		return
	}
	if err != nil {
		log.Printf("[CALL] SFU room retirement after a removal remains pending")
		p.delay = min(p.delay*2, retirementRetryMax)
		p.timer = time.AfterFunc(p.delay, func() { m.retryRetirement(lkRoom) })
		return
	}
	delete(m.retiring, lkRoom)
	for _, uid := range p.fenced {
		m.unfenceLocked(p.roomID, uid)
	}
}

// EndOrphanedCalls is single mode's startup step, before StartupDrainCallEvictions: active calls
// live only in memory there, so every call session a restart left open is ended, and its
// LiveKit room is queued for the drain to delete. Multi mode recovers owned calls instead.
func (m *CallManager) EndOrphanedCalls(ctx context.Context) error {
	if m.routing != nil || m.chatStore == nil {
		return nil
	}
	if !m.servingNow() {
		return ErrNotServing // without the lease these sessions may be another instance's live calls
	}
	n, err := m.chatStore.EndOrphanedCallSessions(ctx, m.livekit != nil)
	if err != nil {
		return err
	}
	if n > 0 {
		log.Printf("[CALL] ended %d call sessions left open by a restart", n)
	}
	return nil
}

// retireLock serializes the room retirements of one chat room's call (removals, guest
// revocations, the drain's preparation, retries). refs counts holders and waiters, so the map
// entry goes away with the last of them.
type retireLock struct {
	mu   sync.Mutex
	refs int
}

// lockRetirement takes roomID's retirement lock and returns its release. It is taken before,
// never while holding, m.mu.
func (m *CallManager) lockRetirement(roomID string) func() {
	m.mu.Lock()
	if m.retireLocks == nil {
		m.retireLocks = make(map[string]*retireLock)
	}
	l := m.retireLocks[roomID]
	if l == nil {
		l = &retireLock{}
		m.retireLocks[roomID] = l
	}
	l.refs++
	m.mu.Unlock()
	l.mu.Lock()
	return func() {
		l.mu.Unlock()
		m.mu.Lock()
		if l.refs--; l.refs == 0 {
			delete(m.retireLocks, roomID)
		}
		m.mu.Unlock()
	}
}

// discardStaleRoom deletes a LiveKit room whose creation finished after a later retirement
// moved the call past it. The deletion is queued first, so a failure is retried by the drain.
func (m *CallManager) discardStaleRoom(ctx context.Context, tenantID, lkRoom string) error {
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
	defer cancel()
	ev := store.CallEviction{TenantID: tenantID, LiveKitRoom: lkRoom}
	var queueErr error
	if m.chatStore != nil {
		queueErr = m.chatStore.QueueCallEviction(ctx, ev)
	}
	if err := m.livekit.DeleteRoom(ctx, lkRoom); err != nil {
		return errors.Join(queueErr, err)
	}
	if queueErr == nil && m.chatStore != nil {
		if err := m.chatStore.ClearCallEviction(ctx, ev); err != nil {
			log.Printf("[CALL] clearing a stale SFU room's retirement failed")
		}
	}
	return nil
}
