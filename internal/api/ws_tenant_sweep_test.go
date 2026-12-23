package api

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/Busnes-app/ky_server_base/internal/chat"
	"github.com/Busnes-app/ky_server_base/internal/config"
	"github.com/Busnes-app/ky_server_base/internal/crypto"
	"github.com/Busnes-app/ky_server_base/internal/store"
	"github.com/Busnes-app/ky_server_base/internal/testdb"
	"github.com/coder/websocket"
)

// TestChatSweepSessionsClosesSocketsForSuspendedAndPendingRevocationOrgs verifies end-to-end
// that the batched WebSocket session sweep (chatBatchSessionCheck -> BatchValidateActiveSessions +
// batchTenantsActive) enforces the exact same tenant-serving rules as chatSessionCheck:
//   - Org A suspended -> closes with 1013 "unavailable", never auth.revoked (the session stays).
//   - Org B pending revocation (even with tenants.status=active and active directory) -> the same.
//   - Org D directory not ready (disabled) -> the same.
//   - Org E cell no longer in served_cells -> the same.
//   - Org C active and serving -> confirmed by batch sweep, stays open and healthy.
func TestChatSweepSessionsClosesSocketsForSuspendedAndPendingRevocationOrgs(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	st, err := store.Open(ctx, testdb.Config(t))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = st.Close() })

	const (
		staffOrg = "00000000-0000-4000-8000-000000000500"
		orgA     = "00000000-0000-4000-8000-000000000501" // will be suspended
		orgB     = "00000000-0000-4000-8000-000000000502" // will have pending revocation
		orgC     = "00000000-0000-4000-8000-000000000503" // remains active
		orgD     = "00000000-0000-4000-8000-000000000504" // directory becomes not ready
		orgE     = "00000000-0000-4000-8000-000000000505" // cell removed from served_cells
	)

	cfg := &config.Config{
		Tenancy:  config.TenancyConfig{Mode: config.TenancyMulti, StaffOrgID: staffOrg, Cells: []string{"cell-a", "cell-b"}},
		Server:   config.ServerConfig{AppName: "KyMessages", AppURL: "https://chat.example.com"},
		Database: config.DatabaseConfig{DataDir: t.TempDir()},
		Security: config.SecurityConfig{SessionTTL: time.Hour, SessionSecret: "0123456789abcdef0123456789abcdef"},
		Push:     config.PushConfig{Disabled: true},
	}
	if err := EnsureTenancyMode(ctx, st, cfg.Tenancy); err != nil {
		t.Fatal(err)
	}

	provisionOrg := func(id, homeRegion string) {
		t.Helper()
		if _, err := st.Chat().EnsureTenant(ctx, id); err != nil {
			t.Fatal(err)
		}
		if err := st.Chat().ApplyTenantDirectory(ctx, store.TenantDirectoryEntry{
			TenantID:   id,
			Revision:   1,
			Status:     store.TenantStatusActive,
			Enabled:    true,
			Valid:      true,
			HomeRegion: homeRegion,
		}); err != nil {
			t.Fatal(err)
		}
	}
	provisionOrg(orgA, "cell-a")
	provisionOrg(orgB, "cell-a")
	provisionOrg(orgC, "cell-a")
	provisionOrg(orgD, "cell-a")
	provisionOrg(orgE, "cell-b")

	type orgClient struct {
		orgID   string
		userID  string
		rawTok  string
		tokHash string
		conn    *websocket.Conn
		events  chan chat.Event
		closed  chan error
	}
	makeUser := func(id, username, orgID string) orgClient {
		t.Helper()
		u := &store.User{
			ID:          id,
			Username:    username,
			Email:       username + "@example.com",
			DisplayName: username,
			Role:        "user",
			Status:      "active",
			SSOProvider: "kyidentity",
			SSOSubject:  "sub-" + id,
			OrgID:       orgID,
		}
		if err := st.Users().CreateUser(ctx, u); err != nil {
			t.Fatal(err)
		}
		rawTok := "raw_tok_" + id
		tokHash := crypto.SHA256Hex([]byte(rawTok))
		if err := st.Sessions().CreateSession(ctx, &store.Session{
			TokenHash: tokHash,
			UserID:    u.ID,
			ExpiresAt: time.Now().UTC().Add(time.Hour),
		}, ""); err != nil {
			t.Fatal(err)
		}
		return orgClient{orgID: orgID, userID: u.ID, rawTok: rawTok, tokHash: tokHash}
	}

	cA := makeUser("u_sweep_a", "sweep-a", orgA)
	cB := makeUser("u_sweep_b", "sweep-b", orgB)
	cC := makeUser("u_sweep_c", "sweep-c", orgC)
	cD := makeUser("u_sweep_d", "sweep-d", orgD)
	cE := makeUser("u_sweep_e", "sweep-e", orgE)

	// Create a room in Org C so we can prove Org C's socket still delivers live events after sweep.
	roomC := &store.Room{TenantID: orgC, Kind: store.RoomKindChannel, Name: "org-c-live", CreatedBy: cC.userID}
	if err := st.Chat().CreateRoom(ctx, roomC, []string{cC.userID}); err != nil {
		t.Fatal(err)
	}

	srv := NewServer(cfg, st)
	t.Cleanup(func() { srv.CloseChat(); srv.WaitDetached() })
	// Keep background timer slow so we control exact sweep passes deterministically.
	srv.chatHub.SetPingIntervalForTest(time.Hour)

	ts := httptest.NewServer(srv)
	defer ts.Close()
	cfg.Server.AppURL = ts.URL

	readCtx, readCancel := context.WithCancel(ctx)
	t.Cleanup(readCancel)

	dialWS := func(c *orgClient) {
		t.Helper()
		wsURL := "ws" + strings.TrimPrefix(ts.URL, "http") + "/api/v1/ws"
		dctx, dcancel := context.WithTimeout(ctx, 3*time.Second)
		conn, _, err := websocket.Dial(dctx, wsURL, &websocket.DialOptions{
			HTTPHeader: http.Header{"Authorization": {"Bearer " + c.rawTok}},
		})
		dcancel()
		if err != nil {
			t.Fatalf("dial ws for %s (%s): %v", c.userID, c.orgID, err)
		}
		t.Cleanup(func() { _ = conn.CloseNow() })
		c.conn = conn
		c.events = make(chan chat.Event, 32)
		c.closed = make(chan error, 1)
		// Dedicated reader keeps coder/websocket control-frame (Ping/Pong/Close) handling live.
		go func() {
			for {
				_, data, err := conn.Read(readCtx)
				if err != nil {
					c.closed <- err
					return
				}
				var ev chat.Event
				if json.Unmarshal(data, &ev) == nil {
					c.events <- ev
				}
			}
		}()
		select {
		case ev := <-c.events:
			if ev.Type != chat.EventHello {
				t.Fatalf("first frame for %s = %+v, want hello", c.userID, ev)
			}
		case err := <-c.closed:
			t.Fatalf("socket %s closed before hello: %v", c.userID, err)
		case <-time.After(2 * time.Second):
			t.Fatalf("timed out waiting for hello on %s", c.userID)
		}
	}

	allClients := []*orgClient{&cA, &cB, &cC, &cD, &cE}
	for _, c := range allClients {
		dialWS(c)
	}

	// 1. Confirm batch check accepts all 5 active orgs and initial sweep keeps every socket alive.
	allSessions := map[string]string{
		cA.tokHash: cA.userID,
		cB.tokHash: cB.userID,
		cC.tokHash: cC.userID,
		cD.tokHash: cD.userID,
		cE.tokHash: cE.userID,
	}
	confirmedBefore, err := srv.chatBatchSessionCheck(ctx, allSessions)
	if err != nil {
		t.Fatalf("initial chatBatchSessionCheck err = %v", err)
	}
	for _, c := range allClients {
		if !confirmedBefore[c.tokHash] {
			t.Fatalf("initial chatBatchSessionCheck omitted active org %s (%s): %+v", c.orgID, c.userID, confirmedBefore)
		}
	}
	srv.chatHub.SweepSessionsForTest(ctx)
	for _, c := range allClients {
		pctx, pcancel := context.WithTimeout(ctx, 2*time.Second)
		err := c.conn.Ping(pctx)
		pcancel()
		if err != nil {
			t.Fatalf("socket %s (%s) died on initial healthy sweep: %v", c.userID, c.orgID, err)
		}
	}

	// 2. Suspend Org A, mark Org B pending-revocation (with status+directory active),
	//    mark Org D directory not ready, and remove Org E's cell from served_cells.
	if err := st.Chat().SetTenantStatus(ctx, orgA, store.TenantStatusSuspended); err != nil {
		t.Fatalf("suspend orgA: %v", err)
	}
	if err := st.Chat().ApplyTenantDirectory(ctx, store.TenantDirectoryEntry{
		TenantID: orgB, Revision: 2, Status: store.TenantStatusSuspended, Enabled: true, Valid: true, HomeRegion: "cell-a",
	}); err != nil {
		t.Fatalf("queue pending revocation orgB: %v", err)
	}
	if err := st.Chat().ApplyTenantDirectory(ctx, store.TenantDirectoryEntry{
		TenantID: orgB, Revision: 3, Status: store.TenantStatusActive, Enabled: true, Valid: true, HomeRegion: "cell-a",
	}); err != nil {
		t.Fatalf("resume orgB while revocation pending: %v", err)
	}
	pending, err := st.Chat().PendingTenantRevocations(ctx)
	if err != nil || len(pending) != 1 || pending[0] != orgB {
		t.Fatalf("PendingTenantRevocations = (%v, %v), want [%s]", pending, err, orgB)
	}
	if err := st.Chat().ApplyTenantDirectory(ctx, store.TenantDirectoryEntry{
		TenantID: orgD, Revision: 2, Status: store.TenantStatusActive, Enabled: false, Valid: true, HomeRegion: "cell-a",
	}); err != nil {
		t.Fatalf("disable directory orgD: %v", err)
	}
	if err := st.Chat().SetServedCells(ctx, []string{"cell-a"}); err != nil {
		t.Fatalf("remove cell-b from served_cells: %v", err)
	}

	// 3. Batch check MUST confirm ONLY Org C and omit Org A, B, D, E.
	confirmedAfter, err := srv.chatBatchSessionCheck(ctx, allSessions)
	if err != nil {
		t.Fatalf("post-transition chatBatchSessionCheck err = %v", err)
	}
	if !confirmedAfter[cC.tokHash] {
		t.Fatalf("post-transition chatBatchSessionCheck omitted active orgC: %+v", confirmedAfter)
	}
	for _, blocked := range []*orgClient{&cA, &cB, &cD, &cE} {
		if confirmedAfter[blocked.tokHash] {
			t.Fatalf("post-transition chatBatchSessionCheck wrongly confirmed blocked org %s (%s): %+v", blocked.orgID, blocked.userID, confirmedAfter)
		}
	}

	// 4. Run live sweepSessions through the Hub (exercising chatBatchSessionCheck + fallback).
	srv.chatHub.SweepSessionsForTest(ctx)

	assertPausedAndClosed1013 := func(label string, c *orgClient) {
		t.Helper()
		deadline := time.After(3 * time.Second)
		var sawAuthRevoked bool
		for {
			select {
			case ev := <-c.events:
				if ev.Type == chat.EventAuthRevoked {
					sawAuthRevoked = true
				}
			case err := <-c.closed:
				// Drain any buffered events queued right before close.
				for {
					select {
					case ev := <-c.events:
						if ev.Type == chat.EventAuthRevoked {
							sawAuthRevoked = true
						}
					default:
						goto drained
					}
				}
			drained:
				if sawAuthRevoked {
					t.Fatalf("%s (%s): auth.revoked sent to a kept session (err=%v)", label, c.orgID, err)
				}
				var ce websocket.CloseError
				if !errors.As(err, &ce) || ce.Code != websocket.StatusTryAgainLater || ce.Reason != chat.CloseReasonUnavailable {
					t.Fatalf("%s (%s): closed with %v, want 1013 %q", label, c.orgID, err, chat.CloseReasonUnavailable)
				}
				return
			case <-deadline:
				t.Fatalf("%s (%s): socket stayed open after sweepSessions (sawAuthRevoked=%v)", label, c.orgID, sawAuthRevoked)
			}
		}
	}

	assertPausedAndClosed1013("orgA suspended", &cA)
	assertPausedAndClosed1013("orgB pending-revocation", &cB)
	assertPausedAndClosed1013("orgD directory-not-ready", &cD)
	assertPausedAndClosed1013("orgE unserved-cell", &cE)

	// 5. Org C's socket MUST remain open and healthy after the sweep.
	pctx, pcancel := context.WithTimeout(ctx, 2*time.Second)
	err = cC.conn.Ping(pctx)
	pcancel()
	if err != nil {
		t.Fatalf("orgC active socket closed unexpectedly after sweep: %v", err)
	}
	// Run a second sweep and publish an event in Org C's room to prove Org C's socket stays live.
	srv.chatHub.SweepSessionsForTest(ctx)
	if err := srv.chatHub.PublishRoom(ctx, roomC.ID, chat.Event{
		Type:   chat.EventMessageNew,
		RoomID: roomC.ID,
		Seq:    1,
	}); err != nil {
		t.Fatalf("orgC PublishRoom: %v", err)
	}
	deadline := time.After(2 * time.Second)
	for {
		select {
		case ev := <-cC.events:
			if ev.Type == chat.EventMessageNew {
				return
			}
		case err := <-cC.closed:
			t.Fatalf("orgC closed unexpectedly while waiting for live message: %v", err)
		case <-deadline:
			t.Fatal("orgC timed out waiting for live message after sweep")
		}
	}
}

type countingChatStore struct {
	store.ChatStore
	getTenantCalls atomic.Int64
}

func (c *countingChatStore) GetTenant(ctx context.Context, tenantID string) (*store.Tenant, error) {
	c.getTenantCalls.Add(1)
	return c.ChatStore.GetTenant(ctx, tenantID)
}

// nonBatchTenantStore exposes BatchValidateActiveSessions but intentionally omits
// BatchActiveTenants so chatBatchSessionCheck exercises the per-distinct-org s.isTenantActive path.
type nonBatchTenantStore struct {
	store.Store
	sql  *store.SQLStore
	chat *countingChatStore
}

func (w *nonBatchTenantStore) Chat() store.ChatStore { return w.chat }

func (w *nonBatchTenantStore) BatchValidateActiveSessions(ctx context.Context, sessions map[string]string) (map[string]string, error) {
	return w.sql.BatchValidateActiveSessions(ctx, sessions)
}

// TestChatBatchSessionCheckFallbackUsesIsTenantActivePerDistinctOrg verifies that when a store
// does not implement BatchActiveTenants, chatBatchSessionCheck evaluates s.isTenantActive once
// per distinct org_id (zero N+1 across many sockets in the same org) and refuses suspended or
// whitespace-org sessions.
func TestChatBatchSessionCheckFallbackUsesIsTenantActivePerDistinctOrg(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	st, err := store.Open(ctx, testdb.Config(t))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = st.Close() })
	sqlSt, ok := st.(*store.SQLStore)
	if !ok {
		t.Skip("not SQLStore")
	}

	const (
		staffOrg  = "00000000-0000-4000-8000-000000000600"
		activeOrg = "00000000-0000-4000-8000-000000000601"
		suspOrg   = "00000000-0000-4000-8000-000000000602"
	)
	cfg := &config.Config{
		Tenancy:  config.TenancyConfig{Mode: config.TenancyMulti, StaffOrgID: staffOrg},
		Server:   config.ServerConfig{AppName: "KyMessages", AppURL: "https://chat.example.com"},
		Database: config.DatabaseConfig{DataDir: t.TempDir()},
		Security: config.SecurityConfig{SessionTTL: time.Hour, SessionSecret: "0123456789abcdef0123456789abcdef"},
		Push:     config.PushConfig{Disabled: true},
	}
	if err := EnsureTenancyMode(ctx, st, cfg.Tenancy); err != nil {
		t.Fatal(err)
	}
	for _, id := range []string{activeOrg, suspOrg} {
		if _, err := st.Chat().EnsureTenant(ctx, id); err != nil {
			t.Fatal(err)
		}
		if err := st.Chat().ApplyTenantDirectory(ctx, store.TenantDirectoryEntry{
			TenantID: id, Revision: 1, Status: store.TenantStatusActive, Enabled: true, Valid: true,
		}); err != nil {
			t.Fatal(err)
		}
	}

	sessions := map[string]string{}
	addUser := func(id, orgID string) string {
		t.Helper()
		if err := st.Users().CreateUser(ctx, &store.User{
			ID: id, Username: id, Email: id + "@example.com", Role: "user", Status: "active",
			SSOProvider: "kyidentity", SSOSubject: "sub-" + id, OrgID: orgID,
		}); err != nil {
			t.Fatal(err)
		}
		tokHash := crypto.SHA256Hex([]byte("tok-" + id))
		if err := st.Sessions().CreateSession(ctx, &store.Session{
			TokenHash: tokHash, UserID: id, ExpiresAt: time.Now().UTC().Add(time.Hour),
		}, ""); err != nil {
			t.Fatal(err)
		}
		sessions[tokHash] = id
		return tokHash
	}

	// Create 4 sockets across activeOrg, 2 across suspOrg (before suspension), and 1 with empty org_id.
	hAct1 := addUser("u_fb_a1", activeOrg)
	hAct2 := addUser("u_fb_a2", activeOrg)
	hAct3 := addUser("u_fb_a3", activeOrg)
	hAct4 := addUser("u_fb_a4", activeOrg)
	hSus1 := addUser("u_fb_s1", suspOrg)
	hSus2 := addUser("u_fb_s2", suspOrg)
	hBlank := addUser("u_fb_blank", "")

	// Now suspend suspOrg after sessions were established.
	if err := st.Chat().SetTenantStatus(ctx, suspOrg, store.TenantStatusSuspended); err != nil {
		t.Fatal(err)
	}

	wrapped := &nonBatchTenantStore{
		Store: st,
		sql:   sqlSt,
		chat:  &countingChatStore{ChatStore: st.Chat()},
	}
	srv := NewServer(cfg, wrapped)
	t.Cleanup(func() { srv.CloseChat(); srv.WaitDetached() })

	valid, err := srv.chatBatchSessionCheck(ctx, sessions)
	if err != nil {
		t.Fatalf("chatBatchSessionCheck err = %v", err)
	}
	for _, h := range []string{hAct1, hAct2, hAct3, hAct4} {
		if !valid[h] {
			t.Fatalf("expected active org session %s confirmed: %+v", h, valid)
		}
	}
	for _, h := range []string{hSus1, hSus2, hBlank} {
		if valid[h] {
			t.Fatalf("expected blocked/blank org session %s omitted: %+v", h, valid)
		}
	}
	// 7 sockets across 2 distinct non-blank orgs -> GetTenant called exactly 2 times (zero N+1).
	if calls := wrapped.chat.getTenantCalls.Load(); calls != 2 {
		t.Fatalf("GetTenant calls = %d, want 2 (once per distinct org)", calls)
	}
}
