package api_test

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/Busnes-app/ky_server_base/internal/api"
	"github.com/Busnes-app/ky_server_base/internal/chat"
	"github.com/Busnes-app/ky_server_base/internal/config"
	"github.com/Busnes-app/ky_server_base/internal/crypto"
	"github.com/Busnes-app/ky_server_base/internal/store"
	"github.com/Busnes-app/ky_server_base/internal/testdb"
	"github.com/coder/websocket"
)

type perfCountingStore struct {
	store.Store
	sessions *perfCountingSessions
	chat     *perfCountingChat
	e2ee     *perfCountingE2EE
	bumpCnt  atomic.Int64
}

func (p *perfCountingStore) Sessions() store.SessionStore { return p.sessions }
func (p *perfCountingStore) Chat() store.ChatStore        { return p.chat }
func (p *perfCountingStore) E2EE() store.E2EEStore {
	if p.e2ee != nil {
		return p.e2ee
	}
	return p.Store.E2EE()
}
func (p *perfCountingStore) BumpAttempt(ctx context.Context, key string, window time.Duration) (int64, error) {
	p.bumpCnt.Add(1)
	return p.Store.BumpAttempt(ctx, key, window)
}

type perfCountingSessions struct {
	store.SessionStore
	getCalls       atomic.Int64
	getJoinedCalls atomic.Int64
	touchCalls     atomic.Int64
}

func (p *perfCountingSessions) GetSession(ctx context.Context, tokenHash string) (*store.Session, error) {
	p.getCalls.Add(1)
	return p.SessionStore.GetSession(ctx, tokenHash)
}

type sessionWithUserGetter interface {
	GetSessionWithUser(ctx context.Context, tokenHash string) (*store.Session, *store.User, error)
}

func (p *perfCountingSessions) GetSessionWithUser(ctx context.Context, tokenHash string) (*store.Session, *store.User, error) {
	p.getJoinedCalls.Add(1)
	return p.SessionStore.(sessionWithUserGetter).GetSessionWithUser(ctx, tokenHash)
}

func (p *perfCountingSessions) TouchSession(ctx context.Context, tokenHash string, expiresAt, activeAt time.Time) error {
	p.touchCalls.Add(1)
	return p.SessionStore.TouchSession(ctx, tokenHash, expiresAt, activeAt)
}

type perfCountingChat struct {
	store.ChatStore
	getTenantCalls       atomic.Int64
	pushTargetsCalls     atomic.Int64
	pushRecipientsCalls  atomic.Int64
	resolveDMPeerCalls   atomic.Int64
	listRoomMembersCalls atomic.Int64
	sharesRoomCalls      atomic.Int64
	sharesRoomBatchCalls atomic.Int64
}

func (p *perfCountingChat) SharesRoom(ctx context.Context, tenantID, a, b string) (bool, error) {
	p.sharesRoomCalls.Add(1)
	return p.ChatStore.SharesRoom(ctx, tenantID, a, b)
}

func (p *perfCountingChat) SharesRoomWithUsers(ctx context.Context, tenantID, userID string, otherUserIDs []string) (map[string]bool, error) {
	p.sharesRoomBatchCalls.Add(1)
	return p.ChatStore.SharesRoomWithUsers(ctx, tenantID, userID, otherUserIDs)
}

type perfCountingE2EE struct {
	store.E2EEStore
	getDeviceCalls  atomic.Int64
	getDevicesCalls atomic.Int64
}

func (p *perfCountingE2EE) GetDevice(ctx context.Context, userID, deviceID string) (*store.E2EEDevice, error) {
	p.getDeviceCalls.Add(1)
	return p.E2EEStore.GetDevice(ctx, userID, deviceID)
}

func (p *perfCountingE2EE) GetDevices(ctx context.Context, tenantID string, refs []store.E2EEDeviceRef) (map[store.E2EEDeviceRef]*store.E2EEDevice, error) {
	p.getDevicesCalls.Add(1)
	return p.E2EEStore.GetDevices(ctx, tenantID, refs)
}

func (p *perfCountingChat) GetTenant(ctx context.Context, tenantID string) (*store.Tenant, error) {
	p.getTenantCalls.Add(1)
	return p.ChatStore.GetTenant(ctx, tenantID)
}

func (p *perfCountingChat) ListRoomPushTargets(ctx context.Context, tenantID, roomID, excludeUserID string) (*store.RoomPushTargets, error) {
	p.pushTargetsCalls.Add(1)
	return p.ChatStore.ListRoomPushTargets(ctx, tenantID, roomID, excludeUserID)
}

func (p *perfCountingChat) ListPushRecipients(ctx context.Context, tenantID, roomID string, userIDs []string) ([]*store.PushSubscription, error) {
	p.pushRecipientsCalls.Add(1)
	return p.ChatStore.ListPushRecipients(ctx, tenantID, roomID, userIDs)
}

func (p *perfCountingChat) ResolveDMRoomPeerNames(ctx context.Context, tenantID, selfID string, roomIDs []string) (map[string]string, error) {
	p.resolveDMPeerCalls.Add(1)
	return p.ChatStore.ResolveDMRoomPeerNames(ctx, tenantID, selfID, roomIDs)
}

func (p *perfCountingChat) ListRoomMembers(ctx context.Context, tenantID, roomID string) ([]*store.RoomMember, error) {
	p.listRoomMembersCalls.Add(1)
	return p.ChatStore.ListRoomMembers(ctx, tenantID, roomID)
}

func TestSingleAuthPerRequestAndNoDBRateLimitForChatWrites(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	dbCfg := testdb.Config(t)
	rawSt := openTestStore(t, dbCfg)
	const orgID = "00000000-0000-4000-8000-0000000000f1"
	cfg := &config.Config{
		Server:   config.ServerConfig{AppName: "KyMessages", AppURL: "https://chat.example.com"},
		Database: config.DatabaseConfig{DataDir: t.TempDir()},
		Security: config.SecurityConfig{SessionTTL: 24 * time.Hour, SessionIdleTTL: 8 * time.Hour, SessionSecret: "0123456789abcdef0123456789abcdef", CookieSecure: true},
		Tenancy:  config.TenancyConfig{Mode: config.TenancyMulti, StaffOrgID: testStaffOrg},
	}
	if err := api.EnsureTenancyMode(ctx, rawSt, cfg.Tenancy); err != nil {
		t.Fatal(err)
	}
	admitOrg(t, rawSt, orgID)

	ps := &perfCountingSessions{SessionStore: rawSt.Sessions()}
	pc := &perfCountingChat{ChatStore: rawSt.Chat()}
	st := &perfCountingStore{Store: rawSt, sessions: ps, chat: pc}

	srv := api.NewServer(cfg, st)
	t.Cleanup(func() { srv.WaitDetached() })

	alice, _ := createOrgUser(t, rawSt, "usr_perf_a", "perfa", "user", orgID)
	bob, _ := createOrgUser(t, rawSt, "usr_perf_b", "perfb", "user", orgID)
	dm, _, err := rawSt.Chat().GetOrCreateDM(ctx, orgID, alice.ID, bob.ID)
	if err != nil {
		t.Fatal(err)
	}

	// Create a hosted web session with last_active_at set to now so TouchSession is throttled.
	rawTok := crypto.RandomHex(32)
	now := time.Now().UTC()
	if err := rawSt.Sessions().CreateSession(ctx, &store.Session{
		TokenHash:     crypto.SHA256Hex([]byte(rawTok)),
		UserID:        alice.ID,
		CreatedAt:     now,
		ExpiresAt:     now.Add(8 * time.Hour),
		HardExpiresAt: now.Add(24 * time.Hour),
		IdleTTL:       8 * time.Hour,
		LastActiveAt:  &now,
		SessionKind:   store.SessionKindWeb,
	}, ""); err != nil {
		t.Fatal(err)
	}

	// Confirm 0 push subscriptions exist before measuring the send path.
	if has, err := rawSt.Chat().HasPushSubscriptions(ctx); err != nil || has {
		t.Fatalf("HasPushSubscriptions = (%v, %v), want (false, nil)", has, err)
	}

	// Reset counters right before the measured request.
	ps.getCalls.Store(0)
	ps.getJoinedCalls.Store(0)
	ps.touchCalls.Store(0)
	pc.getTenantCalls.Store(0)
	pc.pushTargetsCalls.Store(0)
	pc.pushRecipientsCalls.Store(0)
	st.bumpCnt.Store(0)

	rec := doBearerJSON(t, srv, http.MethodPost, "/api/v1/rooms/"+dm.ID+"/messages", rawTok, map[string]any{
		"encoding": "e2ee_room_v1",
		"body":     testEnvelope("hello"),
	}, nil)
	if rec.Code != http.StatusCreated {
		t.Fatalf("send message = %d: %s", rec.Code, rec.Body.String())
	}

	// Wait for any async push task to settle.
	srv.WaitDetached()

	if got := ps.getJoinedCalls.Load(); got != 1 {
		t.Fatalf("GetSessionWithUser calls = %d, want 1 (single auth per request)", got)
	}
	if got := ps.getCalls.Load(); got != 0 {
		t.Fatalf("separate GetSession calls = %d, want 0", got)
	}
	if got := ps.touchCalls.Load(); got != 0 {
		t.Fatalf("TouchSession writes within 5m = %d, want 0", got)
	}
	if got := pc.getTenantCalls.Load(); got != 1 {
		t.Fatalf("GetTenant calls = %d, want 1 (reused from request context)", got)
	}
	if got := st.bumpCnt.Load(); got != 0 {
		t.Fatalf("DB BumpAttempt calls for chat-writes = %d, want 0 (in-memory per-replica)", got)
	}
	if got := pc.pushTargetsCalls.Load() + pc.pushRecipientsCalls.Load(); got != 0 {
		t.Fatalf("push recipient DB queries with 0 subs = %d, want 0", got)
	}
}

func TestMarkReadNoOpSkipsEventReadSyncAndBootstrapBatchesDMNames(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	rawSt := openTestStore(t, testdb.Config(t))
	pc := &perfCountingChat{ChatStore: rawSt.Chat()}
	st := &perfCountingStore{Store: rawSt, sessions: &perfCountingSessions{SessionStore: rawSt.Sessions()}, chat: pc}
	cfg := &config.Config{
		Server:   config.ServerConfig{AppName: "KyMessages", AppURL: "https://chat.example.com"},
		Database: config.DatabaseConfig{DataDir: t.TempDir()},
		Security: config.SecurityConfig{SessionTTL: time.Hour, SessionSecret: "0123456789abcdef0123456789abcdef"},
		Push:     config.PushConfig{Disabled: true},
	}
	srv := api.NewServer(cfg, st)
	t.Cleanup(func() { srv.WaitDetached() })

	alice, aliceTok := createChatTestUser(t, rawSt, "u_read_a", "reada", "user")
	bob, bobTok := createChatTestUser(t, rawSt, "u_read_b", "readb", "user")
	carol, _ := createChatTestUser(t, rawSt, "u_read_c", "readc", "user")
	dm1, _, err := rawSt.Chat().GetOrCreateDM(ctx, store.DefaultTenantID, alice.ID, bob.ID)
	if err != nil {
		t.Fatal(err)
	}
	dm2, _, err := rawSt.Chat().GetOrCreateDM(ctx, store.DefaultTenantID, alice.ID, carol.ID)
	if err != nil {
		t.Fatal(err)
	}

	// Send one message in dm1 so seq=1 exists.
	if rec := doBearerJSON(t, srv, http.MethodPost, "/api/v1/rooms/"+dm1.ID+"/messages", aliceTok, map[string]any{
		"encoding": "e2ee_room_v1",
		"body":     testEnvelope("ping"),
	}, nil); rec.Code != http.StatusCreated {
		t.Fatalf("send = %d: %s", rec.Code, rec.Body.String())
	}

	// Connect Bob over WebSocket and verify EventReadSync fires on advance (0->1) and NOT on repeat (1->1).
	ts := httptest.NewServer(srv)
	defer ts.Close()
	cfg.Server.AppURL = ts.URL

	wsURL := "ws" + strings.TrimPrefix(ts.URL, "http") + "/api/v1/ws"
	dialCtx, dialCancel := context.WithTimeout(ctx, 3*time.Second)
	defer dialCancel()
	bobWS, _, err := websocket.Dial(dialCtx, wsURL, &websocket.DialOptions{
		HTTPHeader: http.Header{"Authorization": {"Bearer " + bobTok}},
	})
	if err != nil {
		t.Fatalf("dial ws: %v", err)
	}
	defer bobWS.CloseNow()
	if ev := readWSEvent(t, bobWS); ev.Type != chat.EventHello {
		t.Fatalf("first event = %q, want hello", ev.Type)
	}

	// First read advances 0 -> 1: must publish EventReadSync.
	if rec := doBearerJSON(t, srv, http.MethodPost, "/api/v1/rooms/"+dm1.ID+"/read", bobTok, map[string]any{"seq": 1}, nil); rec.Code != http.StatusOK {
		t.Fatalf("read 1 = %d", rec.Code)
	}
	if ev := readWSEvent(t, bobWS); ev.Type != chat.EventReadSync {
		t.Fatalf("after advancing read got %q, want read.sync", ev.Type)
	}

	// Second read at same seq=1 is a no-op: must NOT publish EventReadSync.
	if rec := doBearerJSON(t, srv, http.MethodPost, "/api/v1/rooms/"+dm1.ID+"/read", bobTok, map[string]any{"seq": 1}, nil); rec.Code != http.StatusOK {
		t.Fatalf("read 2 = %d", rec.Code)
	}
	// Send a sentinel message to prove no EventReadSync arrived before it.
	if rec := doBearerJSON(t, srv, http.MethodPost, "/api/v1/rooms/"+dm1.ID+"/messages", aliceTok, map[string]any{
		"encoding": "e2ee_room_v1",
		"body":     testEnvelope("after-noop-read"),
	}, nil); rec.Code != http.StatusCreated {
		t.Fatalf("sentinel send = %d", rec.Code)
	}
	if ev := readWSEvent(t, bobWS); ev.Type != chat.EventMessageNew {
		t.Fatalf("after no-op read got %q before sentinel message.new; want no read.sync", ev.Type)
	}

	// Bootstrap resolves both DM names in 1 batched call and 0 per-room ListRoomMembers calls.
	pc.resolveDMPeerCalls.Store(0)
	pc.listRoomMembersCalls.Store(0)
	rec := doBearerJSON(t, srv, http.MethodGet, "/api/v1/bootstrap", aliceTok, nil, nil)
	if rec.Code != http.StatusOK {
		t.Fatalf("bootstrap = %d: %s", rec.Code, rec.Body.String())
	}
	if got := pc.resolveDMPeerCalls.Load(); got != 1 {
		t.Fatalf("ResolveDMRoomPeerNames calls = %d, want 1", got)
	}
	if got := pc.listRoomMembersCalls.Load(); got != 0 {
		t.Fatalf("per-DM ListRoomMembers calls = %d, want 0", got)
	}
	var boot struct {
		Rooms []store.RoomSummary `json:"rooms"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &boot); err != nil {
		t.Fatal(err)
	}
	byID := map[string]string{}
	for _, rm := range boot.Rooms {
		byID[rm.ID] = rm.Name
	}
	if byID[dm1.ID] == "" || byID[dm2.ID] == "" {
		t.Fatalf("DM room names not resolved in bootstrap: %+v", byID)
	}
}

func TestE2EESendToDeviceAndClaimBatchedQueries(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	rawSt := openTestStore(t, testdb.Config(t))
	const orgA = "00000000-0000-4000-8000-0000000000e1"
	const orgB = "00000000-0000-4000-8000-0000000000e2"
	cfg := &config.Config{
		Server:   config.ServerConfig{AppName: "KyMessages", AppURL: "https://chat.example.com"},
		Database: config.DatabaseConfig{DataDir: t.TempDir()},
		Security: config.SecurityConfig{SessionTTL: 24 * time.Hour, SessionIdleTTL: 8 * time.Hour, SessionSecret: "0123456789abcdef0123456789abcdef", CookieSecure: true},
		Tenancy:  config.TenancyConfig{Mode: config.TenancyMulti, StaffOrgID: testStaffOrg},
		Push:     config.PushConfig{Disabled: true},
	}
	if err := api.EnsureTenancyMode(ctx, rawSt, cfg.Tenancy); err != nil {
		t.Fatal(err)
	}
	admitOrg(t, rawSt, orgA)
	admitOrg(t, rawSt, orgB)

	pc := &perfCountingChat{ChatStore: rawSt.Chat()}
	pe := &perfCountingE2EE{E2EEStore: rawSt.E2EE()}
	st := &perfCountingStore{Store: rawSt, sessions: &perfCountingSessions{SessionStore: rawSt.Sessions()}, chat: pc, e2ee: pe}
	srv := api.NewServer(cfg, st)
	t.Cleanup(func() { srv.WaitDetached() })

	alice, aliceTok := createOrgUser(t, rawSt, "u_be_alice", "bealice", "user", orgA)
	bob, bobTok := createOrgUser(t, rawSt, "u_be_bob", "bebob", "user", orgA)
	carol, carolTok := createOrgUser(t, rawSt, "u_be_carol", "becarol", "user", orgA)
	outsider, outsiderTok := createOrgUser(t, rawSt, "u_be_out", "beout", "user", orgA)
	foreign, foreignTok := createOrgUser(t, rawSt, "u_be_for", "befor", "user", orgB)

	shareRoom(t, rawSt, orgA, alice.ID, bob.ID, carol.ID)

	regDev := func(uid, devID, tok string) *testDevice {
		t.Helper()
		d := newTestDevice(t, uid, devID)
		rec := doBearerJSON(t, srv, http.MethodPost, "/api/v1/keys/upload", tok, map[string]any{
			"device_id":     d.id,
			"device_keys":   d.keys(),
			"one_time_keys": []map[string]string{d.otk("OTK001"), d.otk("OTK002")},
			"fallback_key":  d.otk("FB0001"),
		}, nil)
		if rec.Code != http.StatusOK {
			t.Fatalf("upload %s/%s = %d %s", uid, devID, rec.Code, rec.Body.String())
		}
		return d
	}
	devA := regDev(alice.ID, "DEV_ALICE_01", aliceTok)
	devB1 := regDev(bob.ID, "DEV_BOB_0001", bobTok)
	devB2 := regDev(bob.ID, "DEV_BOB_0002", bobTok)
	devC1 := regDev(carol.ID, "DEV_CAROL_01", carolTok)
	devOut := regDev(outsider.ID, "DEV_OUT_0001", outsiderTok)
	devFor := regDev(foreign.ID, "DEV_FOR_0001", foreignTok)

	aliceID := newIdentity(t, orgA, alice.ID)
	if rec := doBearerJSON(t, srv, http.MethodPut, "/api/v1/keys/master", aliceTok, aliceID.put(t, 0), nil); rec.Code != http.StatusOK {
		t.Fatalf("master = %d %s", rec.Code, rec.Body.String())
	}
	aliceID.listDevices(t, srv, aliceTok, 1, devA.id)

	// 1. Batched PUT /api/v1/to-device across 3 devices of 2 colleagues: 1 GetDevices + 1 SharesRoomWithUsers.
	pe.getDeviceCalls.Store(0)
	pe.getDevicesCalls.Store(0)
	pc.sharesRoomCalls.Store(0)
	pc.sharesRoomBatchCalls.Store(0)

	rec := doBearerJSON(t, srv, http.MethodPut, "/api/v1/to-device", aliceTok, map[string]any{
		"device_id": devA.id,
		"messages": []map[string]string{
			{"user_id": bob.ID, "device_id": devB1.id, "type": "olm.v1", "content": "msg-b1"},
			{"user_id": bob.ID, "device_id": devB2.id, "type": "olm.v1", "content": "msg-b2"},
			{"user_id": carol.ID, "device_id": devC1.id, "type": "olm.v1", "content": "msg-c1"},
		},
	}, nil)
	if rec.Code != http.StatusOK {
		t.Fatalf("to-device = %d %s", rec.Code, rec.Body.String())
	}
	if got := pe.getDeviceCalls.Load(); got != 1 {
		t.Fatalf("to-device GetDevice calls = %d, want 1 (sender only)", got)
	}
	if got := pe.getDevicesCalls.Load(); got != 1 {
		t.Fatalf("to-device GetDevices calls = %d, want 1", got)
	}
	if got := pc.sharesRoomCalls.Load(); got != 0 {
		t.Fatalf("to-device per-user SharesRoom calls = %d, want 0", got)
	}
	if got := pc.sharesRoomBatchCalls.Load(); got != 1 {
		t.Fatalf("to-device SharesRoomWithUsers calls = %d, want 1", got)
	}

	// Non-shared colleague still refused with 403 no_shared_room, cross-tenant with 404.
	if rec := doBearerJSON(t, srv, http.MethodPut, "/api/v1/to-device", aliceTok, map[string]any{
		"device_id": devA.id,
		"messages": []map[string]string{
			{"user_id": bob.ID, "device_id": devB1.id, "type": "olm.v1", "content": "should-not-deliver"},
			{"user_id": outsider.ID, "device_id": devOut.id, "type": "olm.v1", "content": "no-room"},
		},
	}, nil); rec.Code != http.StatusForbidden || !strings.Contains(rec.Body.String(), "no_shared_room") {
		t.Fatalf("non-shared recipient = %d %s, want 403 no_shared_room", rec.Code, rec.Body.String())
	}
	if rec := doBearerJSON(t, srv, http.MethodPut, "/api/v1/to-device", aliceTok, map[string]any{
		"device_id": devA.id,
		"messages": []map[string]string{
			{"user_id": foreign.ID, "device_id": devFor.id, "type": "olm.v1", "content": "cross-org"},
		},
	}, nil); rec.Code != http.StatusNotFound {
		t.Fatalf("cross-tenant recipient = %d %s, want 404", rec.Code, rec.Body.String())
	}

	// 2. Batched POST /api/v1/keys/claim: 0 GetDevice, 1 GetDevices, 0 SharesRoom, 1 SharesRoomWithUsers.
	pe.getDeviceCalls.Store(0)
	pe.getDevicesCalls.Store(0)
	pc.sharesRoomCalls.Store(0)
	pc.sharesRoomBatchCalls.Store(0)

	rec = doBearerJSON(t, srv, http.MethodPost, "/api/v1/keys/claim", aliceTok, map[string]any{
		"devices": []map[string]string{
			{"user_id": bob.ID, "device_id": devB1.id},
			{"user_id": bob.ID, "device_id": devB1.id}, // duplicate must yield 1 key
			{"user_id": bob.ID, "device_id": devB2.id},
			{"user_id": carol.ID, "device_id": devC1.id},
			{"user_id": outsider.ID, "device_id": devOut.id}, // no shared room -> omitted
			{"user_id": foreign.ID, "device_id": devFor.id},  // other org -> omitted
		},
	}, nil)
	if rec.Code != http.StatusOK {
		t.Fatalf("claim = %d %s", rec.Code, rec.Body.String())
	}
	var claimedResp struct {
		Keys []struct {
			UserID   string `json:"user_id"`
			DeviceID string `json:"device_id"`
		} `json:"keys"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &claimedResp); err != nil {
		t.Fatal(err)
	}
	if len(claimedResp.Keys) != 3 {
		t.Fatalf("claimed keys = %+v, want 3 (B1, B2, C1)", claimedResp.Keys)
	}
	if got := pe.getDeviceCalls.Load(); got != 0 {
		t.Fatalf("claim GetDevice calls = %d, want 0", got)
	}
	if got := pe.getDevicesCalls.Load(); got != 1 {
		t.Fatalf("claim GetDevices calls = %d, want 1", got)
	}
	if got := pc.sharesRoomCalls.Load(); got != 0 {
		t.Fatalf("claim per-user SharesRoom calls = %d, want 0", got)
	}
	if got := pc.sharesRoomBatchCalls.Load(); got != 1 {
		t.Fatalf("claim SharesRoomWithUsers calls = %d, want 1", got)
	}
}

func TestBootstrapActiveCallRoomIDs(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	rawSt := openTestStore(t, testdb.Config(t))
	cfg := &config.Config{
		Server:   config.ServerConfig{AppName: "KyMessages", AppURL: "https://chat.example.com"},
		Database: config.DatabaseConfig{DataDir: t.TempDir()},
		Security: config.SecurityConfig{SessionTTL: time.Hour, SessionSecret: "0123456789abcdef0123456789abcdef"},
		Push:     config.PushConfig{Disabled: true},
	}
	srv := api.NewServer(cfg, rawSt)
	t.Cleanup(func() { srv.WaitDetached() })

	alice, aliceTok := createChatTestUser(t, rawSt, "u_boot_call", "bootcall", "user")
	rActive := &store.Room{ID: "rm_boot_active", TenantID: store.DefaultTenantID, Kind: store.RoomKindChannel, Name: "Active", CreatedBy: alice.ID}
	rEnded := &store.Room{ID: "rm_boot_ended", TenantID: store.DefaultTenantID, Kind: store.RoomKindChannel, Name: "Ended", CreatedBy: alice.ID}
	rIdle := &store.Room{ID: "rm_boot_idle", TenantID: store.DefaultTenantID, Kind: store.RoomKindChannel, Name: "Idle", CreatedBy: alice.ID}
	for _, rm := range []*store.Room{rActive, rEnded, rIdle} {
		if err := rawSt.Chat().CreateRoom(ctx, rm, []string{alice.ID}); err != nil {
			t.Fatal(err)
		}
	}
	if err := rawSt.Chat().CreateCallSession(ctx, &store.CallSession{ID: "call_boot_1", TenantID: store.DefaultTenantID, RoomID: rActive.ID, StartedBy: alice.ID}); err != nil {
		t.Fatal(err)
	}
	if err := rawSt.Chat().CreateCallSession(ctx, &store.CallSession{ID: "call_boot_2", TenantID: store.DefaultTenantID, RoomID: rEnded.ID, StartedBy: alice.ID}); err != nil {
		t.Fatal(err)
	}
	if err := rawSt.Chat().EndCallSession(ctx, store.DefaultTenantID, "call_boot_2", time.Now().UnixMilli()); err != nil {
		t.Fatal(err)
	}

	readIDs := func() []string {
		t.Helper()
		rec := doBearerJSON(t, srv, http.MethodGet, "/api/v1/bootstrap", aliceTok, nil, nil)
		if rec.Code != http.StatusOK {
			t.Fatalf("bootstrap = %d: %s", rec.Code, rec.Body.String())
		}
		var boot struct {
			ActiveCallRoomIDs []string `json:"active_call_room_ids"`
		}
		if err := json.Unmarshal(rec.Body.Bytes(), &boot); err != nil {
			t.Fatal(err)
		}
		if boot.ActiveCallRoomIDs == nil {
			t.Fatalf("active_call_room_ids was null/absent: %s", rec.Body.String())
		}
		return boot.ActiveCallRoomIDs
	}

	if got := readIDs(); !slices.Equal(got, []string{rActive.ID}) {
		t.Fatalf("active_call_room_ids = %v, want [%s]", got, rActive.ID)
	}

	if err := rawSt.Chat().EndCallSession(ctx, store.DefaultTenantID, "call_boot_1", time.Now().UnixMilli()); err != nil {
		t.Fatal(err)
	}
	if got := readIDs(); len(got) != 0 {
		t.Fatalf("active_call_room_ids after end = %v, want []", got)
	}
}

func BenchmarkHandleChatMarkReadNoOp(b *testing.B) {
	ctx := context.Background()
	st, err := store.Open(ctx, config.DatabaseConfig{Driver: "sqlite", DSN: ":memory:"})
	if err != nil {
		b.Fatal(err)
	}
	b.Cleanup(func() { _ = st.Close() })
	cfg := &config.Config{
		Server:   config.ServerConfig{AppName: "KyMessages", AppURL: "https://chat.example.com"},
		Database: config.DatabaseConfig{DataDir: b.TempDir()},
		Security: config.SecurityConfig{SessionTTL: time.Hour, SessionSecret: "0123456789abcdef0123456789abcdef"},
		Push:     config.PushConfig{Disabled: true},
	}
	srv := api.NewServer(cfg, st)
	b.Cleanup(func() { srv.WaitDetached() })

	u := &store.User{ID: "u_bench", Username: "bench", Role: "user", Status: "active", SSOProvider: "kyidentity", SSOSubject: "bench-sub"}
	if err := st.Users().CreateUser(ctx, u); err != nil {
		b.Fatal(err)
	}
	rawTok := crypto.RandomHex(32)
	now := time.Now().UTC()
	if err := st.Sessions().CreateSession(ctx, &store.Session{
		TokenHash: crypto.SHA256Hex([]byte(rawTok)), UserID: u.ID, CreatedAt: now, ExpiresAt: now.Add(time.Hour),
	}, ""); err != nil {
		b.Fatal(err)
	}
	rm := &store.Room{ID: "rm_bench", TenantID: store.DefaultTenantID, Kind: store.RoomKindChannel, Name: "Bench", CreatedBy: u.ID}
	if err := st.Chat().CreateRoom(ctx, rm, []string{u.ID}); err != nil {
		b.Fatal(err)
	}
	if _, _, err := st.Chat().CreateMessage(ctx, store.CreateMessageParams{
		TenantID: store.DefaultTenantID, RoomID: rm.ID, SenderID: u.ID, SenderName: "Bench",
		Encoding: store.MessageEncodingE2EERoomV1, Body: testEnvelope("seed"),
	}); err != nil {
		b.Fatal(err)
	}

	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		req := httptest.NewRequest(http.MethodPost, "/api/v1/rooms/"+rm.ID+"/read", strings.NewReader(`{"seq":1}`))
		req.Header.Set("Authorization", "Bearer "+rawTok)
		req.Header.Set("Content-Type", "application/json")
		rec := httptest.NewRecorder()
		srv.ServeHTTP(rec, req)
		if rec.Code != http.StatusOK {
			b.Fatalf("mark read status = %d: %s", rec.Code, rec.Body.String())
		}
	}
}

func TestDroppedRemovalNotificationNeverLeaksMessageEndToEnd(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	st := openTestStore(t, testdb.Config(t))
	cfg := &config.Config{
		Server:   config.ServerConfig{AppName: "KyMessages", AppURL: "https://chat.example.com"},
		Database: config.DatabaseConfig{DataDir: t.TempDir()},
		Security: config.SecurityConfig{SessionTTL: time.Hour, SessionSecret: "0123456789abcdef0123456789abcdef"},
		Push:     config.PushConfig{Disabled: true},
	}
	srv := api.NewServer(cfg, st)
	t.Cleanup(func() { srv.CloseChat(); srv.WaitDetached() })

	alice, aliceTok := createChatTestUser(t, st, "u_drop_a", "dropa", "user")
	bob, bobTok := createChatTestUser(t, st, "u_drop_b", "dropb", "user")

	secretRoom := &store.Room{ID: "rm_drop_secret", TenantID: store.DefaultTenantID, Kind: store.RoomKindChannel, Name: "Secret", CreatedBy: bob.ID}
	if err := st.Chat().CreateRoom(ctx, secretRoom, []string{bob.ID, alice.ID}); err != nil {
		t.Fatal(err)
	}
	otherRoom := &store.Room{ID: "rm_drop_other", TenantID: store.DefaultTenantID, Kind: store.RoomKindChannel, Name: "Other", CreatedBy: bob.ID}
	if err := st.Chat().CreateRoom(ctx, otherRoom, []string{bob.ID, alice.ID}); err != nil {
		t.Fatal(err)
	}

	ts := httptest.NewServer(srv)
	defer ts.Close()
	cfg.Server.AppURL = ts.URL

	wsURL := "ws" + strings.TrimPrefix(ts.URL, "http") + "/api/v1/ws"
	dial := func(tok string) *websocket.Conn {
		t.Helper()
		dctx, cancel := context.WithTimeout(ctx, 3*time.Second)
		defer cancel()
		c, _, err := websocket.Dial(dctx, wsURL, &websocket.DialOptions{
			HTTPHeader: http.Header{"Authorization": {"Bearer " + tok}},
		})
		if err != nil {
			t.Fatalf("dial ws: %v", err)
		}
		t.Cleanup(func() { _ = c.CloseNow() })
		if ev := readWSEvent(t, c); ev.Type != chat.EventHello {
			t.Fatalf("first event = %q, want hello", ev.Type)
		}
		return c
	}

	aliceWS := dial(aliceTok)
	bobWS := dial(bobTok)

	// Commit Alice's removal from secretRoom directly in the store WITHOUT publishing
	// EventRoomMember Action:"removed" to srv's Hub (simulating a dropped bus notification).
	changes, err := st.Chat().RemoveRoomMemberWithBots(ctx, store.DefaultTenantID, secretRoom.ID, alice.ID)
	if err != nil || len(changes) != 1 || changes[0].MembershipGen == 0 {
		t.Fatalf("RemoveRoomMemberWithBots = (%+v, %v)", changes, err)
	}

	// Bob posts a confidential message to secretRoom via HTTP.
	if rec := doBearerJSON(t, srv, http.MethodPost, "/api/v1/rooms/"+secretRoom.ID+"/messages", bobTok, map[string]any{
		"encoding": "e2ee_room_v1",
		"body":     testEnvelope("confidential-after-kick"),
	}, nil); rec.Code != http.StatusCreated {
		t.Fatalf("send secret = %d: %s", rec.Code, rec.Body.String())
	}

	// Bob MUST receive the message on secretRoom.
	if ev := readWSEvent(t, bobWS); ev.Type != chat.EventMessageNew || ev.RoomID != secretRoom.ID {
		t.Fatalf("bob got %+v, want secretRoom message.new", ev)
	}

	// Now Bob posts a sentinel message to otherRoom (which Alice is still in).
	if rec := doBearerJSON(t, srv, http.MethodPost, "/api/v1/rooms/"+otherRoom.ID+"/messages", bobTok, map[string]any{
		"encoding": "e2ee_room_v1",
		"body":     testEnvelope("sentinel-other-room"),
	}, nil); rec.Code != http.StatusCreated {
		t.Fatalf("send other = %d: %s", rec.Code, rec.Body.String())
	}

	// Alice MUST receive ONLY the otherRoom sentinel, NEVER the secretRoom message.
	if ev := readWSEvent(t, aliceWS); ev.Type != chat.EventMessageNew || ev.RoomID != otherRoom.ID {
		t.Fatalf("alice received %+v after dropped removal notification, want only otherRoom sentinel", ev)
	}
}

// TestSendMessageConcurrentRemovalNeverStoresPostRemovalMessage races RemoveRoomMemberWithBots
// against HTTP POST /api/v1/rooms/{id}/messages across concurrent iterations. handleChatSendMessage
// maps store.ErrNotFound (non-member) to HTTP 404 to prevent room-ID enumeration. Whenever removal
// wins or completes before the send, the removed user receives 404 with zero stored messages and
// zero sequence gap.
func TestSendMessageConcurrentRemovalNeverStoresPostRemovalMessage(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	st := openTestStore(t, testdb.Config(t))
	cfg := &config.Config{
		Server:   config.ServerConfig{AppName: "KyMessages", AppURL: "https://chat.example.com"},
		Database: config.DatabaseConfig{DataDir: t.TempDir()},
		Security: config.SecurityConfig{SessionTTL: time.Hour, SessionSecret: "0123456789abcdef0123456789abcdef"},
		Push:     config.PushConfig{Disabled: true},
	}
	srv := api.NewServer(cfg, st)
	t.Cleanup(func() { srv.CloseChat(); srv.WaitDetached() })

	alice, _ := createChatTestUser(t, st, "u_race_api_a", "raceapia", "user")
	bob, bobTok := createChatTestUser(t, st, "u_race_api_b", "raceapib", "user")

	const iterations = 20
	for i := range iterations {
		roomID := fmt.Sprintf("rm_api_race_%02d", i)
		rm := &store.Room{ID: roomID, TenantID: store.DefaultTenantID, Kind: store.RoomKindChannel, Name: roomID, CreatedBy: alice.ID}
		if err := st.Chat().CreateRoom(ctx, rm, []string{alice.ID, bob.ID}); err != nil {
			t.Fatalf("iter %d CreateRoom: %v", i, err)
		}

		start := make(chan struct{})
		var wg sync.WaitGroup
		wg.Add(2)

		var (
			changes []store.RoomDeparture
			remErr  error
			rec     *httptest.ResponseRecorder
		)
		go func() {
			defer wg.Done()
			<-start
			changes, remErr = st.Chat().RemoveRoomMemberWithBots(ctx, store.DefaultTenantID, roomID, bob.ID)
		}()
		go func() {
			defer wg.Done()
			<-start
			rec = doBearerJSON(t, srv, http.MethodPost, "/api/v1/rooms/"+roomID+"/messages", bobTok, map[string]any{
				"encoding": "e2ee_room_v1",
				"body":     testEnvelope(fmt.Sprintf("race-msg-%d", i)),
			}, nil)
		}()
		close(start)
		wg.Wait()

		if remErr != nil || len(changes) != 1 || changes[0].MembershipGen < 2 {
			t.Fatalf("iter %d RemoveRoomMemberWithBots = (%+v, %v)", i, changes, remErr)
		}

		msgs, _, err := st.Chat().ListMessages(ctx, store.MessagePageQuery{
			TenantID: store.DefaultTenantID,
			RoomID:   roomID,
			Limit:    20,
		})
		if err != nil {
			t.Fatalf("iter %d ListMessages: %v", i, err)
		}
		gotRoom, err := st.Chat().GetRoom(ctx, store.DefaultTenantID, roomID)
		if err != nil {
			t.Fatalf("iter %d GetRoom: %v", i, err)
		}

		switch rec.Code {
		case http.StatusCreated:
			if len(msgs) != 1 || gotRoom.LastSeq != 1 {
				t.Fatalf("iter %d 201 send: stored=%d last_seq=%d, want 1 and 1", i, len(msgs), gotRoom.LastSeq)
			}
		case http.StatusNotFound:
			if len(msgs) != 0 || gotRoom.LastSeq != 0 {
				t.Fatalf("iter %d 404 rejected send stored message or bumped seq: stored=%d last_seq=%d", i, len(msgs), gotRoom.LastSeq)
			}
		default:
			t.Fatalf("iter %d unexpected POST /messages status = %d: %s", i, rec.Code, rec.Body.String())
		}

		// Any POST after removal must return 404 and leave stored messages and last_seq unchanged.
		afterRec := doBearerJSON(t, srv, http.MethodPost, "/api/v1/rooms/"+roomID+"/messages", bobTok, map[string]any{
			"encoding": "e2ee_room_v1",
			"body":     testEnvelope(fmt.Sprintf("after-removal-%d", i)),
		}, nil)
		if afterRec.Code != http.StatusNotFound {
			t.Fatalf("iter %d post-removal POST /messages = %d: %s, want 404", i, afterRec.Code, afterRec.Body.String())
		}
		afterMsgs, _, err := st.Chat().ListMessages(ctx, store.MessagePageQuery{
			TenantID: store.DefaultTenantID,
			RoomID:   roomID,
			Limit:    20,
		})
		if err != nil {
			t.Fatalf("iter %d post-removal ListMessages: %v", i, err)
		}
		if len(afterMsgs) != len(msgs) {
			t.Fatalf("iter %d post-removal send inserted message: count %d -> %d", i, len(msgs), len(afterMsgs))
		}
	}
}
