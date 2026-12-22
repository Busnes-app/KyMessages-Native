package api_test

import (
	"context"
	"errors"
	"net/http"
	"sync/atomic"
	"testing"
	"time"

	"github.com/Busnes-app/ky_server_base/internal/config"
	"github.com/Busnes-app/ky_server_base/internal/store"
)

// busyPoolStore answers grants for busyOrg as an org whose quota lock stays taken, and fails
// every grant write while fail is set.
type busyPoolStore struct {
	store.Store
	busy, fail *atomic.Bool
	busyOrg    string
}

func (s busyPoolStore) Chat() store.ChatStore { return busyPoolChat{s.Store.Chat(), s} }

type busyPoolChat struct {
	store.ChatStore
	s busyPoolStore
}

func (c busyPoolChat) SetPoolGrants(ctx context.Context, grants []store.PoolGrant) ([]store.PoolGrant, error) {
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
