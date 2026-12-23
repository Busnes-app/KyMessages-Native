package api_test

import (
	"context"
	"fmt"
	"net"
	"net/url"
	"sync"
	"testing"
	"time"

	"github.com/Busnes-app/ky_server_base/internal/api"
	"github.com/Busnes-app/ky_server_base/internal/config"
	"github.com/Busnes-app/ky_server_base/internal/store"
	"github.com/Busnes-app/ky_server_base/internal/testdb"
)

// slowLink forwards TCP to target, delaying every chunk by delay each way: a database reached
// through a router, where each round trip costs about 2*delay whatever the query.
func slowLink(t *testing.T, target string, delay time.Duration) string {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	var wg sync.WaitGroup
	t.Cleanup(func() { _ = ln.Close(); wg.Wait() })
	pipe := func(dst, src net.Conn) {
		defer wg.Done()
		type chunk struct {
			at time.Time
			b  []byte
		}
		ch := make(chan chunk, 1024)
		go func() {
			defer close(ch)
			for {
				buf := make([]byte, 32<<10)
				n, err := src.Read(buf)
				if n > 0 {
					ch <- chunk{time.Now().Add(delay), buf[:n]}
				}
				if err != nil {
					return
				}
			}
		}()
		for c := range ch {
			time.Sleep(time.Until(c.at))
			if _, err := dst.Write(c.b); err != nil {
				break
			}
		}
		_ = dst.Close()
		_ = src.Close()
		for range ch {
		}
	}
	wg.Add(1)
	go func() {
		defer wg.Done()
		for {
			c, err := ln.Accept()
			if err != nil {
				return
			}
			s, err := net.Dial("tcp", target)
			if err != nil {
				_ = c.Close()
				continue
			}
			wg.Add(2)
			go pipe(s, c)
			go pipe(c, s)
		}
	}()
	return ln.Addr().String()
}

// At about 1,000 orgs the periodic storage report must finish within its one-minute tick with
// every org granted, also when each database round trip costs a few milliseconds (UAT reaches
// PostgreSQL through a router). Reporting used to take several round trips per org inside each
// 500-org batch's 5-second limit, so every batch timed out and no org was ever granted.
func TestPoolReportScalesToAThousandOrgs(t *testing.T) {
	t.Parallel()
	const orgs = 1200
	db := testdb.Config(t)
	seed := openTestStore(t, db)
	ctx := context.Background()
	for i := range orgs {
		org := fmt.Sprintf("00000000-0000-4000-8000-%012x", 0x100000+i)
		if _, err := seed.Chat().EnsureTenant(ctx, org); err != nil {
			t.Fatal(err)
		}
		if err := seed.Chat().ApplyTenantDirectory(ctx, store.TenantDirectoryEntry{TenantID: org, Status: store.TenantStatusActive, Enabled: true, Valid: true}); err != nil {
			t.Fatal(err)
		}
	}
	if db.Driver == "postgres" {
		u, err := url.Parse(db.DSN)
		if err != nil {
			t.Fatal(err)
		}
		u.Host = slowLink(t, u.Host, time.Millisecond)
		db.DSN = u.String()
		db.MaxOpenConns, db.MaxIdleConns = 25, 5 // production's pool (factory.go)
	}
	pool := &fakePool{headroom: 4096}
	cfg := &config.Config{
		Server:   config.ServerConfig{AppName: "KyMessages", AppURL: "https://chat.example.com"},
		Database: config.DatabaseConfig{DataDir: t.TempDir()},
		Security: config.SecurityConfig{SessionTTL: time.Hour, SessionSecret: "replica-shared-session-secret-0123456789"},
		SSO:      config.SSOConfig{KyIdentityHMACSecret: testMultiTenantHMAC},
		Tenancy:  config.TenancyConfig{Mode: config.TenancyMulti, StaffOrgID: testStaffOrg},
	}
	withPool(t, pool)(cfg)
	st := openTestStore(t, db)
	srv := api.NewServer(cfg, st)
	t.Cleanup(func() { srv.WaitDetached() })

	run, cancel := context.WithTimeout(ctx, 50*time.Second) // poolLoop's limit
	defer cancel()
	start := time.Now()
	if err := srv.RefreshPool(run, time.Now()); err != nil {
		t.Fatalf("storage report after %s: %v", time.Since(start), err)
	}
	t.Logf("%d orgs reported in %s over %d requests", orgs, time.Since(start), pool.calls.Load())
	usages, err := seed.Chat().PoolUsages(ctx, time.Now().UnixMilli(), "")
	if err != nil {
		t.Fatal(err)
	}
	granted := 0
	for _, u := range usages {
		if u.CeilingBytes != nil && *u.CeilingBytes == 4096 && u.ExpiresInMs != nil && u.ReportedBytes != nil {
			granted++
		}
	}
	if granted != orgs {
		t.Fatalf("%d of %d orgs granted", granted, orgs)
	}
	if n := pool.calls.Load(); n != (orgs+499)/500 {
		t.Fatalf("%d storage requests, want one per 500 orgs", n)
	}
}
