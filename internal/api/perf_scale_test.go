package api_test

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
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
	bumpCnt  atomic.Int64
}

func (p *perfCountingStore) Sessions() store.SessionStore { return p.sessions }
func (p *perfCountingStore) Chat() store.ChatStore        { return p.chat }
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

	// Prime HasPushSubscriptions empty cache (0 subs).
	_, _ = rawSt.Chat().HasPushSubscriptions(ctx)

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
