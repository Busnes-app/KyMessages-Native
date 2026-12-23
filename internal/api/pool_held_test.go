package api_test

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"net/http"
	"slices"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/Busnes-app/ky_server_base/internal/api"
	"github.com/Busnes-app/ky_server_base/internal/config"
	"github.com/Busnes-app/ky_server_base/internal/store"
	"github.com/Busnes-app/ky_server_base/internal/testdb"
)

// failPoolStore fails every grant write while fail is set.
type failPoolStore struct {
	store.Store
	fail *atomic.Bool
	seen *poolCalls    // optional
	late *atomic.Int64 // optional: ms by which each report counts as numbered earlier
}

// poolCalls observes a store's grant writes and lease calls.
type poolCalls struct {
	mu      sync.Mutex
	onWrite func()                      // runs once, just before the next grant write
	writes  []int                       // grants per write
	leases  map[string][]poolLeaseAsked // per lease name, batch acquisitions only
	renews  int                         // batch acquisitions
}

type poolLeaseAsked struct {
	holder string
	ttl    time.Duration
}

// asked returns every batch request for org's report lease since the last call.
func (c *poolCalls) asked(org string) []poolLeaseAsked {
	c.mu.Lock()
	defer c.mu.Unlock()
	asked := c.leases["pool-report:"+org]
	delete(c.leases, "pool-report:"+org)
	return asked
}

func (s failPoolStore) AcquireLeases(ctx context.Context, leases []store.Lease, ttl time.Duration) ([]string, error) {
	if s.seen != nil {
		s.seen.mu.Lock()
		s.seen.renews++
		if s.seen.leases == nil {
			s.seen.leases = map[string][]poolLeaseAsked{}
		}
		for _, l := range leases {
			s.seen.leases[l.Name] = append(s.seen.leases[l.Name], poolLeaseAsked{l.Holder, ttl})
		}
		s.seen.mu.Unlock()
	}
	return s.Store.AcquireLeases(ctx, leases, ttl)
}

func (s failPoolStore) Chat() store.ChatStore { return failPoolChat{s.Store.Chat(), s} }

type failPoolChat struct {
	store.ChatStore
	s failPoolStore
}

func (c failPoolChat) NextPoolReports(ctx context.Context, ids []string) ([]store.PoolReportNumber, []string, error) {
	numbered, skipped, err := c.ChatStore.NextPoolReports(ctx, ids)
	if c.s.late != nil {
		for i := range numbered {
			numbered[i].AtMs -= c.s.late.Load()
		}
	}
	return numbered, skipped, err
}

func (c failPoolChat) SetPoolGrants(ctx context.Context, grants []store.PoolGrant) ([]string, error) {
	if c.s.seen != nil {
		c.s.seen.mu.Lock()
		hook := c.s.seen.onWrite
		c.s.seen.onWrite = nil
		c.s.seen.writes = append(c.s.seen.writes, len(grants))
		c.s.seen.mu.Unlock()
		if hook != nil {
			hook()
		}
	}
	if c.s.fail.Load() {
		return nil, errors.New("grant write failed")
	}
	return c.ChatStore.SetPoolGrants(ctx, grants)
}

// A grant whose write failed is not lost: its org is not reported again until it is stored, and
// the next tick stores it before anything else, even with no org due. So does an upload of that
// org.
func TestPoolHeldGrantIsStoredFirst(t *testing.T) {
	t.Parallel()
	e, fail, _ := newHeldPoolEnv(t)
	ctx := t.Context()
	calls := e.pool.calls.Load()
	reported := func() bool { return e.pool.calls.Load() != calls }
	if err := e.a.RefreshPool(ctx, time.Now().Add(6*time.Minute)); !errors.Is(err, store.ErrPoolUnavailable) || reported() {
		t.Fatalf("tick with a held grant = %v (reported: %v), want ErrPoolUnavailable and no report", err, reported())
	}
	fail.Store(false)
	if err := e.a.RefreshPool(ctx, time.Now()); err != nil { // no org is due
		t.Fatal(err)
	}
	if reported() {
		t.Fatal("the held grant needed a new report")
	}
	wantCeiling(t, e.st, replicaOrgA, 1000, "writes work again")

	// Held again; the org's own upload stores it before it reports (that report gets no answer).
	e.pool.set("", 500)
	fail.Store(true)
	if err := e.a.RefreshPool(ctx, time.Now().Add(6*time.Minute)); err == nil {
		t.Fatal("a failed grant write was not reported")
	}
	wantCeiling(t, e.st, replicaOrgA, 1000, "held again")
	fail.Store(false)
	e.pool.set("wrong_seq", 1<<20)
	wantPool(t, e.upload(t, e.a, 2000), http.StatusRequestEntityTooLarge, "org_storage_full", "upload above both ceilings")
	wantCeiling(t, e.st, replicaOrgA, 500, "after the upload")
}

// newHeldPoolEnv is two replicas with org A's 4096-byte grant stored, then a lower ceiling of
// 1000 that replica a got but could not store: writes fail until fail is cleared. KyIdentity is
// down from then on, so a report numbered meanwhile gets no answer.
func newHeldPoolEnv(t *testing.T) (e *poolEnv, fail *atomic.Bool, seen *poolCalls) {
	t.Helper()
	pool := &fakePool{headroom: 4096}
	fail, seen = new(atomic.Bool), &poolCalls{}
	a, b, st, cfg := newReplicasWithStore(t, func(s store.Store) store.Store {
		return failPoolStore{Store: s, fail: fail, seen: seen}
	}, withPool(t, pool), func(cfg *config.Config) {
		cfg.Attachments.MaxUploadBytes = 8192
		cfg.Attachments.MaxPendingUserBytes = 1 << 20
		cfg.Attachments.PendingTTL = time.Hour
	})
	_, tok := createOrgUser(t, st, "usr_held", "held", "user", replicaOrgA)
	room := roomOf(t, doBearerJSON(t, a, http.MethodPost, "/api/v1/rooms", tok, map[string]any{"kind": store.RoomKindChannel, "name": "held"}, nil))
	e = &poolEnv{a: a, b: b, st: st, cfg: cfg, pool: pool, tok: tok, roomID: room}
	if err := a.RefreshPool(t.Context(), time.Now()); err != nil {
		t.Fatal(err)
	}
	pool.set("", 1000)
	fail.Store(true)
	if err := a.RefreshPool(t.Context(), time.Now().Add(6*time.Minute)); err == nil {
		t.Fatal("a failed grant write was not reported")
	}
	wantCeiling(t, st, replicaOrgA, 4096, "write failed")
	pool.set("down", 0)
	return e, fail, seen
}

func wantCeiling(t *testing.T, st store.Store, org string, want int64, what string) {
	t.Helper()
	u, err := st.Chat().PoolUsages(t.Context(), time.Now().UnixMilli(), org)
	if err != nil || len(u) != 1 || u[0].CeilingBytes == nil || *u[0].CeilingBytes != want {
		t.Fatalf("%s: org %s = %+v %v, want ceiling %d", what, org, u, err, want)
	}
}

// A held grant counts as held until its write succeeded: an upload that reports its org between
// the retry's start and its write must not number a report that makes the grant void.
func TestPoolHeldGrantSurvivesAnUploadDuringItsRetry(t *testing.T) {
	t.Parallel()
	e, fail, seen := newHeldPoolEnv(t)
	fail.Store(false)
	asked := seen.asked(replicaOrgA)
	holder := asked[len(asked)-1].holder
	uploaded := false
	seen.mu.Lock()
	seen.onWrite = func() {
		uploaded = true
		// As if the lease ran out: the replica's own record alone must stop the report.
		if err := e.st.ReleaseLease(t.Context(), "pool-report:"+replicaOrgA, holder); err != nil {
			t.Error(err)
		}
		e.upload(t, e.a, 5000) // more than the stored ceiling: reports the org first
	}
	seen.mu.Unlock()
	if err := e.a.StoreHeldPoolGrants(t.Context()); err != nil {
		t.Fatal(err)
	}
	if !uploaded {
		t.Fatal("the retry wrote nothing")
	}
	wantCeiling(t, e.st, replicaOrgA, 1000, "after the retry")
}

// While one replica holds an org's lower ceiling it keeps the org's report lease, so another
// replica cannot number a report that makes the ceiling void. Each retry renews the lease, and
// storing the grant releases it.
func TestPoolHeldGrantKeepsOtherReplicasFromReporting(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	e, fail, seen := newHeldPoolEnv(t)
	due := time.Now().Add(6 * time.Minute)
	asked := seen.asked(replicaOrgA)
	held := asked[len(asked)-1]
	if held.ttl != 3*api.PoolGrantRetryEvery {
		t.Fatalf("held org's lease lasts %s, want three retries", held.ttl)
	}
	calls := e.pool.calls.Load()
	notReported := func(srv *api.Server, what string) {
		t.Helper()
		if err := srv.RefreshPool(ctx, due); !errors.Is(err, store.ErrPoolUnavailable) {
			t.Fatalf("%s = %v, want ErrPoolUnavailable for the held org", what, err)
		}
		if e.pool.calls.Load() != calls {
			t.Fatalf("%s reported the held org", what)
		}
	}
	notReported(e.b, "other replica's report")
	seen.asked(replicaOrgA)
	// The holding replica renews the lease, once, and does not ask for it again to report.
	notReported(e.a, "own report")
	if asked := seen.asked(replicaOrgA); len(asked) != 1 || asked[0] != held {
		t.Fatalf("lease requests = %+v, want one renewal of %+v", asked, held)
	}
	notReported(e.b, "other replica's report after a retry")

	fail.Store(false)
	if err := e.a.StoreHeldPoolGrants(ctx); err != nil {
		t.Fatal(err)
	}
	wantCeiling(t, e.st, replicaOrgA, 1000, "writes work again")
	e.pool.set("", 700)
	if err := e.b.RefreshPool(ctx, due); err != nil {
		t.Fatalf("other replica once the grant is stored: %v", err)
	}
	wantCeiling(t, e.st, replicaOrgA, 700, "other replica's report")
}

// newHeldBatch is a replica holding 501 orgs' 4096-byte grants, none of them stored: writes
// fail until fail is cleared.
func newHeldBatch(t *testing.T, dbCfg config.DatabaseConfig) (a *api.Server, st store.Store, pool *fakePool, fail *atomic.Bool, seen *poolCalls, orgs []string) {
	t.Helper()
	ctx := t.Context()
	pool, fail, seen = &fakePool{headroom: 4096}, new(atomic.Bool), &poolCalls{}
	a, _, st, _ = newReplicasOn(t, dbCfg, func(s store.Store) store.Store {
		return failPoolStore{Store: s, fail: fail, seen: seen}
	}, withPool(t, pool))
	fail.Store(true)
	for i := range 501 {
		org := fmt.Sprintf("00000000-0000-4000-8000-%012x", 0x100000+i)
		orgs = append(orgs, org)
		if _, err := st.Chat().EnsureTenant(ctx, org); err != nil {
			t.Fatal(err)
		}
		if err := st.Chat().ApplyTenantDirectory(ctx, store.TenantDirectoryEntry{TenantID: org, Status: store.TenantStatusActive, Enabled: true, Valid: true}); err != nil {
			t.Fatal(err)
		}
		// Reported 100 at a time: a slow machine may not report 500 within poolSyncTimeout.
		if len(orgs)%100 == 0 || len(orgs) == 501 {
			if err := a.RefreshPool(ctx, time.Now()); err == nil {
				t.Fatal("failed grant writes were not reported")
			}
		}
	}
	return a, st, pool, fail, seen, orgs
}

// ceilings returns every org's stored ceiling, 0 for none.
func ceilings(t *testing.T, st store.Store) map[string]int64 {
	t.Helper()
	usages, err := st.Chat().PoolUsages(t.Context(), time.Now().UnixMilli(), "")
	if err != nil {
		t.Fatal(err)
	}
	stored := make(map[string]int64, len(usages))
	for _, u := range usages {
		if u.CeilingBytes != nil {
			stored[u.TenantID] = *u.CeilingBytes
		}
	}
	return stored
}

// Held grants are stored in batches of at most 500 orgs: PostgreSQL takes 65,535 parameters per
// statement, six per grant.
func TestPoolHeldGrantsAreStoredInBatches(t *testing.T) {
	t.Parallel()
	a, st, _, fail, seen, orgs := newHeldBatch(t, testdb.Config(t))
	fail.Store(false)
	seen.mu.Lock()
	seen.writes = nil
	seen.mu.Unlock()
	if err := a.StoreHeldPoolGrants(t.Context()); err != nil {
		t.Fatal(err)
	}
	total := 0
	for _, n := range seen.writes {
		if total += n; n > 500 {
			t.Fatalf("one write of %d grants", n)
		}
	}
	if len(seen.writes) != 2 || total != len(orgs) {
		t.Fatalf("writes of %v grants, want %d in two", seen.writes, len(orgs))
	}
	stored := ceilings(t, st)
	for _, org := range orgs {
		if stored[org] != 4096 {
			t.Fatalf("%s: held grant not stored (ceiling %d)", org, stored[org])
		}
	}
}

// An org whose row stays locked costs no other org anything: the grants held with its own are
// stored by the first retry, and the others are reported again, also when the locked row is that
// of an org due in the same batch. Its own grant is stored once the row is free.
func TestPoolStuckOrgHoldsUpNoOther(t *testing.T) {
	t.Parallel()
	dbCfg := testdb.Config(t)
	if dbCfg.Driver != "postgres" {
		t.Skip("PostgreSQL only: SQLite has no row locks")
	}
	ctx, cancel := context.WithTimeout(t.Context(), time.Minute)
	t.Cleanup(cancel)
	a, st, pool, fail, seen, orgs := newHeldBatch(t, dbCfg)
	fail.Store(false)
	db, err := sql.Open("pgx", dbCfg.DSN)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = db.Close() })
	lock := func(org string) (release func()) {
		t.Helper()
		tx, err := db.BeginTx(context.Background(), nil)
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = tx.Rollback() })
		if _, err := tx.Exec(`SELECT 1 FROM tenants WHERE id = $1 FOR UPDATE`, org); err != nil {
			t.Fatal(err)
		}
		return func() { _ = tx.Rollback() }
	}
	held, due := orgs[250], orgs[100]
	want := func(what string, others, heldWant, dueWant int64) {
		t.Helper()
		stored := ceilings(t, st)
		for _, org := range orgs {
			w := others
			switch org {
			case held:
				w = heldWant
			case due:
				w = dueWant
			}
			if stored[org] != w {
				t.Fatalf("%s: %s has ceiling %d, want %d", what, org, stored[org], w)
			}
		}
	}

	releaseHeld := lock(held)
	if err := a.StoreHeldPoolGrants(ctx); !errors.Is(err, store.ErrPoolUnavailable) {
		t.Fatalf("retry with a locked row = %v, want ErrPoolUnavailable", err)
	}
	want("first retry", 4096, 0, 4096)

	releaseDue := lock(due)
	pool.set("", 5000)
	endLeases(t, db)
	if err := a.RefreshPool(ctx, time.Now().Add(6*time.Minute)); !errors.Is(err, store.ErrPoolUnavailable) {
		t.Fatalf("report with locked rows = %v, want ErrPoolUnavailable", err)
	}
	want("report", 5000, 0, 4096)

	releaseHeld()
	if err := a.StoreHeldPoolGrants(ctx); err != nil {
		t.Fatal(err)
	}
	want("held org's row free", 5000, 4096, 4096)
	releaseDue()
	endLeases(t, db)
	if err := a.RefreshPool(ctx, time.Now().Add(6*time.Minute)); err != nil {
		t.Fatal(err)
	}
	want("both rows free", 5000, 5000, 5000)

	// Locked only after its report was numbered: that one grant is held, and no other.
	pool.set("", 6000)
	var release func()
	seen.mu.Lock()
	seen.onWrite = func() { release = lock(held) }
	seen.mu.Unlock()
	endLeases(t, db)
	if err := a.RefreshPool(ctx, time.Now().Add(6*time.Minute)); !errors.Is(err, store.ErrPoolUnavailable) {
		t.Fatalf("report whose grant met a locked row = %v, want ErrPoolUnavailable", err)
	}
	want("locked before the write", 6000, 5000, 6000)
	release()
	seen.mu.Lock()
	seen.writes = nil
	seen.mu.Unlock()
	if err := a.StoreHeldPoolGrants(ctx); err != nil {
		t.Fatal(err)
	}
	if !slices.Equal(seen.writes, []int{1}) {
		t.Fatalf("retry wrote %v grants, want the one held", seen.writes)
	}
	want("free again", 6000, 6000, 6000)
}

// Report leases are renewed together, whoever holds them, and an org whose lease row stays locked
// costs no other org anything: every held grant is stored by the first retry (the report number
// fences it, not the lease), and only that org's next report waits. So does an org whose own row
// is locked while its stale answer is fenced.
func TestPoolLockedLeaseHoldsUpNoOther(t *testing.T) {
	t.Parallel()
	dbCfg := testdb.Config(t)
	if dbCfg.Driver != "postgres" {
		t.Skip("PostgreSQL only: SQLite has no row locks")
	}
	a, st, pool, fail, seen, orgs := newHeldBatch(t, dbCfg)
	fail.Store(false)
	db, err := sql.Open("pgx", dbCfg.DSN)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = db.Close() })
	lock := func(query, id string) (release func()) {
		tx, err := db.BeginTx(context.Background(), nil)
		if err != nil {
			t.Error(err)
			return func() {}
		}
		t.Cleanup(func() { _ = tx.Rollback() })
		if _, err := tx.Exec(query, id); err != nil {
			t.Error(err)
		}
		return func() { _ = tx.Rollback() }
	}
	const lease = `SELECT 1 FROM job_leases WHERE name = $1 FOR UPDATE`
	stuck := orgs[250]
	want := func(what string, others, stuckWant int64) {
		t.Helper()
		stored := ceilings(t, st)
		for _, org := range orgs {
			w := others
			if org == stuck {
				w = stuckWant
			}
			if stored[org] != w {
				t.Fatalf("%s: %s has ceiling %d, want %d", what, org, stored[org], w)
			}
		}
	}

	release := lock(lease, "pool-report:"+stuck)
	seen.mu.Lock()
	seen.renews = 0
	seen.mu.Unlock()
	// As the job runs it: one retry has 10 seconds.
	ctx, cancel := context.WithTimeout(t.Context(), api.PoolGrantRetryEvery)
	defer cancel()
	if err := a.StoreHeldPoolGrants(ctx); err != nil {
		t.Fatalf("retry with a locked lease = %v", err)
	}
	if seen.renews != 2 {
		t.Fatalf("%d renewals for 501 grants held from 6 reports, want two of at most 500", seen.renews)
	}
	want("first retry", 4096, 4096)

	pool.set("", 5000)
	endLeases(t, db)
	if err := a.RefreshPool(t.Context(), time.Now().Add(6*time.Minute)); !errors.Is(err, store.ErrPoolUnavailable) {
		t.Fatalf("report with a locked lease = %v, want ErrPoolUnavailable", err)
	}
	want("report", 5000, 4096)
	release()

	pool.set("", 6000)
	pool.mu.Lock()
	pool.staleOrg, pool.staleSeq = stuck, 1000
	pool.mu.Unlock()
	var once sync.Once
	pool.beforeReply = func(int64) {
		once.Do(func() { release = lock(`SELECT 1 FROM tenants WHERE id = $1 FOR UPDATE`, stuck) })
	}
	endLeases(t, db)
	if err := a.RefreshPool(t.Context(), time.Now().Add(6*time.Minute)); !errors.Is(err, store.ErrPoolUnavailable) {
		t.Fatalf("stale answer for a locked org = %v, want ErrPoolUnavailable", err)
	}
	want("stale answer for a locked org", 6000, 4096)
	release()
}

// endLeases ends every report lease whose row is not locked. A report has a second to release its
// own; on a slow machine they may last until they expire, and the next report would skip their orgs.
func endLeases(t *testing.T, db *sql.DB) {
	t.Helper()
	if _, err := db.ExecContext(t.Context(), `DELETE FROM job_leases WHERE name IN (SELECT name FROM job_leases FOR UPDATE SKIP LOCKED)`); err != nil {
		t.Fatal(err)
	}
}
