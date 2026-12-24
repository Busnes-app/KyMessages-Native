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
// account admin removing a member, or an account revocation) of a user who may hold a token
// retires the LiveKit rooms it could name and advances the call's epoch; a voluntary leave keeps
// the room, and so does removing a member who never held a token for the call.
//
// LiveKit join tokens cannot be revoked, only made useless by deleting their room. A removal
// retires every room of the chat room the user was handed a token for and, when the user is
// seated, the call's current room (and a room still being retired), so a token they kept after
// leaving reaches no live room. A member neither seated nor recorded holds no token: the call
// keeps its room. Which rooms each user was handed tokens for is recorded
// durably (store call_issued_rooms) before the token is minted, and the record goes only in the
// transaction that confirms the room deleted (ClearCallEviction), so a removal or an account
// revocation finds every such room however the user left: the call, the chat room, or both.
// A call that ends queues every room it handed tokens for and deletes them (endCallSingle).
// The room name and epoch live in the call's call_sessions row; single mode keeps active calls
// only in memory, so at startup EndOrphanedCalls ends every call session a restart left open and
// queues its room and every recorded room, and the startup drain deletes those rooms before
// serving. A token from before a restart therefore reaches no live room either.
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
	// unknown: nobody knows the room's server (retireRoomSingle).
	unknown bool
}

// recordIssued durably records that userIDs are about to be handed a token for lkRoom of
// session's call. Single mode writes it before minting (Join, sendMigrations): a removal fences
// the user and then reads the record, so any token minted after a check the fence did not stop
// names a room the removal finds. Multi mode retires on every departure and records nothing.
func (m *CallManager) recordIssued(ctx context.Context, session store.CallSession, lkRoom string, userIDs ...string) error {
	if m.routing != nil || m.chatStore == nil || lkRoom == "" {
		return nil
	}
	return m.chatStore.RecordCallIssuedRoom(ctx, store.CallIssuedRoom{
		TenantID: session.TenantID, LiveKitRoom: lkRoom, RoomID: session.RoomID, CallID: session.ID, Server: m.sfuServer(),
	}, userIDs)
}

// ErrCallRetirementHeld reports a room retirement that only another LiveKit server can confirm:
// the one that issued the room, now switched off or replaced (store call_server.go). It stays
// queued, and its removal is reported as pending, until that server is configured again or an
// operator forgets it (kymessages forget-call-server).
var ErrCallRetirementHeld = errors.New("call room retirement waits for the LiveKit server that issued the room")

// sfuServer is the configured LiveKit server as rooms record it (rtc.ServerID), "" without one.
func (m *CallManager) sfuServer() string {
	if m.livekit == nil {
		return ""
	}
	return m.livekit.ServerID()
}

// endCallSingle ends a single-mode call whose last peer is gone: its session ends and every room
// it handed tokens for is queued for retirement in one transaction, then deleted. A room whose
// deletion fails stays queued for the reconciliation and startup drains.
func (m *CallManager) endCallSingle(ctx context.Context, tenantID, callID string) {
	if m.chatStore == nil {
		return
	}
	rooms, err := m.chatStore.EndCallSessionRetiringRooms(ctx, tenantID, callID, time.Now().UTC().UnixMilli())
	if err != nil {
		log.Printf("[CALL] ending call %s failed", callID)
		return
	}
	if m.livekit == nil || len(rooms) == 0 {
		return
	}
	dctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
	defer cancel()
	for _, lk := range rooms {
		if err := m.livekit.DeleteRoom(dctx, lk); err != nil {
			log.Printf("[CALL] SFU room retirement after call %s ended remains pending", callID)
			continue
		}
		if err := m.chatStore.ClearCallEviction(dctx, store.CallEviction{TenantID: tenantID, LiveKitRoom: lk}); err != nil {
			log.Printf("[CALL] clearing an ended call's SFU room retirement failed")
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
	return true, true
}

// Remove takes userID out of the call in roomID because someone else removed them (a room
// moderator or account admin, or an account revocation), not because they left. In single mode
// it also retires every LiveKit room of roomID the user was handed a token for, and the call's
// current room if the user is seated: the epoch advances, the survivors move to a new room and
// the old one is deleted, so a token the user kept (or one from LiveKit's refresh) reaches no
// live room. Removing a member with neither changes nothing in the call. A voluntary leave (Leave,
// LeaveCall, a closed socket) keeps the room. Multi mode retires on every departure, but waits only
// here, on whichever replica, until the rooms of userID's seats have ended, each on its own server.
//
// Order: the user is fenced (no seat, token or migration from here on), the retirement and the
// user's block are queued in pending_call_evictions, the peer is taken out of the call, and the
// room is rotated and deleted, even when moving the survivors failed. A non-nil error means a
// step failed: the retirement is retried and the user stays blocked until the room is deleted,
// and the caller should report it rather than claim success.
func (m *CallManager) Remove(ctx context.Context, roomID, userID string) error {
	if m.routing != nil {
		silent := map[string]bool{} // one that does not answer holds this up once
		return errors.Join(m.leaveOwned(ctx, roomID, userID, false, silent), m.drainCleanup(ctx, "", userID, nil, true, false, false, silent))
	}
	return m.removeSingle(ctx, roomID, userID, nil)
}

// RemoveUser is Remove for every chat room userID is seated in, was handed a LiveKit token for
// (call_issued_rooms), or belongs to while it has an active call (an account revocation). A
// member room with no call and no record has nothing to retire and is skipped: the user stays
// fenced from every room until all of them are done, so no call started meanwhile admits them.
// The record is read once, after that fence.
//
// First, also after the fence, the retirement of every room the record names is queued durably
// (QueueUserCallRemovals), so no later failure leaves one live. If that cannot be written, the
// error is returned and the queueing is retried until it succeeds (scheduleRevocationRetry),
// then the revocation runs again; a restart retires every recorded room anyway.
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
	tenants := map[string]struct{}{}
	for _, c := range m.calls {
		tenants[c.session.TenantID] = struct{}{}
	}
	m.mu.Unlock()
	defer m.unfence("", userID)

	var errs []error
	var issued *[]store.CallIssuedRoom // nil: each room reads the record itself
	if m.chatStore != nil {
		if err := m.chatStore.QueueUserCallRemovals(ctx, userID); err != nil {
			errs = append(errs, err)
			m.scheduleRevocationRetry(userID)
		}
		// Read after the fence: every token minted from here on was stopped by it, and every
		// earlier one was recorded before it was minted.
		if rows, err := m.chatStore.CallIssuedRooms(ctx, userID); err != nil {
			// Without the record any active call may hold a room the user has a token for:
			// each room reads it again and retires its call's room if that read fails too.
			errs = append(errs, err)
			m.mu.Lock()
			for rid := range m.calls {
				rooms[rid] = struct{}{}
			}
			m.mu.Unlock()
		} else {
			issued = &rows
			for _, r := range rows {
				rooms[r.RoomID] = struct{}{}
			}
		}
		var members []string
		for tenantID := range tenants {
			ids, err := m.chatStore.ListUserRoomIDs(ctx, tenantID, userID)
			if err != nil {
				errs = append(errs, err)
				continue
			}
			members = append(members, ids...)
		}
		m.mu.Lock()
		for _, rid := range members {
			if m.calls[rid] != nil {
				rooms[rid] = struct{}{}
			}
		}
		m.mu.Unlock()
	}
	for rid := range rooms {
		errs = append(errs, m.removeSingle(ctx, rid, userID, issued))
	}
	return errors.Join(errs...)
}

// scheduleRevocationRetry retries, after a bounded delay, a revocation whose durable queueing
// failed (RemoveUser), until it is written; the revocation then runs again. One retry per user.
func (m *CallManager) scheduleRevocationRetry(userID string) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.revoking == nil {
		m.revoking = make(map[string]*time.Timer)
	}
	if m.revoking[userID] != nil {
		return
	}
	delay := retirementRetryMin
	var retry func()
	retry = func() {
		ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		err := m.chatStore.QueueUserCallRemovals(ctx, userID)
		cancel()
		m.mu.Lock()
		if _, ok := m.revoking[userID]; !ok {
			m.mu.Unlock()
			return // stopped
		}
		if err != nil {
			log.Printf("[CALL] queueing a revocation's SFU room retirements remains pending")
			delay = min(delay*2, retirementRetryMax)
			m.revoking[userID] = time.AfterFunc(delay, retry)
			m.mu.Unlock()
			return
		}
		delete(m.revoking, userID)
		m.mu.Unlock()
		ctx, cancel = context.WithTimeout(context.Background(), 30*time.Second)
		defer cancel()
		if err := m.RemoveUser(ctx, userID); err != nil {
			log.Printf("[CALL] SFU room retirement after a revocation remains pending")
		}
	}
	m.revoking[userID] = time.AfterFunc(delay, retry)
}

// removeSingle is Remove in single mode. issued is the user's call_issued_rooms record when the
// caller read it after fencing the user from every room (RemoveUser); nil reads it here, after
// this room's fence.
func (m *CallManager) removeSingle(ctx context.Context, roomID, userID string, issued *[]store.CallIssuedRoom) error {
	m.mu.Lock()
	m.fenceLocked(roomID, userID) // at once: no seat, token or migration from here on
	m.mu.Unlock()
	defer m.unfence(roomID, userID)
	// One retirement of this call at a time: the room read below is the one this removal
	// retires, and no earlier retirement is still creating a room this one would miss.
	unlock := m.lockRetirement(roomID)
	defer unlock()

	// Every room of this chat room the user was handed a token for (the current one, an earlier
	// epoch kept over a step-down, a room of an earlier call) is retired. Read after the fence.
	// If the record cannot be read, the user may hold a token for the call's current room: it
	// is retired as for a seated user (durably queued and retried), and the error is returned.
	var errs []error
	lookupFailed := false
	if issued == nil && m.chatStore != nil {
		rows, err := m.chatStore.CallIssuedRooms(ctx, userID)
		if err != nil {
			errs = append(errs, err)
			lookupFailed = true
		}
		issued = &rows
	}

	m.mu.Lock()
	var tenantID string
	var retire []string
	// The server each room is on: the call's own rooms are on the configured one.
	servers := map[string]string{}
	add := func(lk, server string) {
		if lk != "" && !slices.Contains(retire, lk) {
			retire = append(retire, lk)
			servers[lk] = server
		}
	}
	if c := m.calls[roomID]; c != nil {
		tenantID = c.session.TenantID
		// A seated user may hold a token for the call's rooms: they are retired. An unseated
		// one holds a token only for a room recorded below; with none, the call is left alone.
		// Read after the fence, so a join either is seen here or was refused by it.
		seated := lookupFailed
		for _, p := range c.peers {
			if p.UserID == userID {
				seated = true
				break
			}
		}
		if seated {
			add(c.session.LiveKitRoom, m.sfuServer())
			add(c.retiringRoom, m.sfuServer())
		}
	}
	m.mu.Unlock()
	if issued != nil {
		for _, r := range *issued {
			if r.RoomID != roomID {
				continue
			}
			if tenantID == "" {
				tenantID = r.TenantID
			}
			if r.TenantID == tenantID {
				add(r.LiveKitRoom, r.Server)
			}
		}
	}
	if len(retire) == 0 {
		// No LiveKit room to retire (a P2P call, or no call): an ordinary departure.
		errs = append(errs, m.leaveSingle(ctx, roomID, userID, nil))
		return errors.Join(errs...)
	}
	// Only the server a room is on can retire it. A room another server issued (LiveKit
	// switched off, or pointed elsewhere) stays queued, the user blocked, and the removal pending.
	var live []string
	held := false
	for _, lk := range retire {
		if m.livekit != nil && (servers[lk] == "" || servers[lk] == m.sfuServer()) {
			live = append(live, lk)
		} else {
			held = true
		}
	}
	if held {
		errs = append(errs, ErrCallRetirementHeld)
	}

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

	if len(live) == 0 {
		errs = append(errs, m.leaveSingle(ctx, roomID, userID, nil))
		return errors.Join(errs...)
	}
	m.dropPeerSingle(ctx, roomID, userID)

	for _, lk := range live {
		unknown := servers[lk] == ""
		if err := m.retireRoomSingle(ctx, tenantID, roomID, lk, unknown); err != nil {
			errs = append(errs, err)
			// A room whose server nobody knows, which this server does not have, waits in the
			// queue (drains retry it) unless its block could not be written: then the retry holds
			// an in-memory fence until it succeeds.
			if !errors.Is(err, ErrCallRetirementHeld) || !queued[lk] {
				m.scheduleRetirement(tenantID, roomID, lk, userID, !queued[lk], unknown)
			}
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
	c.forgetPairsLocked(userID)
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
			m.endCallSingle(ctx, sessionCopy.TenantID, sessionCopy.ID)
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
func (m *CallManager) retireRoomSingle(ctx context.Context, tenantID, roomID, lkRoom string, unknown bool) error {
	prepErr := m.prepareSingleRoomRetirement(ctx, tenantID, lkRoom, "member_removed", roomID)
	found, err := m.livekit.DeleteRoomFound(ctx, lkRoom)
	if err != nil {
		return errors.Join(prepErr, err)
	}
	if unknown && !found && m.chatStore != nil {
		// Recorded by an older version, with no server: "not found" may be another server's. It
		// stays queued (the drains try it again after a growing pause) with the user's block.
		err := m.chatStore.DeferUnrecordedCallRoom(ctx, store.CallEviction{TenantID: tenantID, LiveKitRoom: lkRoom})
		return errors.Join(prepErr, err, ErrCallRetirementHeld)
	}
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
func (m *CallManager) scheduleRetirement(tenantID, roomID, lkRoom, userID string, fenced, unknown bool) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.retiring == nil {
		m.retiring = make(map[string]*pendingRetirement)
	}
	p := m.retiring[lkRoom]
	if p == nil {
		p = &pendingRetirement{tenantID: tenantID, roomID: roomID, delay: retirementRetryMin, unknown: unknown}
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
	tenantID, roomID, unknown := p.tenantID, p.roomID, p.unknown
	m.mu.Unlock()

	unlock := m.lockRetirement(roomID)
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	err := m.retireRoomSingle(ctx, tenantID, roomID, lkRoom, unknown)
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
	n, err := m.chatStore.EndOrphanedCallSessions(ctx)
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
