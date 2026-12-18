package api

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/Busnes-app/ky-primitives/applysetup"
	"github.com/Busnes-app/ky_server_base/internal/chat"
	"github.com/Busnes-app/ky_server_base/internal/config"
	"github.com/Busnes-app/ky_server_base/internal/crypto"
	"github.com/Busnes-app/ky_server_base/internal/store"
	"github.com/Busnes-app/ky_server_base/internal/testdb"
	"github.com/coder/websocket"
)

// Verify cross-replica installer ownership enforcement across HTTP and WebSocket session sweeps: Two Server/SQLStore replicas
// sharing one primary database. Replica A observes absent installer.config on HTTP auth AND
// live WebSocket validation (chatBatchSessionCheck); Replica B commits ApplyInstaller;
// Replica A immediately refuses the unowned KyIdentity user in HTTP auth, refuses it in
// chatBatchSessionCheck/chatSessionCheck, and revokes the live WebSocket on sweep.
func TestInstallerOwnershipCrossReplicaHTTPAndWebSocketSweep(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	dbCfg := testdb.Config(t)

	storeA, err := store.Open(ctx, dbCfg)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = storeA.Close() })

	storeB, err := store.Open(ctx, dbCfg)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = storeB.Close() })

	cfgA := &config.Config{
		Server:   config.ServerConfig{AppName: "KyMessages", AppURL: "https://chat.example.com"},
		Database: config.DatabaseConfig{DataDir: t.TempDir()},
		Security: config.SecurityConfig{SessionTTL: time.Hour, SessionSecret: "0123456789abcdef0123456789abcdef"},
		Push:     config.PushConfig{Disabled: true},
	}
	srvA := NewServer(cfgA, storeA)
	t.Cleanup(func() { srvA.CloseChat(); srvA.WaitDetached() })
	// Shorten sweep interval so the live WebSocket revocation sweep fires quickly after ApplyInstaller.
	srvA.chatHub.SetPingIntervalForTest(50 * time.Millisecond)

	unowned := &store.User{
		ID:          "u_ws_unowned_f",
		Username:    "ws-unowned-f",
		Email:       "ws-unowned-f@example.com",
		DisplayName: "Unowned WS",
		Role:        "user",
		Status:      "active",
		SSOProvider: "kyidentity",
		SSOSubject:  "sub-ws-unowned-f",
	}
	if err := storeA.Users().CreateUser(ctx, unowned); err != nil {
		t.Fatal(err)
	}
	rawTok := "raw_tok_ws_unowned_f"
	tokHash := crypto.SHA256Hex([]byte(rawTok))
	if err := storeA.Sessions().CreateSession(ctx, &store.Session{
		TokenHash: tokHash,
		UserID:    unowned.ID,
		ExpiresAt: time.Now().UTC().Add(time.Hour),
	}, ""); err != nil {
		t.Fatal(err)
	}

	tsA := httptest.NewServer(srvA)
	defer tsA.Close()
	cfgA.Server.AppURL = tsA.URL

	// 1. Before ApplyInstaller: HTTP auth on Replica A succeeds and chatBatchSessionCheck confirms session.
	req := httptest.NewRequest(http.MethodGet, "/api/v1/rooms", nil)
	req.Header.Set("Authorization", "Bearer "+rawTok)
	rec := httptest.NewRecorder()
	srvA.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("before ApplyInstaller: HTTP /api/v1/rooms = %d (%s), want 200", rec.Code, rec.Body.String())
	}
	confirmedBefore, err := srvA.chatBatchSessionCheck(ctx, map[string]string{tokHash: unowned.ID})
	if err != nil || !confirmedBefore[tokHash] {
		t.Fatalf("before ApplyInstaller: chatBatchSessionCheck = (%v, %v), want confirmed", confirmedBefore, err)
	}

	// Connect a live WebSocket for unowned on Replica A.
	wsURL := "ws" + strings.TrimPrefix(tsA.URL, "http") + "/api/v1/ws"
	dctx, dcancel := context.WithTimeout(ctx, 3*time.Second)
	wsConn, _, err := websocket.Dial(dctx, wsURL, &websocket.DialOptions{
		HTTPHeader: http.Header{"Authorization": {"Bearer " + rawTok}},
	})
	dcancel()
	if err != nil {
		t.Fatalf("dial ws on Replica A: %v", err)
	}
	defer wsConn.CloseNow()
	rctx, rcancel := context.WithTimeout(ctx, 2*time.Second)
	_, helloData, err := wsConn.Read(rctx)
	rcancel()
	if err != nil {
		t.Fatalf("read hello: %v", err)
	}
	var helloEv chat.Event
	if err := json.Unmarshal(helloData, &helloEv); err != nil || helloEv.Type != chat.EventHello {
		t.Fatalf("first frame = %s, want hello", helloData)
	}

	// 2. Concurrent overlapping HTTP + batch WS checks on Replica A while Replica B commits ApplyInstaller.
	stopRace := make(chan struct{})
	var raceWG sync.WaitGroup
	for range 3 {
		raceWG.Add(1)
		go func() {
			defer raceWG.Done()
			for {
				select {
				case <-stopRace:
					return
				default:
					r := httptest.NewRequest(http.MethodGet, "/api/v1/rooms", nil)
					r.Header.Set("Authorization", "Bearer "+rawTok)
					w := httptest.NewRecorder()
					srvA.ServeHTTP(w, r)
					_, _ = srvA.chatBatchSessionCheck(ctx, map[string]string{tokHash: unowned.ID})
				}
			}
		}()
	}

	bundle := applysetup.Common{
		Schema:  applysetup.Schema,
		Service: "kymessage",
		SetupID: "12345678-1234-1234-1234-123456789abe",
		SSO: &applysetup.SSO{
			IssuerURL:           "https://identity.example",
			ClientID:            "message",
			ClientSecretFile:    "/data/installer/client.secret",
			DirectorySecretFile: "/data/installer/directory.secret",
			RedirectURI:         "https://message.example/api/sso/kyidentity/callback",
		},
		Admins:   []applysetup.Identity{{Issuer: "https://identity.example", Subject: "owner-ws-f", Username: "owner-ws-f"}},
		Everyday: []applysetup.Identity{{Issuer: "https://identity.example", Subject: "daily-ws-f", Username: "daily-ws-f"}},
	}
	if _, err := storeB.ApplyInstaller(ctx, bundle, false); err != nil {
		close(stopRace)
		raceWG.Wait()
		t.Fatalf("storeB.ApplyInstaller: %v", err)
	}
	close(stopRace)
	raceWG.Wait()

	// 3. Immediately on Replica A: HTTP auth MUST return 401 AND chatBatchSessionCheck / chatSessionCheck MUST refuse.
	reqAfter := httptest.NewRequest(http.MethodGet, "/api/v1/rooms", nil)
	reqAfter.Header.Set("Authorization", "Bearer "+rawTok)
	recAfter := httptest.NewRecorder()
	srvA.ServeHTTP(recAfter, reqAfter)
	if recAfter.Code != http.StatusUnauthorized {
		t.Fatalf("after ApplyInstaller: HTTP /api/v1/rooms = %d (%s), want 401", recAfter.Code, recAfter.Body.String())
	}
	confirmedAfter, err := srvA.chatBatchSessionCheck(ctx, map[string]string{tokHash: unowned.ID})
	if err != nil {
		t.Fatalf("after ApplyInstaller: chatBatchSessionCheck err = %v", err)
	}
	if confirmedAfter[tokHash] {
		t.Fatalf("after ApplyInstaller: chatBatchSessionCheck confirmed unowned session %+v", confirmedAfter)
	}
	validAfter, err := srvA.chatSessionCheck(ctx, unowned.ID, tokHash)
	if err != nil || validAfter {
		t.Fatalf("after ApplyInstaller: chatSessionCheck = (%v, %v), want (false, nil)", validAfter, err)
	}

	// 4. The live WebSocket on Replica A MUST receive auth.revoked and close with 1008 on sweep.
	sweepCtx, sweepCancel := context.WithTimeout(ctx, 3*time.Second)
	defer sweepCancel()
	sawRevoked := false
	for {
		_, data, err := wsConn.Read(sweepCtx)
		if err != nil {
			if got := websocket.CloseStatus(err); got != websocket.StatusPolicyViolation {
				t.Fatalf("live WS close status = %v, want StatusPolicyViolation (1008)", got)
			}
			break
		}
		var ev chat.Event
		if json.Unmarshal(data, &ev) == nil && ev.Type == chat.EventAuthRevoked {
			sawRevoked = true
		}
	}
	if !sawRevoked {
		t.Fatal("expected EventAuthRevoked frame before 1008 close on live WS sweep")
	}
}
