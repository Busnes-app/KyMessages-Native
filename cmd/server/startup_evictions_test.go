package main

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"sync"
	"syscall"
	"testing"
	"time"

	"github.com/Busnes-app/ky_server_base/internal/config"
	"github.com/Busnes-app/ky_server_base/internal/store"
	"github.com/Busnes-app/ky_server_base/internal/testdb"
)

// Server startup must synchronously drain every queued SFU call eviction (including
// >200 rooms queued by migration 79) before listening/becoming ready, and must fail
// startup if LiveKit retirement cannot complete.
func TestStartupDrainsMeetingGuestEvictions(t *testing.T) {
	ctx := context.Background()
	dbCfg := testdb.Config(t)
	dataDir := t.TempDir()
	dbCfg.DataDir = dataDir

	const totalRooms = 205 // exceeds one 200-entry global sweep batch
	wantRooms := make(map[string]struct{}, totalRooms)

	seed, err := store.Open(ctx, dbCfg)
	if err != nil {
		t.Fatalf("seed store.Open: %v", err)
	}
	for i := range totalRooms {
		room := fmt.Sprintf("lk_mig79_%03d", i)
		wantRooms[room] = struct{}{}
		if err := seed.Chat().QueueCallEviction(ctx, store.CallEviction{
			TenantID:    store.DefaultTenantID,
			LiveKitRoom: room,
		}); err != nil {
			_ = seed.Close()
			t.Fatalf("QueueCallEviction(%s): %v", room, err)
		}
	}
	if err := seed.Close(); err != nil {
		t.Fatalf("seed.Close: %v", err)
	}

	var mu sync.Mutex
	failDelete := true
	deletedBeforeReady := make(map[string]struct{})
	lk := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/twirp/livekit.RoomService/DeleteRoom" {
			var in struct {
				Room string `json:"room"`
			}
			_ = json.NewDecoder(r.Body).Decode(&in)
			mu.Lock()
			fail := failDelete
			if !fail && in.Room != "" {
				deletedBeforeReady[in.Room] = struct{}{}
			}
			mu.Unlock()
			if fail {
				w.WriteHeader(http.StatusServiceUnavailable)
				return
			}
		}
		_, _ = w.Write([]byte(`{}`))
	}))
	defer lk.Close()

	newCfg := func() *config.Config {
		return &config.Config{
			Server: config.ServerConfig{
				Host:         "127.0.0.1",
				Port:         0,
				ReadTimeout:  15 * time.Second,
				WriteTimeout: 15 * time.Second,
				AppName:      "KyMessages",
				AppURL:       "http://127.0.0.1",
			},
			Database: dbCfg,
			Security: config.SecurityConfig{
				SessionTTL:    time.Hour,
				SessionSecret: "startup-drain-test-session-secret-0123456789",
				AdminUsername: "admin",
			},
			RTC: config.RTCConfig{
				LiveKitURL:       lk.URL,
				LiveKitAPIKey:    "testkey",
				LiveKitAPISecret: "testsecret1234567890",
			},
			Tenancy: config.TenancyConfig{Mode: config.TenancySingle},
		}
	}

	// 1. Failing LiveKit must fail startup before the server becomes ready.
	readyCalled := false
	stopFail := make(chan os.Signal, 1)
	if err := runServerWithConfig(newCfg(), stopFail, func(string) {
		readyCalled = true
		stopFail <- syscall.SIGTERM
	}); err == nil {
		t.Fatal("expected startup to fail while LiveKit DeleteRoom returns 503")
	}
	if readyCalled {
		t.Fatal("server became ready despite failed pending call eviction drain")
	}
	checkStore, err := store.Open(ctx, dbCfg)
	if err != nil {
		t.Fatalf("check store.Open after failure: %v", err)
	}
	if pending, err := checkStore.Chat().PendingCallEvictions(ctx, "", "", 200); err != nil || len(pending) != 200 {
		_ = checkStore.Close()
		t.Fatalf("expected queued evictions preserved after failed startup, got len=%d err=%v", len(pending), err)
	}
	_ = checkStore.Close()

	// 2. Once LiveKit is healthy, startup must delete every queued room across all
	// batches BEFORE the server listens and answers readiness (/api/settings).
	mu.Lock()
	failDelete = false
	mu.Unlock()

	stopOK := make(chan os.Signal, 1)
	var readySnapshot int
	var missingAtReady []string
	var readinessCode int
	var readinessErr error

	err = runServerWithConfig(newCfg(), stopOK, func(addr string) {
		mu.Lock()
		readySnapshot = len(deletedBeforeReady)
		for room := range wantRooms {
			if _, ok := deletedBeforeReady[room]; !ok {
				missingAtReady = append(missingAtReady, room)
			}
		}
		mu.Unlock()

		client := &http.Client{Timeout: 5 * time.Second}
		resp, reqErr := client.Get("http://" + addr + "/api/settings")
		if reqErr != nil {
			readinessErr = reqErr
		} else {
			readinessCode = resp.StatusCode
			_ = resp.Body.Close()
		}
		stopOK <- syscall.SIGTERM
	})
	if err != nil {
		t.Fatalf("runServerWithConfig with healthy LiveKit failed: %v", err)
	}
	if readySnapshot != totalRooms || len(missingAtReady) != 0 {
		t.Fatalf("rooms deleted before readiness = %d/%d (missing=%d, first=%v)", readySnapshot, totalRooms, len(missingAtReady), missingAtReady[:min(5, len(missingAtReady))])
	}
	if readinessErr != nil || readinessCode != http.StatusOK {
		t.Fatalf("readiness GET /api/settings = %d err=%v, want 200", readinessCode, readinessErr)
	}

	verifyStore, err := store.Open(ctx, dbCfg)
	if err != nil {
		t.Fatalf("verify store.Open: %v", err)
	}
	defer verifyStore.Close()
	if pending, err := verifyStore.Chat().PendingCallEvictions(ctx, "", "", 200); err != nil || len(pending) != 0 {
		t.Fatalf("expected empty pending_call_evictions after startup, got len=%d err=%v", len(pending), err)
	}
}
