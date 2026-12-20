package api

import (
	"context"
	"errors"
	"log"
	"net/http"
	"strconv"
	"sync"
	"sync/atomic"
	"time"

	"github.com/Busnes-app/ky_server_base/internal/sso"
	"github.com/Busnes-app/ky_server_base/internal/store"
)

// Serving-time tenancy freshness (multi mode, tenancy design §7.4). A replica may start on a
// KyIdentity sync any replica recorded within sso.StartupSyncMaxAge; the same limit holds while
// it serves. Once no replica has recorded a successful sync for that long (KyIdentity
// unreachable, or every sync failing), stored org admission is too old to trust: a suspension,
// deletion or erasure KyIdentity made since could be missing. Tenant traffic then fails closed
// (503 tenancy_stale) until a sync succeeds.

const (
	// tenancyFreshnessEvery is how often the shared sync time is re-read; between reads a
	// request costs two atomic loads.
	tenancyFreshnessEvery = 10 * time.Second
	tenancyFreshnessRead  = 2 * time.Second
)

type tenancyFreshness struct {
	enabled  atomic.Bool
	syncedAt atomic.Int64 // Unix seconds of the last sync any replica recorded; 0 is none
	checked  atomic.Int64 // Unix nanoseconds of the last read; 0 forces a read
	mu       sync.Mutex   // one re-read at a time; others use the cached value
	future   atomic.Bool  // a future sync time was logged; cleared once times are sane
}

// EnforceTenancyFreshness turns the serving-time freshness limit on (multi mode; single mode is
// unaffected). cmd/server calls it once the start-up sync has let the replica serve.
func (s *Server) EnforceTenancyFreshness(ctx context.Context) error {
	if !s.config.Tenancy.IsMultiTenant() {
		return nil
	}
	if err := s.readTenancyFreshness(ctx); err != nil {
		return err
	}
	s.freshness.enabled.Store(true)
	return nil
}

func (s *Server) readTenancyFreshness(ctx context.Context) error {
	rctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), tenancyFreshnessRead)
	defer cancel()
	v, err := s.store.Settings().GetSetting(rctx, sso.SettingSyncedAt)
	if errors.Is(err, store.ErrNotFound) {
		v, err = "0", nil
	}
	if err != nil {
		return err
	}
	at, _ := strconv.ParseInt(v, 10, 64)
	s.freshness.syncedAt.Store(at)
	return nil
}

// noteTenancySynced makes the next check re-read the shared sync time (a local sync succeeded).
func (s *Server) noteTenancySynced() { s.freshness.checked.Store(0) }

// tenancyStale reports whether tenant traffic must be refused: the limit is on and the last
// sync any replica recorded is at least sso.StartupSyncMaxAge old, or more than
// sso.SyncClockSkew in the future (a fast clock cannot stretch the limit). A failed re-read keeps the
// cached time, which only ages, so it never extends service.
func (s *Server) tenancyStale(ctx context.Context) bool {
	f := &s.freshness
	if !f.enabled.Load() {
		return false
	}
	now := s.now()
	if now.Sub(time.Unix(0, f.checked.Load())) >= tenancyFreshnessEvery && f.mu.TryLock() {
		if err := s.readTenancyFreshness(ctx); err != nil {
			log.Printf("[TENANCY] last sync time unreadable: %v", err)
		}
		f.checked.Store(now.UnixNano())
		f.mu.Unlock()
	}
	fresh, future := sso.SyncAgeFresh(f.syncedAt.Load(), now)
	if future && !f.future.Swap(true) {
		log.Printf("[TENANCY] ALERT: last sync time is more than %s ahead of this replica's clock; refusing tenant traffic until a sync records a sane time", sso.SyncClockSkew)
	} else if !future {
		f.future.Store(false)
	}
	return !fresh
}

// tenancyFreshnessExempt are the /api/ routes served while stale: the public settings the SPA
// and probes read, and KyIdentity's own signed deliveries (directory sync and back-channel
// logout), which only narrow access and must keep applying.
func tenancyFreshnessExempt(path string) bool {
	switch path {
	case "/api/settings", "/api/sso/kyidentity/sync", "/api/sso/kyidentity/logout":
		return true
	}
	return false
}

func (s *Server) writeTenancyStale(w http.ResponseWriter) {
	w.Header().Set("Retry-After", "30")
	s.writeJSON(w, http.StatusServiceUnavailable, map[string]string{
		"error": "Organization directory is out of date: no KyIdentity sync within " + sso.StartupSyncMaxAge.String() + "; try again shortly",
		"code":  "tenancy_stale",
	})
}

// handleReadyz is the replica's readiness: 503 tenancy_stale while the freshness limit refuses
// tenant traffic, else 200.
func (s *Server) handleReadyz(w http.ResponseWriter, r *http.Request) {
	if s.tenancyStale(r.Context()) {
		s.writeJSON(w, http.StatusServiceUnavailable, map[string]string{"status": "tenancy_stale"})
		return
	}
	s.writeJSON(w, http.StatusOK, map[string]string{"status": "ok"})
}
