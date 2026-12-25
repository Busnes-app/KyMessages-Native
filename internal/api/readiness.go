package api

import (
	"context"
	"errors"
	"log"
	"net/http"
	"sync"
	"sync/atomic"
	"time"

	"github.com/Busnes-app/ky_server_base/internal/store"
)

const (
	// databaseCheckEvery is how often /readyz asks the database; probes in between read the answer.
	databaseCheckEvery = 2 * time.Second
	databaseCheckLimit = time.Second
	// databaseDownAfter is how long the database may fail before a replica stops being ready. All
	// replicas share it, so a failover must not take them all out of service.
	databaseDownAfter = 30 * time.Second
)

// databaseCheck is the cached answer of the last look at the database.
type databaseCheck struct {
	mu        sync.Mutex // one look at a time; others use the cached answer
	at        time.Time
	downSince atomic.Pointer[time.Time] // nil: the last look found it, or could not tell
	now       func() time.Time          // tests
}

// databaseDown reports whether every look at the database failed for databaseDownAfter. It never
// waits longer than databaseCheckLimit. A pool with every connection in use tells nothing: a busy
// replica stays in service.
func (s *Server) databaseDown(ctx context.Context) bool {
	c := &s.database
	now := time.Now
	if c.now != nil {
		now = c.now
	}
	if c.mu.TryLock() {
		if at := now(); c.at.IsZero() || at.Sub(c.at) >= databaseCheckEvery {
			pctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), databaseCheckLimit)
			err := s.store.Reachable(pctx)
			cancel()
			c.at = now()
			switch since := c.downSince.Load(); {
			case errors.Is(err, store.ErrPoolBusy):
			case err == nil:
				if since != nil {
					log.Printf("[READY] the database answers again after %s", at.Sub(*since).Round(time.Second))
				}
				c.downSince.Store(nil)
			case since == nil:
				log.Printf("[READY] the database does not answer: %v", err)
				c.downSince.Store(&at)
			}
		}
		c.mu.Unlock()
	}
	since := c.downSince.Load()
	return since != nil && now().Sub(*since) >= databaseDownAfter
}

// handleLivez says that the process answers, and nothing about what it depends on: a restart
// mends neither the database nor KyIdentity.
func (s *Server) handleLivez(w http.ResponseWriter, _ *http.Request) {
	s.writeJSON(w, http.StatusOK, map[string]string{"status": "ok"})
}

// handleReadyz is the replica's readiness: 503 tenancy_stale while the freshness limit refuses
// tenant traffic, 503 database_down once the database has failed for databaseDownAfter, else 200.
// A failing tenancy sync is named in the 200 long before that limit, for monitoring: the replica
// itself still serves. So is an erasure that does not finish.
func (s *Server) handleReadyz(w http.ResponseWriter, r *http.Request) {
	if s.databaseDown(r.Context()) {
		s.writeJSON(w, http.StatusServiceUnavailable, map[string]string{"status": "database_down"})
		return
	}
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
