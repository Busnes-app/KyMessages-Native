package api_test

import (
	"context"
	"fmt"
	"net"
	"net/url"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/Busnes-app/ky_server_base/internal/api"
	"github.com/Busnes-app/ky_server_base/internal/config"
	"github.com/Busnes-app/ky_server_base/internal/store"
	"github.com/Busnes-app/ky_server_base/internal/testdb"
)

// countingLink forwards TCP to target and counts the round trips: each time the client sends
// after the server did. How often a message is split does not matter.
func countingLink(t *testing.T, target string) (addr string, roundTrips *atomic.Int64) {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	var wg sync.WaitGroup
	t.Cleanup(func() { _ = ln.Close(); wg.Wait() })
	roundTrips = new(atomic.Int64)
	pipe := func(dst, src net.Conn, saw func()) {
		defer wg.Done()
		defer dst.Close()
		defer src.Close()
		buf := make([]byte, 32<<10)
		for {
			n, err := src.Read(buf)
			if n > 0 {
				saw()
				if _, err := dst.Write(buf[:n]); err != nil {
					return
				}
			}
			if err != nil {
				return
			}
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
			var answered atomic.Bool
			answered.Store(true)
			wg.Add(2)
			go pipe(s, c, func() {
				if answered.Swap(false) {
					roundTrips.Add(1)
				}
			})
			go pipe(c, s, func() { answered.Store(true) })
		}
	}()
	return ln.Addr().String(), roundTrips
}

// The periodic storage report costs a fixed number of database round trips per batch of 500 orgs.
// Reporting used to take several per org inside each batch's 5-second limit, so with about 1,000
// orgs and a database behind a router every batch timed out and no org was ever granted. The round
// trips are the proof, not the time: a busy machine can take longer than the limit.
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
	var roundTrips *atomic.Int64 // PostgreSQL only
	if db.Driver == "postgres" {
		u, err := url.Parse(db.DSN)
		if err != nil {
			t.Fatal(err)
		}
		u.Host, roundTrips = countingLink(t, u.Host)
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

	const hang = 5 * time.Minute
	api.SetPoolBatchLimitForTest(srv, hang)
	run, cancel := context.WithTimeout(ctx, hang)
	defer cancel()
	var before int64
	if roundTrips != nil {
		before = roundTrips.Load()
	}
	if err := srv.RefreshPool(run, time.Now()); err != nil {
		t.Fatal(err)
	}
	if roundTrips != nil {
		// About 50 for the 3 batches. One more per org would add 1,200.
		n := roundTrips.Load() - before
		t.Logf("%d round trips for %d orgs", n, orgs)
		if n > 100 {
			t.Fatalf("%d database round trips for %d orgs, want a fixed number per batch", n, orgs)
		}
	}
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
