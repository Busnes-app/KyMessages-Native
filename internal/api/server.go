package api

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"log"
	"mime"
	"net/http"
	"net/netip"
	"net/url"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/Busnes-app/ky-primitives/iphash"
	"github.com/Busnes-app/ky-primitives/recoveryclient"
	"github.com/Busnes-app/ky-primitives/s3"
	"github.com/Busnes-app/ky-primitives/syncauth"
	"github.com/Busnes-app/ky_server_base/internal/auth"
	"github.com/Busnes-app/ky_server_base/internal/blobs"
	"github.com/Busnes-app/ky_server_base/internal/chat"
	"github.com/Busnes-app/ky_server_base/internal/config"
	"github.com/Busnes-app/ky_server_base/internal/devices"
	"github.com/Busnes-app/ky_server_base/internal/health"
	"github.com/Busnes-app/ky_server_base/internal/push"
	"github.com/Busnes-app/ky_server_base/internal/rtc"
	"github.com/Busnes-app/ky_server_base/internal/scim"
	"github.com/Busnes-app/ky_server_base/internal/sso"
	"github.com/Busnes-app/ky_server_base/internal/store"
	"github.com/Busnes-app/ky_server_base/web"
	"github.com/google/uuid"
)

// recoveryClient is the KyRecovery client as the handlers use it, narrowed so tests can stand
// in a fake without reaching the network.
type recoveryClient interface {
	ClaimPairing(ctx context.Context, serverURL, pairingCode, serviceName, appName string) (recoveryclient.PairingResult, error)
	recoveryclient.Depositor
}

type Server struct {
	poolHeld  heldPoolGrants // pool.go
	freshness tenancyFreshness
	database  databaseCheck
	config    *config.Config
	store     store.Store
	blobs     blobs.Backend
	blobsErr  error
	// Tests shorten the retained-version expiry limits; zero keeps the defaults.
	retainedReadLimit, retainedBudget time.Duration
	// Tests lengthen a storage report batch's limit; zero keeps poolSyncTimeout.
	poolBatchLimit time.Duration
	// Tests shorten the org purge's upload settle window; zero keeps uploadSettle.
	purgeSettle time.Duration
	// Tests shorten the queued-delete sweep's per-object deadline; zero keeps blobEraseTimeout.
	blobEraseLimit   time.Duration
	push             *push.Dispatcher
	pushPoolMu       sync.Mutex
	pushPoolStarted  bool
	pushPoolClosed   bool
	pushPoolCh       chan pushFanoutTask
	pushPoolWG       sync.WaitGroup
	fcm              wakeFCM // nil unless KY_FCM_SERVICE_ACCOUNT_FILE is set
	wakeHolder       string  // this pod's push_wakes lease holder
	wakeSends        sync.WaitGroup
	wakeMu           sync.Mutex
	wakeBusy         map[string]bool // wakes sending on this pod
	wakeOrgs         map[string]int  // in-flight sends per target org
	wakeUsers        map[string]int  // in-flight sends per target org and user
	noAnswerMu       sync.Mutex
	noAnswerRetry    []noAnswerRetry // "No answer" reports the bus refused, retried each pass
	rings            store.Store     // the ring loop's store, fixed at NewServer (tests swap s.store)
	sessions         *auth.SessionManager
	pairing          *devices.PairingService
	kyidentity       *sso.KyIdentityClient
	orgStatus        joinedRead     // KyIdentity's org list, read for logouts (refreshOrgStatus)
	firstOrgRead     joinedRead     // the same list, read for the first sign-ins of a new org (signInTenant)
	logoutVerifies   chan struct{}  // slots for checkLogout
	logoutFails      attemptLimiter // invalid logout tokens by address, never shared (checkLogout)
	logoutKeysEvery  time.Duration  // logoutKeysInterval, set by tests
	erasureAlert     time.Time      // of the last alert; ContinueErasures runs one at a time
	directoryChanged func()
	pauseLive        func(ctx context.Context, userID string) error // pauseUser without its check
	endLive          func(ctx context.Context, userID string) error // ends a person's calls and sockets after the commit that ended their access
	scim             *scim.Server
	chatHub          *chat.Hub
	calls            *chat.CallManager
	lobby            *chat.LobbyManager
	recovery         recoveryClient
	kypost           *suitePair
	kycal            *suitePair
	suiteApps        suiteAppsCache
	probeHTTP        *http.Client
	mux              *routeMux
	cspHeader        string
	appURLRaw        string
	appURLParsed     *url.URL
	appOrigin        string
	// clientAttempts throttles anonymous callers by address; accountAttempts throttles by
	// user ID. Separate maps, so anonymous traffic filling one cannot evict the other.
	// localChatAttempts keeps high-QPS authenticated chat/E2EE limits in process memory.
	clientAttempts    attemptLimiter
	accountAttempts   attemptLimiter
	localChatAttempts attemptLimiter
	// keyClaims counts one-time key claims by caller and device. Its own map, so its many pairs
	// never evict an account's counter.
	keyClaims attemptLimiter
	pow       auth.PoWSpender
	// detached counts the requests running on a context deliberately separated from their
	// connection. http.Server.Shutdown does not know about them, so runServer waits on this
	// before the store closes.
	detached detachedCounter
	ipHasher *iphash.Hasher
	clockFn  atomic.Pointer[func() time.Time]
}

// SetClock overrides the wall clock across the server, session manager, and store (tests only).
func (s *Server) SetClock(fn func() time.Time) {
	if fn == nil {
		s.clockFn.Store(nil)
	} else {
		s.clockFn.Store(&fn)
	}
	if s.sessions != nil {
		s.sessions.SetClock(fn)
	}
	if s.pairing != nil {
		s.pairing.SetClock(fn)
	}
	if cs, ok := s.store.(interface{ SetClock(func() time.Time) }); ok {
		cs.SetClock(fn)
	}
}

func (s *Server) now() time.Time {
	if fn := s.clockFn.Load(); fn != nil && *fn != nil {
		return (*fn)().UTC()
	}
	return time.Now().UTC()
}

// BlobsError returns any initialization error encountered while opening the attachment blob store.
func (s *Server) BlobsError() error {
	return s.blobsErr
}

// detachedCounter is a WaitGroup that tolerates a registration arriving while the wait is
// already running. sync.WaitGroup panics on an Add from zero concurrent with Wait, and there is
// no barrier that rules that out here: Shutdown returns when its own timeout expires, with
// requests still in flight, so a second admin request can register just as the first finishes
// and drops the count to zero. A counter under a condition variable has no such rule.
type detachedCounter struct {
	once sync.Once
	mu   sync.Mutex
	cond *sync.Cond
	n    int
}

// signal builds the condition variable on first use, so the zero value of Server works.
func (d *detachedCounter) signal() *sync.Cond {
	d.once.Do(func() { d.cond = sync.NewCond(&d.mu) })
	return d.cond
}

func (d *detachedCounter) add() {
	c := d.signal()
	c.L.Lock()
	d.n++
	c.L.Unlock()
}

func (d *detachedCounter) done() {
	c := d.signal()
	c.L.Lock()
	d.n--
	c.L.Unlock()
	c.Broadcast()
}

// tracked counts a request as detached for as long as h runs. It wraps the auth middleware
// rather than the handler: requireAdmin authenticates against the store before the handler is
// reached, ReadTimeout (15s) outlasts cmd/server's shutdownTimeout (5s), and a SIGTERM landing
// during that lookup would otherwise leave the counter at zero, WaitDetached returning and the
// store closing under a request about to pin a key.
//
// The window before ServeHTTP is entered -- while net/http is still reading the request line
// and headers -- cannot be covered by any counter: there is no handler goroutine to register
// yet. Shutdown's own drain is all that covers it, which is why shutdownTimeout is spent first.
func (s *Server) tracked(h http.HandlerFunc) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		s.detached.add()
		defer s.detached.done()
		h(w, r)
	}
}

// finishCountsTimeout is short: a count is a statistic, and a database that is down may stay down.
const finishCountsTimeout = 5 * time.Second

// WaitDetached blocks until every request that detached from its connection has finished. It is
// called after http.Server.Shutdown and before the store is closed: pairing, the key pin and a
// deposit all keep writing after their connection is gone, and a closed store under them leaves
// a key pinned on disk with no row recording it. The direct calls counted but not stored yet get
// finishCountsTimeout first.
func (s *Server) WaitDetached() {
	if s.calls != nil {
		ctx, cancel := context.WithTimeout(context.Background(), finishCountsTimeout)
		s.calls.FinishCounts(ctx)
		cancel()
	}
	c := s.detached.signal()
	c.L.Lock()
	for s.detached.n > 0 {
		c.Wait()
	}
	c.L.Unlock()
	s.stopPushFanout()
	if s.push != nil {
		s.push.Close()
	}
	s.Close()
}

// FenceCalls gates call admission and LiveKit token minting on serving: once it reports false
// every join, escalation and migration token is refused (chat.ErrNotServing). Single mode wires
// it to the database's single-instance lease (cmd/server single_instance.go). Call before serving.
func (s *Server) FenceCalls(serving func() bool) {
	if s.calls != nil {
		s.calls.SetServingCheck(serving)
	}
}

// Close releases background resources held by Server (such as the ephemeral IP hasher's
// rotation timer). Safe to call multiple times.
func (s *Server) Close() {
	if s.ipHasher != nil {
		s.ipHasher.Close()
	}
}

type attemptWindow struct {
	count int
	reset time.Time
}

type attemptLimiter struct {
	// shared, set in multi mode, counts in the database so every replica spends one budget.
	// A database error refuses: no limit may lapse during an outage.
	shared store.Store
	mu     sync.Mutex
	m      map[string]attemptWindow
	// cap hard-bounds the in-memory map; zero defaults to attemptsCap.
	cap int
}

// attemptsCap bounds the client limiter. Unauthenticated callers influence its keys, so the
// map is itself attack surface. At the cap we evict, never refuse: refusing every unknown key
// would let one caller fill the map and lock every new client out of login.
//
// The trade-off: memory is bounded, but an attacker who fills the map shortens other clients'
// windows, since an evicted counter starts again from zero. Per-account windows live in the
// separate, uncapped account limiter, whose keys are existing user IDs, so no flood of
// anonymous keys can reset them.
//
// Eviction is deliberately blind to how much of a window is left. Picking the entry nearest to
// expiry would always sacrifice the shortest windows first, so a caller minting keys with a
// long window could keep the one-minute login counter from ever reaching its limit. Every key
// is therefore equally likely to go. No key carries caller-supplied bytes, and IPv6 clients
// share one key per /64, so filling the map costs an attacker a distinct IPv4 address or /64.
const (
	attemptsCap          = 10000
	localChatAttemptsCap = 20000
	// attemptsEvictSample bounds the number of random map entries inspected under mu when
	// reclaiming expired windows before falling back to unbiased random eviction.
	attemptsEvictSample = 16
)

// sharedLimitTimeout bounds one shared-limit database call.
const sharedLimitTimeout = 2 * time.Second

// OnDirectoryChange registers fn to run after each applied-or-acknowledged directory event.
// fn must not block: the webhook's sender is waiting.
func (s *Server) OnDirectoryChange(fn func()) { s.directoryChanged = fn }

// tenantCellResolver is the object store's org-to-cell lookup: the org's recorded home region,
// or blobs.ErrUnknownCell when none is recorded, so callers can tell a missing address apart.
func tenantCellResolver(st store.Store) blobs.CellFunc {
	return func(ctx context.Context, tenantID string) (string, error) {
		ctx, cancel := context.WithTimeout(ctx, 10*time.Second)
		defer cancel()
		cell, err := st.Chat().TenantHomeRegion(ctx, tenantID)
		if errors.Is(err, store.ErrNotFound) {
			return "", blobs.ErrUnknownCell
		}
		return cell, err
	}
}

// OpenObjectStore is the attachment bucket cfg names. scratch is a private local directory.
func OpenObjectStore(cfg *config.Config, st store.Store, scratch string) (*blobs.S3Store, error) {
	if st == nil {
		return nil, errors.New("object storage needs the database")
	}
	obj := cfg.Attachments.ObjectStore
	client, err := s3.New(obj.S3)
	if err != nil {
		return nil, err
	}
	var opts []blobs.S3Option
	if obj.LifecycleErasure {
		opts = append(opts, blobs.WithLifecycleErasure())
	}
	return blobs.NewS3Store(client, obj.Prefix, obj.SealKey, tenantCellResolver(st), scratch, cfg.Attachments.MaxUploadBytes, opts...)
}

func NewServer(cfg *config.Config, st store.Store) *Server {
	secCfg := cfg.Security.EffectiveForTenancy(cfg.Tenancy)
	sessions := auth.NewSessionManager(st, secCfg)
	if cfg.Tenancy.IsMultiTenant() {
		sessions.EnableHostedCeilings()
	}
	pairing := devices.NewPairingService(st, cfg.Server.AppName, cfg.Server.AppURL)
	kyidentity := sso.NewKyIdentityClient(cfg.SSO, st)
	kyidentity.SetTenancy(cfg.Tenancy)
	scimSrv := scim.NewServer(st, cfg.SCIM, cfg.Server.AppURL)
	recovery := recoveryclient.NewClient(recoveryclient.Options{AllowPrivate: cfg.Backup.AllowPrivateRecovery})

	var bus chat.EventBus = chat.NewMemoryBus()
	listenDSN := cfg.Database.ListenDSN
	if listenDSN == "" {
		listenDSN = cfg.Database.DSN
	}
	if st != nil && st.Driver() == "postgres" && listenDSN != "" {
		pgBus := chat.NewPostgresBus(listenDSN, st)
		if cfg.Tenancy.IsMultiTenant() {
			pgBus.EnableCallFragments()
		}
		bus = pgBus
	}
	chatHub := chat.NewHub(bus)
	// Multi mode: every credential of an org that stopped serving is refused from the moment
	// tenancy sync records it (fsn1 S6). Single mode adds no lookup.
	if cfg.Tenancy.IsMultiTenant() && st != nil {
		sessions.SetOrgCheck(func(ctx context.Context, orgID string) (bool, error) { return tenantActive(ctx, st, orgID) })
	}
	if st != nil {
		chatHub.SetRoomSource(st.Chat().ListUserRoomIDs)
		chatHub.SetRoomGenSource(st.Chat().ListUserRoomGens)
		chatHub.SetBatchRoomGenSource(st.Chat().BatchListUserRoomGens)
		chatHub.SetMultiTenantBatchRoomGenSource(st.Chat().BatchListTenantUserRoomGens)
		chatHub.SetRoomMemberVerifier(st.Chat().VerifyRoomMembers)
		chatHub.SetRoomGenLookup(st.Chat().GetRoomMembershipGen)
	}
	var chatStore store.ChatStore
	if st != nil {
		chatStore = st.Chat()
	}
	var nativeLK *rtc.Client
	if cfg.RTC.LiveKitEnabled() {
		nativeLK = rtc.NewClient(cfg.RTC.LiveKitURL, cfg.RTC.LiveKitAPIKey, cfg.RTC.LiveKitAPISecret)
	}
	callMgr := chat.NewCallManager(chatStore, chatHub, nativeLK, cfg.RTC.STUNURLs)
	lobbyMgr := chat.NewLobbyManager(chatHub, callMgr)

	var blobStore blobs.Backend
	var blobsErr error
	attDir := strings.TrimSpace(cfg.Attachments.Dir)
	if attDir == "" && strings.TrimSpace(cfg.Database.DataDir) != "" {
		attDir = filepath.Join(cfg.Database.DataDir, "attachments")
	}
	if obj := cfg.Attachments.ObjectStore; obj != nil && cfg.Tenancy.IsMultiTenant() {
		// The bucket holds every org; the local directory is only private scratch.
		if s3Store, err := OpenObjectStore(cfg, st, filepath.Join(attDir, ".s3-scratch")); err != nil {
			blobsErr = err
			log.Printf("[ATTACHMENTS] failed to initialize object storage: %v", err)
		} else {
			blobStore = s3Store
		}
	} else if attDir != "" {
		newStore := blobs.NewStore
		if cfg.Tenancy.IsMultiTenant() {
			newStore = blobs.NewOrgStore
		}
		bs, err := newStore(attDir)
		if err == nil && cfg.Tenancy.IsMultiTenant() && st != nil {
			err = sharedBlobVolume(st, bs)
		}
		if err != nil {
			blobsErr = err
			log.Printf("[ATTACHMENTS] failed to initialize attachment storage at %q: %v", attDir, err)
		} else {
			blobStore = bs
		}
	}

	parsedAppURL, appErr := url.Parse(cfg.Server.AppURL)
	var appOrigin string
	if appErr == nil && parsedAppURL != nil && parsedAppURL.Scheme != "" && parsedAppURL.Host != "" {
		appOrigin = parsedAppURL.Scheme + "://" + parsedAppURL.Host
	} else {
		parsedAppURL = nil
	}

	s := &Server{
		config:            cfg,
		store:             st,
		blobsErr:          blobsErr,
		push:              initPushDispatcher(cfg, st),
		wakeHolder:        uuid.NewString(),
		rings:             st,
		sessions:          sessions,
		pairing:           pairing,
		kyidentity:        kyidentity,
		scim:              scimSrv,
		chatHub:           chatHub,
		calls:             callMgr,
		lobby:             lobbyMgr,
		recovery:          recovery,
		kypost:            newSuitePair("kypost", cfg.KyPost),
		kycal:             newSuitePair("kycalendar", cfg.KyCalendar),
		probeHTTP:         health.NewHTTPClient(),
		mux:               &routeMux{ServeMux: http.NewServeMux()},
		cspHeader:         buildCSP(cfg),
		appURLRaw:         cfg.Server.AppURL,
		appURLParsed:      parsedAppURL,
		appOrigin:         appOrigin,
		clientAttempts:    attemptLimiter{m: make(map[string]attemptWindow), cap: attemptsCap},
		accountAttempts:   attemptLimiter{m: make(map[string]attemptWindow), cap: attemptsCap},
		localChatAttempts: attemptLimiter{m: make(map[string]attemptWindow), cap: localChatAttemptsCap},
		keyClaims:         attemptLimiter{m: make(map[string]attemptWindow), cap: localChatAttemptsCap},
		ipHasher:          iphash.New(),
	}

	if blobStore != nil && blobsErr == nil {
		s.blobs = blobStore
	}
	if cfg.Push.FCMServiceAccount != nil {
		s.fcm = push.NewFCMSender(cfg.Push.FCMServiceAccount)
	}
	if st != nil {
		chatHub.SetSessionCheck(s.chatSessionCheck)
		chatHub.SetBatchSessionCheck(s.chatBatchSessionCheck)
	}
	// The browser has a new session: its chat connection only reconnects.
	sessions.OnReplaced(func(ctx context.Context, userID, tokenHash string) { _ = chatHub.RenewSession(ctx, userID, tokenHash) })
	if cfg.Tenancy.IsMultiTenant() && st != nil {
		// Several replicas: limits and lobby sessions live in the database.
		s.clientAttempts.shared = st
		s.accountAttempts.shared = st
		s.keyClaims.shared = st
		lobbyMgr.UseShared(st.GuestSessions())
		callMgr.EnableRoomRouting()
		callMgr.SetDirectLimits(cfg.RTC.DirectMaxVideo, cfg.RTC.DirectMaxVoice)
		if len(cfg.RTC.CallServers) > 0 {
			callMgr.SetCallServers(callServerClients(cfg.RTC.CallServers))
		}
		chatHub.EnableRoomCalls(callMgr.HandleRoomDisconnect)
		// A stale organization directory ends every call on its next reconciliation.
		callMgr.SetUnavailableCheck(s.tenancyStale)
	}

	// Every step runs; any failure is returned so a pending org revocation stays pending (DB-M6).
	revokeLive := func(ctx context.Context, userID string) error {
		// Only for somebody who cannot have signed in again (erased, or of a deleted org): it closes
		// every socket of theirs with auth.revoked, on which apps delete their data.
		return errors.Join(callMgr.RemoveUser(ctx, userID), chatHub.RevokeUser(ctx, userID), s.revokeAgentsForOwner(ctx, userID))
	}
	// Everybody else's access ended in a commit, sessions and bot tokens included, and they may have
	// signed in since: each socket is checked, and so is each call seat of multi mode.
	s.endLive = func(ctx context.Context, userID string) error {
		told := s.checkUser(ctx, userID)
		if cfg.Tenancy.IsMultiTenant() {
			return told
		}
		// A revocation is a removal: in single mode the current LiveKit room of every active call
		// in the user's rooms is retired (RemoveUser). A failed retirement is retried, the user
		// stays blocked from those calls meanwhile, and it is returned, so the caller does not
		// report success.
		return errors.Join(told, callMgr.RemoveUser(ctx, userID))
	}
	s.logoutVerifies = make(chan struct{}, logoutVerifySlots)
	s.logoutKeysEvery = logoutKeysInterval
	kyidentity.OnUserRevoked(revokeLive)
	kyidentity.OnUserEnded(func(ctx context.Context, userID string) error { return s.endLive(ctx, userID) })
	kyidentity.OnUserCheck(s.checkUser)
	kyidentity.OnUserPaused(func(ctx context.Context, userID string) error {
		return errors.Join(callMgr.RemoveUser(ctx, userID), chatHub.PauseUser(ctx, userID), s.revokeAgentsForOwner(ctx, userID))
	})
	s.pauseLive = func(ctx context.Context, userID string) error {
		return errors.Join(callMgr.RemoveUser(ctx, userID), chatHub.PauseUser(ctx, userID), s.pauseAgentsForOwner(ctx, userID))
	}
	kyidentity.OnUserAppOff(s.pauseUser)
	kyidentity.OnUserErased(func(ctx context.Context, user *store.User) error {
		return s.eraseUser(ctx, user, revokeLive)
	}, s.finishErasure)
	chatHub.SetGuestCheck(lobbyMgr.GuestCheck(s.isMeetingGuestsAllowed, chatStore))
	chatHub.SetDisconnectHandler(s.chatDisconnected)
	lobbyMgr.SetAvailability(s.guestsServed)
	if chatStore != nil {
		chatHub.SetGuestHistory(lobbyMgr.GuestFloor, func(ctx context.Context, tenantID, roomID, messageID string) (int64, error) {
			m, err := chatStore.GetMessage(ctx, tenantID, roomID, messageID)
			if err != nil {
				return 0, err
			}
			return m.Seq, nil
		})
	}
	chatHub.SetTenantRevokeHandler(func(tenantID string) {
		if err := lobbyMgr.RevokeTenant(context.Background(), tenantID); err != nil {
			log.Printf("[TENANCY] guest revocation failed; the org's pending revocation retries it")
		}
		callMgr.RevokeTenant(context.Background(), tenantID)
	})
	kyidentity.OnTenantRevoked(func(ctx context.Context, tenantID string) error {
		if cfg.Tenancy.IsMultiTenant() && st != nil {
			if err := st.Chat().QueueTenantCallSeatRemoval(ctx, tenantID); err != nil {
				return err
			}
		}
		if err := chatHub.RevokeTenant(ctx, tenantID); err != nil {
			return err
		}
		// The durable sweep of the org's guest rows, not only each pod's best effort.
		if err := lobbyMgr.RevokeTenant(ctx, tenantID); err != nil {
			return err
		}
		if cfg.Tenancy.IsMultiTenant() {
			return callMgr.DrainCleanup(ctx, tenantID, "")
		}
		return nil
	})
	if cfg.Tenancy.IsMultiTenant() && st != nil {
		cleanupHolder := uuid.NewString()
		callMgr.SetCleanupLease(func(ctx context.Context) (bool, error) {
			return st.AcquireLease(ctx, "call_cleanup", cleanupHolder, time.Minute)
		})
		// A call seat may live on a replica that holds none of the user's sockets: every
		// replica drops a revoked user's seats, and reconciliation catches a missed revocation.
		chatHub.SetUserRevokeHandler(func(userID string) { callMgr.HandleDisconnect(userID, 0) })
		chatHub.SetUserCheckHandler(callMgr.CheckUser)
		callMgr.SetUserCheck(func(ctx context.Context, userID string) (bool, error) {
			u, err := st.Users().GetUserByID(ctx, userID)
			if errors.Is(err, store.ErrNotFound) {
				return false, nil
			}
			return err == nil && u.Status == "active", err
		})
	}
	scimSrv.OnUserRevoked(func(ctx context.Context, userID string) {
		if err := s.endLive(ctx, userID); err != nil {
			log.Printf("[SCIM] live-state revocation incomplete; the user's sessions are already gone")
		}
	})

	s.routes()
	return s
}

func buildCSP(cfg *config.Config) string {
	connectSrc := "'self'"
	if cfg != nil {
		for _, s := range cfg.RTC.CallServers {
			host := strings.TrimPrefix(s.URL, "https://")
			connectSrc += " https://" + host + " wss://" + host
		}
	}
	if cfg != nil && cfg.RTC.LiveKitEnabled() {
		if u, err := url.Parse(cfg.RTC.LiveKitURL); err == nil && u.Host != "" {
			if u.Scheme == "http" || u.Scheme == "ws" {
				connectSrc += " http://" + u.Host + " ws://" + u.Host
			} else {
				connectSrc += " https://" + u.Host + " wss://" + u.Host
			}
		}
	}
	return "default-src 'self'; script-src 'self' 'wasm-unsafe-eval'; style-src 'self' 'unsafe-inline'; img-src 'self' data: blob:; media-src 'self' blob:; font-src 'self'; connect-src " + connectSrc + "; frame-ancestors 'none'; base-uri 'self'; form-action 'self'" + web.WorkerSrc
}

func (l *attemptLimiter) allow(key string, limit int, window time.Duration) bool {
	if l.shared != nil {
		ctx, cancel := context.WithTimeout(context.Background(), sharedLimitTimeout)
		defer cancel()
		n, err := l.shared.BumpAttempt(ctx, key, window)
		return err == nil && n <= int64(limit)
	}
	now := time.Now()
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.m == nil {
		l.m = make(map[string]attemptWindow)
	}
	effectiveCap := l.cap
	if effectiveCap <= 0 {
		effectiveCap = attemptsCap
	}
	if _, known := l.m[key]; !known && len(l.m) >= effectiveCap {
		l.makeRoom(now, effectiveCap)
	}
	entry := bumpWindow(l.m[key], now, window)
	l.m[key] = entry
	return entry.count <= limit
}

// makeRoom frees at least one slot for a new key in O(1) bounded work under mu: it inspects at
// most attemptsEvictSample random entries, deleting any expired windows found, and if the map
// is still at or above limit it drops the first sampled entry as an unbiased random victim
// (never picking the entry nearest expiry). Caller holds mu.
func (l *attemptLimiter) makeRoom(now time.Time, limit int) {
	var victim string
	haveVictim := false
	checked := 0
	for candidate, w := range l.m {
		if !haveVictim {
			victim = candidate
			haveVictim = true
		}
		if now.After(w.reset) {
			delete(l.m, candidate)
		}
		checked++
		if checked >= attemptsEvictSample {
			break
		}
	}
	if len(l.m) >= limit && haveVictim {
		delete(l.m, victim)
	}
}

// resetIn is how long until key's current window ends.
func (l *attemptLimiter) resetIn(key string) time.Duration {
	if l.shared != nil {
		ctx, cancel := context.WithTimeout(context.Background(), sharedLimitTimeout)
		defer cancel()
		if _, left, err := l.shared.AttemptState(ctx, key); err == nil {
			return left
		}
		return time.Minute
	}
	l.mu.Lock()
	defer l.mu.Unlock()
	return max(time.Until(l.m[key].reset), 0)
}

// blocked reports whether key has used up limit in its current window, without counting.
func (l *attemptLimiter) blocked(key string, limit int) bool {
	if l.shared != nil {
		ctx, cancel := context.WithTimeout(context.Background(), sharedLimitTimeout)
		defer cancel()
		n, left, err := l.shared.AttemptState(ctx, key)
		return err != nil || (left > 0 && n >= int64(limit))
	}
	l.mu.Lock()
	defer l.mu.Unlock()
	entry, ok := l.m[key]
	return ok && time.Now().Before(entry.reset) && entry.count >= limit
}

// clientKey is the limiter's name for the caller. An IPv6 client is keyed by its /64: a single
// subscriber usually holds at least that much, and one key per address would let it mint a
// fresh window for every request.
func (s *Server) clientKey(r *http.Request) string {
	client := s.requestIP(r)
	if addr, err := netip.ParseAddr(client); err == nil && addr.Is6() {
		client = netip.PrefixFrom(addr, 64).Masked().String()
	}
	return client
}

// allowClientAttempt throttles an anonymous route per client.
func (s *Server) allowClientAttempt(scope string, r *http.Request, limit int, window time.Duration) bool {
	return s.clientAttempts.allow(scope+":"+s.clientKey(r), limit, window)
}

// allowAccountAttempt throttles by an existing user's ID. Callers must never pass a
// caller-supplied string: this map is unbounded because its keys are not attacker-minted.
func (s *Server) allowAccountAttempt(key string, limit int, window time.Duration) bool {
	return s.accountAttempts.allow(key, limit, window)
}

func bumpWindow(entry attemptWindow, now time.Time, window time.Duration) attemptWindow {
	if now.After(entry.reset) {
		entry = attemptWindow{reset: now.Add(window)}
	}
	entry.count++
	return entry
}

// requestIP is the client address behind the limiter keys and failure audit hashes. It honours
// X-Forwarded-For only from a configured trusted proxy: keying on a caller-supplied header would
// make every limit here bypassable.
func (s *Server) requestIP(r *http.Request) string {
	return auth.ClientIP(r, s.config.Security.TrustedProxies)
}

// hashRequestIP returns an ephemeral 24h-rotating keyed IP hash ("iph_...") for failure/denial
// audit rows, or "" when no client IP or hasher is available. Raw client IPs are never persisted.
func (s *Server) hashRequestIP(r *http.Request) string {
	if r == nil || s.ipHasher == nil {
		return ""
	}
	return s.ipHasher.Hash(s.requestIP(r))
}

// routeMux keeps the registered patterns, so a test can hold every route to a rule
// (TestExportOnlySessionReachesOnlyTheExportRoutes).
type routeMux struct {
	*http.ServeMux
	patterns []string
}

func (m *routeMux) Handle(pattern string, h http.Handler) {
	m.patterns = append(m.patterns, pattern)
	m.ServeMux.Handle(pattern, h)
}

func (m *routeMux) HandleFunc(pattern string, h func(http.ResponseWriter, *http.Request)) {
	m.Handle(pattern, http.HandlerFunc(h))
}

func (s *Server) routes() {
	// Deliberate public, narrow forwarded-header self-check. Directory verifies HMAC itself.
	s.mux.HandleFunc("GET /api/installer/network", s.handleInstallerNetwork)
	s.mux.HandleFunc("POST /api/installer/directory", s.handleInstallerDirectory)
	// Auth
	if !s.config.Tenancy.IsMultiTenant() {
		s.mux.HandleFunc("/api/auth/pow-challenge", s.handlePoWChallenge)
		s.mux.HandleFunc("/api/auth/login", s.handleLogin)
		s.mux.HandleFunc("/api/auth/mfa/totp", s.handleMFATOTP)
		s.mux.HandleFunc("/api/auth/mfa/recovery-code", s.handleMFARecovery)
		s.mux.HandleFunc("/api/auth/change-password", s.handleChangePassword)
		s.mux.HandleFunc("POST /api/auth/totp/begin", s.requireFreshAdmin(s.handleTOTPBegin))
		s.mux.HandleFunc("POST /api/auth/totp/confirm", s.requireFreshAdmin(s.handleTOTPConfirm))
		s.mux.HandleFunc("POST /api/auth/totp/disable", s.requireFreshAdmin(s.handleTOTPDisable))
	}
	s.mux.HandleFunc("/api/auth/logout", s.handleLogout)
	s.mux.HandleFunc("/api/auth/me", s.handleMe)
	s.mux.HandleFunc("POST /api/auth/data-deleted", s.handleDataDeleted)
	s.mux.HandleFunc("POST "+signInRoutePath, s.handleSignInRoute)

	// SSO
	s.mux.HandleFunc("GET "+ssoLoginPath, s.handleKyIdentityLogin)
	s.mux.HandleFunc("POST "+ssoLoginPath, s.handleKyIdentityLogin)
	s.mux.HandleFunc("POST "+ssoNativeStartPath, s.handleNativeKeyringStart)
	s.mux.HandleFunc("POST "+ssoNativeExchangePath, s.handleNativeKeyringExchange)
	s.mux.HandleFunc("GET "+androidCallbackFallbackPath, s.handleAndroidCallbackFallback)
	s.mux.HandleFunc("GET "+androidAssetLinksPath, s.handleAndroidAssetLinks)
	s.mux.HandleFunc("POST "+keyringBindingPath, s.handleKeyringBinding)
	s.mux.HandleFunc("/api/sso/kyidentity/callback", s.handleKyIdentityCallback)
	s.mux.HandleFunc("/api/sso/kyidentity/sync", s.handleKyIdentitySyncWebhook)
	s.mux.HandleFunc("POST /api/sso/kyidentity/logout", s.handleKyIdentityLogout)

	// Devices & Ephemeral QR Pairing
	s.mux.HandleFunc("/api/devices/pair/init", s.requireAuthenticated(s.handlePairInit))
	s.mux.HandleFunc("/api/devices/pair/verify", s.handlePairVerify)
	s.mux.HandleFunc("POST /api/devices/pair/poll", s.handlePairPoll)
	// The old GET carried the secret in its query string; refuse it loudly.
	s.mux.HandleFunc("GET /api/devices/pair/poll", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Allow", http.MethodPost)
		s.writeError(w, http.StatusMethodNotAllowed, "Use POST with the secret in a JSON body")
	})

	// Feature 0 KyBackup & Restore Drills. Capsules carry site data and keys: admins only.
	// Method patterns: only the declared method reaches a handler. Export is a POST so the
	// CSRF check covers a download that carries the whole instance.
	// Routes that move, pin, disable or export the recovery trust root also need a recent
	// sign-in, so a stolen or long-lived session cannot redirect every future capsule.
	s.mux.HandleFunc("POST /api/backup/drill", s.tracked(s.requireAdmin(s.handleBackupDrill)))
	s.mux.HandleFunc("POST /api/backup/export-capsule", s.tracked(s.requireFreshAdmin(s.handleExportCapsule)))
	s.mux.HandleFunc("POST /api/backup/pair-remote", s.tracked(s.requireFreshAdmin(s.handlePairRemoteRecovery)))
	s.mux.HandleFunc("POST /api/backup/deposit", s.tracked(s.requireFreshAdmin(s.handleRunBackup)))
	s.mux.HandleFunc("DELETE /api/backup/pairing", s.tracked(s.requireFreshAdmin(s.handleUnpair)))
	s.mux.HandleFunc("POST /api/backup/pin-key", s.tracked(s.requireFreshAdmin(s.handlePinKey)))
	s.mux.HandleFunc("PUT /api/backup/schedule", s.requireFreshAdmin(s.handleSetSchedule))
	s.mux.HandleFunc("GET /api/backup/status", s.requireAdmin(s.handleBackupStatus))
	s.mux.HandleFunc("GET /api/admin/network-check", s.requireAdmin(s.handleNetworkCheck))
	s.mux.HandleFunc("GET /api/admin/scim/users", s.requireAdmin(s.handleSCIMUsers))

	// Console.
	s.mux.HandleFunc("GET /api/admin/health", s.requireAdmin(s.handleHealth))
	s.mux.HandleFunc("GET /api/admin/kypost", s.requireAdmin(s.handlePairStatus(s.kypost)))
	s.mux.HandleFunc("GET /api/admin/kycalendar", s.requireAdmin(s.handlePairStatus(s.kycal)))
	s.mux.HandleFunc("GET /api/admin/audit", s.requireAdmin(s.handleAudit))

	// Native Bot & Agent accounts.
	s.mux.HandleFunc("GET /api/admin/agents", s.requireAdmin(s.handleAgents))
	s.mux.HandleFunc("GET /api/admin/agents/skill", s.requireAdmin(s.handleAgentSkill))
	s.mux.HandleFunc("POST /api/admin/agents", s.tracked(s.requireFreshAdmin(s.handleAgentCreate)))
	s.mux.HandleFunc("POST /api/admin/agents/{id}/rotate", s.tracked(s.requireFreshAdmin(s.handleAgentRotate)))
	// Revoke cuts access immediately in one click.
	s.mux.HandleFunc("POST /api/admin/agents/{id}/revoke", s.tracked(s.requireAdmin(s.handleAgentRevoke)))
	s.mux.HandleFunc("DELETE /api/admin/agents/{id}", s.tracked(s.requireFreshAdmin(s.handleAgentDelete)))

	// Settings & Theme. The read endpoint tiers its own payload by role.
	s.mux.HandleFunc("/api/settings", s.handleGetSettings)
	s.mux.HandleFunc("GET /livez", s.handleLivez)
	s.mux.HandleFunc("GET /readyz", s.handleReadyz)
	s.mux.HandleFunc("/api/settings/theme", s.requireAdmin(s.handleSetTheme))

	// Branding. Any admin reads it; changes need a recent sign-in, run detached and are audited.
	s.mux.HandleFunc("GET /api/admin/branding", s.requireAdmin(s.handleBranding))
	s.mux.HandleFunc("PUT /api/admin/branding/name", s.tracked(s.requireFreshAdmin(s.handleBrandName)))
	s.mux.HandleFunc("PUT /api/admin/branding/logo", s.tracked(s.requireFreshAdmin(s.handleBrandLogo)))
	s.mux.HandleFunc("DELETE /api/admin/branding/logo", s.tracked(s.requireFreshAdmin(s.handleBrandLogoReset)))

	// Native KyMessages v1 Chat & Real-Time API
	s.mux.HandleFunc("GET /api/v1/bootstrap", s.requireAuthenticated(s.handleChatBootstrap))
	s.mux.HandleFunc("GET /api/v1/suite/apps", s.requireAuthenticated(s.handleSuiteApps))
	s.mux.HandleFunc("GET /api/v1/users", s.requireAuthenticated(s.handleChatListUsers))
	s.mux.HandleFunc("GET /api/v1/rooms", s.requireAuthenticated(s.handleChatListRooms))
	s.mux.HandleFunc("POST /api/v1/rooms", s.requireAuthenticated(s.handleChatCreateRoom))
	s.mux.HandleFunc("GET /api/v1/rooms/{id}", s.requireAuthenticated(s.handleChatGetRoom))
	s.mux.HandleFunc("PATCH /api/v1/rooms/{id}", s.requireAuthenticated(s.handleChatUpdateRoom))
	s.mux.HandleFunc("POST /api/v1/rooms/{id}/members", s.requireAuthenticated(s.handleChatAddMember))
	s.mux.HandleFunc("DELETE /api/v1/rooms/{id}/members/{uid}", s.requireAuthenticated(s.handleChatRemoveMember))
	s.mux.HandleFunc("GET /api/v1/rooms/{id}/messages", s.requireAuthenticated(s.handleChatListMessages))
	s.mux.HandleFunc("POST /api/v1/messages/state", s.requireAuthenticated(s.handleChatMessageStates))
	s.mux.HandleFunc("POST /api/v1/rooms/{id}/messages", s.requireAuthenticated(s.handleChatSendMessage))
	s.mux.HandleFunc("POST /api/v1/rooms/{id}/attachments", s.requireAuthenticated(s.handleChatUploadAttachment))
	s.mux.HandleFunc("GET /api/v1/rooms/{id}/attachments", s.requireAuthenticated(s.handleChatListStagedAttachments))
	s.mux.HandleFunc("GET /api/v1/attachments/{id}", s.requireAuthenticated(s.handleChatDownloadAttachment))
	s.mux.HandleFunc("DELETE /api/v1/attachments/{id}", s.requireAuthenticated(s.handleChatDeleteAttachment))
	s.mux.HandleFunc("GET /api/v1/rooms/{id}/messages/{mid}", s.requireAuthenticated(s.handleChatGetMessage))
	s.mux.HandleFunc("PATCH /api/v1/rooms/{id}/messages/{mid}", s.requireAuthenticated(s.handleChatEditMessage))
	s.mux.HandleFunc("DELETE /api/v1/rooms/{id}/messages/{mid}", s.requireAuthenticated(s.handleChatDeleteMessage))
	s.mux.HandleFunc("PUT /api/v1/rooms/{id}/messages/{mid}/reactions/{emoji}", s.requireAuthenticated(s.handleChatAddReaction))
	s.mux.HandleFunc("DELETE /api/v1/rooms/{id}/messages/{mid}/reactions/{emoji}", s.requireAuthenticated(s.handleChatRemoveReaction))
	s.mux.HandleFunc("POST /api/v1/rooms/{id}/read", s.requireAuthenticated(s.handleChatMarkRead))
	s.mux.HandleFunc("PUT /api/v1/rooms/{id}/notifications", s.requireAuthenticated(s.handleUpdateRoomNotifications))
	s.mux.HandleFunc("GET /api/v1/push/subscriptions", s.requireAuthenticated(s.handleListPushSubscriptions))
	s.mux.HandleFunc("POST /api/v1/push/subscriptions", s.requireAuthenticated(s.handleRegisterPushSubscription))
	s.mux.HandleFunc("DELETE /api/v1/push/subscriptions", s.requireAuthenticated(s.handleDeletePushSubscription))
	s.mux.HandleFunc("PUT /api/v1/push/native", s.requireAuthenticated(s.handlePutNativePush))
	s.mux.HandleFunc("DELETE /api/v1/push/native", s.requireAuthenticated(s.handleDeleteNativePush))
	// Ringing: not under /calls/, so any pod serves them from the database.
	s.mux.HandleFunc("POST /api/v1/wakes/{w}/claim", s.handleClaimWake)
	s.mux.HandleFunc("POST /api/v1/rings/{ring_id}/decline", s.handleDeclineRing)
	s.mux.HandleFunc("POST /api/v1/keys/upload", s.handleE2EEUpload)
	s.mux.HandleFunc("POST /api/v1/keys/query", s.handleE2EEQuery)
	s.mux.HandleFunc("POST /api/v1/keys/claim", s.handleE2EEClaim)
	s.mux.HandleFunc("DELETE /api/v1/keys/devices/{id}", s.handleE2EEDeleteDevice)
	s.mux.HandleFunc("POST /api/v1/keys/devices/{id}/signature", s.handleE2EESignDevice)
	s.mux.HandleFunc("PUT /api/v1/keys/devices/list", s.handleE2EEPutDeviceList)
	s.mux.HandleFunc("PUT /api/v1/keys/bots/{id}/devices", s.handleE2EEPutBotDevices)
	s.mux.HandleFunc("GET /api/v1/bots", s.handleOwnBots)
	s.mux.HandleFunc("POST /api/v1/keys/devices/list/reserve", s.handleE2EEReserveDeviceList)
	s.mux.HandleFunc("GET /api/v1/keys/master", s.requireAuthenticated(s.handleE2EEGetMaster))
	s.mux.HandleFunc("PUT /api/v1/keys/master", s.handleE2EEPutMaster)
	s.mux.HandleFunc("PUT /api/v1/keys/pins", s.handleE2EEPutPins)
	s.mux.HandleFunc("GET /api/v1/keys/backup", s.requireAuthenticated(s.handleE2EEGetBackup))
	s.mux.HandleFunc("PUT /api/v1/keys/backup", s.handleE2EEPutBackup)
	s.mux.HandleFunc("DELETE /api/v1/keys/backup", s.handleE2EEDeleteBackup)
	s.mux.HandleFunc("POST /api/v1/keys/pairings", s.handleE2EEPairingStart)
	s.mux.HandleFunc("GET /api/v1/keys/pairings/{id}", s.handleE2EEPairingGet)
	s.mux.HandleFunc("DELETE /api/v1/keys/pairings/{id}", s.handleE2EEPairingDelete)
	s.mux.HandleFunc("POST /api/v1/keys/pairings/{id}/join", s.handleE2EEPairingJoin)
	s.mux.HandleFunc("PUT /api/v1/keys/pairings/{id}/sealed", s.handleE2EEPairingSeal)
	s.mux.HandleFunc("POST /api/v1/keys/pairings/{id}/consume", s.handleE2EEPairingConsume)
	s.mux.HandleFunc("PUT /api/v1/to-device", s.handleE2EESendToDevice)
	s.mux.HandleFunc("GET /api/v1/to-device", s.handleE2EEToDevice)
	s.mux.HandleFunc("POST /api/v1/to-device/ack", s.handleE2EEAck)
	s.mux.HandleFunc("POST /api/v1/webhooks/in/{id}", s.handleChatIncomingWebhook)
	s.mux.HandleFunc("GET /api/v1/ws", s.handleChatWS)
	if s.config.Tenancy.IsMultiTenant() {
		s.mux.HandleFunc("GET /api/v1/rooms/{id}/calls/ws", s.handleChatWS)
		s.mux.HandleFunc("GET /api/v1/rooms/{id}/calls/guest/{token}/ws", s.handleGuestMeetWS)
		s.mux.HandleFunc("POST /api/v1/rooms/{id}/calls/guest/{token}/join", s.handleGuestCallJoin)
		s.mux.HandleFunc("POST /api/v1/rooms/{id}/calls/guest/{token}/leave", s.handleGuestCallLeave)
	}

	// Hybrid P2P-first / LiveKit SFU Calling & Meeting Waiting Rooms
	s.mux.HandleFunc("GET /api/v1/rooms/{id}/calls/state", s.requireAuthenticated(s.handleCallState))
	s.mux.HandleFunc("POST /api/v1/rooms/{id}/calls/join", s.requireAuthenticated(s.handleCallJoin))
	s.mux.HandleFunc("POST /api/v1/rooms/{id}/calls/leave", s.requireAuthenticated(s.handleCallLeave))
	s.mux.HandleFunc("POST /api/v1/rooms/{id}/calls/escalate", s.requireAuthenticated(s.handleCallEscalate))
	s.mux.HandleFunc("GET /api/v1/rooms/{id}/lobby", s.requireAuthenticated(s.handleRoomLobbyList))
	s.mux.HandleFunc("POST /api/v1/rooms/{id}/lobby/{gid}/admit", s.requireAuthenticated(s.handleRoomLobbyAdmit))
	s.mux.HandleFunc("POST /api/v1/rooms/{id}/lobby/{gid}/deny", s.requireAuthenticated(s.handleRoomLobbyDeny))
	s.mux.HandleFunc("POST /api/v1/rooms/{id}/meeting/guest-link", s.requireAuthenticated(s.handleCreateRoomGuestLink))
	s.mux.HandleFunc("DELETE /api/v1/rooms/{id}/meeting/guest-link", s.requireAuthenticated(s.handleRevokeAllRoomGuestLinks))
	s.mux.HandleFunc("GET /api/v1/rooms/{id}/meeting/guest-links", s.requireAuthenticated(s.handleListRoomGuestLinks))
	s.mux.HandleFunc("DELETE /api/v1/rooms/{id}/meeting/guest-links/{key}", s.requireAuthenticated(s.handleRevokeRoomGuestLink))
	s.mux.HandleFunc("POST /api/v1/rooms/{id}/meeting/close", s.requireAuthenticated(s.handleCloseRoomMeeting))
	s.mux.HandleFunc("POST /api/v1/meetings", s.requireAuthenticated(s.handleCreateInstantMeeting))
	s.mux.HandleFunc("GET /api/admin/media-policy", s.requireAdmin(s.handleAdminGetMediaPolicy))
	s.mux.HandleFunc("PUT /api/admin/media-policy", s.tracked(s.requireAdmin(s.handleAdminUpdateMediaPolicy)))

	// KyCalendar signed meeting sync
	s.mux.HandleFunc("PUT /api/meetings/{id}", s.handleKyCalendarUpsertMeeting)
	s.mux.HandleFunc("POST /api/suite/chat", s.handleSuiteChat)
	if s.config.Tenancy.IsMultiTenant() && len(s.config.RTC.CallServers) > 0 {
		s.mux.HandleFunc("POST /api/call-servers/test", s.requireCallTester(s.handleCallServerTest))
		s.mux.HandleFunc("POST /api/call-servers/test/passed", s.requireCallTester(s.handleCallServerTestPassed))
	}
	s.mux.HandleFunc("POST /api/suite/presence/lookup", s.handlePresenceLookup)
	s.mux.HandleFunc("POST /api/suite/presence/out-of-office", s.handlePresenceOOO)
	s.mux.HandleFunc("POST /api/suite/presence/calendar", s.handlePresenceCalendar)
	s.mux.HandleFunc("POST /api/suite/presence/me", s.handlePresenceMe)
	s.mux.HandleFunc("DELETE /api/meetings/{id}", s.handleKyCalendarCloseMeeting)

	// Confined external guest waiting room & meeting endpoints
	s.mux.HandleFunc("GET /api/meet/{token}", s.handleGuestMeetInfo)
	s.mux.HandleFunc("POST /api/meet/{token}/knock", s.handleGuestMeetKnock)
	s.mux.HandleFunc("GET /api/meet/{token}/ws", s.handleGuestMeetWS)
	s.mux.HandleFunc("POST /api/meet/{token}/call/join", s.handleGuestCallJoin)
	s.mux.HandleFunc("POST /api/meet/{token}/call/leave", s.handleGuestCallLeave)
	s.mux.HandleFunc("GET /api/meet/{token}/messages", s.handleGuestListMessages)
	s.mux.HandleFunc("POST /api/meet/{token}/messages", s.handleGuestSendMessage)

	// SCIM 2.0 routes (disabled in multi-tenant mode; provisioning arrives via signed KyIdentity webhooks).
	if !s.config.Tenancy.IsMultiTenant() {
		s.scim.RegisterRoutes(s.mux.ServeMux)
	}

	// Unmatched API paths fail instead of falling through to the SPA's 200: a webhook sender
	// on a retired or mistyped route must see an error and retry, never a false acknowledgement.
	s.mux.HandleFunc("/api/", func(w http.ResponseWriter, r *http.Request) {
		s.writeError(w, http.StatusNotFound, "Unknown API endpoint")
	})

	// Embedded React PWA Frontend. /app-icon.png is the admin's logo when one is set; public.
	static := web.Handler()
	s.mux.HandleFunc("GET /app-icon.png", s.appIcon(static))
	s.mux.Handle("/", static)
}

// stepUpWindow is how recent a sign-in must be for requireFreshAdmin. Signing in again is the
// step-up: it repeats the password and TOTP, or the suite login, the session was issued on.
const stepUpWindow = 10 * time.Minute

// reauthURL forces a KyIdentity credential prompt (prompt=login, max_age=0) for step-up.
const reauthURL = "/api/sso/kyidentity/login?fresh=1"

// requireAdmin rejects requests without a valid session, or with a non-admin one.
func (s *Server) requireAdmin(h http.HandlerFunc) http.HandlerFunc { return s.admin(h, false) }

// requireFreshAdmin is requireAdmin with step-up: the session must be younger than stepUpWindow.
func (s *Server) requireFreshAdmin(h http.HandlerFunc) http.HandlerFunc { return s.admin(h, true) }

type authContextKey struct{}

type authContext struct {
	user          *store.User
	sess          *store.Session
	tenantID      string
	tenantChecked bool
}

func (s *Server) withAuthContext(r *http.Request, user *store.User, sess *store.Session) *http.Request {
	ac := &authContext{user: user, sess: sess}
	if !s.config.Tenancy.IsMultiTenant() {
		ac.tenantID = store.DefaultTenantID
		ac.tenantChecked = true
	} else if orgID := strings.TrimSpace(user.OrgID); orgID != "" {
		// AuthenticateRequest already verified tenantActive for non-empty user.OrgID, or for an
		// export-only session that its org is open for export.
		ac.tenantID = orgID
		ac.tenantChecked = true
	}
	return r.WithContext(context.WithValue(r.Context(), authContextKey{}, ac))
}

func authContextFromRequest(r *http.Request) *authContext {
	ac, _ := r.Context().Value(authContextKey{}).(*authContext)
	return ac
}

func (s *Server) admin(h http.HandlerFunc, fresh bool) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		user, sess, err := s.sessions.AuthenticateRequest(r)
		if err != nil {
			s.writeAuthError(w, err)
			return
		}
		// A customer org's account never administers the install, whatever its stored role.
		if user.Role != "admin" || (user.OrgID != "" && !s.config.Tenancy.MayAdminister(user.OrgID)) {
			s.writeError(w, http.StatusForbidden, "Administrator role required")
			return
		}
		if user.OrgID != "" {
			active, err := s.isTenantActive(r.Context(), user.OrgID)
			if err != nil {
				s.writeUnavailable(w, err)
				return
			}
			if !active {
				s.writeOrgInactive(w)
				return
			}
		}
		if fresh && s.now().Sub(sess.CreatedAt) > stepUpWindow {
			s.writeStepUp(w, user)
			return
		}
		h(w, s.withAuthContext(r, user, sess))
	}
}

// writeStepUp is the one refusal every step-up check sends.
func (s *Server) writeStepUp(w http.ResponseWriter, user *store.User) {
	body := map[string]string{"error": "Confirm it's you: this change needs a sign-in from the last 10 minutes", "code": "reauthentication_required"}
	if user.SSOProvider == "kyidentity" {
		// A plain SSO login may silently reuse the IdP session; this one forces credentials.
		body["reauth_url"] = reauthURL
	}
	s.writeJSON(w, http.StatusForbidden, body)
}

// pauseUser ends the calls and sockets of a person who is store.UserPaused. It reads the status
// itself, so a late or repeated notice does nothing to someone who is active again.
func (s *Server) pauseUser(ctx context.Context, userID string) error {
	user, err := s.store.Users().GetUserByID(ctx, userID)
	if errors.Is(err, store.ErrNotFound) {
		return nil
	}
	if err != nil || user.Status != store.UserPaused {
		return err
	}
	return s.pauseLive(ctx, userID)
}

// writeOrgInactive refuses an account whose org is not serving, or that is store.UserPaused. The
// code tells clients to keep the session and their local data: the same session works again once
// the org, or the person, is active.
func (s *Server) writeOrgInactive(w http.ResponseWriter) {
	s.writeJSON(w, http.StatusForbidden, map[string]string{"error": "Organization is suspended or inactive", "code": "org_not_active"})
}

// writeAuthError is the refusal for a failed AuthenticateRequest. Clients act on these answers:
// the apps delete local data (encryption keys, decrypted stores) on 401 session_revoked, and the
// hosted Android app drops its cached key on any other 401. So session_revoked is sent only for a
// revocation record really read or written (store.ErrSessionRevoked), 401 only for no valid
// credential (auth.SignedOut), and every store failure is 503 (writeUnavailable).
func (s *Server) writeAuthError(w http.ResponseWriter, err error) {
	switch {
	case errors.Is(err, auth.ErrPasswordChangeRequired):
		s.writeJSON(w, http.StatusForbidden, map[string]string{"error": "Change your password before continuing", "code": "password_change_required"})
	case errors.Is(err, auth.ErrOrgInactive):
		s.writeOrgInactive(w)
	case errors.Is(err, auth.ErrExportOnly):
		s.writeJSON(w, http.StatusForbidden, map[string]string{"error": "This sign-in can only export your data", "code": "export_only"})
	case errors.Is(err, store.ErrSessionRevoked):
		s.writeJSON(w, http.StatusUnauthorized, map[string]string{"error": "Session revoked", "code": "session_revoked"})
	case errors.Is(err, store.ErrSessionExpired):
		s.writeJSON(w, http.StatusUnauthorized, map[string]string{"error": "Session expired", "code": "session_expired"})
	case errors.Is(err, store.ErrAgentTokenExpired):
		s.writeJSON(w, http.StatusUnauthorized, map[string]string{"error": "Bot token expired; renew it in Bots & Agents", "code": "token_expired"})
	case auth.SignedOut(err):
		s.writeError(w, http.StatusUnauthorized, "Authentication required")
	default:
		s.writeUnavailable(w, err)
	}
}

// definiteAuthAnswer reports whether an AuthenticateRequest error is an answer about the
// credential (signed out, password change required, org inactive, export only) rather than the store failing.
func definiteAuthAnswer(err error) bool {
	return auth.SignedOut(err) || errors.Is(err, auth.ErrPasswordChangeRequired) || errors.Is(err, auth.ErrOrgInactive) || errors.Is(err, auth.ErrExportOnly)
}

// writeUnavailable answers a request the store could not serve: 503, never 401, so a browser
// keeps its session and a client its credentials and keys. The cause is logged, never sent.
func (s *Server) writeUnavailable(w http.ResponseWriter, err error) {
	log.Printf("[API] store unavailable: %s", store.LogError(err))
	w.Header().Set("Retry-After", "5")
	s.writeJSON(w, http.StatusServiceUnavailable, map[string]string{"error": s.config.Server.AppName + " is temporarily unavailable; try again", "code": "unavailable"})
}

func (s *Server) requireAuthenticated(h http.HandlerFunc) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		user, sess, err := s.sessions.AuthenticateRequest(r)
		if err != nil {
			s.writeAuthError(w, err)
			return
		}
		h(w, s.withAuthContext(r, user, sess))
	}
}

func (s *Server) parsedAppURL() *url.URL {
	if s.config.Server.AppURL == s.appURLRaw {
		return s.appURLParsed
	}
	u, err := url.Parse(s.config.Server.AppURL)
	if err != nil {
		return nil
	}
	return u
}

func (s *Server) isSameOrigin(origin string) bool {
	if origin == "" {
		return false
	}
	if s.config.Server.AppURL == s.appURLRaw && s.appOrigin != "" && origin == s.appOrigin {
		return true
	}
	return sameOriginParsed(origin, s.parsedAppURL())
}

func (s *Server) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("X-Content-Type-Options", "nosniff")
	w.Header().Set("X-Frame-Options", "DENY")
	w.Header().Set("Referrer-Policy", "strict-origin-when-cross-origin")
	w.Header().Set("Content-Security-Policy", s.cspHeader)
	if app := s.parsedAppURL(); s.config.Security.CookieSecure && app != nil && hostMatches(r.Host, app) {
		w.Header().Set("Strict-Transport-Security", "max-age=31536000; includeSubDomains")
	}

	origin := r.Header.Get("Origin")
	if origin != "" && s.isSameOrigin(origin) {
		w.Header().Set("Access-Control-Allow-Origin", origin)
		w.Header().Set("Access-Control-Allow-Credentials", "true")
		w.Header().Set("Vary", "Origin")
	}
	w.Header().Set("Access-Control-Allow-Methods", "GET, POST, PUT, PATCH, DELETE, OPTIONS")
	w.Header().Set("Access-Control-Allow-Headers", "Content-Type, Authorization, X-CSRF-Token, X-Guest-Session, Idempotency-Key, "+syncauth.HeaderSignature)

	if r.Method == http.MethodOptions {
		if origin != "" && !s.isSameOrigin(origin) {
			http.Error(w, "Origin not allowed", http.StatusForbidden)
			return
		}
		w.WriteHeader(http.StatusOK)
		return
	}

	// Multi mode: tenant routes fail closed once no replica has synced KyIdentity for a day.
	if strings.HasPrefix(r.URL.Path, "/api/") && !tenancyFreshnessExempt(r.URL.Path) && s.tenancyStale(r.Context()) {
		s.writeTenancyStale(w)
		return
	}

	// Routes that mint a session carry no CSRF token. Requiring a JSON body forces a CORS
	// preflight, which foreign origins fail, so a cross-site form cannot log a victim into
	// the attacker's account.
	if r.Method == http.MethodPost && mintsSession(r.URL.Path) && !jsonRequest(r) {
		s.writeError(w, http.StatusUnsupportedMediaType, "Content-Type must be application/json")
		return
	}
	guestCall := isUnsafeMethod(r.Method) && guestCallForm(r.URL.EscapedPath())
	if guestCall && origin != "" && !s.isSameOrigin(origin) {
		s.writeError(w, http.StatusForbidden, "Origin not allowed")
		return
	}
	if isUnsafeMethod(r.Method) && s.sessions.HasSessionCookie(r) && !csrfExempt(r.URL.Path) && !guestCall && !s.sessions.ValidateCSRF(r) {
		s.writeError(w, http.StatusForbidden, "Invalid CSRF token")
		return
	}
	if r.Body != nil && !(r.Method == http.MethodPost && isAttachmentUploadPath(r.URL.Path)) {
		r.Body = http.MaxBytesReader(w, r.Body, 1<<20)
	}

	// SCIM middleware (inbound SCIM is disabled in multi-tenant mode).
	if strings.HasPrefix(r.URL.Path, "/scim/v2") {
		if s.config.Tenancy.IsMultiTenant() {
			s.writeError(w, http.StatusNotFound, "SCIM is disabled in multi-tenant mode")
			return
		}
		s.scim.AuthMiddleware(s.mux).ServeHTTP(w, r)
		return
	}

	s.mux.ServeHTTP(w, r)
}

func decodeStrict(w http.ResponseWriter, r *http.Request, v any) bool {
	dec := json.NewDecoder(http.MaxBytesReader(w, r.Body, 4<<10))
	dec.DisallowUnknownFields()
	return dec.Decode(v) == nil && dec.Decode(&struct{}{}) == io.EOF
}

func isUnsafeMethod(method string) bool {
	return method != http.MethodGet && method != http.MethodHead && method != http.MethodOptions
}

func csrfExempt(path string) bool {
	return path == "/api/auth/login" ||
		path == signInRoutePath || path == ssoLoginPath ||
		path == ssoNativeStartPath || path == ssoNativeExchangePath ||
		strings.HasPrefix(path, "/api/auth/mfa/") ||
		path == "/api/sso/kyidentity/sync" ||
		path == "/api/sso/kyidentity/logout" ||
		strings.HasPrefix(path, "/api/v1/webhooks/in/") ||
		strings.HasPrefix(path, "/api/meetings/") ||
		strings.HasPrefix(path, "/api/suite/") ||
		strings.HasPrefix(path, "/api/meet/")
}

// guestCallForm reports whether path is a guest's call join or leave,
// /api/v1/rooms/{id}/calls/guest/{token}/{join|leave}. As under /api/meet/, the token in the path
// and the guest session are the proof; the account cookies of this browser count for nothing there.
// A path the router would clean into another one (an empty or dot ID) is none.
func guestCallForm(path string) bool {
	p := strings.Split(path, "/")
	if len(p) != 9 || !strings.HasPrefix(path, "/api/v1/rooms/") || p[5] != "calls" || p[6] != "guest" || (p[8] != "join" && p[8] != "leave") {
		return false
	}
	for _, id := range []string{p[4], p[7]} {
		if v, err := url.PathUnescape(id); err != nil || v == "" || v == "." || v == ".." {
			return false
		}
	}
	return true
}

func mintsSession(path string) bool {
	return path == "/api/auth/login" || strings.HasPrefix(path, "/api/auth/mfa/") || path == "/api/devices/pair/verify" || path == ssoNativeExchangePath
}

func jsonRequest(r *http.Request) bool {
	mediaType, _, err := mime.ParseMediaType(r.Header.Get("Content-Type"))
	return err == nil && mediaType == "application/json"
}

func sameOriginParsed(origin string, app *url.URL) bool {
	if app == nil || app.Scheme == "" || app.Host == "" {
		return false
	}
	o, err := url.Parse(origin)
	return err == nil && o.Scheme == app.Scheme && o.Host == app.Host
}

func sameOrigin(origin, appURL string) bool {
	a, err := url.Parse(appURL)
	if err != nil {
		return false
	}
	return sameOriginParsed(origin, a)
}

func (s *Server) writeJSON(w http.ResponseWriter, status int, data any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(data)
}

func (s *Server) writeError(w http.ResponseWriter, status int, message string) {
	s.writeJSON(w, status, map[string]string{"error": message})
}
