package chat

import (
	"context"
	"encoding/json"
	"errors"
	"log"
	"sort"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/Busnes-app/ky_server_base/internal/rtc"
	"github.com/Busnes-app/ky_server_base/internal/store"
	"github.com/google/uuid"
)

const (
	// DefaultStepDownDelay prevents ping-ponging between SFU and P2P when participants
	// briefly leave and reconnect.
	DefaultStepDownDelay = 60 * time.Second
)

var (
	// ErrSFUUnavailable is returned when policy or privacy requires SFU mode (sfu_only,
	// protect_ip, or guest_force_sfu) but LiveKit is not configured on this server.
	ErrSFUUnavailable = errors.New("livekit sfu is not configured on this server")
	// ErrTenantInactive is returned when the call's organization is suspended or deleted.
	ErrTenantInactive = errors.New("organization is suspended or inactive")
	// ErrCallSeatLost is returned when the joining peer left or was replaced during setup.
	ErrCallSeatLost = errors.New("call seat ended while joining")
	// ErrCallNotActive is returned when operating on a room without an active call.
	ErrCallNotActive = errors.New("no active call in this room")
	// ErrCallFull is returned when a hosted direct call is at its limit (SetDirectLimits; KM-1:
	// with a guest, the SFU carries media it could read).
	ErrCallFull = errors.New("call is at its participant limit")
	// ErrEscalationRefused is returned when a member asks to move a hosted call with a guest to
	// the relay.
	ErrEscalationRefused = errors.New("hosted calls are not moved to the relay on request")
)

// JoinCallRequest carries client capabilities and preferences when joining a room call.
type JoinCallRequest struct {
	SessionHash string          `json:"-"`
	TenantID    string          `json:"-"`
	RoomID      string          `json:"-"`
	UserID      string          `json:"-"`
	DisplayName string          `json:"-"`
	IsGuest     bool            `json:"-"`
	RingID      string          `json:"-"` // answering this push ring: join only its call
	Audio       bool            `json:"audio"`
	Video       bool            `json:"video"`
	ScreenShare bool            `json:"screen_share"`
	ProtectIP   bool            `json:"protect_ip"`
	ECDHPubJWK  json.RawMessage `json:"ecdh_pub_jwk,omitempty"`
}

// JoinCallResponse returns the authoritative transport mode, peer roster, STUN servers,
// and (when in sfu_livekit mode) a scoped LiveKit JWT.
type JoinCallResponse struct {
	CallID       string          `json:"call_id"`
	RoomID       string          `json:"room_id"`
	PeerID       string          `json:"peer_id"`
	Mode         string          `json:"mode"`
	Epoch        int             `json:"epoch"`
	SFUSticky    bool            `json:"sfu_sticky"`
	SFUAvailable bool            `json:"sfu_available"`
	ICEServers   []ICEServer     `json:"ice_servers"`
	LiveKitURL   string          `json:"livekit_url,omitempty"`
	LiveKitToken string          `json:"livekit_token,omitempty"`
	Peers        []CallPeerState `json:"peers"`
	Started      bool            `json:"-"`
	CallWSPath   string          `json:"call_ws_path,omitempty"`
	// Hosted: how many people the call takes while it runs directly between them.
	DirectMaxVideo int `json:"direct_max_video,omitempty"`
	DirectMaxVoice int `json:"direct_max_voice,omitempty"`
}

// ICEServer matches the browser RTCIceServer JSON shape.
type ICEServer struct {
	URLs []string `json:"urls"`
}

// CallStats summarizes live voice/video calls across the pod.
type CallStats struct {
	ActiveCalls int `json:"active_calls"`
	P2PCalls    int `json:"p2p_calls"`
	SFUCalls    int `json:"sfu_calls"`
	ActivePeers int `json:"active_peers"`
}

type activeCall struct {
	session       store.CallSession
	tenant        store.Tenant
	peers         map[string]*callPeer // peerID -> peer
	stepDownTimer *time.Timer
	ending        bool      // routed owner must retry durable end before admitting another join
	hadGuest      bool      // true once a guest held a token for the current single-tenant media room
	retiringRoom  string    // original SFU room while its replacement needs setup and migration
	noAnswer      bool      // every ring ended unanswered (store.NoAnswerCall)
	othersJoined  bool      // someone besides the caller has joined: never "No answer"
	reconciled    int64     // routed: the last reconciliation pass that reached this call, also in vain
	checked       time.Time // routed: when ownedRoom last succeeded (callCheckLimit)
	departureLog  bool      // routed: a failing departure was logged (expireRoomDisconnect)

	held map[string]heldPlace // userID -> their place in a direct call after a lost connection

	pairs  map[[2]string]*directPair // the direct links between people who are here, by their users in order
	direct directCount               // what blocked_calls.go counted of this call
}

type callPeer struct {
	CallPeerState
	sessionHash     string
	answering       bool // its rings not answered yet: ring checks don't see the seat
	issuedEpoch     int
	migratedEpoch   int
	disconnectTimer *time.Timer
	disconnects     int  // connection losses so far: which one a running disconnectTimer is for
	graceOver       bool // the last loss's grace is over; the seat goes at its room's next turn
}

// CallManager coordinates hybrid P2P-first / LiveKit SFU voice and video calls.
type CallManager struct {
	chatStore     store.ChatStore
	hub           *Hub
	livekit       *rtc.Client
	stunURLs      []string
	stepDownDelay time.Duration

	// userActive, when set, reports whether a member's account still serves; reconciliation
	// takes out of their calls the peers whose account does not (a missed revocation).
	userActive   func(ctx context.Context, userID string) (bool, error)
	unavailable  func(ctx context.Context) bool
	cleanupLease func(context.Context) (bool, error)
	routing      *roomRouting
	servers      *callServers // a hosted cell with several call servers (call_servers.go)
	// reconcileTimeout bounds the clean-up of a reconciliation pass and, on their own, its
	// checks of the calls.
	reconcileTimeout time.Duration

	mu        sync.Mutex
	calls     map[string]*activeCall       // roomID -> call
	userCalls map[string]map[string]string // userID -> roomID -> peerID
	counted   countedToday                 // the direct calls counted today (blocked_calls.go)
	// unavailableTried is the evictAllUnavailable pass that last tried each room, and
	// unavailableFailed the rooms whose last attempt failed on their own (call_unavailable.go).
	// unavailableRoomTimeout, when set, replaces defaultUnavailableRoomTimeout.
	unavailableTried       map[string]int64
	unavailableFailed      map[string]bool
	unavailablePass        int64
	unavailableRoomTimeout time.Duration

	// Single mode removal state (call_removal.go): removals in progress, and removal
	// retirements awaiting a retry.
	removing    map[string]map[string]int     // roomID ("" for every room) -> userID -> removals
	retiring    map[string]*pendingRetirement // LiveKit room -> retirement to retry
	retireLocks map[string]*retireLock        // roomID -> serializes that call's room retirements
	revoking    map[string]*time.Timer        // userID -> retry of a revocation's durable queueing

	// blocked_calls.go: the numbers per day not stored yet, how often some were lost for good, and
	// the first pause before they are tried again.
	countsDue     map[string]store.DirectCalls
	countsStoring bool
	countsLost    int
	countRetry    time.Duration
	counting      sync.WaitGroup
	countsClosed  bool               // FinishCounts was called
	countsClosing chan struct{}      // closed then
	countsCtx     context.Context    // ends when there is no more time to store counts
	endCounts     context.CancelFunc // ends it

	serving atomic.Pointer[func() bool] // call_serving.go; nil serves
}

// NewCallManager constructs a CallManager and wires it into Hub for signaling & cleanup.
func NewCallManager(chatStore store.ChatStore, hub *Hub, livekit *rtc.Client, stunURLs []string) *CallManager {
	m := &CallManager{
		chatStore:        chatStore,
		hub:              hub,
		livekit:          livekit,
		stunURLs:         append([]string(nil), stunURLs...),
		stepDownDelay:    DefaultStepDownDelay,
		reconcileTimeout: 10 * time.Second,
		calls:            make(map[string]*activeCall),
		userCalls:        make(map[string]map[string]string),
		countRetry:       2 * time.Second,
		countsClosing:    make(chan struct{}),
	}
	m.countsCtx, m.endCounts = context.WithCancel(context.Background())
	if hub != nil {
		hub.SetCallFrameHandler(m.HandleClientFrame)
		hub.callNoAnswer = m.markNoAnswer
	}
	return m
}

// markNoAnswer re-sends call.state with no_answer when this process holds n's call (in
// multi mode only the room's owner does).
func (m *CallManager) markNoAnswer(n noAnswer) {
	m.mu.Lock()
	c := m.calls[n.RoomID]
	if c == nil || c.ending || c.othersJoined || c.session.ID != n.CallID || c.session.TenantID != n.TenantID {
		m.mu.Unlock()
		return
	}
	c.noAnswer = true
	st := m.buildStateLocked(c, true)
	m.mu.Unlock()
	m.broadcastState(context.Background(), n.RoomID, st)
}

// SetStepDownDelay overrides the SFU -> P2P hysteretic step-down wait (useful for tests).
func (m *CallManager) SetStepDownDelay(d time.Duration) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.stepDownDelay = d
}

// SFUAvailable reports whether LiveKit SFU escalation is configured.
func (m *CallManager) SFUAvailable() bool {
	return m.sfuReady()
}

// LiveKitURL returns the browser-facing wss:// or ws:// LiveKit URL, or "" if disabled.
func (m *CallManager) LiveKitURL() string {
	if m.livekit == nil {
		return ""
	}
	return m.livekit.WSURL()
}

// stateURL is the LiveKit URL a call's roster names: its own server's, or the configured one.
func (m *CallManager) stateURL(s store.CallSession) string {
	if client := m.media(s); client != nil {
		return client.WSURL()
	}
	return ""
}

// ICEServers returns the configured STUN servers for P2P calls.
func (m *CallManager) ICEServers() []ICEServer {
	if len(m.stunURLs) == 0 {
		return []ICEServer{}
	}
	return []ICEServer{{URLs: append([]string(nil), m.stunURLs...)}}
}

// Stats returns live call metrics for health/dashboard reporting.
func (m *CallManager) Stats() CallStats {
	m.mu.Lock()
	defer m.mu.Unlock()
	var s CallStats
	for _, c := range m.calls {
		if c.ending {
			continue
		}
		s.ActiveCalls++
		if c.session.Mode == store.CallModeSFULiveKit {
			s.SFUCalls++
		} else {
			s.P2PCalls++
		}
		s.ActivePeers += len(c.peers)
	}
	return s
}

// GetState returns the current call state for roomID, or nil if no call is active.
func (m *CallManager) GetState(roomID string) *CallStatePayload {
	m.mu.Lock()
	defer m.mu.Unlock()
	c := m.calls[roomID]
	if c == nil || c.ending {
		return nil
	}
	st := m.buildStateLocked(c, true)
	return &st
}

// Join starts or joins the active call in req.RoomID, evaluating P2P vs SFU policy.
func (m *CallManager) Join(ctx context.Context, req JoinCallRequest) (*JoinCallResponse, error) {
	if !m.servingNow() {
		return nil, ErrNotServing
	}
	if m.routing != nil {
		return m.joinOwned(ctx, req)
	}
	if req.TenantID == "" {
		req.TenantID = store.DefaultTenantID
	}
	tenant, err := m.chatStore.GetTenant(ctx, req.TenantID)
	if err == nil && (tenant.Status != store.TenantStatusActive || (req.IsGuest && !tenant.AllowMeetingGuests)) {
		return nil, ErrTenantInactive
	}
	if err != nil {
		if req.IsGuest {
			return nil, ErrTenantInactive
		}
		// Fall back to safe defaults if tenant row is missing in unit tests.
		tenant = &store.Tenant{
			ID:            req.TenantID,
			P2PPolicy:     store.P2PPolicyHybrid,
			P2PMaxVideo:   2,
			P2PMaxAudio:   4,
			GuestForceSFU: true,
		}
	}

	ringCall, ringPending := "", false
	if req.RingID != "" {
		// Only checked here; the answer commits once the seat is admitted (below).
		join, err := m.chatStore.CheckRingAnswer(ctx, m.ringAnswer(req), m.ringSeats)
		if err != nil {
			return nil, err
		}
		ringCall = join.CallID
		ringPending = !join.AlreadySeated // a retry from the seated session answered already
	}

	// A pending removal from this room refuses the join (checked again once seated, below).
	if m.removalBlocked(ctx, req.TenantID, req.RoomID, req.UserID) {
		return nil, ErrCallRetirementPending
	}

	m.mu.Lock()
	if m.fencedLocked(req.RoomID, req.UserID) {
		m.mu.Unlock()
		return nil, ErrCallRetirementPending // being removed: no seat and no token
	}
	c := m.calls[req.RoomID]
	if ringCall != "" && (c == nil || c.session.ID != ringCall) {
		m.mu.Unlock()
		return nil, store.ErrRingEnded // never a new or replacement call
	}
	created := false
	if c == nil {
		callID := "call_" + uuid.Must(uuid.NewV7()).String()
		c = &activeCall{
			session: store.CallSession{
				ID:        callID,
				TenantID:  req.TenantID,
				RoomID:    req.RoomID,
				Mode:      store.CallModeP2PMesh,
				Epoch:     1,
				StartedBy: req.UserID,
				StartedAt: time.Now().UTC().UnixMilli(),
			},
			tenant: *tenant,
			peers:  make(map[string]*callPeer),
		}
		created = true
	} else {
		// Refresh tenant policy on join so admin changes take effect promptly.
		c.tenant = *tenant
	}

	// Replace any stale peer record for the same userID in this room (e.g. tab refresh).
	var existingPeerID string
	for pid, p := range c.peers {
		if p.UserID == req.UserID {
			existingPeerID = pid
			break
		}
	}
	peerID := existingPeerID
	if peerID == "" {
		peerID = "peer_" + uuid.Must(uuid.NewV7()).String()
	}

	peer := &callPeer{
		CallPeerState: CallPeerState{
			PeerID:      peerID,
			UserID:      req.UserID,
			DisplayName: req.DisplayName,
			IsGuest:     req.IsGuest,
			Audio:       req.Audio,
			Video:       req.Video,
			ScreenShare: req.ScreenShare,
			ProtectIP:   req.ProtectIP,
			ECDHPubJWK:  req.ECDHPubJWK,
			JoinedAt:    time.Now().UTC().UnixMilli(),
		},
		sessionHash: req.SessionHash,
		answering:   ringPending || (!created && !req.IsGuest && ringCall == ""),
	}

	// Temporarily evaluate candidate peer map before mutating live state so strict privacy
	// failures (ErrSFUUnavailable) leave existing call state untouched.
	candPeers := make(map[string]*callPeer, len(c.peers)+1)
	for k, v := range c.peers {
		candPeers[k] = v
	}
	candPeers[peerID] = peer

	desiredMode, reason, strictSFU := evaluateCallMode(c.tenant, c.session.SFUSticky, candPeers)
	if desiredMode == store.CallModeSFULiveKit && m.livekit == nil {
		if strictSFU {
			m.mu.Unlock()
			return nil, ErrSFUUnavailable
		}
		// LiveKit is optional in local/small deployments: continue best-effort P2P when
		// escalation was only due to participant count/video budget.
		desiredMode = store.CallModeP2PMesh
	}

	// Commit peer into activeCall.
	prevMode := c.session.Mode
	c.peers[peerID] = peer
	c.othersJoined = c.othersJoined || req.UserID != c.session.StartedBy
	if req.IsGuest {
		c.hadGuest = true
	}
	if created {
		c.session.Mode = desiredMode
		if desiredMode == store.CallModeSFULiveKit {
			c.session.LiveKitRoom = mediaRoom(c.session)
		}
		m.calls[req.RoomID] = c
	}

	if m.userCalls[req.UserID] == nil {
		m.userCalls[req.UserID] = make(map[string]string)
	}
	m.userCalls[req.UserID][req.RoomID] = peerID

	var migrateTargets []*callPeer
	escalated := false
	if !created && prevMode == store.CallModeP2PMesh && desiredMode == store.CallModeSFULiveKit {
		c.stopStepDownLocked()
		enterSFULocked(c)
		escalated = true
		for _, p := range c.peers {
			if p.PeerID != peerID {
				migrateTargets = append(migrateTargets, p)
			}
		}
	} else if desiredMode == store.CallModeSFULiveKit {
		c.stopStepDownLocked()
	}

	sessionCopy := c.session
	statePayload := m.buildStateLocked(c, true)
	lkRoom := c.session.LiveKitRoom
	modeNow := c.session.Mode
	epochNow := c.session.Epoch
	stickyNow := c.session.SFUSticky
	m.mu.Unlock()

	// Check the org again now the peer is registered, before any token exists. A suspension that
	// committed first is seen here and the join takes itself back out; one that commits later
	// finds the peer and its revocation removes it.
	if !m.tenantAllowsJoin(ctx, req.TenantID, req.IsGuest) {
		m.Leave(ctx, req.RoomID, req.UserID)
		return nil, ErrTenantInactive
	}
	// Likewise a removal: one that queued its block before this seat existed is seen here; one
	// that comes later takes the seat (dropPeerSingle) before admitSeat.
	if m.removalBlocked(ctx, req.TenantID, req.RoomID, req.UserID) {
		_ = m.leaveSingle(ctx, req.RoomID, req.UserID, peer)
		return nil, ErrCallRetirementPending
	}

	// Persist call session row.
	if created {
		if err := m.chatStore.CreateCallSession(ctx, &sessionCopy); err != nil {
			log.Printf("[CALL] persist new call session %s failed: %v", sessionCopy.ID, err)
		} else if !req.IsGuest {
			// The store rings only for an active human member (user or admin); guests never get here.
			if err := m.chatStore.CreateCallRings(ctx, &sessionCopy, req.UserID, req.Video, m.ringSeats); err != nil {
				log.Printf("[CALL] ringing for call %s failed", sessionCopy.ID)
			}
		}
	} else if escalated {
		if err := m.chatStore.UpdateCallSession(ctx, &sessionCopy); err != nil {
			log.Printf("[CALL] persist escalated call session %s failed: %v", sessionCopy.ID, err)
		}
	}
	if !created && !req.IsGuest && ringCall == "" { // a ring answer is committed below
		if err := m.chatStore.RingTargetJoined(ctx, sessionCopy.ID, req.UserID); err != nil {
			log.Printf("[CALL] answering rings of call %s failed", sessionCopy.ID)
		}
		m.revealPeer(peer)
	}

	var lkURL, lkToken string
	if modeNow == store.CallModeSFULiveKit && m.livekit != nil {
		if created || escalated {
			_ = m.livekit.CreateRoom(ctx, lkRoom, req.RoomID)
			if m.retireStaleSingleRoom(ctx, req.RoomID, sessionCopy) {
				_ = m.leaveSingle(ctx, req.RoomID, req.UserID, peer)
				return nil, ErrCallSeatLost
			}
		}
		if !m.servingNow() {
			_ = m.leaveSingle(ctx, req.RoomID, req.UserID, peer)
			return nil, ErrNotServing
		}
		// The room is recorded as handed to this user before any token for it exists, so a
		// removal or revocation finds it however the user leaves (call_removal.go).
		if err := m.recordIssued(ctx, sessionCopy, lkRoom, req.UserID); err != nil {
			_ = m.leaveSingle(ctx, req.RoomID, req.UserID, peer)
			return nil, err
		}
		lkURL = m.livekit.WSURL()
		lkToken = m.livekit.JoinToken(lkRoom, peerID, req.DisplayName, "", rtc.DefaultTokenTTL)
	}
	// The token is handed out only if the org is still active and the peer outlived setup. A
	// peer that left or was replaced by a newer join is not touched: that seat is not ours now.
	if !m.tenantAllowsJoin(ctx, req.TenantID, req.IsGuest) {
		m.Leave(ctx, req.RoomID, req.UserID)
		return nil, ErrTenantInactive
	}
	// A removal that began meanwhile fenced the user and takes the seat: no token leaves. A
	// token for a room the call has since left is not handed out either.
	tokenRoom := ""
	if lkToken != "" {
		tokenRoom = lkRoom
	}
	if seated, ok := m.admitSeat(req.RoomID, peerID, req.UserID, tokenRoom); !ok {
		if seated {
			_ = m.leaveSingle(ctx, req.RoomID, req.UserID, peer)
		}
		if !m.servingNow() {
			return nil, ErrNotServing
		}
		return nil, ErrCallSeatLost
	}
	if ringPending {
		// Admitted: now answer, which stops the user's other devices. A ring that ended
		// meanwhile takes the seat back out.
		if _, err := m.chatStore.AnswerRing(ctx, m.ringAnswer(req), m.ringSeats); err != nil {
			_ = m.leaveSingle(ctx, req.RoomID, req.UserID, peer) // never a newer join's seat
			return nil, err
		}
		m.revealPeer(peer)
	}

	// Broadcast updated call state to the room.
	m.broadcastState(ctx, req.RoomID, statePayload)

	// Send individualized make-before-break migration frames to pre-existing peers.
	if escalated && m.livekit != nil {
		m.sendMigrations(ctx, req.RoomID, sessionCopy, reason, statePayload.Peers, migrateTargets)
	}

	return &JoinCallResponse{
		CallID:       sessionCopy.ID,
		RoomID:       req.RoomID,
		PeerID:       peerID,
		Mode:         modeNow,
		Epoch:        epochNow,
		SFUSticky:    stickyNow,
		SFUAvailable: m.livekit != nil,
		ICEServers:   m.ICEServers(),
		LiveKitURL:   lkURL,
		LiveKitToken: lkToken,
		Peers:        statePayload.Peers,
		Started:      created,
	}, nil
}

// enterSFULocked moves a single-mode call from P2P to SFU at a new epoch and a LiveKit room
// named for that epoch (mediaRoom). Every room name a call is given carries an epoch it has
// never named a room at, so a retired room's name is never created again: an earlier room, kept
// over a step-down or cleared by a removal, is never reused.
func enterSFULocked(c *activeCall) {
	c.session.Mode = store.CallModeSFULiveKit
	c.session.Epoch++
	c.session.LiveKitRoom = mediaRoom(c.session)
}

// revealPeer shows a joined peer to ring checks once its rings are answered.
func (m *CallManager) revealPeer(p *callPeer) {
	m.mu.Lock()
	p.answering = false
	m.mu.Unlock()
}

// ringAnswer binds a ring_id join to the joining session, user and room.
func (m *CallManager) ringAnswer(req JoinCallRequest) store.RingAnswer {
	return store.RingAnswer{RingID: req.RingID, SessionHash: req.SessionHash, UserID: req.UserID,
		UserTenantID: req.TenantID, RoomID: req.RoomID, RoomTenantID: req.TenantID}
}

// RingSeats is the store's seat check for rings: single mode answers from this process's
// peers; multi mode returns nil, so the store reads call_seats.
func (m *CallManager) RingSeats() store.RingSeats {
	if m.routing != nil {
		return nil
	}
	return m.ringSeats
}

func (m *CallManager) ringSeats(callID, userID, sessionHash string) bool {
	m.mu.Lock()
	defer m.mu.Unlock()
	for _, c := range m.calls {
		if c.session.ID != callID || c.ending {
			continue
		}
		for _, p := range c.peers {
			if p.UserID == userID && !p.answering && (sessionHash == "" || p.sessionHash == sessionHash) {
				return true
			}
		}
	}
	return false
}

// HasGuests reports whether the active call in room has a guest (a ring claim's guests).
func (m *CallManager) HasGuests(ctx context.Context, tenant, room string) (bool, error) {
	if m.routing != nil {
		seats, err := m.chatStore.CallSeats(ctx, tenant, room)
		for _, seat := range seats {
			if seat.Guest {
				return true, err
			}
		}
		return false, err
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	c := m.calls[room]
	return c != nil && hasGuest(c.peers), nil
}

func (m *CallManager) peerRegistered(roomID, peerID string) bool {
	m.mu.Lock()
	defer m.mu.Unlock()
	c := m.calls[roomID]
	return c != nil && c.peers[peerID] != nil
}

// RevokeTenant takes every peer of tenantID's calls on this pod out of its call, members and
// guests alike, whether or not they hold a chat socket here.
func (m *CallManager) RevokeTenant(ctx context.Context, tenantID string) {
	type seat struct{ roomID, userID string }
	var seats []seat
	m.mu.Lock()
	for roomID, c := range m.calls {
		if c.session.TenantID != tenantID {
			continue
		}
		for _, p := range c.peers {
			seats = append(seats, seat{roomID, p.UserID})
		}
	}
	m.mu.Unlock()
	for _, s := range seats {
		m.Leave(ctx, s.roomID, s.userID)
	}
}

// RevokeTenantGuests removes only external guest peers of tenantID from calls on this pod,
// rotates any single-tenant SFU call that had guests (or whose LiveKit room is queued for
// retirement) to a fresh media room while migrating surviving internal members, and drains
// durable SFU room retirements for tenantID. Failed setup still retires the old room.
func (m *CallManager) RevokeTenantGuests(ctx context.Context, tenantID string) error {
	if tenantID == "" {
		tenantID = store.DefaultTenantID
	}
	if m.routing != nil {
		type seat struct{ roomID, userID string }
		var seats []seat
		m.mu.Lock()
		for roomID, c := range m.calls {
			if c.session.TenantID != tenantID {
				continue
			}
			for _, p := range c.peers {
				if p.IsGuest {
					seats = append(seats, seat{roomID, p.UserID})
				}
			}
		}
		m.mu.Unlock()
		var errs []error
		for _, s := range seats {
			if err := m.leaveOwned(ctx, s.roomID, s.userID, false, nil); err != nil {
				errs = append(errs, err)
			}
		}
		if len(seats) == 0 || len(errs) == 0 {
			if err := m.DrainCleanup(ctx, tenantID, ""); err != nil {
				errs = append(errs, err)
			}
		}
		return errors.Join(errs...)
	}

	var roomIDs []string
	m.mu.Lock()
	for roomID, c := range m.calls {
		if c.session.TenantID != tenantID {
			continue
		}
		if hasGuest(c.peers) || c.hadGuest || c.retiringRoom != "" {
			roomIDs = append(roomIDs, roomID)
		}
	}
	m.mu.Unlock()
	var errs []error
	for _, roomID := range roomIDs {
		if err := m.revokeRoomGuestsSingle(ctx, roomID, "", "guest_revoked"); err != nil {
			errs = append(errs, err)
		}
	}
	if len(errs) > 0 {
		return errors.Join(errs...)
	}
	return m.DrainCleanup(ctx, tenantID, "")
}

// DrainPendingGuestCleanup finishes any pending single-tenant replacement SFU room setup
// and drains pending_call_evictions for tenantID without touching unrelated active calls.
func (m *CallManager) DrainPendingGuestCleanup(ctx context.Context, tenantID string) error {
	if tenantID == "" {
		tenantID = store.DefaultTenantID
	}
	if m.routing == nil {
		var roomIDs []string
		m.mu.Lock()
		for roomID, c := range m.calls {
			if c.session.TenantID == tenantID && c.retiringRoom != "" {
				roomIDs = append(roomIDs, roomID)
			}
		}
		m.mu.Unlock()
		var errs []error
		for _, roomID := range roomIDs {
			if err := m.revokeRoomGuestsSingle(ctx, roomID, "", "guest_revoked"); err != nil {
				errs = append(errs, err)
			}
		}
		if len(errs) > 0 {
			return errors.Join(errs...)
		}
	}
	return m.DrainCleanup(ctx, tenantID, "")
}

// prepareSingleRoomRetirement rotates and migrates surviving members of any live
// single-tenant call still holding livekitRoom (or awaiting replacement setup) before
// DrainCleanup deletes that LiveKit room, independent of pending queue size. heldRoom names the
// chat room whose retirement lock the caller already holds ("" for none).
func (m *CallManager) prepareSingleRoomRetirement(ctx context.Context, tenantID, livekitRoom, reason, heldRoom string) error {
	if livekitRoom == "" {
		return nil
	}
	var roomIDs []string
	m.mu.Lock()
	for roomID, c := range m.calls {
		if c.session.TenantID == tenantID && (c.session.LiveKitRoom == livekitRoom || c.retiringRoom == livekitRoom) {
			roomIDs = append(roomIDs, roomID)
		}
	}
	m.mu.Unlock()
	var errs []error
	for _, roomID := range roomIDs {
		var err error
		if roomID == heldRoom {
			err = m.revokeRoomGuestsSingleLocked(ctx, roomID, livekitRoom, reason)
		} else {
			err = m.revokeRoomGuestsSingle(ctx, roomID, livekitRoom, reason)
		}
		if err != nil {
			errs = append(errs, err)
		}
	}
	return errors.Join(errs...)
}

// revokeRoomGuestsSingle removes every guest from a single-tenant call. If the call holds
// a LiveKit room, it durably queues full room retirement (so cached 15-minute guest JWTs
// cannot reconnect), rotates the media epoch/room for surviving internal members, creates
// the replacement room, and migrates surviving members only once replacement setup succeeds.
// reason names the migration: "guest_revoked", or "member_removed" for Remove.
//
// Retirements of one call are serialized by its retirement lock (lockRetirement): a second one
// never runs while the first is still creating the replacement room.
func (m *CallManager) revokeRoomGuestsSingle(ctx context.Context, roomID, retireRoom, reason string) error {
	unlock := m.lockRetirement(roomID)
	defer unlock()
	return m.revokeRoomGuestsSingleLocked(ctx, roomID, retireRoom, reason)
}

// revokeRoomGuestsSingleLocked is revokeRoomGuestsSingle for a caller holding roomID's
// retirement lock.
func (m *CallManager) revokeRoomGuestsSingleLocked(ctx context.Context, roomID, retireRoom, reason string) error {
	var queuedRoom string
	for {
		m.mu.Lock()
		c := m.calls[roomID]
		matchedRetire := c != nil && retireRoom != "" && c.session.LiveKitRoom == retireRoom
		if c == nil || (!matchedRetire && !hasGuest(c.peers) && !c.hadGuest && c.retiringRoom == "") {
			m.mu.Unlock()
			return nil
		}
		oldRoom := c.session.LiveKitRoom
		tenantID := c.session.TenantID
		if !matchedRetire && c.retiringRoom == "" && oldRoom != "" && m.livekit != nil && queuedRoom != oldRoom {
			m.mu.Unlock()
			if m.chatStore != nil {
				if err := m.chatStore.QueueCallEviction(ctx, store.CallEviction{
					TenantID:    tenantID,
					LiveKitRoom: oldRoom,
				}); err != nil {
					return err
				}
			}
			queuedRoom = oldRoom
			continue
		}

		for pid, p := range c.peers {
			// Guests leave, and so does any user being removed: retirement never moves them.
			if !p.IsGuest && !m.fencedLocked(roomID, p.UserID) {
				continue
			}
			delete(c.peers, pid)
			c.forgetPairsLocked(p.UserID)
			if rooms := m.userCalls[p.UserID]; rooms != nil {
				delete(rooms, roomID)
				if len(rooms) == 0 {
					delete(m.userCalls, p.UserID)
				}
			}
		}
		c.hadGuest = false

		if len(c.peers) == 0 {
			c.retiringRoom = ""
			c.stopStepDownLocked()
			delete(m.calls, roomID)
			endPayload := m.buildStateLocked(c, false)
			sessionID := c.session.ID
			m.mu.Unlock()

			m.endCallSingle(ctx, tenantID, sessionID)
			m.broadcastState(ctx, roomID, endPayload)
			return nil
		}

		needsUpdate := false
		// Retiring the call's current room always moves it to a new epoch and room name, even
		// while an earlier replacement still awaits setup: that earlier room (still queued for
		// retirement) is never set up again under a name a retirement already deleted.
		if (c.retiringRoom == "" || matchedRetire) && oldRoom != "" && m.livekit != nil {
			c.stopStepDownLocked()
			if c.session.Mode == store.CallModeSFULiveKit {
				c.session.Epoch++
				c.session.LiveKitRoom = mediaRoom(c.session)
				c.retiringRoom = oldRoom
			} else {
				c.session.LiveKitRoom = ""
				needsUpdate = true
			}
		}
		retiringRoom := c.retiringRoom
		sessionCopy := c.session
		statePayload := m.buildStateLocked(c, true)
		if retiringRoom == "" {
			m.maybeScheduleStepDownLocked(roomID, c)
		}
		m.mu.Unlock()

		if retiringRoom != "" {
			setupErr := error(nil)
			if m.chatStore != nil {
				setupErr = m.chatStore.UpdateCallSession(ctx, &sessionCopy)
			}
			if setupErr == nil {
				setupErr = m.livekit.CreateRoom(ctx, sessionCopy.LiveKitRoom, roomID)
			}
			if setupErr != nil {
				// A failed setup (session update or create) must not defer the old room's
				// retirement: it is deleted now, and the queue entry stays until setup succeeds
				// and the drain confirms retirement.
				cleanup, cancel := context.WithTimeout(context.WithoutCancel(ctx), 3*time.Second)
				defer cancel()
				return errors.Join(setupErr, m.livekit.DeleteRoom(cleanup, retiringRoom))
			}
			m.mu.Lock()
			cur := m.calls[roomID]
			if cur == nil || cur.session.ID != sessionCopy.ID || cur.session.Epoch != sessionCopy.Epoch || cur.session.LiveKitRoom != sessionCopy.LiveKitRoom {
				// A later retirement or step-down moved past the room this created: it is deleted
				// at once and nothing is minted for it.
				m.mu.Unlock()
				return m.discardStaleRoom(ctx, sessionCopy.TenantID, sessionCopy.LiveKitRoom)
			}
			cur.retiringRoom = ""
			m.maybeScheduleStepDownLocked(roomID, cur)
			statePayload = m.buildStateLocked(cur, true)
			survivors := make([]*callPeer, 0, len(cur.peers))
			for _, p := range cur.peers {
				if !p.IsGuest && !m.fencedLocked(roomID, p.UserID) {
					cp := *p
					survivors = append(survivors, &cp)
				}
			}
			m.mu.Unlock()

			m.broadcastState(ctx, roomID, statePayload)
			m.sendMigrations(ctx, roomID, sessionCopy, reason, statePayload.Peers, survivors)
			return nil
		}

		if needsUpdate && m.chatStore != nil {
			if err := m.chatStore.UpdateCallSession(ctx, &sessionCopy); err != nil {
				return err
			}
		}
		m.broadcastState(ctx, roomID, statePayload)
		return nil
	}
}

// SetUserCheck registers the account check ReconcileTenants applies to member peers.
func (m *CallManager) SetUserCheck(fn func(ctx context.Context, userID string) (bool, error)) {
	m.userActive = fn
}

// SetUnavailableCheck registers what ReconcileTenants asks first: while it reports true (multi
// mode with a stale organization directory) no org can be served, so every call ends.
func (m *CallManager) SetUnavailableCheck(fn func(ctx context.Context) bool) {
	m.unavailable = fn
}

// ReconcileTenants takes the peers of every call whose org is no longer active out of their
// calls, so a tenant.revoked notification this pod missed still takes effect, and with a user
// check the member peers whose account no longer serves, for a missed user revocation. While
// the unavailable check reports true, it takes every peer out of every call on this pod: the
// same seat eviction as a revocation (LiveKit participants included), and nothing else, so
// sessions, devices and keys stay and the members can call again once service is back; more
// then reports rooms left for the next pass, which the caller runs at once.
func (m *CallManager) ReconcileTenants(parent context.Context) (more bool) {
	ctx, cancel := context.WithTimeout(parent, m.reconcileTimeout)
	defer cancel()
	var kept []string
	if m.routing != nil {
		kept = m.renewOwned(ctx) // before anything that may use up ctx
	}
	if m.unavailable != nil && m.unavailable(ctx) {
		return m.evictAllUnavailable(ctx)
	}
	_, _ = m.callPlace(ctx) // keeps what sfuReady answers current
	if m.cleanupLease != nil {
		if held, err := m.cleanupLease(ctx); err == nil && held {
			if err := m.chatStore.PruneCallSeats(ctx, DefaultGuestLeaveGrace*5/4); err != nil {
				log.Printf("[CALL] seat reconciliation failed")
			} else if err := m.DrainCleanup(ctx, "", ""); err != nil {
				log.Printf("[CALL] SFU cleanup remains pending")
			}
		}
	}
	if m.routing != nil {
		checks, cancel := context.WithTimeout(parent, m.reconcileTimeout) // whatever clean-up took
		defer cancel()
		m.reconcileOwned(checks, kept)
		return
	}
	defer m.reconcileUsers(ctx)
	m.mu.Lock()
	tenants := map[string]struct{}{}
	for _, c := range m.calls {
		tenants[c.session.TenantID] = struct{}{}
	}
	m.mu.Unlock()
	var failedEviction bool
	for tenantID := range tenants {
		tenant, err := m.chatStore.GetTenant(ctx, tenantID)
		if err == nil && tenant.Status != store.TenantStatusActive {
			m.RevokeTenant(ctx, tenantID)
		} else if err == nil && !tenant.AllowMeetingGuests {
			if err := m.RevokeTenantGuests(ctx, tenantID); err != nil {
				failedEviction = true
				log.Printf("[CALL] guest SFU eviction remains pending")
			}
		} else if err == nil {
			if err := m.DrainPendingGuestCleanup(ctx, tenantID); err != nil {
				failedEviction = true
				log.Printf("[CALL] SFU cleanup remains pending")
			}
		}
	}
	if !failedEviction && m.livekit != nil && m.chatStore != nil {
		if err := m.DrainCleanup(ctx, "", ""); err != nil {
			log.Printf("[CALL] SFU cleanup remains pending")
		}
	}
	return false
}

func (m *CallManager) reconcileUsers(ctx context.Context) {
	if m.userActive == nil {
		return
	}
	m.mu.Lock()
	users := make([]string, 0, len(m.userCalls))
	for uid := range m.userCalls {
		if !strings.HasPrefix(uid, "guest_") {
			users = append(users, uid)
		}
	}
	m.mu.Unlock()
	for _, uid := range users {
		// Only a definite answer removes anyone: an outage must not end every call.
		if ok, err := m.userActive(ctx, uid); err == nil && !ok {
			m.HandleDisconnect(uid, 0)
		}
	}
}

func (m *CallManager) tenantAllowsJoin(ctx context.Context, tenantID string, isGuest bool) bool {
	tenant, err := m.chatStore.GetTenant(ctx, tenantID)
	if errors.Is(err, store.ErrNotFound) {
		return !isGuest // unit tests without a tenant row, as above; guests stay fail-closed
	}
	if err != nil || tenant.Status != store.TenantStatusActive {
		return false
	}
	return !isGuest || tenant.AllowMeetingGuests
}

// Leave removes userID from the active call in roomID, ending the call if empty or
// arming the 60s hysteretic SFU -> P2P step-down timer if conditions now fit P2P.
func (m *CallManager) Leave(ctx context.Context, roomID, userID string) {
	_ = m.leave(ctx, roomID, userID)
}

func (m *CallManager) leave(ctx context.Context, roomID, userID string) error {
	if m.routing != nil {
		return m.leaveOwned(ctx, roomID, userID, false, nil)
	}
	return m.leaveSingle(ctx, roomID, userID, nil)
}

// leaveSingle removes userID from a single-tenant call. When the call uses LiveKit, the
// participant eviction is durably persisted in pending_call_evictions before removing the
// peer from memory so a LiveKit failure remains retryable (and cleared once confirmed).
// A failed ring answer sets only so a newer join keeps its seat.
func (m *CallManager) leaveSingle(ctx context.Context, roomID, userID string, only *callPeer) error {
	drainNow := true
	var queued *store.CallEviction
	for {
		m.mu.Lock()
		c := m.calls[roomID]
		if c == nil {
			m.mu.Unlock()
			return nil
		}

		var target *callPeer
		for _, p := range c.peers {
			if p.UserID == userID {
				target = p
				break
			}
		}
		if only != nil && target != only {
			m.mu.Unlock()
			return nil
		}
		if target == nil {
			if rooms := m.userCalls[userID]; rooms != nil {
				delete(rooms, roomID)
				if len(rooms) == 0 {
					delete(m.userCalls, userID)
				}
			}
			m.mu.Unlock()
			return nil
		}

		lkRoom := c.session.LiveKitRoom
		tenantID := c.session.TenantID
		peerID := target.PeerID
		needQueue := lkRoom != "" && m.livekit != nil &&
			(queued == nil || queued.LiveKitRoom != lkRoom || queued.PeerID != peerID || queued.TenantID != tenantID)
		if needQueue {
			m.mu.Unlock()
			ev := store.CallEviction{
				TenantID:    tenantID,
				LiveKitRoom: lkRoom,
				PeerID:      peerID,
				UserID:      userID,
			}
			if m.chatStore != nil {
				if err := m.chatStore.QueueCallEviction(ctx, ev); err != nil {
					if rmErr := m.livekit.RemoveParticipant(ctx, lkRoom, peerID); rmErr != nil {
						return errors.Join(err, rmErr)
					}
					queued = &ev
					drainNow = false
					continue
				}
			}
			queued = &ev
			continue
		}

		delete(c.peers, peerID)
		c.forgetPairsLocked(userID)
		if rooms := m.userCalls[userID]; rooms != nil {
			delete(rooms, roomID)
			if len(rooms) == 0 {
				delete(m.userCalls, userID)
			}
		}

		if len(c.peers) == 0 {
			c.stopStepDownLocked()
			delete(m.calls, roomID)
			endPayload := m.buildStateLocked(c, false)
			sessionID := c.session.ID
			m.mu.Unlock()

			m.endCallSingle(ctx, tenantID, sessionID)
			var rmErr error
			if drainNow && queued != nil {
				rmErr = m.evictSingleParticipant(ctx, *queued)
			}
			m.broadcastState(ctx, roomID, endPayload)
			return rmErr
		}

		// Re-evaluate whether SFU can step down to P2P after the hysteresis delay.
		m.maybeScheduleStepDownLocked(roomID, c)
		statePayload := m.buildStateLocked(c, true)
		sessionCopy := c.session
		m.mu.Unlock()

		if userID == sessionCopy.StartedBy {
			if err := m.chatStore.CancelCallRings(ctx, &sessionCopy, userID); err != nil {
				log.Printf("[CALL] cancelling rings of call %s failed", sessionCopy.ID)
			}
		}
		var rmErr error
		if drainNow && queued != nil {
			rmErr = m.evictSingleParticipant(ctx, *queued)
		}
		m.broadcastState(ctx, roomID, statePayload)
		return rmErr
	}
}

func (m *CallManager) evictSingleParticipant(ctx context.Context, ev store.CallEviction) error {
	if m.livekit == nil || ev.LiveKitRoom == "" {
		return nil
	}
	if err := m.livekit.RemoveParticipant(ctx, ev.LiveKitRoom, ev.PeerID); err != nil {
		return err
	}
	if m.chatStore != nil {
		return m.chatStore.ClearCallEviction(ctx, ev)
	}
	return nil
}

// ForceEscalate escalates the active call in roomID to LiveKit SFU (e.g. ICE failure or
// user-requested escalation). Sets SFUSticky=true when reason is "ice_failed".
func (m *CallManager) ForceEscalate(ctx context.Context, roomID, userID, reason string) (*CallStatePayload, error) {
	if !m.servingNow() {
		return nil, ErrNotServing
	}
	if reason == "" {
		reason = "manual"
	}
	if m.routing != nil {
		// Hosted: members' SFU calls are end-to-end encrypted (E6 PR 2), but with a guest the
		// relay could read everyone's media, and a request never moves it there (KM-1).
		m.mu.Lock()
		c := m.calls[roomID]
		guest := c != nil && hasGuest(c.peers)
		m.mu.Unlock()
		if guest {
			return nil, ErrEscalationRefused
		}
		return m.escalateOwned(ctx, roomID, userID, reason)
	}
	m.mu.Lock()
	c := m.calls[roomID]
	if c == nil {
		m.mu.Unlock()
		return nil, ErrCallNotActive
	}
	// Verify requester is in the call.
	inCall := false
	for _, p := range c.peers {
		if p.UserID == userID {
			inCall = true
			break
		}
	}
	if !inCall {
		m.mu.Unlock()
		return nil, store.ErrForbidden
	}
	if m.livekit == nil {
		m.mu.Unlock()
		return nil, ErrSFUUnavailable
	}

	if reason == "ice_failed" {
		c.session.SFUSticky = true
	}
	c.stopStepDownLocked()

	alreadySFU := c.session.Mode == store.CallModeSFULiveKit
	if !alreadySFU {
		enterSFULocked(c)
	}

	sessionCopy := c.session
	statePayload := m.buildStateLocked(c, true)
	targets := make([]*callPeer, 0, len(c.peers))
	for _, p := range c.peers {
		targets = append(targets, p)
	}
	m.mu.Unlock()

	_ = m.chatStore.UpdateCallSession(ctx, &sessionCopy)
	if !alreadySFU {
		_ = m.livekit.CreateRoom(ctx, sessionCopy.LiveKitRoom, roomID)
		if m.retireStaleSingleRoom(ctx, roomID, sessionCopy) {
			if st := m.GetState(roomID); st != nil {
				return st, nil
			}
			return nil, ErrCallNotActive
		}
	}
	m.broadcastState(ctx, roomID, statePayload)
	if !alreadySFU {
		m.sendMigrations(ctx, roomID, sessionCopy, reason, statePayload.Peers, targets)
	}
	return &statePayload, nil
}

// HandleClientFrame processes inbound WebSocket call.* frames from Hub.
func (m *CallManager) HandleClientFrame(ctx context.Context, userID string, _ bool, frame ClientFrame) {
	if m.routing != nil {
		m.handleOwnedFrame(ctx, userID, frame)
		return
	}
	switch frame.Type {
	case ClientFrameCallSignal:
		m.handleSignal(ctx, userID, frame)
	case ClientFrameCallMedia:
		m.handleMediaUpdate(ctx, userID, frame)
	case ClientFrameCallICEFailed:
		if frame.RoomID != "" {
			_, _ = m.ForceEscalate(ctx, frame.RoomID, userID, "ice_failed")
		}
	case ClientFrameCallMigrated:
		m.handleMigratedAck(userID, frame)
	case ClientFrameCallLinkFailed:
		m.countBlockedPair(userID, frame)
	}
}

// HandleDisconnect removes a user from active calls when their last WebSocket closes.
func (m *CallManager) HandleDisconnect(userID string, remainingConns int) {
	if remainingConns > 0 {
		return
	}
	m.mu.Lock()
	roomMap := m.userCalls[userID]
	roomIDs := make([]string, 0, len(roomMap))
	for rid := range roomMap {
		roomIDs = append(roomIDs, rid)
	}
	m.mu.Unlock()

	if len(roomIDs) == 0 {
		return
	}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	for _, rid := range roomIDs {
		m.Leave(ctx, rid, userID)
	}
}

// callSignalKinds are what one side of a direct link sends the other through the server. link_failed
// says that the sender's side of the link failed, so that its leave is not taken for a hang-up;
// asking, that its user is deciding about a guest, so that the missing answer is not taken for one.
var callSignalKinds = map[string]bool{"offer": true, "answer": true, "ice": true, "e2ee_key": true, "link_failed": true, "asking": true}

func (m *CallManager) handleSignal(ctx context.Context, userID string, frame ClientFrame) {
	if frame.RoomID == "" || frame.ToPeerID == "" || len(frame.Data) == 0 {
		return
	}
	if !callSignalKinds[frame.Kind] {
		return
	}

	m.mu.Lock()
	c := m.calls[frame.RoomID]
	if c == nil {
		m.mu.Unlock()
		return
	}
	var fromPeer *callPeer
	for _, p := range c.peers {
		if p.UserID == userID {
			fromPeer = p
			break
		}
	}
	toPeer := c.peers[frame.ToPeerID]
	if fromPeer == nil || toPeer == nil || fromPeer.PeerID == toPeer.PeerID {
		m.mu.Unlock()
		return
	}
	callID := c.session.ID
	targetUserID := toPeer.UserID
	fromPeerID := fromPeer.PeerID
	if c.noteSignalLocked(userID, targetUserID, frame.Kind) {
		m.countTriedLocked(c, userID, targetUserID)
	}
	m.mu.Unlock()

	ev := Event{
		Type:   EventCallSignal,
		RoomID: frame.RoomID,
		UserID: targetUserID,
		Data: MustMarshalData(CallSignalPayload{
			CallID:     callID,
			RoomID:     frame.RoomID,
			FromPeerID: fromPeerID,
			ToPeerID:   frame.ToPeerID,
			Kind:       frame.Kind,
			Data:       frame.Data,
		}),
	}
	m.deliverToUser(ctx, targetUserID, ev)
}

func (m *CallManager) handleMediaUpdate(ctx context.Context, userID string, frame ClientFrame) {
	if frame.RoomID == "" {
		return
	}

	m.mu.Lock()
	c := m.calls[frame.RoomID]
	if c == nil {
		m.mu.Unlock()
		return
	}
	var sender *callPeer
	for _, p := range c.peers {
		if p.UserID == userID {
			sender = p
			break
		}
	}
	if sender == nil {
		m.mu.Unlock()
		return
	}

	if frame.Audio != nil {
		sender.Audio = *frame.Audio
	}
	if frame.Video != nil {
		sender.Video = *frame.Video
	}
	if frame.ScreenShare != nil {
		sender.ScreenShare = *frame.ScreenShare
	}
	if frame.ProtectIP != nil && (!*frame.ProtectIP || m.livekit != nil) {
		sender.ProtectIP = *frame.ProtectIP
	}

	desiredMode, reason, _ := evaluateCallMode(c.tenant, c.session.SFUSticky, c.peers)
	escalated := false
	var targets []*callPeer
	if c.session.Mode == store.CallModeP2PMesh && desiredMode == store.CallModeSFULiveKit && m.livekit != nil {
		c.stopStepDownLocked()
		enterSFULocked(c)
		escalated = true
		for _, p := range c.peers {
			targets = append(targets, p)
		}
	} else if c.session.Mode == store.CallModeSFULiveKit {
		if desiredMode == store.CallModeSFULiveKit {
			c.stopStepDownLocked()
		} else {
			m.maybeScheduleStepDownLocked(frame.RoomID, c)
		}
	}

	sessionCopy := c.session
	statePayload := m.buildStateLocked(c, true)
	m.mu.Unlock()

	if escalated {
		_ = m.chatStore.UpdateCallSession(ctx, &sessionCopy)
		_ = m.livekit.CreateRoom(ctx, sessionCopy.LiveKitRoom, frame.RoomID)
		if m.retireStaleSingleRoom(ctx, frame.RoomID, sessionCopy) {
			return
		}
	}
	m.broadcastState(ctx, frame.RoomID, statePayload)
	if escalated {
		m.sendMigrations(ctx, frame.RoomID, sessionCopy, reason, statePayload.Peers, targets)
	}
}

func (m *CallManager) handleMigratedAck(userID string, frame ClientFrame) {
	if frame.RoomID == "" || frame.Epoch <= 0 {
		return
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	c := m.calls[frame.RoomID]
	if c == nil {
		return
	}
	for _, p := range c.peers {
		if p.UserID == userID && frame.Epoch > p.migratedEpoch {
			p.migratedEpoch = frame.Epoch
		}
	}
}

func (m *CallManager) maybeScheduleStepDownLocked(roomID string, c *activeCall) {
	if c.session.Mode != store.CallModeSFULiveKit || c.session.SFUSticky {
		return
	}
	desiredMode, _, _ := m.callMode(c.tenant, c.session.SFUSticky, c.peers)
	if desiredMode != store.CallModeP2PMesh {
		c.stopStepDownLocked()
		return
	}
	if c.stepDownTimer != nil {
		return // already scheduled
	}
	callID := c.session.ID
	delay := m.stepDownDelay
	c.stepDownTimer = time.AfterFunc(delay, func() {
		m.executeStepDown(roomID, callID)
	})
}

func (m *CallManager) executeStepDown(roomID, callID string) {
	if m.routing != nil {
		m.stepDownOwned(roomID, callID)
		return
	}
	m.mu.Lock()
	c := m.calls[roomID]
	if c == nil || c.session.ID != callID {
		m.mu.Unlock()
		return
	}
	c.stepDownTimer = nil
	if c.session.Mode != store.CallModeSFULiveKit || c.session.SFUSticky || len(c.peers) == 0 {
		m.mu.Unlock()
		return
	}
	desiredMode, reason, _ := evaluateCallMode(c.tenant, c.session.SFUSticky, c.peers)
	if desiredMode != store.CallModeP2PMesh {
		m.mu.Unlock()
		return
	}

	c.session.Mode = store.CallModeP2PMesh
	c.session.Epoch++
	sessionCopy := c.session
	statePayload := m.buildStateLocked(c, true)
	targets := make([]*callPeer, 0, len(c.peers))
	for _, p := range c.peers {
		targets = append(targets, p)
	}
	m.mu.Unlock()

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	_ = m.chatStore.UpdateCallSession(ctx, &sessionCopy)
	m.broadcastState(ctx, roomID, statePayload)
	m.sendMigrations(ctx, roomID, sessionCopy, reason, statePayload.Peers, targets)
}

func (c *activeCall) stopStepDownLocked() {
	if c.stepDownTimer != nil {
		c.stepDownTimer.Stop()
		c.stepDownTimer = nil
	}
}

func (m *CallManager) buildStateLocked(c *activeCall, active bool) CallStatePayload {
	peers := make([]CallPeerState, 0, len(c.peers))
	for _, p := range c.peers {
		peers = append(peers, p.CallPeerState)
	}
	sort.Slice(peers, func(i, j int) bool {
		if peers[i].JoinedAt != peers[j].JoinedAt {
			return peers[i].JoinedAt < peers[j].JoinedAt
		}
		return peers[i].PeerID < peers[j].PeerID
	})
	return CallStatePayload{
		CallID:       c.session.ID,
		RoomID:       c.session.RoomID,
		Active:       active,
		Mode:         c.session.Mode,
		Epoch:        c.session.Epoch,
		SFUSticky:    c.session.SFUSticky,
		SFUAvailable: m.sfuReady(),
		LiveKitURL:   m.stateURL(c.session),
		Peers:        peers,
		NoAnswer:     c.noAnswer && !c.othersJoined && active && len(peers) == 1,
	}
}

func (m *CallManager) roomMembershipGen(ctx context.Context, roomID string) int64 {
	if m.chatStore == nil || roomID == "" {
		return 0
	}
	lctx := ctx
	if lctx == nil {
		lctx = context.Background()
	}
	lctx, cancel := context.WithTimeout(lctx, 2*time.Second)
	defer cancel()
	if gen, err := m.chatStore.GetRoomMembershipGen(lctx, roomID); err == nil && gen > 0 {
		return gen
	}
	return 0
}

func (m *CallManager) broadcastState(ctx context.Context, roomID string, payload CallStatePayload) {
	if m.hub == nil {
		return
	}
	_ = m.hub.PublishRoom(ctx, roomID, Event{
		MembershipGen: m.roomMembershipGen(ctx, roomID),
		Type:          EventCallState,
		RoomID:        roomID,
		Data:          MustMarshalData(payload),
	})
}

// retireStaleSingleRoom deletes s's LiveKit room unless roomID's call still holds it in SFU
// mode, reporting whether it did. CreateRoom recreates a room a concurrent guest revocation
// rotated away and deleted (a timed-out create too), so setup calls this after CreateRoom and
// mints nothing when it is true. Revocation rotates the room name, so a stale name never
// matches the current call. The deletion is queued first, so a failed delete is retried.
func (m *CallManager) retireStaleSingleRoom(ctx context.Context, roomID string, s store.CallSession) bool {
	m.mu.Lock()
	c := m.calls[roomID]
	live := c != nil && c.session.ID == s.ID && c.session.Mode == store.CallModeSFULiveKit && c.session.LiveKitRoom == s.LiveKitRoom
	m.mu.Unlock()
	if live {
		return false
	}
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
	defer cancel()
	if m.chatStore.QueueCallEviction(ctx, store.CallEviction{TenantID: s.TenantID, LiveKitRoom: s.LiveKitRoom}) != nil {
		_ = m.livekit.DeleteRoom(ctx, s.LiveKitRoom)
		return true
	}
	_ = m.DrainCleanup(ctx, s.TenantID, "")
	return true
}

func (m *CallManager) sendMigrations(ctx context.Context, roomID string, session store.CallSession, reason string, peers []CallPeerState, targets []*callPeer) {
	if m.hub == nil {
		return
	}
	// targets is a snapshot: drop peers removed since (a revoked guest), and send nothing for
	// an epoch the call has left.
	m.mu.Lock()
	c := m.calls[roomID]
	if c == nil || c.session.ID != session.ID || c.session.Epoch != session.Epoch {
		m.mu.Unlock()
		return
	}
	// A user being removed gets no migration and no token, whatever the snapshot held.
	live := make([]*callPeer, 0, len(targets))
	for _, p := range targets {
		if c.peers[p.PeerID] != nil && !m.fencedLocked(roomID, p.UserID) {
			live = append(live, p)
		}
	}
	m.mu.Unlock()
	if session.Mode == store.CallModeSFULiveKit && m.livekit != nil && m.chatStore != nil && m.routing == nil && len(live) > 0 {
		// Nor does a user whose removal from this room is still retiring an old room. A store
		// error mints nothing: the survivors rejoin, and Join checks again.
		ids := make([]string, 0, len(live))
		for _, p := range live {
			ids = append(ids, p.UserID)
		}
		blocked, err := m.chatStore.CallRemovalsPending(ctx, session.TenantID, roomID, ids)
		if err != nil {
			log.Printf("[CALL] migration of call %s withheld: removal check failed", session.ID)
			return
		}
		kept := live[:0]
		for _, p := range live {
			if !blocked[p.UserID] {
				kept = append(kept, p)
			}
		}
		live = kept
	}
	// The room is recorded as handed to every peer that may get a token, before any exists
	// (call_removal.go). A store error mints nothing: the survivors rejoin.
	if session.Mode == store.CallModeSFULiveKit && m.livekit != nil && len(live) > 0 {
		ids := make([]string, 0, len(live))
		for _, p := range live {
			ids = append(ids, p.UserID)
		}
		if err := m.recordIssued(ctx, session, session.LiveKitRoom, ids...); err != nil {
			log.Printf("[CALL] migration of call %s withheld: recording its room failed", session.ID)
			return
		}
	}
	// Tokens are minted under the lock a removal fences under, after a last check that the call
	// is still on this epoch and room and each peer is still seated and not being removed. A
	// removal is then either fenced first (no token) or reads the call's room afterwards and
	// retires exactly the room the token names.
	type outgoing struct {
		userID string
		mig    CallMigratePayload
	}
	// Nothing is minted once this process may no longer serve calls (call_serving.go).
	m.mu.Lock()
	c = m.calls[roomID]
	if c == nil || c.session.ID != session.ID || c.session.Epoch != session.Epoch || c.session.LiveKitRoom != session.LiveKitRoom || !m.servingNow() {
		m.mu.Unlock()
		return
	}
	out := make([]outgoing, 0, len(live))
	for _, p := range live {
		if c.peers[p.PeerID] == nil || m.fencedLocked(roomID, p.UserID) {
			continue
		}
		mig := CallMigratePayload{
			CallID:     session.ID,
			RoomID:     roomID,
			Epoch:      session.Epoch,
			TargetMode: session.Mode,
			Reason:     reason,
			Peers:      peers,
		}
		if session.Mode == store.CallModeSFULiveKit && m.livekit != nil {
			mig.LiveKitURL = m.livekit.WSURL()
			mig.LiveKitToken = m.livekit.JoinToken(session.LiveKitRoom, p.PeerID, p.DisplayName, "", rtc.DefaultTokenTTL)
		}
		out = append(out, outgoing{p.UserID, mig})
	}
	m.mu.Unlock()
	for _, o := range out {
		m.deliverToUser(ctx, o.userID, Event{
			Type:   EventCallMigrate,
			RoomID: roomID,
			UserID: o.userID,
			Data:   MustMarshalData(o.mig),
		})
	}
}

func (m *CallManager) deliverToUser(ctx context.Context, userID string, ev Event) {
	if m.hub == nil || userID == "" {
		return
	}
	if (ev.Type == EventCallSignal || ev.Type == EventCallMigrate) && ev.RoomID != "" && ev.MembershipGen <= 0 {
		ev.MembershipGen = m.roomMembershipGen(ctx, ev.RoomID)
	}
	if !m.hub.sendToUserLocal(userID, ev, func() {
		if _, isMem := m.hub.bus.(*MemoryBus); !isMem {
			_ = m.hub.PublishUser(context.Background(), userID, ev)
		}
	}) {
		_ = m.hub.PublishUser(ctx, userID, ev)
	}
}

// evaluateCallMode implements the authoritative hybrid P2P-first / SFU escalation rules
// from Section 6.2 of the design spec.
// strictSFU is true when privacy or tenant policy forbids falling back to P2P if LiveKit is unset.
func evaluateCallMode(tenant store.Tenant, sfuSticky bool, peers map[string]*callPeer) (mode, reason string, strictSFU bool) {
	mode, reason, strictSFU = policyCallMode(tenant, sfuSticky, peers)
	if mode == "" {
		if reason = overP2PBudget(tenant, peers); reason != "" {
			return store.CallModeSFULiveKit, reason, false
		}
		return store.CallModeP2PMesh, "within_p2p_budget", false
	}
	return mode, reason, strictSFU
}

// callMode is evaluateCallMode, except for hosted (room-routed) calls with a guest: members' SFU
// calls are end-to-end encrypted (E6 PR 2), but a guest has no call key, so with one the relay
// could read everyone's media. Then the P2P budget is no reason to move media to the relay, and an ICE failure never pins a call there.
func (m *CallManager) callMode(tenant store.Tenant, sfuSticky bool, peers map[string]*callPeer) (mode, reason string, strictSFU bool) {
	if m.routing == nil {
		return evaluateCallMode(tenant, sfuSticky, peers)
	}
	if !hasGuest(peers) {
		if m.routing.maxVoice > 0 { // the organization's budget never lets more people call directly
			tenant.P2PMaxVideo = min(tenant.P2PMaxVideo, m.routing.maxVideo)
			tenant.P2PMaxAudio = min(tenant.P2PMaxAudio, m.routing.maxVoice)
		}
		return evaluateCallMode(tenant, sfuSticky, peers)
	}
	if mode, reason, strictSFU = policyCallMode(tenant, false, peers); mode != "" {
		return mode, reason, strictSFU
	}
	return store.CallModeP2PMesh, "within_p2p_budget", false
}

func hasGuest(peers map[string]*callPeer) bool {
	for _, p := range peers {
		if p.IsGuest {
			return true
		}
	}
	return false
}

// policyCallMode is the SFU a policy, privacy choice or ICE failure requires, else mode "".
func policyCallMode(tenant store.Tenant, sfuSticky bool, peers map[string]*callPeer) (mode, reason string, strictSFU bool) {
	if tenant.P2PPolicy == store.P2PPolicySFUOnly {
		return store.CallModeSFULiveKit, "tenant_policy", true
	}
	if sfuSticky {
		return store.CallModeSFULiveKit, "ice_failed", false
	}
	for _, p := range peers {
		if p.ProtectIP {
			return store.CallModeSFULiveKit, "protect_ip", true
		}
		if p.IsGuest && tenant.GuestForceSFU {
			return store.CallModeSFULiveKit, "guest_joined", true
		}
	}
	return "", "", false
}

// overP2PBudget names the limit peers exceed for a P2P mesh, or "".
func overP2PBudget(tenant store.Tenant, peers map[string]*callPeer) string {
	maxVideo := tenant.P2PMaxVideo
	if maxVideo <= 0 {
		maxVideo = 2
	}
	maxAudio := tenant.P2PMaxAudio
	if maxAudio <= 0 {
		maxAudio = 4
	}
	var anyVideo, anyScreen bool
	for _, p := range peers {
		anyVideo = anyVideo || p.Video
		anyScreen = anyScreen || p.ScreenShare
	}
	n := len(peers)
	switch {
	case anyScreen && n > 2:
		return "screen_share"
	case anyVideo && n > maxVideo:
		return "video_limit"
	case n > maxAudio:
		return "audio_limit"
	}
	return ""
}
