package chat

import (
	"context"
	"encoding/json"
	"errors"
	"math/rand/v2"
	"sort"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/Busnes-app/ky_server_base/internal/store"
	"github.com/coder/websocket"
)

const (
	clientSendBuffer            = 512
	clientMaxReadBytes          = 64 << 10 // 64 KiB max inbound control frame (WebRTC SDP + ICE)
	clientWriteTimeout          = 10 * time.Second
	clientPingInterval          = 25 * time.Second
	defaultResyncInterval       = 10 * time.Second
	defaultResyncSweepTimeout   = 8 * time.Second
	defaultMaxResyncAge         = 25 * time.Second
	resyncSweepWorkers          = 8
	resyncBatchSize             = 500
	typingMinInterval           = 2 * time.Second
	asyncDispatchWorkers        = 16
	asyncDispatchQueuePerWorker = 512
	asyncDispatchMaxPerKey      = 32
	defaultCallFrameRateBurst   = 60.0
	defaultCallFrameRatePerSec  = 20.0
)

type memberEventWatermark struct {
	gen     int64
	removed bool
}

type asyncTask struct {
	key string
	fn  func(context.Context)
}

type callTokenBucket struct {
	tokens float64
	last   time.Time
}

// CallFrameHandler handles inbound WebRTC signaling and call control frames from WS clients.
type CallFrameHandler func(ctx context.Context, userID string, isGuest bool, frame ClientFrame)

// DisconnectHandler is invoked whenever a client disconnects, with the user's remaining socket
// count; unavailable reports that this socket was closed because the server could not answer
// (1013 with CloseReasonUnavailable), not because the client left or its access ended.
type DisconnectHandler func(userID string, isGuest bool, remainingConns int, unavailable bool)

// Hub manages live WebSocket connections on this pod and routes EventBus frames to them.
type Hub struct {
	bus EventBus

	mu               sync.RWMutex
	clients          map[*Client]struct{}
	byUser           map[string]map[*Client]struct{}
	byRoom           map[string]map[*Client]struct{}
	memberWatermarks map[string]map[string]memberEventWatermark // userID -> roomID -> latest applied event

	// sessionValid, when set, is re-checked periodically in a background sweep so a socket
	// never outlives its session, whichever path revoked or expired it. An error skips that tick.
	sessionValid      func(ctx context.Context, userID, sessionHash string) (bool, error)
	batchSessionValid func(ctx context.Context, sessions map[string]string) (map[string]bool, error)
	callFrameHook     CallFrameHandler
	disconnectHook    DisconnectHandler
	tenantRevoked     func(tenantID string)
	callNoAnswer      func(noAnswer)
	userRevoked       func(userID string)
	userChecked       func(ctx context.Context, userID string)
	// guestValid, when set, reports whether a guest still holds a lobby session. It is checked
	// when the socket registers and periodically in the background sweep. An ErrUnavailable
	// error means it cannot tell: the socket closes as unavailable and the session stays.
	guestValid         func(guestID string) (bool, error)
	pingInterval       time.Duration
	resyncInterval     time.Duration
	resyncSweepTimeout time.Duration
	maxResyncAge       time.Duration
	maxResyncJobs      int

	// guestFloor reports an admitted guest's history floor; messageSeq reads the seq of a
	// message an event names without one. A guest socket sees only events above its floor.
	guestFloor func(guestID string) (int64, bool)
	messageSeq func(ctx context.Context, tenantID, roomID, messageID string) (int64, error)

	// roomSource / roomGenSource / batchRoomGenSource rebuild each socket's rooms (and
	// verified membership generations) after register, on PostgresBus reconnect, and on
	// the bounded periodic resync sweep. roomMemberVerifier re-verifies live membership on
	// the primary whenever an event carries a newer MembershipGen than a client has verified.
	roomSource                    func(ctx context.Context, tenantID, userID string) ([]string, error)
	roomGenSource                 func(ctx context.Context, tenantID, userID string) (map[string]int64, error)
	batchRoomGenSource            func(ctx context.Context, tenantID string, userIDs []string) (map[string]map[string]int64, error)
	multiTenantBatchRoomGenSource func(ctx context.Context, users []store.TenantUser) (map[store.TenantUser]map[string]int64, error)
	roomMemberVerifier            func(ctx context.Context, tenantID, roomID string, userIDs []string) (int64, map[string]bool, error)
	roomGenLookup                 func(ctx context.Context, roomID string) (int64, error)
	roomCalls                     bool
	roomCallDisconnected          func(userID, roomID, sessionHash string)

	sweepMu      sync.Mutex
	sweepStarted bool
	sweepClosed  bool
	sweepStop    chan struct{}
	sweepWG      sync.WaitGroup

	// Sharded bounded worker pool for Dispatch work that may hit the store
	// (stale membership checks, guest delivery, and room-call session checks), keeping
	// the single-threaded EventBus reader non-blocking while preserving per-key order.
	// asyncKeyQueued isolates noisy rooms/principals so one key cannot fill a shared shard.
	asyncMu        sync.Mutex
	asyncStarted   bool
	asyncClosed    bool
	asyncCtx       context.Context
	asyncCancel    context.CancelFunc
	asyncQueues    []chan asyncTask
	asyncKeyQueued map[string]int
	asyncMaxPerKey int
	asyncWG        sync.WaitGroup
	checkWaiting   map[string]bool // users whose EventUserCheck waits in the pool, guarded by asyncMu

	// Frame-boundary token-bucket rate limiter for inbound WebSocket call.* frames,
	// keyed by (userID, roomID) and cleaned up when the user's last socket unregisters.
	callRateMu     sync.Mutex
	callRates      map[string]*callTokenBucket
	callFrameBurst float64
	callFrameRate  float64
}

// Client represents one authenticated WebSocket connection (member or confined guest).
type Client struct {
	hub         *Hub
	conn        *websocket.Conn
	userID      string
	tenantID    string
	sessionHash string
	nativeApp   bool        // set by NativeApp
	renewed     atomic.Bool // set by RenewSession
	callRoomID  string
	isGuest     bool

	roomsMu     sync.RWMutex
	rooms       map[string]struct{}
	roomGen     map[string]int64
	roomPending map[string]int // pending room-shard tasks per roomID; preserves FIFO while draining
	// memberEvents counts membership events applied to this client, under hub.mu, so a
	// resync that raced one discards its now-stale list.
	memberEvents uint64
	// lastRoomSyncAt tracks UnixNano of the last completed primary room reconciliation
	// (or registration) so sockets never silently outlive the reconciliation deadline.
	lastRoomSyncAt atomic.Int64

	floorMu sync.Mutex // guards the guest's cached admission floor
	floor   int64
	floorOK bool

	send      chan []byte
	stop      chan struct{}
	closeOnce sync.Once
	closeCode websocket.StatusCode
	closeMsg  string
	closeMu   sync.Mutex

	typingMu   sync.Mutex
	lastTyping map[string]time.Time
}

// NewHub constructs a Hub backed by bus. If bus is a *MemoryBus, its handler is wired
// immediately so events work even before Run is started.
func NewHub(bus EventBus) *Hub {
	if bus == nil {
		bus = NewMemoryBus()
	}
	h := &Hub{
		bus:              bus,
		clients:          make(map[*Client]struct{}),
		byUser:           make(map[string]map[*Client]struct{}),
		byRoom:           make(map[string]map[*Client]struct{}),
		memberWatermarks: make(map[string]map[string]memberEventWatermark),
		asyncKeyQueued:   make(map[string]int),
		checkWaiting:     make(map[string]bool),
		callRates:        make(map[string]*callTokenBucket),

		pingInterval: clientPingInterval,
	}
	if mb, ok := bus.(*MemoryBus); ok {
		mb.SetHandler(h.Dispatch)
	}
	return h
}

// EnableRoomCalls confines hosted signaling to a room-addressed socket, so edge affinity
// routes both HTTP and WebSocket call control to the same owner. Configure before serving.
func (h *Hub) EnableRoomCalls(onDisconnect func(userID, roomID, sessionHash string)) {
	h.roomCalls = true
	h.roomCallDisconnected = onDisconnect
}

// SetSessionCheck registers the periodic session check. Call it before serving connections.
func (h *Hub) SetSessionCheck(fn func(ctx context.Context, userID, sessionHash string) (bool, error)) {
	h.sessionValid = fn
}

// SetBatchSessionCheck registers a batched session check used by the hub's background sweep
// to validate active non-agent sessions in bulk before falling back to SetSessionCheck for
// any session not confirmed valid. Call it before serving connections.
func (h *Hub) SetBatchSessionCheck(fn func(ctx context.Context, sessions map[string]string) (map[string]bool, error)) {
	h.batchSessionValid = fn
}

// SetCallFrameHandler registers the handler for inbound call.* WebSocket frames.
func (h *Hub) SetCallFrameHandler(fn CallFrameHandler) {
	h.callFrameHook = fn
}

// SetDisconnectHandler registers a callback invoked when a WebSocket client disconnects.
func (h *Hub) SetDisconnectHandler(fn DisconnectHandler) {
	h.disconnectHook = fn
}

// SetGuestCheck registers the guest session lookup. Call it before serving connections.
func (h *Hub) SetGuestCheck(fn func(guestID string) (bool, error)) {
	h.guestValid = fn
}

// guestVerdict is a guest check's answer.
type guestVerdict uint8

const (
	guestHeld guestVerdict = iota
	guestEnded
	guestUndecided
)

func (h *Hub) checkGuest(guestID string) guestVerdict {
	ok, err := h.guestValid(guestID)
	switch {
	case errors.Is(err, ErrUnavailable):
		return guestUndecided
	case err == nil && ok:
		return guestHeld
	}
	return guestEnded
}

// closeGuest closes a guest socket whose check failed: as unavailable (the session stays and
// the guest may rejoin) when the check could not decide, else as a session that ended.
func (c *Client) closeGuest(v guestVerdict) {
	if v == guestUndecided {
		c.closeUnavailable()
		return
	}
	c.kick(websocket.StatusPolicyViolation, "guest session ended")
}

// endSession closes the socket of a session that ended, after revokedFrame (EventAuthRevoked)
// unless it only expired and the client is an app, or a browser that must not delete its device (RenewSession).
func (c *Client) endSession(revokedFrame []byte, expired bool) {
	if expired && (c.nativeApp || c.renewed.Load()) {
		c.kick(websocket.StatusPolicyViolation, "session expired")
		return
	}
	c.tryEnqueue(revokedFrame)
	c.kick(websocket.StatusPolicyViolation, "session revoked")
}

// closeUnavailable closes a socket whose session cannot be served for now. Close code 1013
// carries that; the event queued before it is only a hint (a full queue drops it).
func (c *Client) closeUnavailable() {
	if frame, err := json.Marshal(Event{Type: EventUnavailable}); err == nil {
		c.tryEnqueue(frame)
	}
	c.kick(websocket.StatusTryAgainLater, CloseReasonUnavailable)
}

// SetGuestHistory registers the guest admission floor lookup and the message seq lookup that
// gate message events to guest sockets. Call it before serving connections.
func (h *Hub) SetGuestHistory(floor func(guestID string) (int64, bool), messageSeq func(ctx context.Context, tenantID, roomID, messageID string) (int64, error)) {
	h.guestFloor, h.messageSeq = floor, messageSeq
}

// SetUserRevokeHandler registers what each pod does when a user (not one session) is revoked,
// beyond closing its sockets: a call seat may live on a pod with no socket of that user.
func (h *Hub) SetUserRevokeHandler(fn func(userID string)) {
	h.userRevoked = fn
}

// SetUserCheckHandler registers what each pod checks for a user after their sockets (CheckUser): a
// call seat may live on a pod with no socket of that user. fn must end with ctx.
func (h *Hub) SetUserCheckHandler(fn func(ctx context.Context, userID string)) {
	h.userChecked = fn
}

// SetTenantRevokeHandler registers what each pod does when a tenant's access is revoked.
func (h *Hub) SetTenantRevokeHandler(fn func(tenantID string)) {
	h.tenantRevoked = fn
}

// PublishCallNoAnswer tells every pod that n's call got no answer; its room's owner re-sends
// call.state.
func (h *Hub) PublishCallNoAnswer(ctx context.Context, tenantID, roomID, callID string) error {
	return h.bus.PublishUser(ctx, "", Event{Type: EventCallNoAnswer, Data: MustMarshalData(noAnswer{tenantID, roomID, callID})})
}

// SetRoomSource registers the store lookup resync uses. Call it before serving connections.
func (h *Hub) SetRoomSource(fn func(ctx context.Context, tenantID, userID string) ([]string, error)) {
	h.roomSource = fn
}

// SetRoomGenSource registers the store lookup that returns each subscribed room's current
// membership_gen from the primary. Call it before serving connections.
func (h *Hub) SetRoomGenSource(fn func(ctx context.Context, tenantID, userID string) (map[string]int64, error)) {
	h.roomGenSource = fn
}

// SetBatchRoomGenSource registers the batched primary lookup used by periodic and reconnect
// resync sweeps to reconcile many users concurrently. Call it before serving connections.
func (h *Hub) SetBatchRoomGenSource(fn func(ctx context.Context, tenantID string, userIDs []string) (map[string]map[string]int64, error)) {
	h.batchRoomGenSource = fn
}

// SetMultiTenantBatchRoomGenSource registers a cross-tenant batched primary lookup used by
// periodic and reconnect resync sweeps so many small tenants share one 500-user batch query
// instead of spawning one query per tenant. Call it before serving connections.
func (h *Hub) SetMultiTenantBatchRoomGenSource(fn func(ctx context.Context, users []store.TenantUser) (map[store.TenantUser]map[string]int64, error)) {
	h.multiTenantBatchRoomGenSource = fn
}

// SetRoomMemberVerifier registers the batched primary verifier invoked when an incoming room
// event carries a newer (or unstamped zero) MembershipGen than a subscribed client has verified.
func (h *Hub) SetRoomMemberVerifier(fn func(ctx context.Context, tenantID, roomID string, userIDs []string) (int64, map[string]bool, error)) {
	h.roomMemberVerifier = fn
}

// SetPingIntervalForTest overrides the session-sweep / ping interval in tests. Call before serving.
func (h *Hub) SetPingIntervalForTest(d time.Duration) {
	h.pingInterval = d
}

// SweepSessionsForTest runs a single background session-validation sweep immediately in tests.
func (h *Hub) SweepSessionsForTest(ctx context.Context) {
	h.sweepSessions(ctx, "")
}

// SetRoomGenLookup registers the primary lookup used to stamp live MembershipGen on room events
// whose publisher did not already capture a generation from a primary write transaction.
func (h *Hub) SetRoomGenLookup(fn func(ctx context.Context, roomID string) (int64, error)) {
	h.roomGenLookup = fn
}

func (h *Hub) hasRoomVerifier() bool {
	return h.roomMemberVerifier != nil || h.roomGenSource != nil || h.roomSource != nil
}

func (h *Hub) hasRoomResyncSource() bool {
	return h.multiTenantBatchRoomGenSource != nil || h.batchRoomGenSource != nil || h.roomGenSource != nil || h.roomSource != nil
}

// Run starts consuming events from the EventBus and dispatching them until ctx is canceled.
func (h *Hub) Run(ctx context.Context) error {
	if pgBus, ok := h.bus.(*PostgresBus); ok {
		pgBus.SetReconnectHandler(func() {
			go h.resyncAll(ctx)
		})
	}
	return h.bus.Run(ctx, h.Dispatch)
}

// WaitReady blocks until the backing EventBus is subscribed and ready to deliver events,
// or until ctx is canceled. In-memory buses return immediately.
func (h *Hub) WaitReady(ctx context.Context) error {
	r, ok := h.bus.(interface{ Ready() <-chan struct{} })
	if !ok {
		return nil
	}
	select {
	case <-r.Ready():
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}

// PublishRoom emits a room-scoped event onto the bus (all pods). It clears UserID, which
// names a recipient (see Event), so a room event always reaches the whole room. When
// MembershipGen is unset and a primary lookup is configured, it stamps the live primary
// rooms.membership_gen so remote replicas can fence delivery without relying on cached state.
func (h *Hub) PublishRoom(ctx context.Context, roomID string, ev Event) error {
	ev.UserID = ""
	if ev.MembershipGen <= 0 && h.roomGenLookup != nil && roomID != "" {
		lctx := ctx
		if lctx == nil {
			lctx = context.Background()
		}
		lctx, cancel := context.WithTimeout(lctx, 2*time.Second)
		if gen, err := h.roomGenLookup(lctx, roomID); err == nil && gen > 0 {
			ev.MembershipGen = gen
		}
		cancel()
	}
	return h.bus.PublishRoom(ctx, roomID, ev)
}

// PublishUser emits a user-scoped event onto the bus (all pods). For room-scoped call
// signaling/migration events without a pre-stamped generation, it stamps the live primary
// rooms.membership_gen so recipients can fence delivery without relying on cached state.
func (h *Hub) PublishUser(ctx context.Context, userID string, ev Event) error {
	if (ev.Type == EventCallSignal || ev.Type == EventCallMigrate) && ev.RoomID != "" && ev.MembershipGen <= 0 && h.roomGenLookup != nil {
		lctx := ctx
		if lctx == nil {
			lctx = context.Background()
		}
		lctx, cancel := context.WithTimeout(lctx, 2*time.Second)
		if gen, err := h.roomGenLookup(lctx, ev.RoomID); err == nil && gen > 0 {
			ev.MembershipGen = gen
		}
		cancel()
	}
	return h.bus.PublishUser(ctx, userID, ev)
}

// RevokeUser immediately disconnects every live WebSocket for userID across all pods.
func (h *Hub) RevokeUser(ctx context.Context, userID string) error {
	if userID == "" {
		return nil
	}
	return h.bus.PublishUser(ctx, userID, Event{
		Type:   EventAuthRevoked,
		UserID: userID,
	})
}

// PauseUser is RevokeUser for a user whose org stopped serving: every pod closes the user's
// sockets as unavailable, which is no sign-out, and ends their calls.
func (h *Hub) PauseUser(ctx context.Context, userID string) error {
	if userID == "" {
		return nil
	}
	return h.bus.PublishUser(ctx, userID, Event{Type: EventUserPaused, UserID: userID})
}

// CheckUser makes every pod check userID's sockets now, as the sweep does: those whose session is
// gone close, with auth.revoked if it was revoked. Seats in calls follow (SetUserCheckHandler). Unlike
// RevokeUser it leaves a session signed in since alone, whose app would delete its local data.
func (h *Hub) CheckUser(ctx context.Context, userID string) error {
	if userID == "" {
		return nil
	}
	return h.bus.PublishUser(ctx, userID, Event{Type: EventUserCheck, UserID: userID})
}

// RevokeTenant tells every pod that tenantID lost access, so each drops its guests.
func (h *Hub) RevokeTenant(ctx context.Context, tenantID string) error {
	if tenantID == "" {
		return nil
	}
	return h.bus.PublishUser(ctx, "", Event{
		Type: EventTenantRevoked,
		Data: MustMarshalData(tenantRevoke{TenantID: tenantID}),
	})
}

type tenantRevoke struct {
	TenantID string `json:"tenant_id"`
}

type noAnswer struct {
	TenantID string `json:"tenant_id"`
	RoomID   string `json:"room_id"`
	CallID   string `json:"call_id"`
}

// RevokeSession disconnects the user's WebSockets bound to sessionHash across all pods.
func (h *Hub) RevokeSession(ctx context.Context, userID, sessionHash string) error {
	return h.endSession(ctx, userID, sessionRevoke{Session: sessionHash})
}

// ExpireSession is RevokeSession for a session that ended without being revoked: see
// ErrSessionExpired.
func (h *Hub) ExpireSession(ctx context.Context, userID, sessionHash string) error {
	return h.endSession(ctx, userID, sessionRevoke{Session: sessionHash, Expired: true})
}

// RenewSession closes the sockets of an ended session without auth.revoked, on which a browser deletes
// its device: the browser has a new session and reconnects with it, or it asks how this one ended.
func (h *Hub) RenewSession(ctx context.Context, userID, sessionHash string) error {
	return h.endSession(ctx, userID, sessionRevoke{Session: sessionHash, Expired: true, Renewed: true})
}

func (h *Hub) endSession(ctx context.Context, userID string, end sessionRevoke) error {
	if userID == "" || end.Session == "" {
		return nil
	}
	return h.bus.PublishUser(ctx, userID, Event{
		Type:   EventAuthRevoked,
		UserID: userID,
		Data:   MustMarshalData(end),
	})
}

// sessionRevoke narrows an EventAuthRevoked to one session. It travels only on the bus.
type sessionRevoke struct {
	Session string `json:"session"`
	Expired bool   `json:"expired,omitempty"`
	Renewed bool   `json:"renewed,omitempty"`
}

// Close terminates all active WebSocket connections on shutdown.
func (h *Hub) Close() {
	h.mu.RLock()
	targets := make([]*Client, 0, len(h.clients))
	for c := range h.clients {
		targets = append(targets, c)
	}
	h.mu.RUnlock()

	for _, c := range targets {
		c.kick(websocket.StatusGoingAway, "server shutting down")
	}
	h.stopAsync()
	h.stopSweep()
}

func shardIndex(key string, n int) int {
	var h uint64 = 14695981039346656037
	for i := 0; i < len(key); i++ {
		h ^= uint64(key[i])
		h *= 1099511628211
	}
	return int(h % uint64(n))
}

func (h *Hub) effectiveAsyncMaxPerKey() int {
	if h.asyncMaxPerKey > 0 {
		return h.asyncMaxPerKey
	}
	return asyncDispatchMaxPerKey
}

func (h *Hub) enqueueAsync(key string, fn func(context.Context)) bool {
	h.asyncMu.Lock()
	if h.asyncClosed {
		h.asyncMu.Unlock()
		return false
	}
	if h.asyncKeyQueued == nil {
		h.asyncKeyQueued = make(map[string]int)
	}
	if h.asyncKeyQueued[key] >= h.effectiveAsyncMaxPerKey() {
		h.asyncMu.Unlock()
		return false
	}
	if !h.asyncStarted {
		h.asyncStarted = true
		h.asyncCtx, h.asyncCancel = context.WithCancel(context.Background())
		h.asyncQueues = make([]chan asyncTask, asyncDispatchWorkers)
		for i := range h.asyncQueues {
			q := make(chan asyncTask, asyncDispatchQueuePerWorker)
			h.asyncQueues[i] = q
			h.asyncWG.Add(1)
			go h.runAsyncWorker(q, h.asyncCtx)
		}
	}
	q := h.asyncQueues[shardIndex(key, len(h.asyncQueues))]
	select {
	case q <- asyncTask{key: key, fn: fn}:
		h.asyncKeyQueued[key]++
		h.asyncMu.Unlock()
		return true
	default:
		h.asyncMu.Unlock()
		return false
	}
}

// queueUserCheck checks userID's sockets and call seats in the pool. At most one check of a user runs
// and one waits: that one still sees whatever ended before it starts.
func (h *Hub) queueUserCheck(userID string) {
	h.asyncMu.Lock()
	waiting := h.checkWaiting[userID]
	h.checkWaiting[userID] = true
	h.asyncMu.Unlock()
	if waiting {
		return
	}
	started := func() {
		h.asyncMu.Lock()
		delete(h.checkWaiting, userID)
		h.asyncMu.Unlock()
	}
	if h.enqueueAsync("check:"+userID, func(ctx context.Context) {
		started()
		h.sweepSessions(ctx, userID)
		if h.userChecked != nil {
			h.userChecked(ctx, userID)
		}
	}) {
		return
	}
	started()
	h.mu.RLock()
	targets := copyClients(h.byUser[userID])
	h.mu.RUnlock()
	for _, c := range targets {
		c.kick(websocket.StatusTryAgainLater, "session check overloaded")
	}
}

func (h *Hub) runAsyncWorker(q <-chan asyncTask, ctx context.Context) {
	defer h.asyncWG.Done()
	for task := range q {
		func() {
			defer func() {
				h.asyncMu.Lock()
				if n := h.asyncKeyQueued[task.key] - 1; n <= 0 {
					delete(h.asyncKeyQueued, task.key)
				} else {
					h.asyncKeyQueued[task.key] = n
				}
				h.asyncMu.Unlock()
			}()
			if ctx.Err() != nil {
				return
			}
			task.fn(ctx)
		}()
	}
}

func (h *Hub) allowCallFrame(userID string, now time.Time) bool {
	burst := h.callFrameBurst
	if burst <= 0 {
		burst = defaultCallFrameRateBurst
	}
	rate := h.callFrameRate
	if rate <= 0 {
		rate = defaultCallFrameRatePerSec
	}
	h.callRateMu.Lock()
	defer h.callRateMu.Unlock()
	if h.callRates == nil {
		h.callRates = make(map[string]*callTokenBucket)
	}
	b := h.callRates[userID]
	if b == nil {
		b = &callTokenBucket{tokens: burst, last: now}
		h.callRates[userID] = b
	} else if elapsed := now.Sub(b.last).Seconds(); elapsed > 0 {
		b.tokens = min(burst, b.tokens+elapsed*rate)
		b.last = now
	}
	if b.tokens < 1.0 {
		return false
	}
	b.tokens -= 1.0
	return true
}

func (h *Hub) stopAsync() {
	h.asyncMu.Lock()
	if h.asyncClosed {
		h.asyncMu.Unlock()
		return
	}
	h.asyncClosed = true
	started := h.asyncStarted
	cancel := h.asyncCancel
	queues := h.asyncQueues
	if started {
		cancel()
		for _, q := range queues {
			close(q)
		}
	}
	h.asyncMu.Unlock()
	if started {
		h.asyncWG.Wait()
	}
}

// Stats returns live counts of connected clients, unique users, and subscribed rooms.
func (h *Hub) Stats() (clients, users, rooms int) {
	h.mu.RLock()
	defer h.mu.RUnlock()
	return len(h.clients), len(h.byUser), len(h.byRoom)
}

// Dispatch delivers an EventBus event to all matching local WebSocket clients.
// Marshaling is deferred until at least one local listener matches so multi-pod NOTIFY
// fan-out avoids serializing events for rooms or users with no local sockets.
func (h *Hub) Dispatch(ev Event) {
	sessionHash := ev.SessionHash
	ev.SessionHash = ""
	membershipGen := ev.MembershipGen
	ev.MembershipGen = 0

	if h.roomCalls && (ev.Type == EventCallSignal || ev.Type == EventCallMigrate) {
		if ev.UserID == "" || ev.RoomID == "" {
			return
		}
		h.mu.RLock()
		var targets []*Client
		for c := range h.byUser[ev.UserID] {
			if c.callRoomID == ev.RoomID && (c.isGuest || (sessionHash != "" && c.sessionHash == sessionHash)) {
				targets = append(targets, c)
			}
		}
		h.mu.RUnlock()
		if len(targets) == 0 {
			return
		}
		if !h.enqueueAsync("call:"+ev.UserID+"\x00"+ev.RoomID, func(ctx context.Context) {
			h.dispatchRoomCall(ctx, ev, sessionHash, membershipGen)
		}) {
			for _, c := range targets {
				c.kick(websocket.StatusTryAgainLater, "call dispatch overloaded")
			}
		}
		return
	}
	switch ev.Type {
	case EventTenantRevoked:
		var t tenantRevoke
		if json.Unmarshal(ev.Data, &t) == nil && t.TenantID != "" && h.tenantRevoked != nil {
			h.tenantRevoked(t.TenantID)
		}
		return

	case EventCallNoAnswer:
		var n noAnswer
		if json.Unmarshal(ev.Data, &n) == nil && n.CallID != "" && h.callNoAnswer != nil {
			h.callNoAnswer(n)
		}
		return

	case EventUserPaused:
		if ev.UserID == "" {
			return
		}
		if h.userRevoked != nil {
			go h.userRevoked(ev.UserID) // may call LiveKit; never block the bus
		}
		h.mu.RLock()
		paused := copyClients(h.byUser[ev.UserID])
		h.mu.RUnlock()
		for _, c := range paused {
			c.closeUnavailable()
		}
		return

	case EventUserCheck:
		if ev.UserID != "" {
			h.queueUserCheck(ev.UserID) // reads the store; never block the bus
		}
		return

	case EventAuthRevoked:
		if ev.UserID == "" {
			return
		}
		// Without a readable session it revokes every socket the user has.
		var only sessionRevoke
		if len(ev.Data) > 0 {
			_ = json.Unmarshal(ev.Data, &only)
		}
		if only.Session == "" && h.userRevoked != nil {
			go h.userRevoked(ev.UserID) // may call LiveKit; never block the bus
		}
		if only.Session != "" && h.userChecked != nil {
			// The session's call seat ended with it. Its closed socket alone would keep the grace of a
			// lost connection, during which the others still use a call key that device has.
			h.enqueueAsync("seats:"+ev.UserID, func(ctx context.Context) { h.userChecked(ctx, ev.UserID) })
		}
		h.mu.RLock()
		targets := copyClients(h.byUser[ev.UserID])
		h.mu.RUnlock()
		if len(targets) == 0 {
			return
		}
		var raw []byte
		if len(ev.Data) > 0 {
			raw, _ = json.Marshal(Event{Type: EventAuthRevoked, UserID: ev.UserID})
		} else {
			raw, _ = json.Marshal(ev)
		}
		for _, c := range targets {
			if only.Session != "" && c.sessionHash != only.Session {
				continue
			}
			if only.Renewed {
				c.renewed.Store(true)
			}
			c.endSession(raw, only.Expired)
		}
		return

	case EventRoomMember:
		var delta RoomMemberDelta
		if len(ev.Data) > 0 && json.Unmarshal(ev.Data, &delta) == nil && delta.UserID != "" && ev.RoomID != "" {
			switch delta.Action {
			case "added":
				h.handleRoomMemberAdded(ev, delta.UserID, membershipGen)
				return
			case "removed":
				h.broadcastRoom(ev, membershipGen, false, delta.UserID)
				h.unsubscribeUserFromRoomAt(delta.UserID, ev.RoomID, membershipGen)
				return
			}
		}
	}

	// A user-targeted event (call signal, call migration, lobby decision) may also name its
	// room; it still goes only to that user, never to everyone in the room.
	if ev.UserID != "" {
		if ev.Type == EventCallSignal || ev.Type == EventCallMigrate {
			if ev.RoomID == "" {
				return
			}
			h.mu.RLock()
			var targets []*Client
			for c := range h.byUser[ev.UserID] {
				if c.callRoomID == "" && c.hasRoom(ev.RoomID) {
					targets = append(targets, c)
				}
			}
			h.mu.RUnlock()
			if len(targets) == 0 {
				return
			}
			if !h.enqueueAsync("call:"+ev.UserID+"\x00"+ev.RoomID, func(ctx context.Context) {
				h.dispatchDirectCall(ctx, ev, membershipGen)
			}) {
				for _, c := range targets {
					c.kick(websocket.StatusTryAgainLater, "call dispatch overloaded")
				}
			}
			return
		}
		// An admission decided on another replica subscribes the guest's sockets here.
		if ev.Type == EventLobbyDecision && ev.RoomID != "" {
			var d LobbyDecisionPayload
			if json.Unmarshal(ev.Data, &d) == nil && d.Decision == "admitted" && d.GuestID == ev.UserID {
				h.subscribeUserToRoom(ev.UserID, ev.RoomID, 0)
			}
		}
		h.broadcastUser(ev)
		return
	}
	if ev.RoomID != "" {
		includeRoomCalls := h.roomCalls && (ev.Type == EventCallState || ev.Type == EventRoomClosed)
		h.broadcastRoom(ev, membershipGen, includeRoomCalls, "")
	}
}

func (h *Hub) handleRoomMemberAdded(ev Event, userID string, membershipGen int64) {
	// Reject delayed adds whose generation is at or behind a recorded removal for this (user, room).
	h.mu.RLock()
	staleAdd := false
	if wm := h.memberWatermarks[userID]; wm != nil {
		if w, ok := wm[ev.RoomID]; ok && w.removed && (w.gen > 0 && membershipGen <= w.gen || (w.gen == 0 && membershipGen == 0 && h.hasRoomVerifier())) {
			staleAdd = true
		}
	}
	h.mu.RUnlock()
	if staleAdd {
		return
	}

	if !h.hasRoomVerifier() {
		// Fail closed: never subscribe a socket from an unverified bus 'added' hint.
		h.broadcastRoom(ev, membershipGen, false, "")
		return
	}

	// Treat bus 'added' notifications as hints: broadcast to currently verified room members,
	// and verify the added user's live primary membership on the room's sharded worker before
	// subscribing their local sockets.
	h.broadcastRoom(ev, membershipGen, false, "")

	h.mu.RLock()
	var candidates []*Client
	for c := range h.byUser[userID] {
		if c.isGuest {
			continue
		}
		if c.callRoomID != "" && c.callRoomID != ev.RoomID {
			continue
		}
		if c.hasRoom(ev.RoomID) {
			continue
		}
		candidates = append(candidates, c)
	}
	h.mu.RUnlock()
	if len(candidates) == 0 {
		return
	}

	if !h.enqueueAsync("room:"+ev.RoomID, func(ctx context.Context) {
		byTenant := make(map[string][]*Client)
		for _, c := range candidates {
			byTenant[c.tenantID] = append(byTenant[c.tenantID], c)
		}
		var raw []byte
		for tenantID, group := range byTenant {
			vctx, vcancel := context.WithTimeout(ctx, clientWriteTimeout)
			verifiedGen, active, err := h.verifyRoomMembership(vctx, tenantID, ev.RoomID, membershipGen, []string{userID})
			vcancel()
			if errors.Is(err, store.ErrNotFound) || (err == nil && !active[userID]) {
				h.unsubscribeUserFromRoomAt(userID, ev.RoomID, max(verifiedGen, membershipGen))
				continue
			}
			if err != nil {
				// Fail closed: do not subscribe when primary membership cannot be confirmed.
				continue
			}
			if membershipGen > 0 && verifiedGen < membershipGen {
				continue
			}
			if raw == nil {
				b, merr := json.Marshal(ev)
				if merr != nil {
					return
				}
				raw = b
			}
			h.subscribeVerifiedClientsToRoom(userID, ev.RoomID, verifiedGen, group, raw)
		}
	}) {
		for _, c := range candidates {
			c.kick(websocket.StatusTryAgainLater, "membership verification overloaded")
		}
	}
}

func (h *Hub) broadcastRoom(ev Event, membershipGen int64, includeRoomCalls bool, exemptRemovedUser string) {
	h.mu.RLock()
	targets := copyClients(h.byRoom[ev.RoomID])
	h.mu.RUnlock()
	if len(targets) == 0 {
		return
	}

	verifyEnabled := h.hasRoomVerifier()
	var raw []byte
	marshalOnce := func() ([]byte, bool) {
		if raw != nil {
			return raw, true
		}
		b, err := json.Marshal(ev)
		if err != nil {
			return nil, false
		}
		raw = b
		return raw, true
	}

	var guests []*Client
	var stale []*Client
	for _, c := range targets {
		if c.callRoomID != "" && (!includeRoomCalls || c.callRoomID != ev.RoomID) {
			continue
		}
		if c.isGuest {
			guests = append(guests, c)
			continue
		}
		if c.userID == exemptRemovedUser {
			if data, ok := marshalOnce(); ok {
				c.enqueue(data)
			}
			continue
		}
		if c.claimRoomDelivery(ev.RoomID, membershipGen, verifyEnabled, marshalOnce) {
			stale = append(stale, c)
		}
	}
	if len(stale) == 0 && len(guests) == 0 {
		return
	}
	// Offload stale membership verification and guest room delivery to a room-sharded worker
	// so DB lookups never stall the single-threaded EventBus reader, while preserving strict
	// per-room event ordering. If the shard or per-key queue is saturated, fail closed by
	// closing only the affected sockets with 1013 Try Again Later so they reconnect and resync.
	gated := ev.Type == EventMessageNew || ev.Type == EventMessageEdit || ev.Type == EventMessageDelete || ev.Type == EventReactionSet
	preMarshaled := raw
	if !h.enqueueAsync("room:"+ev.RoomID, func(ctx context.Context) {
		data := preMarshaled
		if len(stale) > 0 {
			data = h.deliverStaleRoomClients(ctx, ev, membershipGen, data, stale)
		}
		if len(guests) == 0 {
			return
		}
		var guestOK map[string]guestVerdict
		if h.guestValid != nil {
			guestOK = make(map[string]guestVerdict, len(guests))
		}
		var seq int64
		seqLoaded := false
		for _, c := range guests {
			if !c.hasRoom(ev.RoomID) {
				continue
			}
			if h.guestValid != nil {
				v, checked := guestOK[c.userID]
				if !checked {
					v = h.checkGuest(c.userID)
					guestOK[c.userID] = v
				}
				if v != guestHeld {
					h.unsubscribeClientFromRoom(c, ev.RoomID)
					c.closeGuest(v)
					continue
				}
			}
			if c.callRoomID == "" && gated {
				if !seqLoaded {
					seq, seqLoaded = h.eventSeq(ctx, c.tenantID, ev), true
				}
				if !c.mayRead(seq) {
					continue
				}
			}
			if data == nil {
				b, err := json.Marshal(ev)
				if err != nil {
					return
				}
				data = b
			}
			c.enqueue(data)
		}
	}) {
		for _, c := range stale {
			c.releaseRoomPending(ev.RoomID)
			c.kick(websocket.StatusTryAgainLater, "membership verification overloaded")
		}
		for _, c := range guests {
			c.kick(websocket.StatusTryAgainLater, "room dispatch overloaded")
		}
	}
}

func (h *Hub) deliverStaleRoomClients(ctx context.Context, ev Event, membershipGen int64, data []byte, stale []*Client) []byte {
	defer func() {
		for _, c := range stale {
			c.releaseRoomPending(ev.RoomID)
		}
	}()

	marshal := func() ([]byte, bool) {
		if data != nil {
			return data, true
		}
		b, err := json.Marshal(ev)
		if err != nil {
			return nil, false
		}
		data = b
		return data, true
	}

	byTenant := make(map[string][]*Client)
	for _, c := range stale {
		if !c.hasRoom(ev.RoomID) {
			continue
		}
		// An earlier queued task on this same room shard may have already verified c at >= membershipGen,
		// or c may have been routed here while draining roomPending > 0.
		// Never skip verification when membershipGen <= 0 (unstamped events always fail closed).
		if membershipGen > 0 && c.getRoomGen(ev.RoomID) >= membershipGen {
			if b, ok := marshal(); ok {
				c.enqueue(b)
			}
			continue
		}
		byTenant[c.tenantID] = append(byTenant[c.tenantID], c)
	}
	if len(byTenant) == 0 {
		return data
	}

	for tenantID, group := range byTenant {
		userIDs := make([]string, 0, len(group))
		seenUsers := make(map[string]struct{}, len(group))
		for _, c := range group {
			if _, dup := seenUsers[c.userID]; !dup {
				seenUsers[c.userID] = struct{}{}
				userIDs = append(userIDs, c.userID)
			}
		}
		vctx, vcancel := context.WithTimeout(ctx, clientWriteTimeout)
		verifiedGen, active, err := h.verifyRoomMembership(vctx, tenantID, ev.RoomID, membershipGen, userIDs)
		vcancel()
		if errors.Is(err, store.ErrNotFound) {
			for _, c := range group {
				h.unsubscribeClientFromRoom(c, ev.RoomID)
				if c.callRoomID == ev.RoomID {
					c.kick(websocket.StatusPolicyViolation, "removed from room")
				}
			}
			continue
		}
		if err != nil {
			// Fail closed: membership could not be verified, so never deliver the event.
			for _, c := range group {
				c.kick(websocket.StatusTryAgainLater, "membership verification failed")
			}
			continue
		}
		for _, c := range group {
			if !active[c.userID] {
				h.unsubscribeClientFromRoom(c, ev.RoomID)
				if c.callRoomID == ev.RoomID {
					c.kick(websocket.StatusPolicyViolation, "removed from room")
				}
				continue
			}
			if membershipGen > 0 && verifiedGen < membershipGen {
				c.kick(websocket.StatusTryAgainLater, "membership verification stale")
				continue
			}
			if !c.hasRoom(ev.RoomID) {
				continue
			}
			if b, ok := marshal(); ok {
				// Enqueue before advancing roomGen (and before the deferred releaseRoomPending)
				// so no concurrent fast-path Dispatch can observe fresh+idle before this frame is queued.
				c.enqueue(b)
				if verifiedGen > 0 {
					c.setRoomGen(ev.RoomID, verifiedGen)
				}
			}
		}
	}
	return data
}

func (h *Hub) verifyRoomMembership(ctx context.Context, tenantID, roomID string, minGen int64, userIDs []string) (int64, map[string]bool, error) {
	if h.roomMemberVerifier != nil {
		return h.roomMemberVerifier(ctx, tenantID, roomID, userIDs)
	}
	if h.roomGenSource != nil {
		active := make(map[string]bool, len(userIDs))
		verifiedGen := int64(0)
		haveGen := false
		for _, uid := range userIDs {
			gens, err := h.roomGenSource(ctx, tenantID, uid)
			if err != nil {
				return 0, nil, err
			}
			if g, ok := gens[roomID]; ok {
				active[uid] = true
				if !haveGen || g < verifiedGen {
					verifiedGen = g
					haveGen = true
				}
			}
		}
		if !haveGen {
			verifiedGen = minGen
		}
		return verifiedGen, active, nil
	}
	if h.roomSource != nil {
		active := make(map[string]bool, len(userIDs))
		for _, uid := range userIDs {
			ids, err := h.roomSource(ctx, tenantID, uid)
			if err != nil {
				return 0, nil, err
			}
			for _, rid := range ids {
				if rid == roomID {
					active[uid] = true
					break
				}
			}
		}
		return minGen, active, nil
	}
	return 0, nil, errors.New("no room membership verifier configured")
}

// eventSeq is the seq of the message ev is about, or 0 when it cannot be told.
func (h *Hub) eventSeq(parent context.Context, tenantID string, ev Event) int64 {
	if ev.Seq > 0 {
		return ev.Seq
	}
	var d struct {
		MessageID string `json:"message_id"`
	}
	if h.messageSeq == nil || json.Unmarshal(ev.Data, &d) != nil || d.MessageID == "" {
		return 0
	}
	ctx, cancel := context.WithTimeout(parent, clientWriteTimeout)
	defer cancel()
	seq, err := h.messageSeq(ctx, tenantID, ev.RoomID, d.MessageID)
	if err != nil {
		return 0
	}
	return seq
}

// mayRead reports whether a guest admitted after its floor may see the message at seq. An
// unknown seq or floor hides it.
func (c *Client) mayRead(seq int64) bool {
	c.floorMu.Lock()
	defer c.floorMu.Unlock()
	if !c.floorOK && c.hub.guestFloor != nil {
		c.floor, c.floorOK = c.hub.guestFloor(c.userID)
	}
	return c.floorOK && seq > 0 && seq > c.floor
}

func (h *Hub) broadcastUser(ev Event) {
	h.mu.RLock()
	targets := copyClients(h.byUser[ev.UserID])
	h.mu.RUnlock()
	if len(targets) == 0 {
		return
	}
	var raw []byte
	for _, c := range targets {
		if c.callRoomID == "" {
			if raw == nil {
				var err error
				raw, err = json.Marshal(ev)
				if err != nil {
					return
				}
			}
			c.enqueue(raw)
		}
	}
}

func copyClients(set map[*Client]struct{}) []*Client {
	if len(set) == 0 {
		return nil
	}
	out := make([]*Client, 0, len(set))
	for c := range set {
		out = append(out, c)
	}
	return out
}

// SendToUserLocal delivers ev directly to local WebSocket connections for userID without
// passing through the PostgreSQL NOTIFY bus (preserving full >4 KiB WebRTC SDP frames).
// Returns true if at least one local connection for userID was found.
func (h *Hub) SendToUserLocal(userID string, ev Event) bool {
	return h.sendToUserLocal(userID, ev, nil)
}

func (h *Hub) sendToUserLocal(userID string, ev Event, onAsyncDrop func()) bool {
	if userID == "" {
		return false
	}
	if ev.Type == EventCallSignal || ev.Type == EventCallMigrate {
		if ev.RoomID == "" {
			return false
		}
		ev.UserID = userID
		sessionHash := ev.SessionHash
		ev.SessionHash = ""
		membershipGen := ev.MembershipGen
		ev.MembershipGen = 0
		verifyEnabled := h.hasRoomVerifier()

		h.mu.RLock()
		var eligible []*Client
		needsVerify := false
		for c := range h.byUser[userID] {
			if c.isStopped() || !c.hasRoom(ev.RoomID) {
				continue
			}
			if h.roomCalls {
				if c.callRoomID != ev.RoomID {
					continue
				}
				if !c.isGuest && (sessionHash == "" || c.sessionHash != sessionHash) {
					continue
				}
			} else if c.callRoomID != "" {
				continue
			}
			if !c.isGuest && !verifyEnabled {
				continue
			}
			eligible = append(eligible, c)
			if c.isGuest {
				if h.guestValid != nil {
					needsVerify = true
				}
			} else {
				if (h.roomCalls && h.sessionValid != nil) || membershipGen <= 0 || c.getRoomGen(ev.RoomID) < membershipGen {
					needsVerify = true
				}
			}
		}
		h.mu.RUnlock()
		if len(eligible) == 0 {
			return false
		}
		if !needsVerify {
			raw, err := json.Marshal(ev)
			if err != nil {
				return false
			}
			delivered := false
			for _, c := range eligible {
				if c.enqueue(raw) {
					delivered = true
				}
			}
			return delivered
		}
		// Verification requires a primary DB check: route onto the sharded async worker so
		// callers (e.g. ICE trickle) never block synchronously on DB I/O.
		if !h.enqueueAsync("call:"+userID+"\x00"+ev.RoomID, func(ctx context.Context) {
			var delivered bool
			if h.roomCalls {
				delivered = h.dispatchRoomCall(ctx, ev, sessionHash, membershipGen)
			} else {
				delivered = h.dispatchDirectCall(ctx, ev, membershipGen)
			}
			if !delivered && onAsyncDrop != nil {
				onAsyncDrop()
			}
		}) {
			for _, c := range eligible {
				c.kick(websocket.StatusTryAgainLater, "call dispatch overloaded")
			}
			return false
		}
		return true
	}
	raw, err := json.Marshal(ev)
	if err != nil {
		return false
	}
	h.mu.RLock()
	targets := copyClients(h.byUser[userID])
	h.mu.RUnlock()
	if len(targets) == 0 {
		return false
	}
	delivered := false
	for _, c := range targets {
		if c.callRoomID == "" && c.enqueue(raw) {
			delivered = true
		}
	}
	return delivered
}

// SubscribeUserToRoom subscribes all local WebSocket connections for userID to roomID.
func (h *Hub) SubscribeUserToRoom(userID, roomID string) {
	h.subscribeUserToRoom(userID, roomID, 0)
}

// UnsubscribeUserFromRoom unsubscribes all local WebSocket connections for userID from roomID.
func (h *Hub) UnsubscribeUserFromRoom(userID, roomID string) {
	h.unsubscribeUserFromRoom(userID, roomID)
}

func (h *Hub) register(c *Client, roomIDs []string) bool {
	h.mu.Lock()
	defer h.mu.Unlock()

	if c.callRoomID != "" {
		n := 0
		for other := range h.byUser[c.userID] {
			if other.callRoomID == c.callRoomID {
				n++
			}
		}
		if n >= 8 {
			return false
		}
	}
	h.clients[c] = struct{}{}
	if h.byUser[c.userID] == nil {
		h.byUser[c.userID] = make(map[*Client]struct{})
	}
	h.byUser[c.userID][c] = struct{}{}

	c.roomsMu.Lock()
	for _, rid := range roomIDs {
		if rid == "" {
			continue
		}
		c.rooms[rid] = struct{}{}
		if h.byRoom[rid] == nil {
			h.byRoom[rid] = make(map[*Client]struct{})
		}
		h.byRoom[rid][c] = struct{}{}
	}
	c.roomsMu.Unlock()
	return true
}

func (h *Hub) unregister(c *Client) {
	h.mu.Lock()

	delete(h.clients, c)
	remaining := 0
	if set := h.byUser[c.userID]; set != nil {
		delete(set, c)
		remaining = len(set)
		if remaining == 0 {
			delete(h.byUser, c.userID)
			delete(h.memberWatermarks, c.userID)
		}
	}

	c.roomsMu.Lock()
	for rid := range c.rooms {
		if set := h.byRoom[rid]; set != nil {
			delete(set, c)
			if len(set) == 0 {
				delete(h.byRoom, rid)
			}
		}
	}
	clear(c.rooms)
	clear(c.roomGen)
	clear(c.roomPending)
	c.roomsMu.Unlock()
	remainingCalls := 0
	if c.callRoomID != "" {
		for other := range h.byUser[c.userID] {
			if other.callRoomID == c.callRoomID && other.sessionHash == c.sessionHash {
				remainingCalls++
			}
		}
	}
	hook := h.disconnectHook
	h.mu.Unlock()
	if remaining == 0 {
		h.callRateMu.Lock()
		delete(h.callRates, c.userID)
		h.callRateMu.Unlock()
	}
	if c.callRoomID != "" && remainingCalls == 0 && h.roomCallDisconnected != nil {
		h.roomCallDisconnected(c.userID, c.callRoomID, c.sessionHash)
	}

	if hook != nil {
		c.closeMu.Lock()
		unavailable := c.closeCode == websocket.StatusTryAgainLater && c.closeMsg == CloseReasonUnavailable
		c.closeMu.Unlock()
		hook(c.userID, c.isGuest, remaining, unavailable)
	}
}

func (h *Hub) recordMemberWatermarkLocked(userID, roomID string, gen int64, removed bool) {
	if len(h.byUser[userID]) == 0 {
		return
	}
	if h.memberWatermarks == nil {
		h.memberWatermarks = make(map[string]map[string]memberEventWatermark)
	}
	wm := h.memberWatermarks[userID]
	if wm == nil {
		wm = make(map[string]memberEventWatermark)
		h.memberWatermarks[userID] = wm
	}
	cur, exists := wm[roomID]
	if !exists || gen > cur.gen || (gen == cur.gen && removed && !cur.removed) {
		wm[roomID] = memberEventWatermark{gen: max(cur.gen, gen), removed: removed}
	}
}

func (h *Hub) subscribeUserToRoom(userID, roomID string, gen int64) {
	h.mu.Lock()
	defer h.mu.Unlock()

	set := h.byUser[userID]
	if len(set) == 0 {
		return
	}
	if h.byRoom[roomID] == nil {
		h.byRoom[roomID] = make(map[*Client]struct{})
	}
	for c := range set {
		if c.callRoomID != "" && c.callRoomID != roomID {
			continue
		}
		c.memberEvents++
		c.roomsMu.Lock()
		c.rooms[roomID] = struct{}{}
		if gen > 0 {
			if c.roomGen == nil {
				c.roomGen = make(map[string]int64)
			}
			if gen > c.roomGen[roomID] {
				c.roomGen[roomID] = gen
			}
		}
		c.roomsMu.Unlock()
		h.byRoom[roomID][c] = struct{}{}
	}
	h.recordMemberWatermarkLocked(userID, roomID, gen, false)
}

func (h *Hub) subscribeVerifiedClientsToRoom(userID, roomID string, verifiedGen int64, clients []*Client, raw []byte) {
	h.mu.Lock()
	if wm := h.memberWatermarks[userID]; wm != nil {
		if w, ok := wm[roomID]; ok && w.removed && (w.gen > 0 && verifiedGen <= w.gen || (w.gen == 0 && verifiedGen == 0)) {
			h.mu.Unlock()
			return
		}
	}
	var delivered []*Client
	for _, c := range clients {
		if _, live := h.clients[c]; !live {
			continue
		}
		if c.callRoomID != "" && c.callRoomID != roomID {
			continue
		}
		c.memberEvents++
		c.roomsMu.Lock()
		_, already := c.rooms[roomID]
		c.rooms[roomID] = struct{}{}
		if verifiedGen > 0 {
			if c.roomGen == nil {
				c.roomGen = make(map[string]int64)
			}
			if verifiedGen > c.roomGen[roomID] {
				c.roomGen[roomID] = verifiedGen
			}
		}
		c.roomsMu.Unlock()
		if h.byRoom[roomID] == nil {
			h.byRoom[roomID] = make(map[*Client]struct{})
		}
		h.byRoom[roomID][c] = struct{}{}
		if !already {
			delivered = append(delivered, c)
		}
	}
	h.recordMemberWatermarkLocked(userID, roomID, verifiedGen, false)
	h.mu.Unlock()

	for _, c := range delivered {
		c.enqueue(raw)
	}
}

func (h *Hub) unsubscribeUserFromRoom(userID, roomID string) {
	h.unsubscribeUserFromRoomAt(userID, roomID, 0)
}

func (h *Hub) unsubscribeUserFromRoomAt(userID, roomID string, gen int64) {
	h.mu.Lock()
	defer h.mu.Unlock()

	h.recordMemberWatermarkLocked(userID, roomID, gen, true)
	set := h.byUser[userID]
	roomSet := h.byRoom[roomID]
	for c := range set {
		c.memberEvents++
		c.roomsMu.Lock()
		delete(c.rooms, roomID)
		delete(c.roomGen, roomID)
		c.roomsMu.Unlock()
		if roomSet != nil {
			delete(roomSet, c)
		}
	}
	if roomSet != nil && len(roomSet) == 0 {
		delete(h.byRoom, roomID)
	}
}

func (h *Hub) unsubscribeClientFromRoom(c *Client, roomID string) {
	h.mu.Lock()
	defer h.mu.Unlock()

	c.memberEvents++
	c.roomsMu.Lock()
	delete(c.rooms, roomID)
	delete(c.roomGen, roomID)
	c.roomsMu.Unlock()
	if roomSet := h.byRoom[roomID]; roomSet != nil {
		delete(roomSet, c)
		if len(roomSet) == 0 {
			delete(h.byRoom, roomID)
		}
	}
}

func roomsEqualGens(have map[string]struct{}, want map[string]int64) bool {
	if len(have) != len(want) {
		return false
	}
	for rid := range have {
		if _, ok := want[rid]; !ok {
			return false
		}
	}
	return true
}

func filterWantRooms(c *Client, raw map[string]int64) map[string]int64 {
	want := make(map[string]int64, len(raw))
	for rid, gen := range raw {
		if rid != "" && (c.callRoomID == "" || rid == c.callRoomID) {
			want[rid] = gen
		}
	}
	return want
}

// applyResyncResult reconciles c's subscribed rooms and verified roomGen against want,
// guarded by seen == c.memberEvents. Returns false only if a concurrent membership event
// invalidated the snapshot (caller should retry). Unchanged rooms never take Hub.mu.Lock().
func (h *Hub) applyResyncResult(c *Client, seen uint64, want map[string]int64, haveGens bool) bool {
	// Fast path: verify under read lock whether c's room set already matches want.
	h.mu.RLock()
	_, live := h.clients[c]
	raced := c.memberEvents != seen
	unchanged := false
	if live && !raced {
		c.roomsMu.Lock()
		unchanged = roomsEqualGens(c.rooms, want)
		if unchanged && haveGens {
			if c.roomGen == nil && len(want) > 0 {
				c.roomGen = make(map[string]int64, len(want))
			}
			for rid, gen := range want {
				if gen > c.roomGen[rid] {
					c.roomGen[rid] = gen
				}
			}
		}
		c.roomsMu.Unlock()
	}
	h.mu.RUnlock()
	if !live {
		return true
	}
	if raced {
		return false
	}
	if unchanged {
		c.lastRoomSyncAt.Store(time.Now().UnixNano())
		return true
	}

	h.mu.Lock()
	if _, live := h.clients[c]; !live {
		h.mu.Unlock()
		return true // unregistered while the list loaded: never re-add it
	}
	if c.memberEvents != seen {
		h.mu.Unlock()
		return false
	}
	c.roomsMu.Lock()
	if haveGens && c.roomGen == nil && len(want) > 0 {
		c.roomGen = make(map[string]int64, len(want))
	}
	for rid := range c.rooms {
		if _, ok := want[rid]; ok {
			continue
		}
		delete(c.rooms, rid)
		delete(c.roomGen, rid)
		if set := h.byRoom[rid]; set != nil {
			delete(set, c)
			if len(set) == 0 {
				delete(h.byRoom, rid)
			}
		}
	}
	for rid, gen := range want {
		c.rooms[rid] = struct{}{}
		if haveGens && gen > c.roomGen[rid] {
			c.roomGen[rid] = gen
		}
		if h.byRoom[rid] == nil {
			h.byRoom[rid] = make(map[*Client]struct{})
		}
		h.byRoom[rid][c] = struct{}{}
	}
	callRemoved := c.callRoomID != "" && func() bool { _, ok := want[c.callRoomID]; return !ok }()
	c.roomsMu.Unlock()
	h.mu.Unlock()
	c.lastRoomSyncAt.Store(time.Now().UnixNano())
	if callRemoved {
		c.kick(websocket.StatusPolicyViolation, "removed from room")
	}
	return true
}

// resync replaces c's rooms with the store's list. A membership event that lands while
// the list is loading makes it stale, so it retries; after three races the next sweep does.
// Unchanged rooms return under read locks without taking Hub.mu.Lock().
// A lookup the store doesn't answer changes nothing: the socket stays for the next sweep, and
// enforceResyncAge closes it with 1013 once its last completed check is effectiveMaxResyncAge old,
// so uncertain memberships never linger. Closing at once would add a reconnect to a busy store.
// Guests have no store membership: the lobby admits them, so they are left alone.
func (h *Hub) resync(ctx context.Context, c *Client) {
	if (h.roomGenSource == nil && h.roomSource == nil) || c.isGuest {
		return
	}
	for range 3 {
		h.mu.RLock()
		if _, live := h.clients[c]; !live {
			h.mu.RUnlock()
			return
		}
		seen := c.memberEvents
		h.mu.RUnlock()

		rctx, rcancel := context.WithTimeout(ctx, clientWriteTimeout)
		var (
			raw      map[string]int64
			haveGens bool
			err      error
		)
		if h.roomGenSource != nil {
			raw, err = h.roomGenSource(rctx, c.tenantID, c.userID)
			haveGens = true
		} else {
			var ids []string
			ids, err = h.roomSource(rctx, c.tenantID, c.userID)
			if err == nil {
				raw = make(map[string]int64, len(ids))
				for _, rid := range ids {
					if rid != "" {
						raw[rid] = 0
					}
				}
			}
		}
		rcancel()
		if err != nil {
			return
		}
		want := filterWantRooms(c, raw)
		if h.applyResyncResult(c, seen, want, haveGens) {
			return
		}
	}
}

func (h *Hub) effectiveResyncInterval() time.Duration {
	if h.resyncInterval > 0 {
		return h.resyncInterval
	}
	if h.pingInterval > 0 && h.pingInterval < time.Second {
		return h.pingInterval
	}
	return defaultResyncInterval
}

func (h *Hub) effectiveMaxResyncAge() time.Duration {
	if h.maxResyncAge > 0 {
		return h.maxResyncAge
	}
	if h.resyncInterval > 0 {
		return max(defaultMaxResyncAge, h.resyncInterval*2)
	}
	return defaultMaxResyncAge
}

func (h *Hub) effectiveResyncSweepTimeout() time.Duration {
	if h.resyncSweepTimeout > 0 {
		return h.resyncSweepTimeout
	}
	maxAge := h.effectiveMaxResyncAge()
	if maxAge < defaultResyncSweepTimeout {
		return max(maxAge/2, time.Millisecond)
	}
	return defaultResyncSweepTimeout
}

func (h *Hub) effectiveMaxResyncJobs() int {
	return h.maxResyncJobs
}

func (h *Hub) ensureSweep() {
	hasSessionSweep := h.sessionValid != nil || h.batchSessionValid != nil || h.guestValid != nil
	hasRoomSweep := h.hasRoomResyncSource()
	if !hasSessionSweep && !hasRoomSweep {
		return
	}
	h.sweepMu.Lock()
	if h.sweepStarted || h.sweepClosed {
		h.sweepMu.Unlock()
		return
	}
	h.sweepStarted = true
	h.sweepStop = make(chan struct{})
	sweepCtx, sweepCancel := context.WithCancel(context.Background())
	go func() {
		<-h.sweepStop
		sweepCancel()
	}()
	if hasSessionSweep {
		h.sweepWG.Add(1)
		go h.sessionSweepLoop(sweepCtx)
	}
	if hasRoomSweep {
		h.sweepWG.Add(2)
		go h.roomResyncLoop(sweepCtx)
		go h.resyncAgeWatchdog(sweepCtx)
	}
	h.sweepMu.Unlock()
}

func (h *Hub) stopSweep() {
	h.sweepMu.Lock()
	if h.sweepClosed {
		h.sweepMu.Unlock()
		return
	}
	h.sweepClosed = true
	started := h.sweepStarted
	stop := h.sweepStop
	h.sweepMu.Unlock()
	if started {
		close(stop)
		h.sweepWG.Wait()
	}
}

func (h *Hub) sessionSweepLoop(ctx context.Context) {
	defer h.sweepWG.Done()
	sessionInterval := h.pingInterval
	if sessionInterval <= 0 {
		sessionInterval = clientPingInterval
	}
	ticker := time.NewTicker(sessionInterval)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			h.sweepSessions(ctx, "")
		}
	}
}

func (h *Hub) roomResyncLoop(ctx context.Context) {
	defer h.sweepWG.Done()
	ticker := time.NewTicker(h.effectiveResyncInterval())
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			h.resyncAll(ctx)
		}
	}
}

// resyncAgeWatchdog runs purely in memory on its own goroutine so even if every
// room-resync worker is blocked on slow primary reads, any socket whose room state
// has gone unverified for >= effectiveMaxResyncAge is closed with 1013 on time.
func (h *Hub) resyncAgeWatchdog(ctx context.Context) {
	defer h.sweepWG.Done()
	maxAge := h.effectiveMaxResyncAge()
	checkEvery := min(time.Second, max(maxAge/5, 10*time.Millisecond))
	ticker := time.NewTicker(checkEvery)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			h.enforceResyncAge()
		}
	}
}

func (h *Hub) enforceResyncAge() {
	if !h.hasRoomResyncSource() {
		return
	}
	maxAge := h.effectiveMaxResyncAge()
	now := time.Now()
	h.mu.RLock()
	var expired []*Client
	for c := range h.clients {
		if c.isGuest {
			continue
		}
		last := c.lastRoomSyncAt.Load()
		if last > 0 && now.Sub(time.Unix(0, last)) >= maxAge {
			expired = append(expired, c)
		}
	}
	h.mu.RUnlock()
	for _, c := range expired {
		c.kick(websocket.StatusTryAgainLater, "membership resync deadline exceeded")
	}
}

// sweepSessions checks the session of every socket, or of userID's when it is not empty, and closes
// those whose session is gone.
func (h *Hub) sweepSessions(ctx context.Context, userID string) {
	if h.sessionValid == nil && h.batchSessionValid == nil && h.guestValid == nil {
		return
	}
	type memberKey struct {
		userID      string
		sessionHash string
	}
	var guests map[string][]*Client
	var members map[memberKey][]*Client

	h.mu.RLock()
	clients := h.clients
	if userID != "" {
		clients = h.byUser[userID]
	}
	for c := range clients {
		if c.isGuest {
			if h.guestValid != nil {
				if guests == nil {
					guests = make(map[string][]*Client)
				}
				guests[c.userID] = append(guests[c.userID], c)
			}
			continue
		}
		if h.sessionValid != nil || h.batchSessionValid != nil {
			if members == nil {
				members = make(map[memberKey][]*Client)
			}
			k := memberKey{userID: c.userID, sessionHash: c.sessionHash}
			members[k] = append(members[k], c)
		}
	}
	h.mu.RUnlock()

	for guestID, cs := range guests {
		if ctx.Err() != nil {
			return
		}
		if v := h.checkGuest(guestID); v != guestHeld {
			for _, c := range cs {
				c.closeGuest(v)
			}
		}
	}

	if len(members) == 0 {
		return
	}

	var confirmed map[string]bool
	var batchInput map[string]string
	if h.batchSessionValid != nil {
		batchInput = make(map[string]string, len(members))
		collisions := map[string]bool{}
		for k := range members {
			if k.sessionHash == "" || strings.HasPrefix(k.sessionHash, "agent:") {
				continue
			}
			if prev, exists := batchInput[k.sessionHash]; exists && prev != k.userID {
				collisions[k.sessionHash] = true
				continue
			}
			batchInput[k.sessionHash] = k.userID
		}
		for col := range collisions {
			delete(batchInput, col)
		}
		if len(batchInput) > 0 {
			vctx, vcancel := context.WithTimeout(ctx, clientWriteTimeout)
			validSet, err := h.batchSessionValid(vctx, batchInput)
			vcancel()
			if err != nil {
				// Store outage: never sign anyone out on a transient lookup failure.
				return
			}
			confirmed = validSet
		}
	}

	var revokedFrame []byte
	for k, cs := range members {
		if ctx.Err() != nil {
			return
		}
		if confirmed != nil && batchInput[k.sessionHash] == k.userID && confirmed[k.sessionHash] {
			continue
		}
		if h.sessionValid == nil {
			continue
		}
		vctx, vcancel := context.WithTimeout(ctx, clientWriteTimeout)
		valid, err := h.sessionValid(vctx, k.userID, k.sessionHash)
		vcancel()
		// Access that cannot be decided, or that the org lost for now, is refused without a
		// sign-out: the client keeps its device and reconnects once the server can serve it.
		if errors.Is(err, ErrUnavailable) {
			for _, c := range cs {
				c.closeUnavailable()
			}
			continue
		}
		// A store outage must not sign everyone out: only a definite answer revokes.
		expired := errors.Is(err, ErrSessionExpired)
		if expired || (err == nil && !valid) {
			if revokedFrame == nil {
				revokedFrame, _ = json.Marshal(Event{Type: EventAuthRevoked})
			}
			for _, c := range cs {
				if expired && !errors.Is(err, ErrSessionEnded) {
					// It ran out, or nobody knows: a browser asks /api/auth/me how it ended.
					c.kick(websocket.StatusPolicyViolation, "session expired")
				} else {
					c.endSession(revokedFrame, expired)
				}
			}
		}
	}
}

func (h *Hub) resyncAll(ctx context.Context) {
	if !h.hasRoomResyncSource() {
		return
	}
	h.mu.RLock()
	targets := make([]*Client, 0, len(h.clients))
	for c := range h.clients {
		if !c.isGuest {
			targets = append(targets, c)
		}
	}
	h.mu.RUnlock()
	if len(targets) == 0 {
		return
	}

	// Process oldest-synced clients first so no tenant or client is starved across ticks.
	sort.Slice(targets, func(i, j int) bool {
		return targets[i].lastRoomSyncAt.Load() < targets[j].lastRoomSyncAt.Load()
	})

	sweepTimeout := h.effectiveResyncSweepTimeout()
	sweepCtx, sweepCancel := context.WithTimeout(ctx, sweepTimeout)
	defer sweepCancel()
	defer func() {
		if ctx.Err() == nil {
			h.enforceResyncAge()
		}
	}()

	if h.multiTenantBatchRoomGenSource != nil {
		normTenant := func(tid string) string {
			if tid == "" {
				return store.DefaultTenantID
			}
			return tid
		}
		byKey := make(map[store.TenantUser][]*Client, len(targets))
		orderedKeys := make([]store.TenantUser, 0, len(targets))
		for _, c := range targets {
			k := store.TenantUser{TenantID: normTenant(c.tenantID), UserID: c.userID}
			if _, exists := byKey[k]; !exists {
				orderedKeys = append(orderedKeys, k)
			}
			byKey[k] = append(byKey[k], c)
		}
		type multiBatchJob struct {
			users   []store.TenantUser
			clients []*Client
		}
		jobs := make([]multiBatchJob, 0, (len(orderedKeys)+resyncBatchSize-1)/resyncBatchSize)
		for start := 0; start < len(orderedKeys); start += resyncBatchSize {
			chunkUsers := orderedKeys[start:min(start+resyncBatchSize, len(orderedKeys))]
			var chunkClients []*Client
			for _, k := range chunkUsers {
				chunkClients = append(chunkClients, byKey[k]...)
			}
			jobs = append(jobs, multiBatchJob{users: chunkUsers, clients: chunkClients})
		}
		if maxJobs := h.effectiveMaxResyncJobs(); maxJobs > 0 && len(jobs) > maxJobs {
			jobs = jobs[:maxJobs]
		}

		workers := min(resyncSweepWorkers, len(jobs))
		var nextJob atomic.Int64
		var wg sync.WaitGroup
		wg.Add(workers)
		for range workers {
			go func() {
				defer wg.Done()
				for {
					if sweepCtx.Err() != nil {
						return
					}
					idx := int(nextJob.Add(1) - 1)
					if idx >= len(jobs) {
						return
					}
					job := jobs[idx]
					seen := make(map[*Client]uint64, len(job.clients))
					h.mu.RLock()
					for _, c := range job.clients {
						seen[c] = c.memberEvents
					}
					h.mu.RUnlock()

					rctx, rcancel := context.WithTimeout(sweepCtx, min(clientWriteTimeout, sweepTimeout))
					byTenantUser, err := h.multiTenantBatchRoomGenSource(rctx, job.users)
					rcancel()
					if err != nil {
						continue // unanswered, not refused: see resync
					}
					for _, c := range job.clients {
						k := store.TenantUser{TenantID: normTenant(c.tenantID), UserID: c.userID}
						want := filterWantRooms(c, byTenantUser[k])
						if !h.applyResyncResult(c, seen[c], want, true) {
							h.resync(sweepCtx, c)
						}
					}
				}
			}()
		}
		wg.Wait()
		return
	}

	if h.batchRoomGenSource != nil {
		type tenantGroup struct {
			byUser   map[string][]*Client
			users    []string
			oldestAt int64
		}
		tenants := make(map[string]*tenantGroup)
		for _, c := range targets {
			g := tenants[c.tenantID]
			if g == nil {
				g = &tenantGroup{
					byUser:   make(map[string][]*Client),
					oldestAt: c.lastRoomSyncAt.Load(),
				}
				tenants[c.tenantID] = g
			} else if ts := c.lastRoomSyncAt.Load(); ts < g.oldestAt {
				g.oldestAt = ts
			}
			if _, exists := g.byUser[c.userID]; !exists {
				g.users = append(g.users, c.userID)
			}
			g.byUser[c.userID] = append(g.byUser[c.userID], c)
		}

		type batchJob struct {
			tenantID string
			userIDs  []string
			clients  []*Client
			oldestAt int64
		}
		var jobs []batchJob
		for tid, g := range tenants {
			for start := 0; start < len(g.users); start += resyncBatchSize {
				chunkUsers := g.users[start:min(start+resyncBatchSize, len(g.users))]
				var chunkClients []*Client
				var oldest int64
				for _, uid := range chunkUsers {
					for _, c := range g.byUser[uid] {
						chunkClients = append(chunkClients, c)
						if ts := c.lastRoomSyncAt.Load(); oldest == 0 || ts < oldest {
							oldest = ts
						}
					}
				}
				jobs = append(jobs, batchJob{
					tenantID: tid,
					userIDs:  chunkUsers,
					clients:  chunkClients,
					oldestAt: oldest,
				})
			}
		}
		sort.Slice(jobs, func(i, j int) bool {
			return jobs[i].oldestAt < jobs[j].oldestAt
		})
		if maxJobs := h.effectiveMaxResyncJobs(); maxJobs > 0 && len(jobs) > maxJobs {
			jobs = jobs[:maxJobs]
		}

		workers := min(resyncSweepWorkers, len(jobs))
		var nextJob atomic.Int64
		var wg sync.WaitGroup
		wg.Add(workers)
		for range workers {
			go func() {
				defer wg.Done()
				for {
					if sweepCtx.Err() != nil {
						return
					}
					idx := int(nextJob.Add(1) - 1)
					if idx >= len(jobs) {
						return
					}
					job := jobs[idx]
					seen := make(map[*Client]uint64, len(job.clients))
					h.mu.RLock()
					for _, c := range job.clients {
						seen[c] = c.memberEvents
					}
					h.mu.RUnlock()

					rctx, rcancel := context.WithTimeout(sweepCtx, min(clientWriteTimeout, sweepTimeout))
					byUser, err := h.batchRoomGenSource(rctx, job.tenantID, job.userIDs)
					rcancel()
					if err != nil {
						continue // unanswered, not refused: see resync
					}
					for _, c := range job.clients {
						want := filterWantRooms(c, byUser[c.userID])
						if !h.applyResyncResult(c, seen[c], want, true) {
							h.resync(sweepCtx, c)
						}
					}
				}
			}()
		}
		wg.Wait()
		return
	}

	workers := min(resyncSweepWorkers, len(targets))
	ch := make(chan *Client, len(targets))
	for _, c := range targets {
		ch <- c
	}
	close(ch)

	var wg sync.WaitGroup
	wg.Add(workers)
	for range workers {
		go func() {
			defer wg.Done()
			for c := range ch {
				if sweepCtx.Err() != nil {
					return
				}
				h.resync(sweepCtx, c)
			}
		}()
	}
	wg.Wait()
}

// ConnOption describes the client behind a member's socket.
type ConnOption func(*Client)

// NativeApp marks the socket of an app: one opened with a Bearer token, which no browser can.
func NativeApp(c *Client) { c.nativeApp = true }

// ServeConn registers conn, sends the hello frame, and runs its read/write pumps until closed.
func (h *Hub) ServeConn(ctx context.Context, conn *websocket.Conn, tenantID, userID, sessionHash string, roomIDs []string, opts ...ConnOption) {
	h.serveClient(ctx, conn, tenantID, userID, sessionHash, false, roomIDs, "", opts...)
}

// ServeGuestConn serves a strictly confined WebSocket for an external meeting guest.
// Until admitted, roomIDs is empty and the guest only receives targeted lobby.decision events.
func (h *Hub) ServeGuestConn(ctx context.Context, conn *websocket.Conn, tenantID, guestID string, roomIDs []string) {
	h.serveClient(ctx, conn, tenantID, guestID, "", true, roomIDs, "")
}

// ServeRoomCallConn is a member's room-affine signaling socket; chat stays on ServeConn.
func (h *Hub) ServeRoomCallConn(ctx context.Context, conn *websocket.Conn, tenantID, userID, sessionHash, roomID string, opts ...ConnOption) {
	h.serveClient(ctx, conn, tenantID, userID, sessionHash, false, []string{roomID}, roomID, opts...)
}

// ServeGuestRoomCallConn requires an already-admitted guest of this exact room.
func (h *Hub) ServeGuestRoomCallConn(ctx context.Context, conn *websocket.Conn, tenantID, guestID, roomID string) {
	h.serveClient(ctx, conn, tenantID, guestID, "", true, []string{roomID}, roomID)
}

func (h *Hub) serveClient(ctx context.Context, conn *websocket.Conn, tenantID, userID, sessionHash string, isGuest bool, roomIDs []string, callRoomID string, opts ...ConnOption) {
	conn.SetReadLimit(clientMaxReadBytes)

	c := &Client{
		hub:         h,
		conn:        conn,
		userID:      userID,
		tenantID:    tenantID,
		sessionHash: sessionHash,
		callRoomID:  callRoomID,
		isGuest:     isGuest,
		rooms:       make(map[string]struct{}, len(roomIDs)),
		roomGen:     make(map[string]int64, len(roomIDs)),
		send:        make(chan []byte, clientSendBuffer),
		stop:        make(chan struct{}),
		closeCode:   websocket.StatusNormalClosure,
		lastTyping:  make(map[string]time.Time),
	}
	for _, opt := range opts {
		opt(c)
	}
	c.lastRoomSyncAt.Store(time.Now().UnixNano())

	if !h.register(c, roomIDs) {
		_ = conn.Close(websocket.StatusPolicyViolation, "too many call sockets")
		return
	}
	defer func() {
		c.kick(websocket.StatusNormalClosure, "")
		h.unregister(c)
	}()
	// A guest authenticated before a revocation swept its session may register after the
	// sweep's kick; registered first, this check or the kick always catches it.
	if isGuest && h.guestValid != nil {
		if v := h.checkGuest(userID); v == guestUndecided {
			c.kick(websocket.StatusTryAgainLater, CloseReasonUnavailable) // recorded for the disconnect handler
			_ = conn.Close(websocket.StatusTryAgainLater, CloseReasonUnavailable)
			return
		} else if v != guestHeld {
			_ = conn.Close(websocket.StatusPolicyViolation, "guest session ended")
			return
		}
	}
	h.ensureSweep() // first, so its time limit also covers the check below
	// roomIDs was listed before register, so a change between the two reached no client. A lookup
	// that never returns, even after its deadline, holds up neither the close nor unregister.
	checked := make(chan struct{})
	go func() { defer close(checked); h.resync(ctx, c) }()
	select {
	case <-checked:
	case <-c.stop:
	}
	select {
	case <-c.stop:
		c.closeMu.Lock()
		code, reason := c.closeCode, c.closeMsg
		c.closeMu.Unlock()
		_ = conn.Close(code, reason)
		return
	default:
	}

	hello, _ := json.Marshal(Event{
		Type: EventHello,
		Data: MustMarshalData(map[string]any{
			"user_id":     userID,
			"is_guest":    isGuest,
			"server_time": time.Now().UTC().UnixMilli(),
		}),
	})
	c.enqueue(hello)

	connCtx, cancel := context.WithCancel(ctx)
	defer cancel()

	var wg sync.WaitGroup
	wg.Add(1)
	go func() {
		defer wg.Done()
		c.writeLoop(connCtx, cancel)
	}()

	c.readLoop(connCtx)
	cancel()
	c.kick(websocket.StatusNormalClosure, "")
	wg.Wait()
}

func (c *Client) hasRoom(roomID string) bool {
	c.roomsMu.RLock()
	_, ok := c.rooms[roomID]
	c.roomsMu.RUnlock()
	return ok
}

func (c *Client) getRoomGen(roomID string) int64 {
	c.roomsMu.RLock()
	g := c.roomGen[roomID]
	c.roomsMu.RUnlock()
	return g
}

func (c *Client) setRoomGen(roomID string, gen int64) {
	c.roomsMu.Lock()
	if _, ok := c.rooms[roomID]; ok {
		if c.roomGen == nil {
			c.roomGen = make(map[string]int64)
		}
		if gen > c.roomGen[roomID] {
			c.roomGen[roomID] = gen
		}
	}
	c.roomsMu.Unlock()
}

// claimRoomDelivery atomically checks under c.roomsMu whether an event for roomID at
// membershipGen can be enqueued directly or must wait behind room-shard tasks.
//
// If c is no longer subscribed to roomID, it drops the event and returns false.
// If verification is required (verifyEnabled && (membershipGen <= 0 || roomGen < membershipGen))
// or earlier room-shard tasks for (c, roomID) have not yet finished delivering (roomPending > 0),
// it increments roomPending[roomID] and returns true; the caller must either enqueue a room-shard
// task that calls releaseRoomPending(roomID) after delivery, or call releaseRoomPending(roomID)
// immediately if enqueueAsync fails.
//
// Otherwise (fresh and roomPending == 0), it marshals and enqueues directly under c.roomsMu so
// no concurrent room delivery can overtake it, and returns false.
func (c *Client) claimRoomDelivery(roomID string, membershipGen int64, verifyEnabled bool, marshalOnce func() ([]byte, bool)) bool {
	c.roomsMu.Lock()
	defer c.roomsMu.Unlock()
	if _, ok := c.rooms[roomID]; !ok {
		return false
	}
	if (verifyEnabled && (membershipGen <= 0 || c.roomGen[roomID] < membershipGen)) || c.roomPending[roomID] > 0 {
		if c.roomPending == nil {
			c.roomPending = make(map[string]int)
		}
		c.roomPending[roomID]++
		return true
	}
	if data, ok := marshalOnce(); ok {
		c.enqueue(data)
	}
	return false
}

func (c *Client) releaseRoomPending(roomID string) {
	c.roomsMu.Lock()
	if n := c.roomPending[roomID] - 1; n <= 0 {
		delete(c.roomPending, roomID)
	} else {
		c.roomPending[roomID] = n
	}
	c.roomsMu.Unlock()
}

func (c *Client) getRoomPending(roomID string) int {
	c.roomsMu.RLock()
	n := c.roomPending[roomID]
	c.roomsMu.RUnlock()
	return n
}

func (c *Client) isStopped() bool {
	if c.stop == nil {
		return false
	}
	select {
	case <-c.stop:
		return true
	default:
		return false
	}
}

func (c *Client) enqueue(data []byte) bool {
	select {
	case <-c.stop:
		return false
	default:
	}
	select {
	case c.send <- data:
		return true
	case <-c.stop:
		return false
	default:
		// Slow consumer: disconnect rather than growing server memory.
		c.kick(websocket.StatusTryAgainLater, "slow consumer")
		return false
	}
}

func (c *Client) tryEnqueue(data []byte) {
	select {
	case c.send <- data:
	default:
	}
}

func (c *Client) kick(code websocket.StatusCode, reason string) {
	c.closeOnce.Do(func() {
		c.closeMu.Lock()
		c.closeCode = code
		c.closeMsg = reason
		c.closeMu.Unlock()
		if c.stop != nil {
			close(c.stop)
		}
	})
}

func (c *Client) writeLoop(ctx context.Context, cancel context.CancelFunc) {
	interval := c.hub.pingInterval
	if interval <= 0 {
		interval = clientPingInterval
	}
	initialDelay := interval
	if interval >= time.Second {
		half := interval / 2
		initialDelay = half + time.Duration(rand.Int64N(int64(half)))
	}
	pingTimer := time.NewTimer(initialDelay)
	defer pingTimer.Stop()

	flushFinal := func() {
		// Drain any queued final control frame (e.g. auth.revoked) before closing.
		select {
		case msg := <-c.send:
			wctx, wcancel := context.WithTimeout(context.Background(), 2*time.Second)
			_ = c.conn.Write(wctx, websocket.MessageText, msg)
			wcancel()
		default:
		}
		c.closeMu.Lock()
		code, reason := c.closeCode, c.closeMsg
		c.closeMu.Unlock()
		_ = c.conn.Close(code, reason)
		cancel()
	}

	for {
		select {
		case <-c.stop:
			flushFinal()
			return
		case <-ctx.Done():
			c.kick(websocket.StatusNormalClosure, "")
			flushFinal()
			return
		case msg := <-c.send:
			wctx, wcancel := context.WithTimeout(ctx, clientWriteTimeout)
			err := c.conn.Write(wctx, websocket.MessageText, msg)
			wcancel()
			if err != nil {
				c.kick(websocket.StatusGoingAway, "")
				cancel()
				return
			}
		case <-pingTimer.C:
			pctx, pcancel := context.WithTimeout(ctx, clientWriteTimeout)
			err := c.conn.Ping(pctx)
			pcancel()
			if err != nil {
				c.kick(websocket.StatusGoingAway, "ping timeout")
				cancel()
				return
			}
			pingTimer.Reset(interval)
		}
	}
}

func (c *Client) readLoop(ctx context.Context) {
	for {
		msgType, data, err := c.conn.Read(ctx)
		if err != nil {
			return
		}
		if msgType != websocket.MessageText {
			continue
		}
		var frame ClientFrame
		if err := json.Unmarshal(data, &frame); err != nil {
			continue
		}
		switch frame.Type {
		case ClientFramePing:
			pong, _ := json.Marshal(Event{Type: EventPong})
			c.enqueue(pong)
		case ClientFrameTyping:
			if c.callRoomID != "" {
				continue
			}
			if frame.RoomID == "" || !c.hasRoom(frame.RoomID) {
				continue
			}
			now := time.Now()
			c.typingMu.Lock()
			if frame.Active && now.Sub(c.lastTyping[frame.RoomID]) < typingMinInterval {
				c.typingMu.Unlock()
				continue
			}
			c.lastTyping[frame.RoomID] = now
			c.typingMu.Unlock()

			var liveGen int64
			if c.isGuest {
				if c.hub.guestValid != nil {
					if v := c.hub.checkGuest(c.userID); v != guestHeld {
						c.hub.unsubscribeClientFromRoom(c, frame.RoomID)
						c.closeGuest(v)
						return
					}
				}
			} else if c.hub.hasRoomVerifier() {
				if c.hub.roomGenLookup != nil {
					lctx, lcancel := context.WithTimeout(ctx, 2*time.Second)
					if g, err := c.hub.roomGenLookup(lctx, frame.RoomID); err == nil && g > 0 {
						liveGen = g
					}
					lcancel()
				}
				if liveGen <= 0 || c.getRoomGen(frame.RoomID) < liveGen {
					vctx, vcancel := context.WithTimeout(ctx, 2*time.Second)
					verifiedGen, active, err := c.hub.verifyRoomMembership(vctx, c.tenantID, frame.RoomID, liveGen, []string{c.userID})
					vcancel()
					if errors.Is(err, store.ErrNotFound) || (err == nil && !active[c.userID]) {
						c.hub.unsubscribeClientFromRoom(c, frame.RoomID)
						continue
					}
					if err != nil {
						continue
					}
					if verifiedGen > 0 {
						c.setRoomGen(frame.RoomID, verifiedGen)
						liveGen = verifiedGen
					}
				}
			}

			_ = c.hub.PublishRoom(ctx, frame.RoomID, Event{
				MembershipGen: liveGen,
				Type:          EventTyping,
				RoomID:        frame.RoomID,
				Data:          MustMarshalData(TypingPayload{UserID: c.userID, Active: frame.Active}),
			})
		case ClientFrameCallSignal, ClientFrameCallMedia, ClientFrameCallMigrated, ClientFrameCallICEFailed, ClientFrameCallLinkFailed:
			if frame.RoomID == "" || !c.hasRoom(frame.RoomID) {
				continue
			}
			if c.hub.roomCalls && (c.callRoomID == "" || frame.RoomID != c.callRoomID) {
				continue
			}
			if !c.hub.allowCallFrame(c.userID, time.Now()) {
				continue
			}
			frame.SessionHash = c.sessionHash
			if c.hub.callFrameHook != nil {
				c.hub.callFrameHook(ctx, c.userID, c.isGuest, frame)
			}
		}
	}
}

type callVerifyOutcome struct {
	verifiedGen int64
	active      bool
	notFound    bool
	err         error
}

// dispatchRoomCall never sends a fresh media grant or call signal to another session or the
// global chat socket. Primary membership-generation fencing, guest revocation checks, and
// session revocation checks all precede delivery.
func (h *Hub) dispatchRoomCall(parent context.Context, ev Event, sessionHash string, membershipGen int64) bool {
	if ev.UserID == "" || ev.RoomID == "" {
		return false
	}
	h.mu.RLock()
	targets := copyClients(h.byUser[ev.UserID])
	h.mu.RUnlock()
	if len(targets) == 0 {
		return false
	}
	delivered := false
	var raw []byte
	ctx, cancel := context.WithTimeout(parent, 2*time.Second)
	defer cancel()
	verifyEnabled := h.hasRoomVerifier()
	var (
		sessionChecked bool
		sessionOK      bool
		sessionErr     error
		guestChecked   bool
		guestOK        guestVerdict
		verifiedTenant map[string]callVerifyOutcome
	)
	for _, c := range targets {
		if c.callRoomID != ev.RoomID || !c.hasRoom(ev.RoomID) {
			continue
		}
		var advanceGen int64
		if c.isGuest {
			if h.guestValid != nil {
				if !guestChecked {
					guestOK = h.checkGuest(c.userID)
					guestChecked = true
				}
				if guestOK != guestHeld {
					h.unsubscribeClientFromRoom(c, ev.RoomID)
					c.closeGuest(guestOK)
					continue
				}
			}
		} else {
			if sessionHash == "" || c.sessionHash != sessionHash {
				continue
			}
			if h.sessionValid != nil {
				if !sessionChecked {
					sessionOK, sessionErr = h.sessionValid(ctx, c.userID, c.sessionHash)
					sessionChecked = true
				}
				if sessionErr != nil && !errors.Is(sessionErr, ErrSessionExpired) {
					continue
				}
				if !sessionOK {
					c.kick(websocket.StatusPolicyViolation, "session revoked")
					continue
				}
			}
			if !verifyEnabled {
				// Fail closed: never deliver member call signaling/grants without a room verifier.
				continue
			}
			if membershipGen <= 0 || c.getRoomGen(ev.RoomID) < membershipGen {
				if verifiedTenant == nil {
					verifiedTenant = make(map[string]callVerifyOutcome, 1)
				}
				out, done := verifiedTenant[c.tenantID]
				if !done {
					vgen, active, err := h.verifyRoomMembership(ctx, c.tenantID, ev.RoomID, membershipGen, []string{c.userID})
					out = callVerifyOutcome{
						verifiedGen: vgen,
						active:      active[c.userID],
						notFound:    errors.Is(err, store.ErrNotFound),
						err:         err,
					}
					verifiedTenant[c.tenantID] = out
				}
				if out.notFound || (out.err == nil && !out.active) {
					h.unsubscribeClientFromRoom(c, ev.RoomID)
					c.kick(websocket.StatusPolicyViolation, "removed from room")
					continue
				}
				if out.err != nil {
					c.kick(websocket.StatusTryAgainLater, "membership verification failed")
					continue
				}
				if membershipGen > 0 && out.verifiedGen < membershipGen {
					c.kick(websocket.StatusTryAgainLater, "membership verification stale")
					continue
				}
				if !c.hasRoom(ev.RoomID) {
					continue
				}
				advanceGen = out.verifiedGen
			}
		}
		if raw == nil {
			var err error
			raw, err = json.Marshal(ev)
			if err != nil {
				return delivered
			}
		}
		if c.enqueue(raw) {
			delivered = true
		}
		if advanceGen > 0 {
			c.setRoomGen(ev.RoomID, advanceGen)
		}
	}
	return delivered
}

// dispatchDirectCall enforces the same primary generation fence and live guestValid check
// for direct call.signal / call.migrate events delivered on single-mode chat sockets.
func (h *Hub) dispatchDirectCall(parent context.Context, ev Event, membershipGen int64) bool {
	if ev.UserID == "" || ev.RoomID == "" {
		return false
	}
	h.mu.RLock()
	targets := copyClients(h.byUser[ev.UserID])
	h.mu.RUnlock()
	if len(targets) == 0 {
		return false
	}
	delivered := false
	var raw []byte
	ctx, cancel := context.WithTimeout(parent, 2*time.Second)
	defer cancel()
	verifyEnabled := h.hasRoomVerifier()
	var (
		guestChecked   bool
		guestOK        guestVerdict
		verifiedTenant map[string]callVerifyOutcome
	)
	for _, c := range targets {
		if c.callRoomID != "" || !c.hasRoom(ev.RoomID) {
			continue
		}
		var advanceGen int64
		if c.isGuest {
			if h.guestValid != nil {
				if !guestChecked {
					guestOK = h.checkGuest(c.userID)
					guestChecked = true
				}
				if guestOK != guestHeld {
					h.unsubscribeClientFromRoom(c, ev.RoomID)
					c.closeGuest(guestOK)
					continue
				}
			}
		} else {
			if !verifyEnabled {
				// Fail closed: never deliver member call signaling/grants without a room verifier.
				continue
			}
			if membershipGen <= 0 || c.getRoomGen(ev.RoomID) < membershipGen {
				if verifiedTenant == nil {
					verifiedTenant = make(map[string]callVerifyOutcome, 1)
				}
				out, done := verifiedTenant[c.tenantID]
				if !done {
					vgen, active, err := h.verifyRoomMembership(ctx, c.tenantID, ev.RoomID, membershipGen, []string{c.userID})
					out = callVerifyOutcome{
						verifiedGen: vgen,
						active:      active[c.userID],
						notFound:    errors.Is(err, store.ErrNotFound),
						err:         err,
					}
					verifiedTenant[c.tenantID] = out
				}
				if out.notFound || (out.err == nil && !out.active) {
					h.unsubscribeClientFromRoom(c, ev.RoomID)
					c.kick(websocket.StatusPolicyViolation, "removed from room")
					continue
				}
				if out.err != nil {
					c.kick(websocket.StatusTryAgainLater, "membership verification failed")
					continue
				}
				if membershipGen > 0 && out.verifiedGen < membershipGen {
					c.kick(websocket.StatusTryAgainLater, "membership verification stale")
					continue
				}
				if !c.hasRoom(ev.RoomID) {
					continue
				}
				advanceGen = out.verifiedGen
			}
		}
		if raw == nil {
			var err error
			raw, err = json.Marshal(ev)
			if err != nil {
				return delivered
			}
		}
		if c.enqueue(raw) {
			delivered = true
		}
		if advanceGen > 0 {
			c.setRoomGen(ev.RoomID, advanceGen)
		}
	}
	return delivered
}

// CloseRoomCalls makes clients reconnect through the room's new edge affinity after loss
// of ownership. Ordinary chat and another room's sockets remain connected.
func (h *Hub) CloseRoomCalls(roomID string) {
	h.mu.RLock()
	targets := copyClients(h.byRoom[roomID])
	h.mu.RUnlock()
	for _, c := range targets {
		if c.callRoomID == roomID {
			c.kick(websocket.StatusGoingAway, "call owner changed")
		}
	}
}

// HasRoomCallSocket rechecks a captured disconnect after acquiring room control. A late
// callback must not evict the same session's already-connected replacement socket.
func (h *Hub) HasRoomCallSocket(user, room, hash string) bool {
	h.mu.RLock()
	defer h.mu.RUnlock()
	for c := range h.byUser[user] {
		if c.callRoomID == room && c.sessionHash == hash {
			select {
			case <-c.stop:
			default:
				return true
			}
		}
	}
	return false
}
