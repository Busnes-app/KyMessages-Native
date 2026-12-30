package chat

import (
	"cmp"
	"context"
	"errors"
	"hash/fnv"
	"log"
	"slices"
	"strconv"
	"sync"
	"sync/atomic"
	"time"

	"github.com/Busnes-app/ky_server_base/internal/rtc"
	"github.com/Busnes-app/ky_server_base/internal/store"
	"github.com/google/uuid"
)

const roomOwnerTTL = 90 * time.Second

// Departures after a lost connection wait for a turn, so many at once (a router or a proxy
// restarting) leave database connections for everything else. Each has its time limit from its
// turn on: one that ran out while waiting would only come back after another grace.
const (
	maxRoomDepartures    = 3 // rooms: everyone lost from one room by then goes together
	roomDepartureTimeout = 5 * time.Second
)

// callCheckLimit is how long a call may go without a completed ownedRoom before this replica
// stops extending its ownership, which then runs out unless a check succeeds first: a replica
// that can hold its calls but no longer look after them passes them on. Measured with a database
// 5 ms away and 5 connections: a pass checks about 160 calls, and none of 300 waited longer than
// 90 seconds. About 1,500 calls would reach the limit.
const callCheckLimit = 5 * time.Minute

// Room affinity keeps each room's latency-sensitive seats and SDP on one process. The
// database holds a fenced recovery record, not a second distributed signaling engine.
type roomRouting struct {
	holder    string
	afterFunc func(time.Duration, func()) *time.Timer
	turns     chan struct{}  // departures running now; process-local, never durable
	locks     [64]sync.Mutex // bounded stripes; colliding rooms only serialize control operations
	passes    atomic.Int64   // reconciliation passes so far

	maxVideo, maxVoice int // people in a direct call (SetDirectLimits); 0: no limit
}

func (m *CallManager) EnableRoomRouting() {
	m.routing = &roomRouting{holder: uuid.NewString(), afterFunc: time.AfterFunc, turns: make(chan struct{}, maxRoomDepartures)}
}

func (m *CallManager) lockRoom(room string) func() {
	lock := m.routing.stripe(room)
	lock.Lock()
	return lock.Unlock
}

func (r *roomRouting) stripe(room string) *sync.Mutex {
	h := fnv.New64a()
	_, _ = h.Write([]byte(room))
	return &r.locks[h.Sum64()%uint64(len(r.locks))]
}

// takeTurn answers with both a departure's turn and the room's lock, and never keeps one while it
// waits for the other: a room that is busy for long holds up no other room's departure.
func (r *roomRouting) takeTurn(room string) (done func()) {
	lock := r.stripe(room)
	done = func() { lock.Unlock(); <-r.turns }
	for {
		r.turns <- struct{}{}
		if lock.TryLock() {
			return done
		}
		<-r.turns
		lock.Lock() // sleeps until whoever has the room is done
		select {
		case r.turns <- struct{}{}:
			return done
		default:
			lock.Unlock()
		}
	}
}

// ClaimRoom is called only after HTTP/WS authentication and exact room authorization.
func (m *CallManager) ClaimRoom(ctx context.Context, tenant, room string) error {
	if m.routing == nil {
		return nil
	}
	defer m.lockRoom(room)()
	_, err := m.ownedRoom(ctx, tenant, room)
	return err
}

// CheckUser brings the calls of this replica that userID sits in in line with the database (multi
// mode): the commit that ends a session deletes its seats. A seat of a newer session stays.
func (m *CallManager) CheckUser(ctx context.Context, userID string) {
	rooms := map[string]string{}
	m.mu.Lock()
	for room := range m.userCalls[userID] {
		if c := m.calls[room]; c != nil {
			rooms[room] = c.session.TenantID
		}
	}
	m.mu.Unlock()
	if len(rooms) == 0 {
		return
	}
	ctx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	for room, tenant := range rooms {
		if err := m.ClaimRoom(ctx, tenant, room); err != nil {
			log.Printf("[CALL] seat check after an ended session failed; reconciliation repeats it")
		}
	}
}

// leaseLocked is this replica's ownership of c as it knows it.
func (m *CallManager) leaseLocked(c *activeCall) store.CallLease {
	return store.CallLease{TenantID: c.session.TenantID, RoomID: c.session.RoomID, Holder: m.routing.holder, Generation: c.session.OwnerGeneration}
}

// ownedRoom is serialized by the room stripe. A new generation recovers the persisted
// call identity/policy, retires old media and requires peers to rejoin with fresh credentials.
func (m *CallManager) ownedRoom(ctx context.Context, tenant, room string) (*activeCall, error) {
	return m.ownedRoomDraining(ctx, tenant, room, m.drainOrg(tenant, nil))
}

func (m *CallManager) ownedRoomDraining(ctx context.Context, tenant, room string, drain func(context.Context) error) (*activeCall, error) {
	m.mu.Lock()
	cached := m.calls[room]
	var lease store.CallLease
	overdue := false
	if cached != nil {
		lease, overdue = m.leaseLocked(cached), time.Since(cached.checked) > callCheckLimit
	}
	m.mu.Unlock()
	if overdue {
		// Extended only once this check has succeeded.
		if held, err := m.chatStore.CallRoomHeld(ctx, lease); err != nil {
			return nil, err
		} else if !held {
			return nil, store.ErrCallOwnerLost
		}
	} else {
		var err error
		if lease, err = m.chatStore.AcquireCallRoom(ctx, tenant, room, m.routing.holder, roomOwnerTTL); err != nil {
			return nil, err
		}
	}
	c, err := m.checkOwned(ctx, lease, cached, drain)
	if err != nil || c == nil {
		return nil, err
	}
	if overdue {
		kept, err := m.chatStore.RenewCallRooms(ctx, []store.CallLease{lease}, roomOwnerTTL)
		if err != nil {
			return nil, err
		}
		if len(kept) == 0 { // ran out during the check, or only locked just now: then the next pass extends it
			if held, err := m.chatStore.CallRoomHeld(ctx, lease); err != nil {
				return nil, err
			} else if !held {
				return nil, store.ErrCallOwnerLost
			}
		}
	}
	m.mu.Lock()
	c.checked = time.Now()
	m.mu.Unlock()
	return c, nil
}

// checkOwned brings the cached call in line with the database under lease.
func (m *CallManager) checkOwned(ctx context.Context, lease store.CallLease, cached *activeCall, drain func(context.Context) error) (_ *activeCall, err error) {
	tenant, room := lease.TenantID, lease.RoomID
	if cached == nil || cached.session.OwnerGeneration != lease.Generation {
		previousOwner := cached != nil
		if previousOwner {
			// Its ownership ran out. Unless the recovery succeeds, don't extend the new one.
			defer func(old *activeCall) {
				if err != nil {
					m.mu.Lock()
					old.checked = time.Time{}
					m.mu.Unlock()
				}
			}(cached)
		}
		session, err := m.chatStore.RecoverCallSession(ctx, lease)
		if err != nil && !errors.Is(err, store.ErrNotFound) {
			return nil, err
		}
		if errors.Is(err, store.ErrNotFound) {
			return nil, drain(ctx)
		}
		policy, err := m.chatStore.GetTenant(ctx, tenant)
		if err != nil {
			return nil, err
		}
		// "No answer" lived in the old owner's memory and its final rings report no expiry
		// again: rebuild it from them. Who joined and left before is not recorded.
		noAnswer, err := m.chatStore.CallNoAnswer(ctx, tenant, session.ID)
		if err != nil {
			return nil, err
		}
		cached = &activeCall{session: *session, tenant: *policy, peers: make(map[string]*callPeer), noAnswer: noAnswer, direct: directCount{decided: true}}
		m.mu.Lock()
		m.forgetRoomLocked(room)
		m.calls[room] = cached
		m.mu.Unlock()
		if previousOwner && m.hub != nil {
			m.hub.CloseRoomCalls(room)
		}
	}
	if cached.ending {
		return nil, m.endOwnedRoom(ctx, cached, drain)
	}
	fresh, err := m.chatStore.GetActiveCallSession(ctx, tenant, room)
	if err != nil {
		return nil, err
	}
	fresh.OwnerID, fresh.OwnerGeneration = lease.Holder, lease.Generation
	if ended, err := m.endMisplaced(ctx, cached, *fresh, drain); ended || err != nil {
		return nil, err
	}
	seats, err := m.chatStore.CallSeats(ctx, tenant, room)
	if err != nil {
		return nil, err
	}
	m.mu.Lock()
	changed := fresh.Epoch != cached.session.Epoch || fresh.Mode != cached.session.Mode
	cached.session = *fresh
	// Primary seat deletion is authoritative even when this process missed its bus event.
	var removed []string
	for id, peer := range cached.peers {
		valid := false
		for _, seat := range seats {
			if seat.UserID == peer.UserID && seat.PeerID == id && seat.SessionHash == peer.sessionHash {
				valid = true
				break
			}
		}
		if valid && peer.issuedEpoch < fresh.Epoch {
			changed = true
		}
		if !valid {
			removed = append(removed, id)
		}
	}
	empty := len(cached.peers) > 0 && len(removed) == len(cached.peers)
	if !empty {
		for _, id := range removed {
			m.removePeerLocked(room, cached, id)
		}
	}
	if !empty && len(cached.peers) > 0 {
		m.maybeScheduleStepDownLocked(room, cached)
	}
	var roster CallStatePayload
	if len(removed) > 0 && !empty {
		roster = m.buildStateLocked(cached, true)
	}
	m.mu.Unlock()
	if empty {
		// A newly recovered owner has no cached peers and still permits a fresh rejoin.
		return nil, m.endOwnedRoom(ctx, cached, drain)
	}
	if len(removed) > 0 {
		// Roster revocation must not wait for media cleanup or an epoch change.
		m.broadcastState(ctx, room, roster)
	}
	if err := drain(ctx); err != nil {
		if !changed && fresh.Mode != store.CallModeSFULiveKit {
			m.mu.Lock()
			cached.checked = time.Now() // this call needs nothing from the SFU
			m.mu.Unlock()
		}
		return nil, err
	}
	if changed {
		if err := m.migrateOwnedPeers(ctx, cached, "media_reconciled"); err != nil {
			return nil, err
		}
	}
	return cached, nil
}

// endOwnedRoom retains explicit end intent across a failed durable write. Empty recovery
// caches remain distinct: only a failed start or a previously populated call enters here.
func (m *CallManager) endOwnedRoom(ctx context.Context, c *activeCall, drain func(context.Context) error) error {
	m.mu.Lock()
	c.ending = true
	state := m.buildStateLocked(c, false)
	state.Peers = []CallPeerState{}
	m.mu.Unlock()
	m.broadcastState(ctx, c.session.RoomID, state)
	if err := m.chatStore.EndOwnedCallSession(ctx, &c.session, 0); err != nil {
		return err
	}
	m.mu.Lock()
	m.forgetRoomLocked(c.session.RoomID)
	m.mu.Unlock()
	return drain(ctx)
}

func (m *CallManager) forgetRoomLocked(room string) {
	if c := m.calls[room]; c != nil {
		c.stopStepDownLocked()
		for id := range c.peers {
			m.removePeerLocked(room, c, id)
		}
	}
	delete(m.calls, room)
}

func (m *CallManager) removePeerLocked(room string, c *activeCall, id string) {
	p := c.peers[id]
	if p.disconnectTimer != nil {
		p.disconnectTimer.Stop()
	}
	delete(c.peers, id)
	c.forgetPairsLocked(p.UserID)
	if calls := m.userCalls[p.UserID]; calls != nil {
		delete(calls, room)
		if len(calls) == 0 {
			delete(m.userCalls, p.UserID)
		}
	}
}

func (m *CallManager) joinOwned(ctx context.Context, req JoinCallRequest) (response *JoinCallResponse, err error) {
	defer m.lockRoom(req.RoomID)()
	c, err := m.ownedRoom(ctx, req.TenantID, req.RoomID)
	if err != nil {
		return nil, err
	}
	tenant, err := m.chatStore.GetTenant(ctx, req.TenantID)
	if err != nil || tenant.Status != store.TenantStatusActive || (req.IsGuest && !tenant.AllowMeetingGuests) {
		return nil, ErrTenantInactive
	}
	m.mu.Lock()
	var previous *callPeer
	returning := false // the person has a place in this call already
	if c != nil {
		returning = time.Now().Before(c.held[req.UserID].until)
		for _, p := range c.peers {
			if p.UserID == req.UserID {
				previous, returning = p, true
				break
			}
		}
	}
	m.mu.Unlock()
	// Another authenticated session cannot inherit its predecessor's SFU bearer or SDP seat.
	if previous != nil && previous.sessionHash != req.SessionHash {
		if err := m.chatStore.QueueOwnedCallSeatRemoval(ctx, &c.session, store.CallSeat{UserID: req.UserID, PeerID: previous.PeerID, SessionHash: previous.sessionHash, Guest: previous.IsGuest}); err != nil {
			return nil, err
		}
		c, err = m.ownedRoom(ctx, req.TenantID, req.RoomID)
		if err != nil {
			return nil, err
		}
		previous = nil
	}
	if req.RingID != "" && c == nil {
		// No active call: the ring is over (or not this session's). Never start a call for it.
		if _, err := m.chatStore.AnswerRing(ctx, m.ringAnswer(req), nil); err != nil {
			return nil, err
		}
		return nil, store.ErrRingEnded
	}
	created := c == nil
	if created {
		lease, err := m.chatStore.AcquireCallRoom(ctx, req.TenantID, req.RoomID, m.routing.holder, roomOwnerTTL)
		if err != nil {
			return nil, err
		}
		c = &activeCall{session: store.CallSession{ID: "call_" + uuid.Must(uuid.NewV7()).String(), TenantID: req.TenantID, RoomID: req.RoomID, Mode: store.CallModeP2PMesh, Epoch: 1, StartedBy: req.UserID, OwnerID: lease.Holder, OwnerGeneration: lease.Generation}, tenant: *tenant, peers: make(map[string]*callPeer), checked: time.Now()}
	}
	place, err := m.callPlace(ctx)
	if err != nil {
		return nil, err
	}
	peerID := "peer_" + uuid.Must(uuid.NewV7()).String()
	if previous != nil {
		peerID = previous.PeerID
	}
	peer := &callPeer{CallPeerState: CallPeerState{PeerID: peerID, UserID: req.UserID, DisplayName: req.DisplayName, IsGuest: req.IsGuest, Audio: req.Audio, Video: req.Video, ScreenShare: req.ScreenShare, ProtectIP: req.ProtectIP, ECDHPubJWK: req.ECDHPubJWK, JoinedAt: time.Now().UTC().UnixMilli()}, sessionHash: req.SessionHash}
	m.mu.Lock()
	candidate := make(map[string]*callPeer, len(c.peers)+1)
	for k, v := range c.peers {
		candidate[k] = v
	}
	candidate[peerID] = peer
	mode, reason, strict := m.callMode(*tenant, c.session.SFUSticky, candidate)
	full := m.staysDirect(c, mode, place.ok) && m.overDirectLimit(c, candidate)
	session := c.session
	m.mu.Unlock()
	before := session
	if !created && session.Mode == store.CallModeSFULiveKit && mode == store.CallModeP2PMesh {
		// Only stepDownOwned may lower privacy after its delay and durable retirement.
		mode = store.CallModeSFULiveKit
		strict = true
	}
	if mode == store.CallModeSFULiveKit && !place.ok {
		if strict {
			return nil, ErrSFUUnavailable
		}
		mode = store.CallModeP2PMesh
	}
	if full {
		if !returning {
			return nil, ErrCallFull
		}
		// Their place was within the limit, so it is a camera or screen they did not have on.
		peer.Video, peer.ScreenShare = false, false
	}
	// A call left without anyone while its server was closed goes to the open one.
	changed := session.Mode != mode || mode == store.CallModeSFULiveKit && !place.has(session)
	if changed {
		session.Mode = mode
		session.Epoch++
	}
	if mode == store.CallModeSFULiveKit && (session.LiveKitRoom == "" || changed) {
		place.put(&session)
	}
	seat := store.CallSeat{UserID: req.UserID, PeerID: peerID, SessionHash: req.SessionHash, Guest: req.IsGuest}
	if created {
		// Rings start with the call and its first seat; a guest's seat rings nobody.
		err = m.chatStore.CreateOwnedCallSessionRinging(ctx, &session, seat, req.Video)
	} else {
		if req.RingID != "" {
			// One transaction: a refused answer changes neither the call nor its seats. Bound
			// to the ring's exact generation; a retry must name its seat's peer.
			_, err = m.chatStore.PutCallSeatForRing(ctx, &session, seat, m.ringAnswer(req))
		} else {
			put := m.chatStore.PutCallSeat // most joins leave the call as it is
			if session != before {
				put = m.chatStore.UpdateCallForSeat
			}
			err = put(ctx, &session, seat)
		}
	}
	if err != nil {
		return nil, err
	}
	completed := false
	defer func() {
		if !completed {
			cleanupCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
			defer cancel()
			if created {
				// Cache end intent even when external setup failed before the normal cache install.
				m.mu.Lock()
				c.session = session
				m.calls[req.RoomID] = c
				m.mu.Unlock()
				err = errors.Join(err, m.endOwnedRoom(cleanupCtx, c, m.drainOrg(req.TenantID, nil)))
			} else {
				err = errors.Join(err, m.chatStore.QueueOwnedCallSeatRemoval(cleanupCtx, &session, seat))
			}
		}
	}()
	if mode == store.CallModeSFULiveKit {
		// CreateRoom can recreate a room a concurrent disable just deleted (even when it
		// times out), so confirm the seat and room afterwards, before any token exists.
		createErr := m.media(session).CreateRoom(ctx, session.LiveKitRoom, req.RoomID)
		stale, err := m.retireStaleMedia(ctx, session, seat, createErr == nil)
		if err = errors.Join(createErr, err); err != nil {
			return nil, err
		}
		if stale {
			return nil, ErrCallSeatLost
		}
	}
	m.mu.Lock()
	c.session = session
	c.tenant = *tenant
	peer.issuedEpoch = session.Epoch
	if previous != nil && previous.disconnectTimer != nil {
		previous.disconnectTimer.Stop()
	}
	c.peers[peerID] = peer
	c.othersJoined = c.othersJoined || req.UserID != c.session.StartedBy
	m.calls[req.RoomID] = c
	if m.userCalls[req.UserID] == nil {
		m.userCalls[req.UserID] = make(map[string]string)
	}
	m.userCalls[req.UserID][req.RoomID] = peerID
	m.maybeScheduleStepDownLocked(req.RoomID, c)
	state := m.buildStateLocked(c, true)
	m.mu.Unlock()
	if changed {
		if err := m.migrateOwnedPeers(ctx, c, reason); err != nil {
			return nil, err
		}
	}
	// Repeat the durable admission check after external work, before returning a credential.
	if err := m.chatStore.PutCallSeat(ctx, &session, store.CallSeat{UserID: req.UserID, PeerID: peerID, SessionHash: req.SessionHash, Guest: req.IsGuest}); err != nil {
		return nil, err
	}
	response = &JoinCallResponse{CallID: session.ID, RoomID: req.RoomID, PeerID: peerID, Mode: mode, Epoch: session.Epoch, SFUSticky: session.SFUSticky, SFUAvailable: m.SFUAvailable(), ICEServers: m.ICEServers(), Peers: state.Peers, Started: created,
		DirectMaxVideo: m.routing.maxVideo, DirectMaxVoice: m.routing.maxVoice}
	if mode == store.CallModeSFULiveKit {
		response.LiveKitURL = m.media(session).WSURL()
		response.LiveKitToken = m.media(session).JoinToken(session.LiveKitRoom, peerID, req.DisplayName, "", rtc.DefaultTokenTTL)
	}
	m.broadcastState(ctx, req.RoomID, state)
	if mode == store.CallModeP2PMesh && m.hub != nil && m.hub.HasRoomCallSocket(req.UserID, req.RoomID, req.SessionHash) {
		if err := m.notifyP2PPeerReady(ctx, c, peerID); err != nil {
			return nil, err
		}
	}
	completed = true
	return response, nil
}

// notifyP2PPeerReady asks only existing authenticated seats to resend an unanswered
// offer after the newcomer's socket exists. It changes no epoch, mode or bearer.
func (m *CallManager) notifyP2PPeerReady(ctx context.Context, c *activeCall, peerID string) error {
	m.mu.Lock()
	session := c.session
	ready := c.peers[peerID].CallPeerState
	var peers []callPeer
	for id, p := range c.peers {
		if id != peerID {
			peers = append(peers, *p)
		}
	}
	m.mu.Unlock()
	for _, p := range peers {
		if err := m.chatStore.PutCallSeat(ctx, &session, store.CallSeat{UserID: p.UserID, PeerID: p.PeerID, SessionHash: p.sessionHash, Guest: p.IsGuest}); err != nil {
			return err
		}
		notice := CallMigratePayload{CallID: session.ID, RoomID: session.RoomID, Epoch: session.Epoch, TargetMode: store.CallModeP2PMesh, Reason: "peer_signaling_ready", Peers: []CallPeerState{ready}}
		if err := m.hub.PublishUser(ctx, p.UserID, Event{MembershipGen: m.roomMembershipGen(ctx, session.RoomID), Type: EventCallMigrate, RoomID: session.RoomID, UserID: p.UserID, SessionHash: p.sessionHash, Data: MustMarshalData(notice)}); err != nil {
			return err
		}
	}
	return nil
}

// retireStaleMedia queues and deletes session's room when its call, epoch or seat no longer
// backs it. It runs detached so a cancelled request still retires a room it just created. With
// several call servers, a room that was opened goes at once on its own server, which may take
// nobody any more or run again after a fence; without that server's answer it stays queued.
func (m *CallManager) retireStaleMedia(ctx context.Context, session store.CallSession, seat store.CallSeat, opened bool) (bool, error) {
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
	defer cancel()
	stale, err := m.chatStore.RetireStaleCallMedia(ctx, &session, seat, opened)
	if err != nil || stale == nil {
		return false, err
	}
	if m.servers != nil && opened {
		if err := m.media(session).DeleteRoom(ctx, session.LiveKitRoom); err != nil {
			log.Printf("[CALL] a room opened during a change on call server %s stays queued: %v", session.SFUServer, err)
		} else if err := m.chatStore.ClearCallEviction(ctx, *stale); err != nil {
			return true, err
		}
	}
	return true, m.drainOpenCleanup(ctx, session.TenantID)
}

func mediaRoom(cs store.CallSession) string { return "ky_" + cs.ID + "_e" + strconv.Itoa(cs.Epoch) }

// migrateOwnedPeers binds the exact new epoch to each still-valid principal before
// sending a credential. A primary failure never becomes a guessed successful grant.
func (m *CallManager) migrateOwnedPeers(ctx context.Context, c *activeCall, reason string) error {
	m.mu.Lock()
	session := c.session
	state := m.buildStateLocked(c, true)
	peers := make([]callPeer, 0, len(c.peers))
	for _, p := range c.peers {
		peers = append(peers, *p)
	}
	m.mu.Unlock()
	// With several call servers an empty call may be on one that takes nobody (endMisplaced).
	if session.Mode == store.CallModeSFULiveKit && (m.servers == nil || len(peers) > 0) {
		client := m.media(session)
		if client == nil {
			return ErrSFUUnavailable
		}
		createErr := client.CreateRoom(ctx, session.LiveKitRoom, session.RoomID)
		stale, err := m.retireStaleMedia(ctx, session, store.CallSeat{}, createErr == nil)
		if err = errors.Join(createErr, err); err != nil {
			return err
		}
		if stale {
			return ErrCallSeatLost
		}
	}
	for _, p := range peers {
		if p.issuedEpoch >= session.Epoch {
			continue
		}
		if err := m.chatStore.PutCallSeat(ctx, &session, store.CallSeat{UserID: p.UserID, PeerID: p.PeerID, SessionHash: p.sessionHash, Guest: p.IsGuest}); err != nil {
			return err
		}
		migration := CallMigratePayload{CallID: session.ID, RoomID: session.RoomID, Epoch: session.Epoch, TargetMode: session.Mode, Reason: reason, Peers: state.Peers}
		if session.Mode == store.CallModeSFULiveKit {
			migration.LiveKitURL = m.media(session).WSURL()
			migration.LiveKitToken = m.media(session).JoinToken(session.LiveKitRoom, p.PeerID, p.DisplayName, "", rtc.DefaultTokenTTL)
		}
		if m.hub != nil {
			if err := m.hub.PublishUser(ctx, p.UserID, Event{MembershipGen: m.roomMembershipGen(ctx, session.RoomID), Type: EventCallMigrate, RoomID: session.RoomID, UserID: p.UserID, SessionHash: p.sessionHash, Data: MustMarshalData(migration)}); err != nil {
				return err
			}
		}
		m.mu.Lock()
		if current := c.peers[p.PeerID]; current != nil {
			current.issuedEpoch = session.Epoch
		}
		m.mu.Unlock()
	}
	m.broadcastState(ctx, session.RoomID, state)
	return nil
}

// HandleRoomDisconnect allows the existing 20s guest/reconnect window for transport
// loss only. Explicit leave and primary revocation still remove seats immediately.
func (m *CallManager) HandleRoomDisconnect(user, room, hash string) {
	defer m.lockRoom(room)()
	if m.hub != nil && m.hub.HasRoomCallSocket(user, room, hash) {
		return
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	c := m.calls[room]
	if c == nil || c.ending {
		return
	}
	for _, peer := range c.peers {
		if peer.UserID != user || peer.sessionHash != hash {
			continue
		}
		m.scheduleRoomDisconnectLocked(room, peer)
		return
	}
}

func (m *CallManager) scheduleRoomDisconnectLocked(room string, peer *callPeer) {
	if peer.disconnectTimer != nil {
		peer.disconnectTimer.Stop()
	}
	peer.disconnects++
	peer.graceOver = false // a later loss has its own grace
	loss := peer.disconnects
	peer.disconnectTimer = m.routing.afterFunc(DefaultGuestLeaveGrace, func() { m.expireRoomDisconnect(room, peer, loss) })
}

// expireRoomDisconnect ends the grace of connection loss number loss. At its turn it removes
// everyone in the room whose grace is over by then, so those behind it find nothing left to do.
// While it waits it holds no lock, no turn and no connection, and nothing waits for it: at a
// shutdown the seats go with the room's owner record (PruneCallSeats).
func (m *CallManager) expireRoomDisconnect(room string, expected *callPeer, loss int) {
	m.mu.Lock()
	if expected.disconnects == loss {
		expected.graceOver = true
	}
	m.mu.Unlock()
	defer m.routing.takeTurn(room)()
	ctx, cancel := context.WithTimeout(context.Background(), roomDepartureTimeout)
	defer cancel()
	var lost []*callPeer
	call := ""
	m.mu.Lock()
	if c := m.calls[room]; c != nil {
		call = c.session.ID
		for _, p := range c.peers { // Rejoin replaces a peer, even if its socket is still opening.
			if p.graceOver {
				p.graceOver, p.disconnectTimer = false, nil
				lost = append(lost, p)
			}
		}
	}
	m.mu.Unlock()
	lost = slices.DeleteFunc(lost, func(p *callPeer) bool {
		return m.hub != nil && m.hub.HasRoomCallSocket(p.UserID, room, p.sessionHash)
	})
	if len(lost) == 0 {
		return
	}
	if err := m.leaveOwnedLocked(ctx, room, "", lost, nil); err != nil {
		report := false // once per call: it is tried again after every grace
		m.mu.Lock()
		if c := m.calls[room]; c != nil {
			report, c.departureLog = !c.departureLog, true
			for _, p := range lost {
				if c.peers[p.PeerID] == p {
					m.scheduleRoomDisconnectLocked(room, p)
				}
			}
		}
		m.mu.Unlock()
		if report {
			log.Printf("[CALL] lost connections stay in room %s, call %s, and are tried again: %v", room, call, err)
		}
	}
	m.keepPlaces(room, call, lost, placeKept-DefaultGuestLeaveGrace)
}

// leaveOwned takes user out of the call. lost says that their app lost the call and may come back:
// then their place is kept for a while. silent is drainCleanup's.
func (m *CallManager) leaveOwned(ctx context.Context, room, user string, lost bool, silent map[string]bool) error {
	defer m.lockRoom(room)()
	call := ""
	var seat []*callPeer
	m.mu.Lock()
	if c := m.calls[room]; c != nil {
		call = c.session.ID
		if !lost {
			delete(c.held, user)
		}
		for _, p := range c.peers {
			if lost && p.UserID == user {
				seat = append(seat, p)
			}
		}
	}
	m.mu.Unlock()
	err := m.leaveOwnedLocked(ctx, room, user, nil, silent)
	m.keepPlaces(room, call, seat, placeKept)
	return err
}

// leaveOwnedLocked removes user, who left or lost access, or the peers whose connection was lost.
func (m *CallManager) leaveOwnedLocked(ctx context.Context, room, user string, lost []*callPeer, silent map[string]bool) error {
	m.mu.Lock()
	c := m.calls[room]
	m.mu.Unlock()
	if c == nil {
		if user != "" {
			return m.chatStore.QueueCallSeatRemoval(ctx, room, user)
		}
		return nil
	}
	drain := m.drainOrg(c.session.TenantID, silent)
	c, err := m.ownedRoomDraining(ctx, c.session.TenantID, room, drain)
	if err != nil {
		return err
	}
	if c == nil {
		return nil
	}
	m.mu.Lock()
	var removed []store.CallSeat
	for _, p := range c.peers {
		if (user != "" && p.UserID == user) || slices.Contains(lost, p) {
			removed = append(removed, store.CallSeat{UserID: p.UserID, PeerID: p.PeerID, SessionHash: p.sessionHash, Guest: p.IsGuest})
		}
	}
	// Nobody stays: ending the call below takes the seats with it, in one transaction.
	endsCall := len(lost) > 0 && len(removed) == len(c.peers)
	m.mu.Unlock()
	if len(removed) > 0 && !endsCall {
		if err := m.chatStore.QueueOwnedCallSeatRemoval(ctx, &c.session, removed...); err != nil {
			return err
		}
		c, err = m.ownedRoomDraining(ctx, c.session.TenantID, room, drain)
		if err != nil {
			return err
		}
		if c == nil {
			return nil // Primary reconciliation already ended and cleaned the empty call.
		}
	}
	m.mu.Lock()
	empty := endsCall || len(c.peers) == 0
	state := m.buildStateLocked(c, !empty)
	if empty {
		state.Peers = []CallPeerState{}
	} else {
		m.maybeScheduleStepDownLocked(room, c)
	}
	m.mu.Unlock()
	if empty {
		if err := m.chatStore.EndOwnedCallSession(ctx, &c.session, 0); err != nil {
			return err
		}
		m.mu.Lock()
		m.forgetRoomLocked(room)
		m.mu.Unlock()
	}
	m.broadcastState(ctx, room, state)
	return drain(ctx)
}

func (m *CallManager) escalateOwned(ctx context.Context, room, user, reason string) (*CallStatePayload, error) {
	defer m.lockRoom(room)()
	return m.escalateOwnedLocked(ctx, room, user, reason)
}

// escalateOwnedLocked is escalateOwned for a caller that holds the room's lock.
func (m *CallManager) escalateOwnedLocked(ctx context.Context, room, user, reason string) (*CallStatePayload, error) {
	m.mu.Lock()
	c := m.calls[room]
	m.mu.Unlock()
	if c == nil {
		return nil, ErrCallNotActive
	}
	c, err := m.ownedRoom(ctx, c.session.TenantID, room)
	if err != nil {
		return nil, err
	}
	if c == nil {
		return nil, ErrCallNotActive
	}
	m.mu.Lock()
	inCall := false
	for _, p := range c.peers {
		if p.UserID == user {
			inCall = true
			break
		}
	}
	session := c.session
	m.mu.Unlock()
	if !inCall {
		return nil, store.ErrForbidden
	}
	place, err := m.callPlace(ctx)
	if err != nil {
		return nil, err
	}
	if !place.ok {
		return nil, ErrSFUUnavailable
	}
	if reason == "ice_failed" {
		session.SFUSticky = true
	}
	if session.Mode != store.CallModeSFULiveKit {
		session.Mode = store.CallModeSFULiveKit
		session.Epoch++
		place.put(&session)
	}
	if err := m.chatStore.UpdateCallSession(ctx, &session); err != nil {
		return nil, err
	}
	m.mu.Lock()
	c.session = session
	c.stopStepDownLocked()
	m.mu.Unlock()
	if err := m.migrateOwnedPeers(ctx, c, reason); err != nil {
		return nil, err
	}
	m.mu.Lock()
	state := m.buildStateLocked(c, true)
	m.mu.Unlock()
	return &state, nil
}

func (m *CallManager) handleOwnedFrame(ctx context.Context, user string, frame ClientFrame) {
	defer m.lockRoom(frame.RoomID)()
	m.mu.Lock()
	c := m.calls[frame.RoomID]
	m.mu.Unlock()
	if c == nil {
		return
	}
	c, err := m.ownedRoom(ctx, c.session.TenantID, frame.RoomID)
	if err != nil || c == nil || c.session.ID != frame.CallID {
		return
	}
	m.mu.Lock()
	var from *callPeer
	for _, p := range c.peers {
		if p.UserID == user && p.sessionHash == frame.SessionHash {
			copy := *p
			from = &copy
			break
		}
	}
	m.mu.Unlock()
	if from == nil {
		return
	}
	if err := m.chatStore.PutCallSeat(ctx, &c.session, store.CallSeat{UserID: user, PeerID: from.PeerID, SessionHash: from.sessionHash, Guest: from.IsGuest}); err != nil {
		return
	}
	switch frame.Type {
	case ClientFrameCallSignal:
		if !callSignalKinds[frame.Kind] || len(frame.Data) == 0 {
			return
		}
		m.mu.Lock()
		target := c.peers[frame.ToPeerID]
		var to callPeer
		if target != nil {
			to = *target
			if c.noteSignalLocked(user, to.UserID, frame.Kind) {
				m.countTriedLocked(c, user, to.UserID)
			}
		}
		m.mu.Unlock()
		if target == nil || from.PeerID == to.PeerID {
			return
		}
		if err := m.chatStore.PutCallSeat(ctx, &c.session, store.CallSeat{UserID: to.UserID, PeerID: to.PeerID, SessionHash: to.sessionHash, Guest: to.IsGuest}); err != nil {
			return
		}
		_ = m.hub.PublishUser(ctx, to.UserID, Event{MembershipGen: m.roomMembershipGen(ctx, frame.RoomID), Type: EventCallSignal, RoomID: frame.RoomID, UserID: to.UserID, SessionHash: to.sessionHash, Data: MustMarshalData(CallSignalPayload{CallID: c.session.ID, RoomID: frame.RoomID, FromPeerID: from.PeerID, ToPeerID: to.PeerID, Kind: frame.Kind, Data: frame.Data})})
	case ClientFrameCallICEFailed:
		// Hosted: with a guest, one member's network never moves everyone's media to the relay
		// (KM-1); members alone go there end-to-end encrypted.
		m.mu.Lock()
		guest := hasGuest(c.peers)
		m.mu.Unlock()
		if !guest {
			_, _ = m.escalateOwnedLocked(ctx, frame.RoomID, user, "ice_failed")
		}
	case ClientFrameCallMigrated:
		m.mu.Lock()
		if p := c.peers[from.PeerID]; p != nil && frame.Epoch == c.session.Epoch {
			p.migratedEpoch = frame.Epoch
		}
		m.mu.Unlock()
	case ClientFrameCallLinkFailed:
		m.countBlockedPair(user, frame)
	case ClientFrameCallMedia:
		m.mu.Lock()
		p := c.peers[from.PeerID]
		video, screen := p.Video, p.ScreenShare
		if frame.Audio != nil {
			p.Audio = *frame.Audio
		}
		if frame.Video != nil {
			p.Video = *frame.Video
		}
		if frame.ScreenShare != nil {
			p.ScreenShare = *frame.ScreenShare
		}
		if frame.ProtectIP != nil && (!*frame.ProtectIP || m.sfuReady()) {
			p.ProtectIP = *frame.ProtectIP
		}
		mode, reason, _ := m.callMode(c.tenant, c.session.SFUSticky, c.peers)
		over := (p.Video && !video || p.ScreenShare && !screen) && m.overDirectLimit(c, c.peers)
		refused := over && m.staysDirect(c, mode, m.sfuReady())
		if refused {
			p.Video, p.ScreenShare = p.Video && video, p.ScreenShare && screen
		}
		escalate := c.session.Mode == store.CallModeP2PMesh && mode == store.CallModeSFULiveKit && m.sfuReady()
		if !escalate {
			m.maybeScheduleStepDownLocked(frame.RoomID, c)
		}
		state := m.buildStateLocked(c, true)
		m.mu.Unlock()
		if escalate {
			if _, err := m.escalateOwnedLocked(ctx, frame.RoomID, user, reason); err != nil && over {
				m.undoVideoMove(ctx, frame.RoomID, state.CallID, from.PeerID, video, screen)
			}
		} else {
			m.broadcastState(ctx, frame.RoomID, state)
		}
		if refused {
			m.sendVideoRefused(ctx, *from, state)
		}
	}
}

func (m *CallManager) stepDownOwned(room, call string) {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	defer m.lockRoom(room)()
	m.mu.Lock()
	c := m.calls[room]
	m.mu.Unlock()
	if c == nil || c.session.ID != call {
		return
	}
	c, err := m.ownedRoom(ctx, c.session.TenantID, room)
	if err != nil || c == nil {
		return
	}
	m.mu.Lock()
	c.stepDownTimer = nil
	mode, reason, _ := m.callMode(c.tenant, c.session.SFUSticky, c.peers)
	session := c.session
	empty := len(c.peers) == 0
	if !empty && m.overDirectLimit(c, c.peers) {
		m.maybeScheduleStepDownLocked(room, c) // on the relay until everybody fits a direct call
		m.mu.Unlock()
		return
	}
	m.mu.Unlock()
	if empty || mode != store.CallModeP2PMesh || session.Mode != store.CallModeSFULiveKit {
		return
	}
	// Retire the SFU address before handing out a lower-privacy transport epoch.
	if err := m.chatStore.QueueCallRoomRemoval(ctx, session.TenantID, session.LiveKitRoom); err != nil {
		return
	}
	if err := m.drainOpenCleanup(ctx, session.TenantID); err != nil {
		return
	}
	// Nothing was asked of a server that closed meanwhile: its room runs on, and the call ends with it.
	if place, err := m.callPlace(ctx); err != nil || !place.has(session) {
		return
	}
	session.Mode = mode
	session.Epoch++
	session.LiveKitRoom, session.SFUServer, session.SFUGeneration = "", "", 0
	if err := m.chatStore.UpdateCallSession(ctx, &session); err != nil {
		return
	}
	m.mu.Lock()
	c.session = session
	m.mu.Unlock()
	_ = m.migrateOwnedPeers(ctx, c, reason)
}

// renewOwned keeps this replica's hold on its calls in one statement, however many there are,
// and returns the rooms it still holds. Checking the calls one by one (reconcileOwned) may take
// longer than a pass has. A call past callCheckLimit is left to its own check.
func (m *CallManager) renewOwned(ctx context.Context) []string {
	m.mu.Lock()
	leases, overdue := make([]store.CallLease, 0, len(m.calls)), 0
	for _, c := range m.calls {
		if time.Since(c.checked) > callCheckLimit {
			overdue++
			continue
		}
		leases = append(leases, m.leaseLocked(c))
	}
	m.mu.Unlock()
	if overdue > 0 {
		log.Printf("[CALL] %d calls could not be checked for %s; their ownership runs out unless a check succeeds", overdue, callCheckLimit)
	}
	kept, err := m.chatStore.RenewCallRooms(ctx, leases, roomOwnerTTL)
	if err != nil {
		log.Printf("[CALL] ownership renewal failed; tried again next pass: %v", err)
	}
	return kept
}

// reconcileOwned checks this replica's calls against the database until ctx ends: first those
// renewOwned did not renew, which another replica may own by now, then those checked longest ago,
// so every call has its turn. Only an answer of the database ends a call here, never a pass that
// ran out of time.
func (m *CallManager) reconcileOwned(ctx context.Context, kept []string) {
	type owned struct {
		room, tenant string
		unsure       bool
		reconciled   int64
	}
	held := make(map[string]bool, len(kept))
	for _, room := range kept {
		held[room] = true
	}
	m.mu.Lock()
	rooms := make([]owned, 0, len(m.calls))
	for room, c := range m.calls {
		rooms = append(rooms, owned{room, c.session.TenantID, !held[room], c.reconciled})
	}
	m.mu.Unlock()
	slices.SortFunc(rooms, func(a, b owned) int {
		if a.unsure != b.unsure {
			if a.unsure {
				return -1
			}
			return 1
		}
		return cmp.Compare(a.reconciled, b.reconciled)
	})
	pass := m.routing.passes.Add(1)
	// In one pass, an SFU that doesn't answer is waited for once, and so is an org whose clean-up
	// takes too long for another reason: neither holds up the checks of every other call.
	var mediaDown error
	slow := map[string]error{}
	drain := func(tenant string) func(context.Context) error {
		return func(ctx context.Context) error {
			if mediaDown != nil {
				return mediaDown
			}
			if slow[tenant] != nil {
				return slow[tenant]
			}
			dctx, cancel := context.WithTimeout(ctx, m.reconcileTimeout/4)
			defer cancel()
			err := m.drainOpenCleanup(dctx, tenant)
			if errors.Is(err, errSFUNoAnswer) {
				mediaDown = err
			} else if err != nil && dctx.Err() != nil {
				slow[tenant] = err
			}
			return err
		}
	}
	for _, r := range rooms {
		if ctx.Err() != nil {
			return
		}
		room := r.room
		unlock := m.lockRoom(room)
		m.mu.Lock()
		if c := m.calls[room]; c != nil {
			c.reconciled = pass // even if it fails, so it cannot hold back the others
		}
		m.mu.Unlock()
		_, err := m.ownedRoomDraining(ctx, r.tenant, room, drain(r.tenant))
		if errors.Is(err, store.ErrCallOwnerLost) || errors.Is(err, store.ErrNotFound) || errors.Is(err, store.ErrForbidden) {
			m.mu.Lock()
			m.forgetRoomLocked(room)
			m.mu.Unlock()
			if m.hub != nil {
				m.hub.CloseRoomCalls(room)
			}
		}
		unlock()
	}
}

// LeaveCall reports durable cleanup failure to an HTTP caller instead of acknowledging an
// incomplete SFU departure. Lobby and revocation callbacks retain their retryable queue.
func (m *CallManager) LeaveCall(ctx context.Context, room, user string) error {
	if m.routing != nil {
		return m.leaveOwned(ctx, room, user, false, nil)
	}
	return m.leaveSingle(ctx, room, user, nil)
}

// LeaveLostCall is LeaveCall for an app that lost the call: a hosted direct call keeps the
// person's place for a while.
func (m *CallManager) LeaveLostCall(ctx context.Context, room, user string) error {
	if m.routing != nil {
		return m.leaveOwned(ctx, room, user, true, nil)
	}
	return m.leaveSingle(ctx, room, user, nil)
}
