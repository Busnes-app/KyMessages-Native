package api_test

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/Busnes-app/ky_server_base/internal/api"
	"github.com/Busnes-app/ky_server_base/internal/config"
	"github.com/Busnes-app/ky_server_base/internal/store"
)

// busyPoolStore answers grants for busyOrg as an org whose quota lock stays taken, and fails
// every grant write while fail is set.
type busyPoolStore struct {
	store.Store
	busy, fail *atomic.Bool
	busyOrg    string
	seen       *poolCalls // optional
}

// poolCalls observes a store's grant writes and lease calls.
type poolCalls struct {
	mu      sync.Mutex
	onWrite func()                      // runs once, just before the next grant write
	writes  []int                       // grants per write
	leases  map[string][]poolLeaseAsked // per lease name, batch acquisitions only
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

func (s busyPoolStore) AcquireLeases(ctx context.Context, names []string, holder string, ttl time.Duration) ([]string, error) {
	if s.seen != nil {
		s.seen.mu.Lock()
		if s.seen.leases == nil {
			s.seen.leases = map[string][]poolLeaseAsked{}
		}
		for _, name := range names {
			s.seen.leases[name] = append(s.seen.leases[name], poolLeaseAsked{holder, ttl})
		}
		s.seen.mu.Unlock()
	}
	return s.Store.AcquireLeases(ctx, names, holder, ttl)
}

func (s busyPoolStore) Chat() store.ChatStore { return busyPoolChat{s.Store.Chat(), s} }

type busyPoolChat struct {
	store.ChatStore
	s busyPoolStore
}

func (c busyPoolChat) SetPoolGrants(ctx context.Context, grants []store.PoolGrant) ([]store.PoolGrant, error) {
	if c.s.seen != nil && len(grants) > 0 {
		c.s.seen.mu.Lock()
		hook := c.s.seen.onWrite
		c.s.seen.onWrite = nil
		c.s.seen.writes = append(c.s.seen.writes, len(grants))
		c.s.seen.mu.Unlock()
		if hook != nil {
			hook()
		}
	}
	if c.s.fail.Load() && len(grants) > 0 {
		return nil, errors.New("grant write failed")
	}
	var free, busy []store.PoolGrant
	for _, g := range grants {
		if c.s.busy.Load() && g.TenantID == c.s.busyOrg {
			busy = append(busy, g)
		} else {
			free = append(free, g)
		}
	}
	more, err := c.ChatStore.SetPoolGrants(ctx, free)
	return append(busy, more...), err
}

// A lower ceiling whose org stays busy is not lost: the org is not reported again until it is
// stored, and the next tick stores it before anything else, even with no org due. So does an
// upload of that org, and a failed write is retried the same way.
func TestPoolHeldGrantIsStoredFirst(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	pool := &fakePool{headroom: 4096}
	var busy, fail atomic.Bool
	a, _, st, cfg := newReplicasWithStore(t, func(s store.Store) store.Store {
		return busyPoolStore{Store: s, busy: &busy, fail: &fail, busyOrg: replicaOrgA}
	}, withPool(t, pool), func(cfg *config.Config) {
		cfg.Attachments.MaxUploadBytes = 8192
		cfg.Attachments.MaxPendingUserBytes = 1 << 20
		cfg.Attachments.PendingTTL = time.Hour
	})
	_, tok := createOrgUser(t, st, "usr_held_a", "helda", "user", replicaOrgA)
	createOrgUser(t, st, "usr_held_b", "heldb", "user", replicaOrgB)
	room := roomOf(t, doBearerJSON(t, a, http.MethodPost, "/api/v1/rooms", tok, map[string]any{"kind": store.RoomKindChannel, "name": "held"}, nil))
	e := &poolEnv{a: a, st: st, cfg: cfg, pool: pool, tok: tok, roomID: room}
	ceilings := func(what string, wantA, wantB int64) {
		t.Helper()
		for org, want := range map[string]int64{replicaOrgA: wantA, replicaOrgB: wantB} {
			u, err := st.Chat().PoolUsages(ctx, time.Now().UnixMilli(), org)
			if err != nil || len(u) != 1 || u[0].CeilingBytes == nil || *u[0].CeilingBytes != want {
				t.Fatalf("%s: org %s = %+v %v, want ceiling %d", what, org, u, err, want)
			}
		}
	}
	reportsOf := func(org string) (n int) {
		pool.mu.Lock()
		defer pool.mu.Unlock()
		for _, r := range pool.reports {
			if r["org_id"] == org {
				n++
			}
		}
		return n
	}
	tick := func(at time.Duration) error { return a.RefreshPool(ctx, time.Now().Add(at)) }
	const due = 6 * time.Minute // every grant is due for renewal
	if err := tick(0); err != nil {
		t.Fatal(err)
	}
	ceilings("first grants", 4096, 4096)

	pool.set("", 1000)
	busy.Store(true)
	if err := tick(due); err != nil {
		t.Fatal(err)
	}
	ceilings("one org busy", 4096, 1000)
	n := reportsOf(replicaOrgA)
	if err := tick(due); !errors.Is(err, store.ErrPoolUnavailable) {
		t.Fatalf("tick with a held grant = %v, want ErrPoolUnavailable for its org", err)
	}
	if got := reportsOf(replicaOrgA); got != n {
		t.Fatal("the busy org was reported again: its held grant is void")
	}
	busy.Store(false)
	if err := tick(0); err != nil { // no org is due
		t.Fatal(err)
	}
	ceilings("lock free again", 1000, 1000)
	if got := reportsOf(replicaOrgA); got != n {
		t.Fatal("the held grant needed a new report")
	}

	// Held again; the org's own upload stores it before it reports (that report gets no answer).
	pool.set("", 500)
	busy.Store(true)
	if err := tick(due); err != nil {
		t.Fatal(err)
	}
	ceilings("held again", 1000, 500)
	busy.Store(false)
	pool.set("wrong_seq", 1<<20)
	wantPool(t, e.upload(t, a, 2000), http.StatusRequestEntityTooLarge, "org_storage_full", "upload above both ceilings")
	ceilings("after the upload", 500, 500)

	// A failed write holds its grants too.
	pool.set("", 300)
	fail.Store(true)
	if err := tick(due); err == nil {
		t.Fatal("a failed grant write was not reported")
	}
	ceilings("failed write", 500, 500)
	fail.Store(false)
	if err := tick(0); err != nil {
		t.Fatal(err)
	}
	ceilings("after the failed write", 300, 300)
}

// newHeldPoolEnv is two replicas with org A's 4096-byte grant stored, then a lower ceiling of
// 1000 that replica a got but could not store: org A is busy (until busy is cleared). KyIdentity
// is down from then on, so a report numbered meanwhile gets no answer.
func newHeldPoolEnv(t *testing.T) (e *poolEnv, busy *atomic.Bool, seen *poolCalls) {
	t.Helper()
	pool := &fakePool{headroom: 4096}
	busy, seen = new(atomic.Bool), &poolCalls{}
	a, b, st, cfg := newReplicasWithStore(t, func(s store.Store) store.Store {
		return busyPoolStore{Store: s, busy: busy, fail: new(atomic.Bool), busyOrg: replicaOrgA, seen: seen}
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
	busy.Store(true)
	if err := a.RefreshPool(t.Context(), time.Now().Add(6*time.Minute)); err != nil {
		t.Fatal(err)
	}
	wantCeiling(t, st, replicaOrgA, 4096, "org busy")
	pool.set("down", 0)
	return e, busy, seen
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
	e, busy, seen := newHeldPoolEnv(t)
	busy.Store(false)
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
	e, busy, seen := newHeldPoolEnv(t)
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

	busy.Store(false)
	if err := e.a.StoreHeldPoolGrants(ctx); err != nil {
		t.Fatal(err)
	}
	wantCeiling(t, e.st, replicaOrgA, 1000, "org free again")
	e.pool.set("", 700)
	if err := e.b.RefreshPool(ctx, due); err != nil {
		t.Fatalf("other replica once the grant is stored: %v", err)
	}
	wantCeiling(t, e.st, replicaOrgA, 700, "other replica's report")
}

// Held grants are stored in batches of at most 500 orgs: PostgreSQL takes 65,535 parameters per
// statement, five per grant.
func TestPoolHeldGrantsAreStoredInBatches(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	const orgs = 501
	pool := &fakePool{headroom: 4096}
	var fail atomic.Bool
	seen := &poolCalls{}
	a, _, st, _ := newReplicasWithStore(t, func(s store.Store) store.Store {
		return busyPoolStore{Store: s, busy: new(atomic.Bool), fail: &fail, seen: seen}
	}, withPool(t, pool))
	for i := range orgs {
		org := fmt.Sprintf("00000000-0000-4000-8000-%012x", 0x100000+i)
		if _, err := st.Chat().EnsureTenant(ctx, org); err != nil {
			t.Fatal(err)
		}
		if err := st.Chat().ApplyTenantDirectory(ctx, store.TenantDirectoryEntry{TenantID: org, Status: store.TenantStatusActive, Enabled: true, Valid: true}); err != nil {
			t.Fatal(err)
		}
	}
	fail.Store(true)
	if err := a.RefreshPool(ctx, time.Now()); err == nil {
		t.Fatal("failed grant writes were not reported")
	}
	fail.Store(false)
	seen.mu.Lock()
	seen.writes = nil
	seen.mu.Unlock()
	if err := a.StoreHeldPoolGrants(ctx); err != nil {
		t.Fatal(err)
	}
	total := 0
	for _, n := range seen.writes {
		if total += n; n > 500 {
			t.Fatalf("one write of %d grants", n)
		}
	}
	if len(seen.writes) != 2 || total != orgs {
		t.Fatalf("writes of %v grants, want %d in two", seen.writes, orgs)
	}
	usages, err := st.Chat().PoolUsages(ctx, time.Now().UnixMilli(), "")
	if err != nil {
		t.Fatal(err)
	}
	granted := 0
	for _, u := range usages {
		if u.CeilingBytes != nil && *u.CeilingBytes == 4096 {
			granted++
		}
	}
	if granted != orgs {
		t.Fatalf("%d of %d held grants stored", granted, orgs)
	}
}
