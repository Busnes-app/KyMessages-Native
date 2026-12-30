package main

import (
	"context"
	"database/sql"
	"errors"
	"log"
	"strings"
	"time"

	"github.com/Busnes-app/ky_server_base/internal/api"
	"github.com/Busnes-app/ky_server_base/internal/crypto"
	"github.com/Busnes-app/ky_server_base/internal/store"
	"github.com/Busnes-app/ky_server_base/internal/store/migrations"
)

// jobGate reports whether this replica runs one tick of job, which runs every interval.
type jobGate func(ctx context.Context, job string, every time.Duration) bool

// everyReplica is single mode: every job runs in the one process, as it always has.
func everyReplica(context.Context, string, time.Duration) bool { return true }

// leasedJobs is multi mode: a tick runs only on the replica holding the job's lease. The lease
// lasts three ticks and each tick renews it, so a dead replica's jobs move within three ticks.
func leasedJobs(st store.Store) jobGate {
	holder := crypto.RandomHex(16)
	return func(ctx context.Context, job string, every time.Duration) bool {
		ok, err := st.AcquireLease(ctx, job, holder, 3*every)
		if err != nil && ctx.Err() == nil {
			log.Printf("[JOBS] %s lease unavailable: %v", job, err)
		}
		return ok
	}
}

// maintenanceLoop deletes expired QR pairings, suite replay IDs, the IDs of old directory
// messages, expired sessions and stale end-to-end encryption mail once a minute. done closes between ticks,
// so shutdown can wait for it before the store closes.
// It also prunes the counted limits, spent challenges and lobby sessions;
// keepIdleGuests (nil: never) says when idle lobby sessions must stay. Audit rows go after
// auditDays (0: never).
func maintenanceLoop(ctx context.Context, st store.Store, gate jobGate, auditDays int, keepIdleGuests func(context.Context) bool, done chan<- struct{}) {
	defer close(done)
	audit := auditSweep{days: auditDays}
	var sessions sessionSweep
	var directory directorySweep
	ticker := time.NewTicker(time.Minute)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			if gate(ctx, "maintenance", time.Minute) {
				sweepPairings(ctx, st)
				sweepSuiteReplay(ctx, st)
				directory.run(ctx, st, time.Now())
				sweepE2EEMailbox(ctx, st)
				audit.run(ctx, st, time.Now())
				sessions.run(ctx, st, time.Now())
				sweepShared(ctx, st, keepIdleGuests != nil && keepIdleGuests(ctx))
			}
		}
	}
}

func sweepPairings(ctx context.Context, st store.Store) {
	run, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	if err := st.Devices().CleanExpiredPairings(run); err != nil && ctx.Err() == nil {
		log.Printf("[DEVICES] expired pairing sweep failed: %v", err)
	}
}

func sweepShared(ctx context.Context, st store.Store, keepIdleGuests bool) {
	run, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	if err := st.PruneShared(run, keepIdleGuests); err != nil && ctx.Err() == nil {
		log.Printf("[JOBS] shared limit sweep failed: %v", err)
	}
}

func sweepSuiteReplay(ctx context.Context, st store.Store) {
	run, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	if err := st.SuiteReplay().Prune(run, time.Now().Unix()); err != nil && ctx.Err() == nil {
		log.Printf("[SUITE] replay ledger sweep failed: %v", err)
	}
}

// directoryEventKeep is how long a repeat of a directory message is recognised by its ID. KyIdentity
// keeps a delivered message for 7 days. The IDs from before a restore of it stay. Which message is
// the newest for a person is kept elsewhere and for good (directory_sync_state).
const directoryEventKeep = 14 * 24 * time.Hour

// directorySweep deletes the IDs of old directory messages, a batch per run. Once no batch is full
// the next run is due an hour later: each reads the whole table.
type directorySweep struct{ next time.Time }

func (d *directorySweep) run(ctx context.Context, st store.Store, now time.Time) {
	if now.Before(d.next) {
		return
	}
	run, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	more, err := st.SuiteReplay().SweepDirectoryEvents(run, now.Unix(), int64(directoryEventKeep/time.Second))
	if err != nil {
		if ctx.Err() == nil {
			log.Printf("[JOBS] sweep of directory message IDs failed: %v", err)
		}
		return
	}
	if !more {
		d.next = now.Add(time.Hour)
	}
}

// auditSweep deletes audit rows older than days (0: never), a batch per run. Once a batch is not
// full (or failed) the next run is due only after an hour: it reads the whole table then.
type auditSweep struct {
	days int
	next time.Time
}

func (a *auditSweep) run(ctx context.Context, st store.Store, now time.Time) {
	if a.days == 0 || now.Before(a.next) {
		return
	}
	run, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	n, err := st.Audit().PruneAudit(run, now.AddDate(0, 0, -a.days))
	if err != nil && ctx.Err() == nil {
		log.Printf("[AUDIT] sweep of old audit rows failed: %v", err)
	}
	if n < store.AuditPruneBatch {
		a.next = now.Add(time.Hour)
	}
}

// sessionSweep takes expired sessions away, a batch per run, and once there are none also their old
// records; the next run is due an hour later then.
type sessionSweep struct{ next time.Time }

func (s *sessionSweep) run(ctx context.Context, st store.Store, now time.Time) {
	if now.Before(s.next) {
		return
	}
	run, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	n, err := st.Sessions().CleanExpiredSessions(run)
	if err != nil {
		if ctx.Err() == nil {
			log.Printf("[JOBS] sweep of expired sessions failed: %v", err)
		}
		return
	}
	if n == 0 {
		s.next = now.Add(time.Hour)
	}
}

func sweepE2EEMailbox(ctx context.Context, st store.Store) {
	run, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	if err := st.E2EE().PruneToDevice(run, time.Now().Add(-api.E2EEMailboxTTL)); err != nil && ctx.Err() == nil {
		log.Printf("[E2EE] to-device mailbox sweep failed: %v", err)
	}
	if err := st.E2EE().PrunePairings(run, time.Now()); err != nil && ctx.Err() == nil {
		log.Printf("[E2EE] verification pairing sweep failed: %v", err)
	}
}

// agentExpiryLoop revokes idle (90d) and inactive-owner bot tokens (api.Server.ExpireIdleAgents)
// at its start and hourly. done closes between runs, so shutdown can wait before the store closes.
func agentExpiryLoop(ctx context.Context, expire func(context.Context, time.Time) error, gate jobGate, done chan<- struct{}) {
	defer close(done)
	ticker := time.NewTicker(time.Hour)
	defer ticker.Stop()
	for {
		if gate(ctx, "agent_expiry", time.Hour) {
			run, cancel := context.WithTimeout(ctx, 2*time.Minute)
			err := expire(run, time.Now())
			cancel()
			if err != nil && ctx.Err() == nil {
				log.Printf("[AGENTS] idle token expiry incomplete (retrying hourly): %v", err)
			}
		}
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
		}
	}
}

// attachmentSweepLoop expires abandoned unposted (staged) attachments at start and every
// 15 minutes. done closes between runs so shutdown waits cleanly before the store closes.
func attachmentSweepLoop(ctx context.Context, sweep func(context.Context, time.Time) (int, error), gate jobGate, done chan<- struct{}) {
	defer close(done)
	ticker := time.NewTicker(15 * time.Minute)
	defer ticker.Stop()
	for {
		if gate(ctx, "attachment_sweep", 15*time.Minute) {
			run, cancel := context.WithTimeout(ctx, 2*time.Minute)
			removed, err := sweep(run, time.Now())
			cancel()
			if err != nil && ctx.Err() == nil {
				log.Printf("[ATTACHMENTS] orphan sweep failed: %v", err)
			} else if removed > 0 {
				log.Printf("[ATTACHMENTS] purged %d expired staged attachment(s)", removed)
			}
		}
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
		}
	}
}

// poolLoop reports each org's attachment bytes to KyIdentity's storage pool and refreshes its
// grant once a minute (multi mode; api.Server.RefreshPool). done closes between runs.
func poolLoop(ctx context.Context, refresh func(context.Context, time.Time) error, gate jobGate, done chan<- struct{}) {
	defer close(done)
	ticker := time.NewTicker(time.Minute)
	defer ticker.Stop()
	for {
		if gate(ctx, "pool_report", time.Minute) {
			run, cancel := context.WithTimeout(ctx, 50*time.Second)
			_ = refresh(run, time.Now()) // logs its own outcome, and the next run retries
			cancel()
		}
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
		}
	}
}

// tenancyPollEvery is how often KyIdentity's org list is read: KyIdentity sends apps no org
// lifecycle webhook, so this bounds how long a suspended org keeps its sessions (fsn1 S6).
const tenancyPollEvery = 10 * time.Second

// tenancyFullSyncTimeout bounds the daily full read, which holds the lease for 3x as long.
// A full read applies only orgs that changed and checkpoints them, so one cut short resumes.
const tenancyFullSyncTimeout = 5 * time.Minute

// tenancyStartupWait is how long a start waits for its KyIdentity read before serving on a
// sync recorded in the last 24 hours; tenancyStartupReadTimeout bounds that read, in the
// background or, with no recent sync, before serving (its applied orgs persist, so a start
// cut short resumes on the next).
const (
	tenancyStartupWait        = time.Minute
	tenancyStartupReadTimeout = tenancyFullSyncTimeout
)

// leasedLoop runs job every interval on the replica holding its lease (multi mode). run gets a
// held func that renews the lease, for jobs that must stop between batches once it is lost.
func leasedLoop(ctx context.Context, job string, every time.Duration, gate jobGate, run func(ctx context.Context, held func() bool) error, done chan<- struct{}) {
	defer close(done)
	ticker := time.NewTicker(every)
	defer ticker.Stop()
	for {
		if gate(ctx, job, every) {
			rctx, cancel := context.WithTimeout(ctx, every)
			err := run(rctx, func() bool { return rctx.Err() == nil && gate(rctx, job, every) })
			cancel()
			if err != nil && ctx.Err() == nil {
				log.Printf("[JOBS] %s incomplete (retrying): %v", job, err)
			}
		}
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
		}
	}
}

// A replica looks at the background indexes again after indexRetryEvery while another one builds
// them. After a failed build, which reads the whole table, it doubles the wait up to indexRetryMax.
const (
	indexRetryEvery = time.Minute
	indexRetryMax   = time.Hour
)

// indexLoop builds the indexes no start waits for (store.BuildBackgroundIndexes), tries again
// until they are all there, and ends. Every replica runs it: one builds at a time.
func indexLoop(ctx context.Context, build func(context.Context) ([]string, error), done chan<- struct{}) {
	defer close(done)
	retry := indexRetryEvery
	for {
		start := time.Now()
		built, err := build(ctx)
		if len(built) > 0 {
			log.Printf("[DB] built %s in %s", strings.Join(built, ", "), time.Since(start).Round(time.Millisecond))
		}
		if err == nil || ctx.Err() != nil {
			return
		}
		wait := indexRetryEvery
		if !errors.Is(err, migrations.ErrIndexBuildBusy) {
			wait, retry = retry, min(2*retry, indexRetryMax)
			log.Printf("[DB] index build failed (next try in %s; everything works without it, more slowly): %v", wait, err)
		}
		select {
		case <-ctx.Done():
			return
		case <-time.After(wait):
		}
	}
}

// dbPoolLoop logs this replica's PostgreSQL connection pool once a minute when callers had to
// wait for a connection in that minute: counts and times only, never a query or user data. A
// stall then shows whether the pool was full (store.openPGPool).
func dbPoolLoop(ctx context.Context, st store.Store, done chan<- struct{}) {
	defer close(done)
	pool, ok := st.(interface{ PoolStats() (sql.DBStats, bool) })
	if !ok {
		return
	}
	last, ok := pool.PoolStats()
	if !ok {
		return
	}
	ticker := time.NewTicker(time.Minute)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
		}
		s, _ := pool.PoolStats()
		if s.WaitCount > last.WaitCount {
			log.Printf("[DB] connection pool: %d open (%d in use, %d idle, limit %d); %d waits for a connection took %s in the last minute; closed %d over the idle limit, %d past their lifetime",
				s.OpenConnections, s.InUse, s.Idle, s.MaxOpenConnections, s.WaitCount-last.WaitCount, (s.WaitDuration - last.WaitDuration).Round(time.Millisecond),
				s.MaxIdleClosed-last.MaxIdleClosed, s.MaxLifetimeClosed-last.MaxLifetimeClosed)
		}
		last = s
	}
}
