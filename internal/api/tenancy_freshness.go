package api

import (
	"context"
	"errors"
	"fmt"
	"log"
	"net/http"
	"sync"
	"sync/atomic"
	"time"

	"github.com/Busnes-app/ky_server_base/internal/chat"
	"github.com/Busnes-app/ky_server_base/internal/sso"
	"github.com/Busnes-app/ky_server_base/internal/store"
)

// Serving-time tenancy freshness (multi mode, tenancy design §7.4). A replica may start on a
// KyIdentity sync any replica recorded within sso.StartupSyncMaxAge; the same limit holds while
// it serves. Once no replica has recorded a successful sync for that long (KyIdentity
// unreachable, or every sync failing), stored org admission is too old to trust: a suspension,
// deletion or erasure KyIdentity made since could be missing. Tenant traffic then fails closed
// (503 tenancy_stale) until a sync succeeds.

// errTenancyStale is isTenantActive's answer while stale: undecided, never "inactive", so a
// live socket closes as unavailable and its client keeps its session and device.
var errTenancyStale = fmt.Errorf("organization directory out of date: %w", chat.ErrUnavailable)

const (
	// tenancyFreshnessEvery is how often the shared sync age is re-read; between reads a
	// request costs two atomic loads and a monotonic clock read.
	tenancyFreshnessEvery = 10 * time.Second
	tenancyFreshnessRead  = 2 * time.Second
)

// freshnessReading is one read of the last sync's age, measured on the database clock, and the
// local monotonic time of that read. The current age is age plus the monotonic time elapsed
// since: no wall clock, this replica's or another's, enters it.
type freshnessReading struct {
	age    time.Duration
	synced bool // a sync is on record
	at     time.Time

	oldestErasure time.Time // zero: none open
}

type tenancyFreshness struct {
	enabled atomic.Bool
	reading atomic.Pointer[freshnessReading]
	force   atomic.Bool // a local sync succeeded: re-read at the next check
	mu      sync.Mutex  // one re-read at a time; others use the cached reading
	ahead   atomic.Bool // a sync time ahead of the database clock was logged

	guestsUnservedAt atomic.Int64 // unix nanos of the last guestsServed that failed (guest_hold.go)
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
	age, err := s.store.Chat().TenancySettingAge(rctx, sso.SettingSyncedAt)
	r := &freshnessReading{age: age, synced: err == nil, at: time.Now()} // monotonic
	if err != nil && !errors.Is(err, store.ErrNotFound) && !errors.Is(err, store.ErrInvalidInput) {
		return err // unreadable: the caller keeps aging the cached reading
	}
	if open, err := s.store.Chat().OpenErasures(rctx); err != nil {
		log.Printf("[ERASURE] open erasures unreadable: %v", err)
		if last := s.freshness.reading.Load(); last != nil {
			r.oldestErasure = last.oldestErasure // an overdue one stays reported
		}
	} else if len(open) > 0 {
		r.oldestErasure = open[0].Since
	}
	s.freshness.reading.Store(r)
	return nil
}

// noteTenancySynced makes the next check re-read the shared sync age (a local sync succeeded).
func (s *Server) noteTenancySynced() { s.freshness.force.Store(true) }

// tenancyStale reports whether tenant traffic must be refused: the limit is on and the last
// sync any replica recorded is not sso.SyncAgeFresh by the database clock (24 h or older, or
// ahead of that clock). A failed re-read keeps the cached reading, whose age keeps growing
// with monotonic time, so it never extends service.
func (s *Server) tenancyStale(ctx context.Context) bool {
	f := &s.freshness
	if !f.enabled.Load() {
		return false
	}
	r := f.reading.Load()
	if (r == nil || f.force.Load() || time.Since(r.at) >= tenancyFreshnessEvery) && f.mu.TryLock() {
		f.force.Store(false)
		if err := s.readTenancyFreshness(ctx); err != nil {
			log.Printf("[TENANCY] last sync time unreadable: %v", err)
			if r != nil { // retry after the interval, still aging the old reading
				f.reading.Store(&freshnessReading{age: r.age + time.Since(r.at), synced: r.synced, at: time.Now()})
			}
		}
		f.mu.Unlock()
		r = f.reading.Load()
	}
	if r == nil || !r.synced {
		return true
	}
	age := r.age + time.Since(r.at)
	if ahead := age < -sso.SyncAgeTolerance; ahead && !f.ahead.Swap(true) {
		log.Printf("[TENANCY] ALERT: last sync time is %s ahead of the database clock; refusing tenant traffic until a sync records a sane time", (-age).Round(time.Second))
	} else if !ahead {
		f.ahead.Store(false)
	}
	return !sso.SyncAgeFresh(age)
}

// tenancyFreshnessExempt are the /api/ routes served while stale: the public settings the SPA
// and probes read (public tier only while stale), and KyIdentity's own signed deliveries (directory sync and back-channel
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

// tenancySyncLate is how long the tenancy sync may fail before /readyz says so. It runs every 10 s
// and records its time at least once a minute.
const tenancySyncLate = 5 * time.Minute

// tenancySyncFailing reports whether no replica has recorded a sync for tenancySyncLate. Call it
// after tenancyStale, which keeps the reading fresh.
func (s *Server) tenancySyncFailing() bool {
	r := s.freshness.reading.Load()
	return s.freshness.enabled.Load() && (r == nil || !r.synced || r.age+time.Since(r.at) >= tenancySyncLate)
}

// handleReadyz is the replica's readiness: 503 tenancy_stale while the freshness limit refuses
// tenant traffic, else 200. A failing tenancy sync is named in the 200 long before that limit, for
// monitoring: the replica itself still serves. So is an erasure that does not finish.
func (s *Server) handleReadyz(w http.ResponseWriter, r *http.Request) {
	if s.tenancyStale(r.Context()) {
		s.writeJSON(w, http.StatusServiceUnavailable, map[string]string{"status": "tenancy_stale"})
		return
	}
	out := map[string]string{"status": "ok"}
	if s.tenancySyncFailing() {
		out["tenancy_sync"] = "failing"
	}
	if r := s.freshness.reading.Load(); r != nil && !r.oldestErasure.IsZero() && time.Since(r.oldestErasure) >= erasureLate {
		out["erasures"] = "overdue"
	}
	s.writeJSON(w, http.StatusOK, out)
}
