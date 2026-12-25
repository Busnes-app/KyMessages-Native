package api_test

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"log"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"sort"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/Busnes-app/ky-primitives/syncauth"
	"github.com/Busnes-app/ky_server_base/internal/api"
	"github.com/Busnes-app/ky_server_base/internal/chat"
	"github.com/Busnes-app/ky_server_base/internal/config"
	"github.com/Busnes-app/ky_server_base/internal/crypto"
	"github.com/Busnes-app/ky_server_base/internal/sso"
	"github.com/Busnes-app/ky_server_base/internal/store"
	"github.com/google/uuid"
)

type listedOrg struct {
	ID       string `json:"id"`
	Status   string `json:"status"`
	Revision int64  `json:"revision"`
	Enabled  bool   `json:"enabled"`
	Quotas   any    `json:"quotas"`
	// HomeRegion is the org's cell; empty is left out, like an install without cells.
	HomeRegion string `json:"home_region,omitempty"`
	Export     bool   `json:"export,omitempty"`
}

type erasedSubject struct {
	Sub      string `json:"sub"`
	OrgID    string `json:"org_id"`
	Revision int64  `json:"revision"`
}

// fakeDirectory is KyIdentity's org list, erased list and storage pool.
type fakeDirectory struct {
	pool       fakePool
	mu         sync.Mutex
	orgs       []listedOrg
	erased     []erasedSubject
	down       bool
	erasedDown bool
	page       int           // entries per page when set: answers carry next, and a cursor resumes
	slow       chan struct{} // when set, the org list answers only once it is closed
	orgReads   atomic.Int32  // requests for the org list
}

func (f *fakeDirectory) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	if r.URL.Path == "/api/suite/storage" {
		f.pool.ServeHTTP(w, r)
		return
	}
	if r.URL.Path == "/api/suite/orgs" {
		f.orgReads.Add(1)
		f.mu.Lock()
		slow := f.slow
		f.mu.Unlock()
		if slow != nil {
			select {
			case <-slow:
			case <-r.Context().Done():
				return
			}
		}
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.erasedDown && r.URL.Path == "/api/suite/erased" {
		w.WriteHeader(http.StatusServiceUnavailable)
		return
	}
	if f.down {
		w.WriteHeader(http.StatusServiceUnavailable)
		return
	}
	since, _ := strconv.ParseInt(r.URL.Query().Get("since"), 10, 64)
	if c := r.URL.Query().Get("cursor"); c != "" {
		since, _ = strconv.ParseInt(c, 10, 64)
	}
	page := func(n int) (int, string) {
		if f.page == 0 || n <= f.page {
			return n, ""
		}
		return f.page, "more"
	}
	switch r.URL.Path {
	case "/api/suite/orgs":
		out := []listedOrg{}
		for _, o := range f.orgs {
			if o.Revision > since {
				if o.Quotas == nil {
					o.Quotas = map[string]any{}
				}
				out = append(out, o)
			}
		}
		n, next := page(len(out))
		out = out[:n]
		if next != "" {
			next = strconv.FormatInt(out[n-1].Revision, 10)
		}
		_ = json.NewEncoder(w).Encode(map[string]any{"orgs": out, "next": next})
	case "/api/suite/erased":
		out := []erasedSubject{}
		for _, s := range f.erased {
			if s.Revision > since {
				out = append(out, s)
			}
		}
		n, next := page(len(out))
		out = out[:n]
		if next != "" {
			next = strconv.FormatInt(out[n-1].Revision, 10)
		}
		_ = json.NewEncoder(w).Encode(map[string]any{"subjects": out, "next": next})
	default:
		http.NotFound(w, r)
	}
}

func (f *fakeDirectory) list(orgs ...listedOrg) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.orgs = orgs
}

func syncOrgID(i int) string { return fmt.Sprintf("00000000-0000-4000-8000-%012d", 100+i) }

type syncEnv struct {
	srv  *api.Server
	st   store.Store
	cfg  *config.Config
	kyid *sso.KyIdentityClient
	dir  *fakeDirectory
}

func newSyncEnv(t *testing.T) *syncEnv {
	t.Helper()
	dir := &fakeDirectory{pool: fakePool{headroom: 1 << 20}}
	idp := httptest.NewServer(dir)
	t.Cleanup(idp.Close)
	a, _, st, cfg := newReplicas(t, func(cfg *config.Config) {
		cfg.SSO.Enabled = true
		cfg.SSO.KyIdentityIssuer = idp.URL
		cfg.SSO.KyIdentityClientID = "kymessages"
		cfg.SSO.KyIdentitySecret = "client-secret"
	})
	kyid := sso.NewKyIdentityClient(cfg.SSO, st)
	kyid.SetTenancy(cfg.Tenancy)
	return &syncEnv{srv: a, st: st, cfg: cfg, kyid: kyid, dir: dir}
}

func (e *syncEnv) status(t *testing.T, id string) string {
	t.Helper()
	tn, err := e.st.Chat().GetTenant(context.Background(), id)
	if err != nil {
		t.Fatal(err)
	}
	return tn.Status
}

func (e *syncEnv) activeCount(t *testing.T) int {
	t.Helper()
	ids, err := e.st.Chat().ActiveTenantIDs(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	return len(ids)
}

func listedAll(n int, skip ...int) []listedOrg {
	skipped := map[int]bool{}
	for _, s := range skip {
		skipped[s] = true
	}
	var out []listedOrg
	for i := range n {
		if !skipped[i] {
			out = append(out, listedOrg{ID: syncOrgID(i), Status: "active", Enabled: true, Revision: int64(10 + i)})
		}
	}
	return out
}

type syncBatchBudget struct {
	store.ChatStore
	left int
}

func (b *syncBatchBudget) ApplyTenantDirectory(ctx context.Context, org store.TenantDirectoryEntry) error {
	if b.left == 0 {
		expired, cancel := context.WithDeadline(ctx, time.Unix(0, 0))
		defer cancel()
		return b.ChatStore.ApplyTenantDirectory(expired, org)
	}
	b.left--
	return b.ChatStore.ApplyTenantDirectory(ctx, org)
}

type syncBudgetStore struct {
	store.Store
	chat *syncBatchBudget
}

func (s syncBudgetStore) Chat() store.ChatStore { return s.chat }

func (e *syncEnv) syncWithBudget(ctx context.Context, full bool, budget int) error {
	return e.budgetClient(budget).SyncTenancy(ctx, full, false)
}

// budgetClient is a KyIdentity client whose store applies at most budget org snapshots.
func (e *syncEnv) budgetClient(budget int) *sso.KyIdentityClient {
	st := syncBudgetStore{Store: e.st, chat: &syncBatchBudget{ChatStore: e.st.Chat(), left: budget}}
	client := sso.NewKyIdentityClient(e.cfg.SSO, st)
	client.SetTenancy(e.cfg.Tenancy)
	return client
}

func TestTenancySyncResumesAfterTimeout(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	e := newSyncEnv(t)
	orgs := listedAll(4)
	orgs[2].Revision = orgs[1].Revision
	e.dir.list(orgs...)
	if err := e.syncWithBudget(ctx, false, 2); !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("expected a timeout during the tied revision: %v", err)
	}
	if at, err := e.st.Settings().GetSetting(ctx, sso.SettingSyncedAt); at != "" || err != nil && !errors.Is(err, store.ErrNotFound) {
		t.Fatalf("partial sync reported fresh: %q, %v", at, err)
	}
	// A new client has budget for both ties and the final org, but not for replaying the first.
	if err := e.syncWithBudget(ctx, false, 3); err != nil {
		t.Fatalf("second tick did not finish: %v", err)
	}
	for _, org := range orgs {
		if got, err := e.st.Chat().GetTenant(ctx, org.ID); err != nil || !got.DirectoryReady || got.Status != store.TenantStatusActive {
			t.Fatalf("org %s was not admitted: %+v, %v", org.ID, got, err)
		}
	}
	if err := e.syncWithBudget(ctx, false, 0); err != nil {
		t.Fatalf("unchanged tick reapplied orgs: %v", err)
	}
}

func TestTenancyFullSyncRemovesOrgDuringPartialPass(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	e := newSyncEnv(t)
	e.dir.list(listedAll(7)...)
	if err := e.syncWithBudget(ctx, true, 4); !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("expected a timeout after four orgs: %v", err)
	}
	if !e.kyid.FullSyncDue(ctx) {
		t.Fatal("a partial full read postponed reconciliation")
	}
	// One processed org disappears; two others change at new revisions behind the backlog.
	orgs := listedAll(7, 0, 1, 2)
	orgs = append(orgs,
		listedOrg{ID: syncOrgID(1), Revision: 17, Status: "suspended", Enabled: true},
		listedOrg{ID: syncOrgID(2), Revision: 18, Status: "deleted"},
	)
	e.dir.list(orgs...)
	if err := e.syncWithBudget(ctx, true, 5); err != nil {
		t.Fatalf("resumed full pass did not finish after removal: %v", err)
	}
	for i, want := range []string{store.TenantStatusSuspended, store.TenantStatusSuspended, store.TenantStatusDeleted, store.TenantStatusActive} {
		if got := e.status(t, syncOrgID(i)); got != want {
			t.Errorf("org %d status = %q, want %q", i, got, want)
		}
	}
	if missing, err := e.st.Chat().TenantMissing(ctx, syncOrgID(0)); !missing || err != nil {
		t.Fatalf("disappeared org must be held, not purged: missing=%t, err=%v", missing, err)
	}
}

// A short or empty org list never takes orgs offline wholesale, never purges, and a start-up or
// incremental read holds none offline. One missing org of ten is held offline, keeps its data,
// and serves again (with its lifecycle revision untouched) once a full read lists it.
func TestTenancySyncMissingOrgGuards(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	e := newSyncEnv(t)
	for i := range 10 {
		if _, err := e.st.Chat().EnsureTenant(ctx, syncOrgID(i)); err != nil {
			t.Fatal(err)
		}
		admitOrg(t, e.st, syncOrgID(i))
	}
	victim, victimTok := createOrgUser(t, e.st, "usr_sync_v", "syncv", "user", syncOrgID(3))
	_ = victim

	e.dir.list() // empty answer
	if err := e.kyid.SyncTenancy(ctx, true, false); err != nil {
		t.Fatal(err)
	}
	if e.activeCount(t) != 10 {
		t.Fatal("an empty list took orgs offline")
	}
	recs, _, _ := e.st.Audit().ListAuditRecords(ctx, 0, 10, "tenancy.sync_aborted")
	if len(recs) != 1 {
		t.Fatalf("sync_aborted audits: %d", len(recs))
	}
	e.dir.list(listedAll(10, 1, 2, 3, 4)...) // four missing: past the guard
	if err := e.kyid.SyncTenancy(ctx, true, false); err != nil || e.activeCount(t) != 10 {
		t.Fatalf("four of ten missing: %v, active %d", err, e.activeCount(t))
	}
	e.dir.list(listedAll(10, 3)...)
	if err := e.kyid.SyncTenancy(ctx, true, true); err != nil || e.activeCount(t) != 10 {
		t.Fatalf("start-up read held an org offline: %v", err)
	}
	if err := e.kyid.SyncTenancy(ctx, false, false); err != nil || e.activeCount(t) != 10 {
		t.Fatalf("incremental read held an org offline: %v", err)
	}
	if err := e.kyid.SyncTenancy(ctx, true, false); err != nil {
		t.Fatal(err)
	}
	if e.status(t, syncOrgID(3)) != store.TenantStatusSuspended || e.activeCount(t) != 9 {
		t.Fatalf("one missing of ten: status %q, active %d", e.status(t, syncOrgID(3)), e.activeCount(t))
	}
	if rec := doBearerJSON(t, e.srv, http.MethodGet, "/api/v1/rooms", victimTok, nil, nil); requestAnswer(rec) != "403 org_not_active" {
		t.Fatalf("missing org's session = %s, want 403 org_not_active", requestAnswer(rec))
	}
	if _, err := e.st.Users().GetUserByID(ctx, "usr_sync_v"); err != nil {
		t.Fatal("a missing org lost data")
	}
	// Listed active again: serves, and an older lifecycle event still cannot change it.
	e.dir.list(listedAll(10)...)
	if err := e.kyid.SyncTenancy(ctx, true, false); err != nil {
		t.Fatal(err)
	}
	if e.status(t, syncOrgID(3)) != store.TenantStatusActive {
		t.Fatal("found org not serving")
	}
	if rec := doBearerJSON(t, e.srv, http.MethodGet, "/api/v1/rooms", victimTok, nil, nil); rec.Code != http.StatusOK {
		t.Fatalf("found org's session = %s, want 200", requestAnswer(rec))
	}
	if changed, _ := e.st.Chat().ApplyTenantLifecycle(ctx, syncOrgID(3), store.TenantStatusSuspended, 13); changed {
		t.Fatal("the missing flag rewound the org's lifecycle revision")
	}
	if recs, _, _ := e.st.Audit().ListAuditRecords(ctx, 0, 10, "tenancy.org_"); len(recs) != 2 {
		t.Fatalf("org_missing/org_found audits: %d", len(recs))
	}
}

// An explicit deleted status purges exactly that org: blobs and rows, its prefix, and nothing of
// any other org. The tenants row stays as a tombstone. A lost lease stops the purge.
func TestTenancySyncDeletedOrgIsPurged(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	e := newSyncEnv(t)
	gone, keep := syncOrgID(0), syncOrgID(1)
	upload := func(org, user string) string {
		_, tok := createOrgUser(t, e.st, "usr_"+user, user, "user", org)
		rec := doBearerJSON(t, e.srv, http.MethodPost, "/api/v1/rooms", tok, map[string]any{"kind": store.RoomKindChannel, "name": user}, nil)
		room := roomOf(t, rec)
		if rec := doBearerJSON(t, e.srv, http.MethodPost, "/api/v1/rooms/"+room+"/messages", tok, sealed("hi", nil), nil); rec.Code != http.StatusCreated {
			t.Fatal(rec.Code)
		}
		up := doMultipartUpload(t, e.srv, "/api/v1/rooms/"+room+"/attachments", tok, "file", "f.txt", []byte("bytes of "+user))
		if up.Code != http.StatusCreated {
			t.Fatalf("upload: %d %s", up.Code, up.Body.String())
		}
		return room
	}
	upload(gone, "purgeme")
	keepRoom := upload(keep, "keepme")
	orgDir := func(org string) string { return filepath.Join(e.cfg.Database.DataDir, "attachments", "orgs", org) }

	e.dir.list(listedOrg{ID: gone, Status: "deleted", Revision: 50}, listedOrg{ID: keep, Status: "active", Enabled: true, Revision: 51})
	if err := e.kyid.SyncTenancy(ctx, false, false); err != nil {
		t.Fatal(err)
	}
	if e.status(t, gone) != store.TenantStatusDeleted {
		t.Fatal("deleted status not applied")
	}
	api.SetPurgeSettleForTest(e.srv, time.Nanosecond)
	// A lost lease purges nothing.
	if err := e.srv.PurgeDeletedOrgs(ctx, func() bool { return false }); err != nil {
		t.Fatal(err)
	}
	if _, err := e.st.Users().GetUserByID(ctx, "usr_purgeme"); err != nil {
		t.Fatal("purged without the lease")
	}
	// The first run has the sessions ended, the next one goes on.
	if err := e.srv.PurgeDeletedOrgs(ctx, func() bool { return true }); err != nil {
		t.Fatal(err)
	}
	if err := e.kyid.SyncTenancy(ctx, false, false); err != nil {
		t.Fatal(err)
	}
	if err := e.srv.PurgeDeletedOrgs(ctx, func() bool { return true }); err != nil {
		t.Fatal(err)
	}
	if _, err := e.st.Users().GetUserByID(ctx, "usr_purgeme"); err == nil {
		t.Fatal("deleted org's user kept")
	}
	if _, err := os.Stat(orgDir(gone)); !errors.Is(err, os.ErrNotExist) {
		t.Fatal("deleted org's blobs kept")
	}
	if e.status(t, gone) != store.TenantStatusDeleted {
		t.Fatal("tombstone lost")
	}
	if _, err := e.st.Users().GetUserByID(ctx, "usr_keepme"); err != nil {
		t.Fatal("another org's user purged")
	}
	if _, err := os.Stat(orgDir(keep)); err != nil {
		t.Fatal("another org's blobs purged")
	}
	if _, err := e.st.Chat().GetRoom(ctx, keep, keepRoom); err != nil {
		t.Fatal("another org's room purged")
	}
	// A late event cannot revive the tombstone, and a rerun is a no-op.
	if changed, _ := e.st.Chat().ApplyTenantLifecycle(ctx, gone, store.TenantStatusActive, 999); changed {
		t.Fatal("deleted org revived")
	}
	if err := e.srv.PurgeDeletedOrgs(ctx, func() bool { return true }); err != nil {
		t.Fatal(err)
	}
}

// The erased list erases each listed person, incrementally from the stored revision; rewinding
// that revision (a restore) replays the erasures.
func TestTenancySyncErasedList(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	e := newSyncEnv(t)
	e.kyid.OnUserErased(func(ctx context.Context, u *store.User) error {
		_, err := e.st.Chat().EraseUser(ctx, u.OrgID, u)
		return err
	}, nil)
	org := syncOrgID(0)
	u, _ := createOrgUser(t, e.st, "usr_erlist", "erlist", "user", org)
	e.dir.list(listedOrg{ID: org, Status: "active", Enabled: true, Revision: 1})
	e.dir.mu.Lock()
	e.dir.erased = []erasedSubject{{Sub: u.SSOSubject, OrgID: org, Revision: 7}}
	e.dir.mu.Unlock()
	if err := e.kyid.SyncTenancy(ctx, false, false); err != nil {
		t.Fatal(err)
	}
	if _, err := e.st.Users().GetUserByID(ctx, u.ID); err == nil {
		t.Fatal("listed person not erased")
	}
	// A live database cannot recreate the person. A restored pre-erasure database has no
	// tombstone yet, so exercise a separate database with that earlier state and the same
	// authoritative feed, rather than deleting the permanent fence to fake a restore.
	if err := e.st.Users().CreateUser(ctx, u); !errors.Is(err, store.ErrSubjectErased) {
		t.Fatalf("live reprovision: %v", err)
	}
	restored := newSyncEnv(t)
	restored.kyid.OnUserErased(func(ctx context.Context, u *store.User) error {
		_, err := restored.st.Chat().EraseUser(ctx, u.OrgID, u)
		return err
	}, nil)
	createOrgUser(t, restored.st, "usr_erlist", "erlist", "user", org)
	restored.dir.list(listedOrg{ID: org, Status: "active", Enabled: true, Revision: 1})
	restored.dir.mu.Lock()
	restored.dir.erased = []erasedSubject{{Sub: u.SSOSubject, OrgID: org, Revision: 7}}
	restored.dir.mu.Unlock()
	if err := restored.kyid.SyncTenancy(ctx, false, false); err != nil {
		t.Fatal(err)
	}
	if _, err := restored.st.Users().GetUserByID(ctx, u.ID); !errors.Is(err, store.ErrNotFound) {
		t.Fatalf("restored person not erased again: %v", err)
	}
}

// A replica starts when the start-up read succeeds, or when KyIdentity is down but the database
// records a sync from the last 24 hours. Otherwise it refuses.
func TestTenancyStartupSync(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	e := newSyncEnv(t)
	e.dir.mu.Lock()
	e.dir.down = true
	e.dir.mu.Unlock()
	if err := e.kyid.StartupSync(ctx); err == nil {
		t.Fatal("started with KyIdentity down and no sync on record")
	}
	set := func(at time.Time) {
		if err := e.st.Settings().SetSetting(ctx, sso.SettingSyncedAt, strconv.FormatInt(at.Unix(), 10)); err != nil {
			t.Fatal(err)
		}
	}
	set(time.Now().Add(-25 * time.Hour))
	if err := e.kyid.StartupSync(ctx); err == nil {
		t.Fatal("started on a sync older than a day")
	}
	set(time.Now().Add(-time.Hour))
	if err := e.kyid.StartupSync(ctx); err != nil {
		t.Fatalf("refused on a recent sync: %v", err)
	}
	e.dir.mu.Lock()
	e.dir.down = false
	e.dir.mu.Unlock()
	if err := e.kyid.StartupSync(ctx); err != nil {
		t.Fatalf("KyIdentity up: %v", err)
	}
	if !e.kyid.FullSyncDue(ctx) {
		t.Fatal("a successful startup read postponed enforcing background reconciliation")
	}
	if at, err := e.st.Settings().GetSetting(ctx, sso.SettingSyncedAt); err != nil || at == "" {
		t.Fatalf("successful startup did not retain sync freshness: %q %v", at, err)
	}
}

// A newer lifecycle event wins over a missing org's stale "active" listing.
func TestTenancySyncStaleListingCannotUndoANewerSuspension(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	e := newSyncEnv(t)
	for i := range 10 {
		if _, err := e.st.Chat().EnsureTenant(ctx, syncOrgID(i)); err != nil {
			t.Fatal(err)
		}
		admitOrg(t, e.st, syncOrgID(i))
	}
	e.dir.list(listedAll(10)...)
	if err := e.kyid.SyncTenancy(ctx, true, false); err != nil {
		t.Fatal(err)
	}
	e.dir.list(listedAll(10, 3)...)
	if err := e.kyid.SyncTenancy(ctx, true, false); err != nil || e.status(t, syncOrgID(3)) != store.TenantStatusSuspended {
		t.Fatalf("missing org not held: %v", err)
	}
	// A real suspension, newer than the list's revision 13, lands while it is missing.
	if changed, err := e.st.Chat().ApplyTenantLifecycle(ctx, syncOrgID(3), store.TenantStatusSuspended, 999); err != nil || !changed {
		t.Fatalf("suspension: %v %v", changed, err)
	}
	e.dir.list(listedAll(10)...) // the stale snapshot lists it active at 13
	if err := e.kyid.SyncTenancy(ctx, true, false); err != nil {
		t.Fatal(err)
	}
	if e.status(t, syncOrgID(3)) != store.TenantStatusSuspended {
		t.Fatal("a stale active listing undid a newer suspension")
	}
}

// failOnceSessions fails the first member sweep, whichever kind it is.
type failOnceSessions struct {
	store.SessionStore
	failed bool
}

func (f *failOnceSessions) DeleteUserSessions(ctx context.Context, userID string) error {
	if !f.failed {
		f.failed = true
		return errors.New("injected")
	}
	return f.SessionStore.DeleteUserSessions(ctx, userID)
}

func (f *failOnceSessions) PauseUserGrants(ctx context.Context, userID string) error {
	if !f.failed {
		f.failed = true
		return errors.New("injected")
	}
	return f.SessionStore.PauseUserGrants(ctx, userID)
}

type failOnceStore struct {
	store.Store
	sessions *failOnceSessions
}

func (f *failOnceStore) Sessions() store.SessionStore { return f.sessions }

// A revocation that failed after the status committed is retried on the next read of the same
// listing: revocation follows the resulting status, not whether this read changed it. The org's
// purge waits for it, and afterwards its sessions still answer session_revoked everywhere.
func TestTenancySyncRetriesAFailedRevocation(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	e := newSyncEnv(t)
	org := syncOrgID(0)
	_, tok := createOrgUser(t, e.st, "usr_rv", "rvuser", "user", org)
	kyid := sso.NewKyIdentityClient(e.cfg.SSO, &failOnceStore{Store: e.st, sessions: &failOnceSessions{SessionStore: e.st.Sessions()}})
	kyid.SetTenancy(e.cfg.Tenancy)
	e.dir.list(listedOrg{ID: org, Status: "deleted", Revision: 20})
	if err := kyid.SyncTenancy(ctx, false, false); err != nil {
		t.Fatal(err)
	}
	if ids, err := e.st.Chat().PendingTenantRevocations(ctx); err != nil || !slices.Equal(ids, []string{org}) {
		t.Fatalf("pending after a failed revocation = %v, %v; want %s", ids, err, org)
	}
	api.SetPurgeSettleForTest(e.srv, time.Nanosecond)
	purge := func() error {
		t.Helper()
		if err := e.srv.PurgeDeletedOrgs(ctx, func() bool { return true }); err != nil {
			t.Fatal(err)
		}
		_, err := e.st.Users().GetUserByID(ctx, "usr_rv")
		return err
	}
	if err := purge(); err != nil {
		t.Fatalf("purged before its sessions ended: %v", err)
	}
	if err := kyid.SyncTenancy(ctx, false, false); err != nil {
		t.Fatal(err)
	}
	revoked := func(when string) {
		t.Helper()
		for _, path := range []string{"/api/v1/rooms", "/api/v1/keys/master"} {
			if rec := doBearerJSON(t, e.srv, http.MethodGet, path, tok, nil, nil); requestAnswer(rec) != "401 session_revoked" {
				t.Fatalf("%s after %s = %s, want 401 session_revoked", path, when, requestAnswer(rec))
			}
		}
	}
	revoked("the retried revocation")
	if err := purge(); !errors.Is(err, store.ErrNotFound) {
		t.Fatalf("purge after the revocation: user lookup = %v, want not found", err)
	}
	revoked("the purge")
}

// An org deleted by a version that recorded no open sessions: its first purge run only records
// them, and the purge goes on once the tenancy sync has ended them. A purge that had begun before
// (that version purged the rows first) records nothing.
func TestPurgeOfAnOrgDeletedWithoutARecordOfItsSessions(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	e := newSyncEnv(t)
	org, begun := syncOrgID(0), syncOrgID(1)
	_, tok := createOrgUser(t, e.st, "usr_old", "olduser", "user", org)
	createOrgUser(t, e.st, "usr_begun", "begunuser", "user", begun)
	pending := func() []string {
		t.Helper()
		ids, err := e.st.Chat().PendingTenantRevocations(ctx)
		if err != nil {
			t.Fatal(err)
		}
		return ids
	}
	for _, id := range []string{org, begun} {
		if _, err := e.st.Chat().ApplyTenantLifecycle(ctx, id, store.TenantStatusDeleted, 20); err != nil {
			t.Fatal(err)
		}
		if id == begun {
			if _, err := e.st.Chat().StartTenantPurge(ctx, id, time.Now()); err != nil {
				t.Fatal(err)
			}
		}
		if err := e.st.Chat().CompleteTenantRevocation(ctx, id, true); err != nil { // as that version left it
			t.Fatal(err)
		}
	}
	if _, err := e.st.Chat().StartTenantPurge(ctx, store.DefaultTenantID, time.Now()); !errors.Is(err, store.ErrForbidden) {
		t.Fatalf("purge of a protected org = %v, want refused", err)
	}
	if ids := pending(); len(ids) != 0 {
		t.Fatalf("pending = %v before the purge", ids)
	}
	api.SetPurgeSettleForTest(e.srv, time.Nanosecond)
	purge := func(user string) error {
		t.Helper()
		if err := e.srv.PurgeDeletedOrgs(ctx, func() bool { return true }); err != nil {
			t.Fatal(err)
		}
		_, err := e.st.Users().GetUserByID(ctx, user)
		return err
	}
	for range 2 { // however many runs come before the sync
		if err := purge("usr_old"); err != nil {
			t.Fatalf("purged before its sessions ended: %v", err)
		}
	}
	if _, err := e.st.Users().GetUserByID(ctx, "usr_begun"); !errors.Is(err, store.ErrNotFound) {
		t.Fatalf("purge that had begun: user lookup = %v, want not found", err)
	}
	if ids := pending(); !slices.Equal(ids, []string{org}) {
		t.Fatalf("pending = %v, want %s", ids, org)
	}
	e.dir.list(listedOrg{ID: org, Status: "deleted", Revision: 20}, listedOrg{ID: begun, Status: "deleted", Revision: 20})
	if err := e.kyid.SyncTenancy(ctx, false, false); err != nil {
		t.Fatal(err)
	}
	revoked := func(when string) {
		t.Helper()
		if rec := doBearerJSON(t, e.srv, http.MethodGet, "/api/v1/rooms", tok, nil, nil); requestAnswer(rec) != "401 session_revoked" {
			t.Fatalf("session after %s = %s, want 401 session_revoked", when, requestAnswer(rec))
		}
	}
	revoked("the sync")
	if err := purge("usr_old"); !errors.Is(err, store.ErrNotFound) {
		t.Fatalf("purge after its sessions ended: user lookup = %v, want not found", err)
	}
	revoked("the purge")
}

// stuckSessions cannot end the sessions of one user while stuck: it fails, or hangs until its
// caller gives up.
type stuckSessions struct {
	store.SessionStore
	user        string
	hang, stuck bool
}

func (f *stuckSessions) try(ctx context.Context, userID string) error {
	if !f.stuck || userID != f.user {
		return nil
	}
	if f.hang {
		<-ctx.Done()
		return ctx.Err()
	}
	return errors.New("injected")
}

func (f *stuckSessions) DeleteUserSessions(ctx context.Context, userID string) error {
	if err := f.try(ctx, userID); err != nil {
		return err
	}
	return f.SessionStore.DeleteUserSessions(ctx, userID)
}

func (f *stuckSessions) PauseUserGrants(ctx context.Context, userID string) error {
	if err := f.try(ctx, userID); err != nil {
		return err
	}
	return f.SessionStore.PauseUserGrants(ctx, userID)
}

// An org whose sessions cannot be ended, for longer than the freshness limit, stops nobody else:
// the lists still apply, the sync counts as done and the orgs behind it end. It stays refused,
// also when it is listed as active again, and finishes once the fault is gone.
func TestTenancySyncGoesOnPastAStuckOrg(t *testing.T) {
	t.Parallel()
	for _, hang := range []bool{false, true} {
		t.Run(fmt.Sprintf("hangs=%v", hang), func(t *testing.T) {
			t.Parallel()
			ctx := context.Background()
			e := newSyncEnv(t)
			stuck, gone, late, kept := syncOrgID(0), syncOrgID(1), syncOrgID(2), syncOrgID(3)
			e.dir.list(listedAll(4)...)
			if err := e.kyid.StartupSync(ctx); err != nil {
				t.Fatal(err)
			}
			toks := map[string]string{}
			for i, org := range []string{stuck, gone, late, kept} {
				_, toks[org] = createOrgUser(t, e.st, fmt.Sprintf("usr_%d", i), fmt.Sprintf("user%d", i), "user", org)
			}
			sessions := &stuckSessions{SessionStore: e.st.Sessions(), user: "usr_0", hang: hang, stuck: true}
			kyid := sso.NewKyIdentityClient(e.cfg.SSO, stoppedStore{Store: e.st, sessions: sessions})
			kyid.SetTenancy(e.cfg.Tenancy)
			if err := e.srv.EnforceTenancyFreshness(ctx); err != nil {
				t.Fatal(err)
			}
			tick := func(orgs ...listedOrg) {
				t.Helper()
				e.dir.list(append([]listedOrg{{ID: kept, Status: "active", Enabled: true, Revision: 13}}, orgs...)...)
				// The last sync is a day old before each one.
				e.setSyncedAt(t, time.Now().Add(-sso.StartupSyncMaxAge-time.Minute))
				tctx, cancel := context.WithTimeout(ctx, 4*time.Second)
				defer cancel()
				if err := kyid.SyncTenancy(tctx, false, false); err != nil {
					t.Fatal(err)
				}
				api.ExpireTenancyFreshnessCacheForTest(e.srv)
			}
			want := func(org, answer string) {
				t.Helper()
				if rec := e.get(t, "/api/v1/rooms", toks[org]); requestAnswer(rec) != answer {
					t.Fatalf("org %s: %s, want %s", org, requestAnswer(rec), answer)
				}
			}
			pending := func(orgs ...string) {
				t.Helper()
				if ids, err := e.st.Chat().PendingTenantRevocations(ctx); err != nil || !slices.Equal(ids, orgs) {
					t.Fatalf("pending = %v, %v; want %v", ids, err, orgs)
				}
			}
			suspended := listedOrg{ID: stuck, Status: "suspended", Enabled: true, Revision: 20}
			// Both go offline in one sync, the stuck one first.
			tick(suspended, listedOrg{ID: gone, Status: "deleted", Revision: 21})
			pending(stuck)
			want(kept, "200 ")
			want(gone, "401 session_revoked")
			want(stuck, "403 org_not_active")
			// The next sync still applies the lists.
			tick(suspended, listedOrg{ID: gone, Status: "deleted", Revision: 21}, listedOrg{ID: late, Status: "deleted", Revision: 22})
			pending(stuck)
			want(kept, "200 ")
			want(late, "401 session_revoked")
			// Listed as active again: refused until its sessions were ended.
			active := listedOrg{ID: stuck, Status: "active", Enabled: true, Revision: 23}
			tick(active)
			pending(stuck)
			want(stuck, "403 org_not_active")
			sessions.stuck = false
			tick(active)
			pending()
			want(stuck, "200 ")
			want(kept, "200 ")
		})
	}
}

// slowSessions ends the sessions of at most left users, then hangs until its caller gives up, as
// it does for the users in hang.
type slowSessions struct {
	store.SessionStore
	left  int
	hang  map[string]bool
	ended map[string]int
}

func (f *slowSessions) DeleteUserSessions(ctx context.Context, userID string) error {
	if f.left == 0 || f.hang[userID] {
		<-ctx.Done()
		return ctx.Err()
	}
	f.left--
	f.ended[userID]++
	return f.SessionStore.DeleteUserSessions(ctx, userID)
}

// slowTicks runs syncs of 2 s, each able to end the sessions of perTick users, until want is what
// is still pending, at most n of them.
func slowTicks(t *testing.T, e *syncEnv, kyid *sso.KyIdentityClient, sessions *slowSessions, perTick, n int, want []string) {
	t.Helper()
	for i := range n + 1 {
		ids, err := e.st.Chat().PendingTenantRevocations(context.Background())
		if err != nil {
			t.Fatal(err)
		}
		if slices.Equal(ids, want) {
			return
		}
		if i == n {
			t.Fatalf("pending after %d syncs = %v, want %v; ended %v", n, ids, want, sessions.ended)
		}
		sessions.left = perTick
		ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
		err = kyid.SyncTenancy(ctx, false, false)
		cancel()
		if err != nil {
			t.Fatal(err)
		}
	}
}

func slowSyncEnv(t *testing.T, hang ...string) (*syncEnv, *sso.KyIdentityClient, *slowSessions) {
	e := newSyncEnv(t)
	sessions := &slowSessions{SessionStore: e.st.Sessions(), hang: map[string]bool{}, ended: map[string]int{}}
	for _, u := range hang {
		sessions.hang[u] = true
	}
	kyid := sso.NewKyIdentityClient(e.cfg.SSO, stoppedStore{Store: e.st, sessions: sessions})
	kyid.SetTenancy(e.cfg.Tenancy)
	return e, kyid, sessions
}

// An org too large for one sync's time is finished over several: each goes on where the last one
// stopped, and a member that hangs holds up only itself.
func TestTenancySyncFinishesALargeOrgOverSeveralTries(t *testing.T) {
	t.Parallel()
	org := syncOrgID(0)
	e, kyid, sessions := slowSyncEnv(t, "usr_6") // listed first
	for i := range 7 {
		createOrgUser(t, e.st, fmt.Sprintf("usr_%d", i), fmt.Sprintf("user%d", i), "user", org)
	}
	if _, err := e.st.Chat().ApplyTenantLifecycle(context.Background(), org, store.TenantStatusDeleted, 20); err != nil {
		t.Fatal(err)
	}
	for i := 0; len(sessions.ended) < 6; i++ { // members that failed once are tried again in any order
		if i == 20 {
			t.Fatalf("ended %v after %d syncs, want everyone but the one that hangs", sessions.ended, i)
		}
		sessions.left = 2
		ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
		err := kyid.SyncTenancy(ctx, false, false)
		cancel()
		if err != nil {
			t.Fatal(err)
		}
	}
	if ids, err := e.st.Chat().PendingTenantRevocations(context.Background()); err != nil || !slices.Equal(ids, []string{org}) {
		t.Fatalf("pending = %v, %v; want %s", ids, err, org)
	}
	delete(sessions.hang, "usr_6")
	slowTicks(t, e, kyid, sessions, 2, 1, nil)
	for id, n := range sessions.ended {
		if n != 1 {
			t.Fatalf("%s ended %d times: %v", id, n, sessions.ended)
		}
	}
	if len(sessions.ended) != 7 {
		t.Fatalf("ended %v, want all 7", sessions.ended)
	}
}

// An org deleted while its suspension is still being swept: every member's sessions end, also of
// those the suspension was done with.
func TestTenancySyncSweepsAgainWhenASuspendedOrgIsDeleted(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	e := newSyncEnv(t)
	org := syncOrgID(0)
	_, tok := createOrgUser(t, e.st, "usr_done", "done", "user", org)
	createOrgUser(t, e.st, "usr_stuck", "stuck", "user", org)
	sessions := &stuckSessions{SessionStore: e.st.Sessions(), user: "usr_stuck", stuck: true}
	kyid := sso.NewKyIdentityClient(e.cfg.SSO, stoppedStore{Store: e.st, sessions: sessions})
	kyid.SetTenancy(e.cfg.Tenancy)
	e.dir.list(listedOrg{ID: org, Status: "suspended", Enabled: true, Revision: 20})
	if err := kyid.SyncTenancy(ctx, false, false); err != nil {
		t.Fatal(err)
	}
	if _, err := e.st.Chat().ApplyTenantLifecycle(ctx, org, store.TenantStatusDeleted, 21); err != nil {
		t.Fatal(err)
	}
	sessions.stuck = false
	if err := kyid.SyncTenancy(ctx, false, false); err != nil {
		t.Fatal(err)
	}
	if rec := e.get(t, "/api/v1/rooms", tok); requestAnswer(rec) != "401 session_revoked" {
		t.Fatalf("session = %s, want 401 session_revoked", requestAnswer(rec))
	}
	if ids, err := e.st.Chat().PendingTenantRevocations(ctx); err != nil || len(ids) != 0 {
		t.Fatalf("pending = %v, %v", ids, err)
	}
}

// Orgs that hang do not starve the one behind them: each sync begins with another one.
func TestTenancySyncBeginsWithAnotherOrgEachTime(t *testing.T) {
	t.Parallel()
	const n = 12 // the last one's share of a sync's 1 s would be under a millisecond
	var hang, ids []string
	for i := range n {
		ids = append(ids, syncOrgID(i))
		if i < n-1 {
			hang = append(hang, fmt.Sprintf("usr_%d", i))
		}
	}
	e, kyid, sessions := slowSyncEnv(t, hang...)
	for i, id := range ids {
		createOrgUser(t, e.st, fmt.Sprintf("usr_%d", i), fmt.Sprintf("user%d", i), "user", id)
		if _, err := e.st.Chat().ApplyTenantLifecycle(context.Background(), id, store.TenantStatusDeleted, 20); err != nil {
			t.Fatal(err)
		}
	}
	slowTicks(t, e, kyid, sessions, n, n, ids[:n-1])
}

// The log names a stuck org in one line, however many members it has.
func TestTenancySyncNamesAStuckOrgInTheLog(t *testing.T) {
	ctx := context.Background()
	e := newSyncEnv(t)
	org := syncOrgID(0)
	createOrgUser(t, e.st, "usr_a", "usera", "user", org)
	createOrgUser(t, e.st, "usr_b", "userb", "user", org)
	if _, err := e.st.Chat().ApplyTenantLifecycle(ctx, org, store.TenantStatusDeleted, 20); err != nil {
		t.Fatal(err)
	}
	kyid := sso.NewKyIdentityClient(e.cfg.SSO, stoppedStore{Store: e.st, sessions: stoppedSessions{e.st.Sessions()}})
	kyid.SetTenancy(e.cfg.Tenancy)
	var logged bytes.Buffer
	log.SetOutput(&logged)
	err := kyid.SyncTenancy(ctx, false, false)
	log.SetOutput(os.Stderr)
	if err != nil {
		t.Fatal(err)
	}
	if out := logged.String(); strings.Count(out, "ALERT: org "+org) != 1 || !strings.Contains(out, "stopped (and 1 more)") || strings.Count(out, "\n") != 1 {
		t.Fatalf("log = %q, want one line naming %s", out, org)
	}
}

type stoppedStore struct {
	store.Store
	sessions store.SessionStore
}

func (s stoppedStore) Sessions() store.SessionStore { return s.sessions }

type stoppedSessions struct{ store.SessionStore }

func (stoppedSessions) DeleteUserSessions(context.Context, string) error {
	return errors.New("stopped")
}

// A deletion delivered by webhook commits before its sessions end. When the server stops there,
// another replica's purge waits, says so once that lasts, and runs after the sessions have ended.
// Not parallel: it reads the process log.
func TestOrgDeletedWebhookThenPurgeOnAnotherReplica(t *testing.T) {
	ctx := context.Background()
	replicas := 0
	idp := httptest.NewServer(&fakeDirectory{pool: fakePool{headroom: 1 << 20}})
	t.Cleanup(idp.Close)
	first, second, st, cfg := newReplicasWithStore(t, func(st store.Store) store.Store {
		if replicas++; replicas == 1 {
			return stoppedStore{Store: st, sessions: stoppedSessions{st.Sessions()}}
		}
		return st
	}, func(cfg *config.Config) {
		cfg.SSO.Enabled, cfg.SSO.KyIdentityIssuer = true, idp.URL
		cfg.SSO.KyIdentityClientID, cfg.SSO.KyIdentitySecret = "kymessages", "client-secret"
	})
	org := syncOrgID(0)
	_, tok := createOrgUser(t, st, "usr_wh", "whuser", "user", org)
	room := roomOf(t, doBearerJSON(t, second, http.MethodPost, "/api/v1/rooms", tok, map[string]any{"kind": store.RoomKindChannel, "name": "wh"}, nil))
	var files []string
	for range 2 {
		up := doMultipartUpload(t, second, "/api/v1/rooms/"+room+"/attachments", tok, "file", "f.txt", []byte("bytes"))
		var body struct{ Attachment struct{ ID string } }
		if err := json.Unmarshal(up.Body.Bytes(), &body); err != nil || up.Code != http.StatusCreated {
			t.Fatalf("upload: %d %s", up.Code, up.Body.String())
		}
		files = append(files, body.Attachment.ID)
	}
	blobsLeft := func() (n int) {
		_ = filepath.WalkDir(filepath.Join(cfg.Database.DataDir, "attachments", "orgs", org), func(_ string, d fs.DirEntry, err error) error {
			if err == nil && !d.IsDir() {
				n++
			}
			return nil
		})
		return n
	}
	deliver := func(srv http.Handler) int {
		t.Helper()
		body := []byte(`{"org_id":"` + org + `","revision":20}`)
		hdr, err := syncauth.Sign([]byte(testMultiTenantHMAC), time.Now(), "org.deleted", uuid.NewString(), body)
		if err != nil {
			t.Fatal(err)
		}
		req := httptest.NewRequest(http.MethodPost, "/api/sso/kyidentity/sync", bytes.NewReader(body))
		hdr.Apply(req)
		rec := httptest.NewRecorder()
		srv.ServeHTTP(rec, req)
		return rec.Code
	}
	if code := deliver(first); code == http.StatusOK {
		t.Fatal("deletion acknowledged although no session ended")
	}
	if tenant, err := st.Chat().GetTenant(ctx, org); err != nil || tenant.Status != store.TenantStatusDeleted {
		t.Fatalf("org = %+v, %v; want deleted", tenant, err)
	}
	api.SetPurgeSettleForTest(second, time.Nanosecond)
	var logged bytes.Buffer
	purge := func() error {
		t.Helper()
		logged.Reset()
		log.SetOutput(&logged)
		err := second.PurgeDeletedOrgs(ctx, func() bool { return true })
		log.SetOutput(os.Stderr)
		if err != nil {
			t.Fatal(err)
		}
		_, err = st.Users().GetUserByID(ctx, "usr_wh")
		return err
	}
	// It has waited two hours: the first run that found it so recorded when.
	if _, err := st.Chat().StartTenantPurge(ctx, org, time.Now().Add(-2*time.Hour)); err != nil {
		t.Fatal(err)
	}
	// And a purge had begun with the attachments.
	if err := st.Chat().DeleteAttachmentRows(ctx, org, []store.BlobRef{{ID: files[0]}}); err != nil {
		t.Fatal(err)
	}
	if err := purge(); err != nil {
		t.Fatalf("purged before its sessions ended: %v", err)
	}
	if _, err := st.Chat().GetAttachment(ctx, org, files[1]); err != nil || blobsLeft() != 2 {
		t.Fatalf("before its sessions ended: attachment %v, %d blobs; want both kept", err, blobsLeft())
	}
	if want := "deleted org " + org + " has waited 2h0m0s"; !strings.Contains(logged.String(), want) {
		t.Fatalf("log = %q, want %q", logged.String(), want)
	}
	if code := deliver(second); code != http.StatusOK {
		t.Fatalf("redelivery = %d", code)
	}
	if err := purge(); !errors.Is(err, store.ErrNotFound) {
		t.Fatalf("purge after the sessions ended: user lookup = %v, want not found", err)
	}
	if n := blobsLeft(); n != 0 {
		t.Fatalf("%d blobs left after the purge", n)
	}
	if strings.Contains(logged.String(), "ALERT") {
		t.Fatalf("still alerting: %q", logged.String())
	}
	if rec := doBearerJSON(t, second, http.MethodGet, "/api/v1/rooms", tok, nil, nil); requestAnswer(rec) != "401 session_revoked" {
		t.Fatalf("session after the purge = %s, want 401 session_revoked", requestAnswer(rec))
	}
}

// Both lists are read to their end, however many pages: a person on the 101st page of the erased
// list is erased, and an org on a page past suitedir's bound is not taken for missing.
func TestTenancySyncReadsEveryPage(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	e := newSyncEnv(t)
	e.kyid.OnUserErased(func(ctx context.Context, u *store.User) error {
		_, err := e.st.Chat().EraseUser(ctx, u.OrgID, u)
		return err
	}, nil)
	org := syncOrgID(0)
	last, _ := createOrgUser(t, e.st, "usr_last", "lastpage", "user", org)
	var subjects []erasedSubject
	for i := range 100 {
		subjects = append(subjects, erasedSubject{Sub: fmt.Sprintf("sub-never-held-%d", i), OrgID: org, Revision: int64(i + 1)})
	}
	subjects = append(subjects, erasedSubject{Sub: last.SSOSubject, OrgID: org, Revision: 101})
	var orgs []listedOrg
	for i := range 102 { // suitedir stops after 100 pages; 2 past it fit inside the guard
		orgs = append(orgs, listedOrg{ID: syncOrgID(i), Status: "active", Enabled: true, Revision: int64(i + 1)})
		if _, err := e.st.Chat().EnsureTenant(ctx, syncOrgID(i)); err != nil {
			t.Fatal(err)
		}
		admitOrg(t, e.st, syncOrgID(i))
	}
	e.dir.mu.Lock()
	e.dir.page, e.dir.erased, e.dir.orgs = 1, subjects, orgs
	e.dir.mu.Unlock()
	if err := e.kyid.StartupSync(ctx); err != nil {
		t.Fatal(err)
	}
	if err := e.kyid.SyncTenancy(ctx, true, false); err != nil {
		t.Fatal(err)
	}
	if _, err := e.st.Users().GetUserByID(ctx, last.ID); err == nil {
		t.Fatal("the person on the 101st page was not erased")
	}
	if e.activeCount(t) != 102 {
		t.Fatalf("orgs past the page bound were taken for missing: %d active", e.activeCount(t))
	}
}

// On a small install (three customer orgs) an empty list, or one that names none of them, holds
// no org offline.
func TestTenancySyncSmallInstallGuard(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	e := newSyncEnv(t)
	for i := range 3 {
		if _, err := e.st.Chat().EnsureTenant(ctx, syncOrgID(i)); err != nil {
			t.Fatal(err)
		}
		admitOrg(t, e.st, syncOrgID(i))
	}
	e.dir.list()
	if err := e.kyid.SyncTenancy(ctx, true, false); err != nil || e.activeCount(t) != 3 {
		t.Fatalf("empty list on a small install: %v, active %d", err, e.activeCount(t))
	}
	e.dir.list(listedOrg{ID: syncOrgID(9), Status: "active", Enabled: true, Revision: 1}) // names none of ours
	if err := e.kyid.SyncTenancy(ctx, true, false); err != nil {
		t.Fatal(err)
	}
	for i := range 3 {
		if e.status(t, syncOrgID(i)) != store.TenantStatusActive {
			t.Fatalf("a list naming none of ours held org %d offline", i)
		}
	}
	// One of three missing is still held.
	e.dir.list(listedAll(3, 1)...)
	if err := e.kyid.SyncTenancy(ctx, true, false); err != nil || e.status(t, syncOrgID(1)) != store.TenantStatusSuspended {
		t.Fatalf("one of three missing not held: %v", err)
	}
}

// A stale non-active listing of a missing org changes nothing; the current active listing
// still brings it back.
func TestTenancySyncStaleSuspendedListingKeepsRecovery(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	e := newSyncEnv(t)
	for i := range 10 {
		if _, err := e.st.Chat().EnsureTenant(ctx, syncOrgID(i)); err != nil {
			t.Fatal(err)
		}
		admitOrg(t, e.st, syncOrgID(i))
	}
	e.dir.list(listedAll(10)...) // org 3 active at revision 13
	if err := e.kyid.SyncTenancy(ctx, true, false); err != nil {
		t.Fatal(err)
	}
	e.dir.list(listedAll(10, 3)...)
	if err := e.kyid.SyncTenancy(ctx, true, false); err != nil || e.status(t, syncOrgID(3)) != store.TenantStatusSuspended {
		t.Fatalf("not held: %v", err)
	}
	stale := listedAll(10, 3)
	stale = append(stale, listedOrg{ID: syncOrgID(3), Status: "suspended", Revision: 12})
	sort.Slice(stale, func(i, j int) bool { return stale[i].Revision < stale[j].Revision })
	e.dir.list(stale...)
	if err := e.kyid.SyncTenancy(ctx, true, false); err != nil {
		t.Fatal(err)
	}
	if missing, _ := e.st.Chat().TenantMissing(ctx, syncOrgID(3)); !missing {
		t.Fatal("a stale suspended listing dropped the missing flag")
	}
	e.dir.list(listedAll(10)...)
	if err := e.kyid.SyncTenancy(ctx, true, false); err != nil || e.status(t, syncOrgID(3)) != store.TenantStatusActive {
		t.Fatalf("the active listing did not bring it back: %v %q", err, e.status(t, syncOrgID(3)))
	}
}

// A failed missing-org revocation remains work even though the org is no longer active.
func TestTenancySyncRetriesMissingOrgRevocationBeforeRecovery(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	e := newSyncEnv(t)
	org := syncOrgID(0)
	user, tok := createOrgUser(t, e.st, "usr_missing_retry", "missingretry", "user", org)
	for i := 1; i < 10; i++ {
		if _, err := e.st.Chat().EnsureTenant(ctx, syncOrgID(i)); err != nil {
			t.Fatal(err)
		}
		admitOrg(t, e.st, syncOrgID(i))
	}
	kyid := sso.NewKyIdentityClient(e.cfg.SSO, &failOnceStore{Store: e.st, sessions: &failOnceSessions{SessionStore: e.st.Sessions()}})
	kyid.SetTenancy(e.cfg.Tenancy)
	e.dir.list(listedAll(10, 0)...)
	if err := kyid.SyncTenancy(ctx, true, false); err != nil {
		t.Fatal(err)
	}
	pending, err := e.st.Chat().PendingTenantRevocations(ctx)
	if err != nil || len(pending) != 1 || pending[0] != org {
		t.Fatalf("missing revocation not durable: %v %v", pending, err)
	}
	// A concurrent lifecycle resume cannot bypass the cleanup fence.
	if err := e.st.Chat().SetTenantStatus(ctx, org, store.TenantStatusActive); err != nil {
		t.Fatal(err)
	}
	if e.status(t, org) == store.TenantStatusActive {
		t.Fatal("resume restored access before revocation completed")
	}
	if err := e.st.Sessions().CreateSession(ctx, &store.Session{TokenHash: "missing-retry-session", UserID: user.ID, ExpiresAt: time.Now().Add(time.Hour)}, user.PasswordHash); err == nil {
		t.Fatal("pending cleanup admitted a new session")
	}
	// Even an incremental read, which cannot discover missing orgs, must finish the queued work.
	e.dir.list(listedAll(10)...)
	if err := kyid.SyncTenancy(ctx, false, false); err != nil {
		t.Fatal(err)
	}
	if pending, err := e.st.Chat().PendingTenantRevocations(ctx); err != nil || len(pending) != 0 {
		t.Fatalf("pending after retry: %v %v", pending, err)
	}
	if rec := doBearerJSON(t, e.srv, http.MethodGet, "/api/v1/rooms", tok, nil, nil); rec.Code != http.StatusOK {
		t.Fatalf("the member's session after recovery: %s, want 200", requestAnswer(rec))
	}
}

func TestTenancySyncStopsServingADisabledApp(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	e := newSyncEnv(t)
	org := syncOrgID(0)
	_, tok := createOrgUser(t, e.st, "usr_disabled_app", "disabledapp", "user", org)
	e.dir.list(listedOrg{ID: org, Status: "active", Revision: 10, Enabled: false})
	if err := e.kyid.SyncTenancy(ctx, true, false); err != nil {
		t.Fatal(err)
	}
	if e.status(t, org) != store.TenantStatusSuspended {
		t.Fatal("disabled app stayed active")
	}
	if rec := doBearerJSON(t, e.srv, http.MethodGet, "/api/v1/rooms", tok, nil, nil); requestAnswer(rec) != "403 org_not_active" {
		t.Fatalf("session while the app is off: %s, want 403 org_not_active", requestAnswer(rec))
	}
	e.dir.list(listedOrg{ID: org, Status: "active", Revision: 11, Enabled: true})
	if err := e.kyid.SyncTenancy(ctx, true, false); err != nil {
		t.Fatal(err)
	}
	if e.status(t, org) != store.TenantStatusActive {
		t.Fatal("re-enabled app did not recover")
	}
	if rec := doBearerJSON(t, e.srv, http.MethodGet, "/api/v1/rooms", tok, nil, nil); rec.Code != http.StatusOK {
		t.Fatalf("session after the app is on again: %s, want 200", requestAnswer(rec))
	}
}

// Startup alerts without enforcing missing orgs, so it cannot renew the background job's
// reconciliation deadline. Repeated successful restarts must leave that work due.
func TestTenancyStartupDoesNotDeferMissingReconciliation(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	e := newSyncEnv(t)
	for i := range 10 {
		if _, err := e.st.Chat().EnsureTenant(ctx, syncOrgID(i)); err != nil {
			t.Fatal(err)
		}
		admitOrg(t, e.st, syncOrgID(i))
	}
	e.dir.list(listedAll(10, 3)...)
	if err := e.st.Settings().SetSetting(ctx, sso.SettingFullSyncAt, "1"); err != nil {
		t.Fatal(err)
	}
	for range 3 {
		if err := e.kyid.StartupSync(ctx); err != nil {
			t.Fatal(err)
		}
		if got, err := e.st.Settings().GetSetting(ctx, sso.SettingFullSyncAt); err != nil || got != "1" {
			t.Fatalf("startup renewed enforcing timestamp: %q %v", got, err)
		}
		if !e.kyid.FullSyncDue(ctx) || e.status(t, syncOrgID(3)) != store.TenantStatusActive {
			t.Fatal("startup either enforced or postponed missing-org reconciliation")
		}
	}
	elected, err := e.st.AcquireLease(ctx, "tenancy_sync", "elected-background", time.Minute)
	if err != nil || !elected {
		t.Fatalf("background election: %v %v", elected, err)
	}
	other, err := e.st.AcquireLease(ctx, "tenancy_sync", "other-background", time.Minute)
	if err != nil || other {
		t.Fatalf("second background worker also elected: %v %v", other, err)
	}
	if err := e.kyid.SyncTenancy(ctx, e.kyid.FullSyncDue(ctx), false); err != nil {
		t.Fatal(err)
	}
	if e.kyid.FullSyncDue(ctx) || e.status(t, syncOrgID(3)) != store.TenantStatusSuspended {
		t.Fatal("background full read did not enforce missing org and renew its deadline")
	}
}

func TestErasedFeedFailureCannotAdmitAnOrgFirst(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	e := newSyncEnv(t)
	e.dir.mu.Lock()
	e.dir.erasedDown = true
	e.dir.mu.Unlock()
	e.dir.list(listedOrg{ID: replicaOrgA, Revision: 1, Status: "active", Enabled: true})
	if err := e.kyid.SyncTenancy(ctx, true, false); err == nil {
		t.Fatal("acknowledged unavailable erased feed")
	}
	if got, err := e.st.Chat().GetTenant(ctx, replicaOrgA); !errors.Is(err, store.ErrNotFound) {
		t.Fatalf("failed erasure reconciliation admitted org first: %+v %v", got, err)
	}
	e.dir.mu.Lock()
	e.dir.erasedDown = false
	e.dir.mu.Unlock()
	if err := e.kyid.SyncTenancy(ctx, true, false); err != nil {
		t.Fatal(err)
	}
	if got, err := e.st.Chat().GetTenant(ctx, replicaOrgA); err != nil || !got.DirectoryReady {
		t.Fatalf("recovery did not admit org: %+v %v", got, err)
	}
}

// Restoring a <24h backup offline must fail closed when KyIdentity is unreachable (refusing
// startup, customer org admission, and cached storage pool grants while keeping erased_subjects
// tombstones), and recover cleanly once KyIdentity answers — even for orgs unchanged at the
// same revision — while keeping deleted/omitted orgs unserved and applying post-backup erasures.
func TestTenancyRestoreFailsClosedOfflineAndRecovers(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	e := newSyncEnv(t)
	e.kyid.OnUserErased(func(ctx context.Context, u *store.User) error {
		_, err := e.st.Chat().EraseUser(ctx, u.OrgID, u)
		return err
	}, nil)
	orgKeep := syncOrgID(0)
	orgDeleted := syncOrgID(1)
	orgOmitted := syncOrgID(2)
	e.dir.list(
		listedOrg{ID: orgKeep, Status: "active", Revision: 10, Enabled: true},
		listedOrg{ID: orgDeleted, Status: "active", Revision: 10, Enabled: true},
		listedOrg{ID: orgOmitted, Status: "active", Revision: 10, Enabled: true},
	)
	if err := e.kyid.StartupSync(ctx); err != nil {
		t.Fatal(err)
	}
	alice, aliceTok := createOrgUser(t, e.st, "usr_restore_alice", "restorealice", "user", orgKeep)
	bob, _ := createOrgUser(t, e.st, "usr_restore_bob", "restorebob", "user", orgKeep)
	_, carolTok := createOrgUser(t, e.st, "usr_restore_carol", "restorecarol", "user", orgDeleted)
	if err := e.st.Chat().RememberErasedSubject(ctx, "sub-prebackup-erased", orgKeep); err != nil {
		t.Fatal(err)
	}
	seq, _, err := e.st.Chat().NextPoolReport(ctx, orgKeep)
	if err != nil {
		t.Fatal(err)
	}
	if err := e.st.Chat().SetPoolGrant(ctx, orgKeep, seq, 0, 1<<20, time.Now().Add(10*time.Minute).UnixMilli()); err != nil {
		t.Fatal(err)
	}

	// Simulate offline restore invalidation of a <24h backup.
	if err := e.st.InvalidateRestoredGrants(ctx); err != nil {
		t.Fatal(err)
	}

	// KyIdentity unreachable immediately after restore: startup and admission must fail closed.
	e.dir.mu.Lock()
	e.dir.down = true
	e.dir.mu.Unlock()
	if err := e.kyid.StartupSync(ctx); err == nil {
		t.Fatal("StartupSync trusted pre-restore <24h sync timestamp while KyIdentity was unreachable")
	}
	if _, err := e.st.Settings().GetSetting(ctx, sso.SettingSyncedAt); !errors.Is(err, store.ErrNotFound) {
		t.Fatalf("tenancy.kyidentity_synced_at after restore = %v, want ErrNotFound", err)
	}
	for _, org := range []string{orgKeep, orgDeleted, orgOmitted} {
		if got := e.status(t, org); got != store.TenantStatusSuspended {
			t.Fatalf("org %s status after restore = %q, want suspended", org, got)
		}
	}
	if err := e.st.Sessions().CreateSession(ctx, &store.Session{
		TokenHash: "post-restore-offline", UserID: alice.ID, CreatedAt: time.Now(), ExpiresAt: time.Now().Add(time.Hour),
	}, ""); !errors.Is(err, store.ErrNotFound) {
		t.Fatalf("CreateSession on stale org before sync = %v, want ErrNotFound", err)
	}
	if rec := doBearerJSON(t, e.srv, http.MethodGet, "/api/v1/rooms", aliceTok, nil, nil); rec.Code != http.StatusUnauthorized {
		t.Fatalf("pre-restore alice token after restore = %d, want 401", rec.Code)
	}
	if rec := doBearerJSON(t, e.srv, http.MethodGet, "/api/v1/rooms", carolTok, nil, nil); rec.Code != http.StatusUnauthorized {
		t.Fatalf("pre-restore carol token after restore = %d, want 401", rec.Code)
	}
	if _, err := e.st.Chat().ReserveAttachmentQuota(ctx, orgKeep, alice.ID, 64, store.AttachmentQuotaLimits{Pool: true, ActiveUploader: true}, time.Minute); !errors.Is(err, store.ErrForbidden) {
		t.Fatalf("ReserveAttachmentQuota(ActiveUploader) before sync = %v, want ErrForbidden", err)
	}
	if _, err := e.st.Chat().ReserveAttachmentQuota(ctx, orgKeep, alice.ID, 64, store.AttachmentQuotaLimits{Pool: true}, time.Minute); !errors.Is(err, store.ErrPoolUnavailable) {
		t.Fatalf("ReserveAttachmentQuota(Pool) before sync = %v, want ErrPoolUnavailable", err)
	}
	if err := e.st.Users().CreateUser(ctx, &store.User{
		ID: "usr_prebackup_revive", Username: "prebackuprevive", Role: "user", Status: "active",
		SSOProvider: "kyidentity", SSOSubject: "sub-prebackup-erased", OrgID: orgKeep,
	}); !errors.Is(err, store.ErrSubjectErased) {
		t.Fatalf("pre-backup erased_subjects tombstone did not survive restore: %v", err)
	}

	// KyIdentity comes back online: orgKeep is still active at the same revision 10,
	// orgDeleted was deleted, orgOmitted is gone from the listing, and bob was erased.
	e.dir.mu.Lock()
	e.dir.down = false
	e.dir.orgs = []listedOrg{
		{ID: orgKeep, Status: "active", Revision: 10, Enabled: true},
		{ID: orgDeleted, Status: "deleted", Revision: 11, Enabled: false},
	}
	e.dir.erased = []erasedSubject{{Sub: bob.SSOSubject, OrgID: orgKeep, Revision: 1}}
	e.dir.mu.Unlock()

	if err := e.kyid.StartupSync(ctx); err != nil {
		t.Fatalf("StartupSync recovery failed: %v", err)
	}
	if got, err := e.st.Chat().GetTenant(ctx, orgKeep); err != nil || got.Status != store.TenantStatusActive || !got.DirectoryReady {
		t.Fatalf("orgKeep did not recover at same revision: %+v %v", got, err)
	}
	if got := e.status(t, orgDeleted); got != store.TenantStatusDeleted {
		t.Fatalf("orgDeleted status after recovery = %q, want deleted", got)
	}
	if got := e.status(t, orgOmitted); got != store.TenantStatusSuspended {
		t.Fatalf("orgOmitted status after recovery = %q, want suspended", got)
	}
	if _, err := e.st.Users().GetUserByID(ctx, bob.ID); !errors.Is(err, store.ErrNotFound) {
		t.Fatalf("post-backup erased user bob survived recovery: %v", err)
	}
	if !e.kyid.FullSyncDue(ctx) {
		t.Fatal("FullSyncDue = false after restore + startup sync, want true")
	}

	// Recovered orgKeep can issue a fresh session and serve requests.
	freshTok := "fresh-post-restore-tok"
	if err := e.st.Sessions().CreateSession(ctx, &store.Session{
		TokenHash: crypto.SHA256Hex([]byte(freshTok)), UserID: alice.ID, CreatedAt: time.Now(), ExpiresAt: time.Now().Add(time.Hour),
	}, ""); err != nil {
		t.Fatalf("CreateSession after recovery: %v", err)
	}
	if rec := doBearerJSON(t, e.srv, http.MethodGet, "/api/v1/rooms", freshTok, nil, nil); rec.Code != http.StatusOK {
		t.Fatalf("GET /api/v1/rooms after recovery = %d %s, want 200", rec.Code, rec.Body.String())
	}

	// Pre-restore cached storage pool grant remains cleared until a fresh report succeeds.
	if _, err := e.st.Chat().ReserveAttachmentQuota(ctx, orgKeep, alice.ID, 64, store.AttachmentQuotaLimits{Pool: true, ActiveUploader: true}, time.Minute); !errors.Is(err, store.ErrPoolUnavailable) {
		t.Fatalf("ReserveAttachmentQuota before fresh pool report = %v, want ErrPoolUnavailable", err)
	}
	if err := e.srv.RefreshPool(ctx, time.Now()); err != nil {
		t.Fatalf("RefreshPool after recovery: %v", err)
	}
	if _, err := e.st.Chat().ReserveAttachmentQuota(ctx, orgKeep, alice.ID, 64, store.AttachmentQuotaLimits{Pool: true, ActiveUploader: true}, time.Minute); err != nil {
		t.Fatalf("ReserveAttachmentQuota after fresh pool grant: %v", err)
	}
}

// Daybreak DB-M6: a failed live-state revocation step (hub, bots) keeps the org's pending
// revocation, and the next sync retries it.
func TestTenancySyncKeepsPendingWhenUserRevocationFails(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	e := newSyncEnv(t)
	org := syncOrgID(0)
	createOrgUser(t, e.st, "usr_revoke_fail", "revokefail", "user", org)
	for i := 1; i < 10; i++ {
		if _, err := e.st.Chat().EnsureTenant(ctx, syncOrgID(i)); err != nil {
			t.Fatal(err)
		}
		admitOrg(t, e.st, syncOrgID(i))
	}
	kyid := sso.NewKyIdentityClient(e.cfg.SSO, e.st)
	kyid.SetTenancy(e.cfg.Tenancy)
	fail := true
	kyid.OnUserPaused(func(context.Context, string) error {
		if fail {
			return errors.New("injected hub failure")
		}
		return nil
	})
	e.dir.list(listedAll(10, 0)...)
	if err := kyid.SyncTenancy(ctx, true, false); err != nil {
		t.Fatal(err)
	}
	if pending, err := e.st.Chat().PendingTenantRevocations(ctx); err != nil || len(pending) != 1 || pending[0] != org {
		t.Fatalf("revocation not kept pending: %v %v", pending, err)
	}
	fail = false
	if err := kyid.SyncTenancy(ctx, false, false); err != nil {
		t.Fatal(err)
	}
	if pending, err := e.st.Chat().PendingTenantRevocations(ctx); err != nil || len(pending) != 0 {
		t.Fatalf("pending after retry: %v %v", pending, err)
	}
}

func (e *syncEnv) setSyncedAt(t *testing.T, at time.Time) {
	t.Helper()
	if err := e.st.Settings().SetSetting(context.Background(), sso.SettingSyncedAt, strconv.FormatInt(at.Unix(), 10)); err != nil {
		t.Fatal(err)
	}
}

func (e *syncEnv) slowOrgList() chan struct{} {
	slow := make(chan struct{})
	e.dir.mu.Lock()
	e.dir.slow = slow
	e.dir.mu.Unlock()
	return slow
}

func (e *syncEnv) requireAdmitted(t *testing.T, orgs []listedOrg) {
	t.Helper()
	for _, o := range orgs {
		if got, err := e.st.Chat().GetTenant(context.Background(), o.ID); err != nil || !got.DirectoryReady || got.Status != store.TenantStatusActive {
			t.Fatalf("org %s not admitted: %+v %v", o.ID, got, err)
		}
	}
}

// A replica whose KyIdentity read outlasts its start-up budget serves on a sync another replica
// recorded moments ago (hosted UAT: ~1,000 orgs, synced 53 s earlier), while the read completes
// in the background. The freshness fallback never inherits the read's spent deadline.
func TestTenancyStartupServesOnRecentSyncWhileReadIsSlow(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	e := newSyncEnv(t)
	orgs := listedAll(3)
	e.dir.list(orgs...)
	slow := e.slowOrgList()
	e.setSyncedAt(t, time.Now().Add(-53*time.Second))

	sctx, cancel := context.WithTimeout(ctx, 50*time.Millisecond)
	err := e.kyid.StartupSync(sctx)
	cancel()
	if err != nil {
		t.Fatalf("a read past the caller's deadline refused a recent sync: %v", err)
	}

	rctx, rcancel := context.WithTimeout(ctx, time.Minute)
	defer rcancel()
	ended, err := e.kyid.StartupSyncWithin(rctx, 50*time.Millisecond)
	if err != nil {
		t.Fatalf("refused to serve on a recent sync while the read ran: %v", err)
	}
	select {
	case <-ended:
		t.Fatal("start-up read ended before KyIdentity answered")
	default:
	}
	close(slow)
	select {
	case <-ended:
	case <-time.After(30 * time.Second):
		t.Fatal("background start-up read never ended")
	}
	e.requireAdmitted(t, orgs)
}

// With no sync on record within a day, a slow read is waited for, never skipped: past its
// deadline the start is refused and admits nothing; an answer after the wait budget serves.
func TestTenancyStartupWithoutRecentSyncWaitsForTheRead(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	e := newSyncEnv(t)
	orgs := listedAll(3)
	e.dir.list(orgs...)
	slow := e.slowOrgList()

	for _, stale := range []bool{false, true} {
		if stale {
			e.setSyncedAt(t, time.Now().Add(-25*time.Hour))
		}
		sctx, cancel := context.WithTimeout(ctx, 300*time.Millisecond)
		ended, err := e.kyid.StartupSyncWithin(sctx, 50*time.Millisecond)
		cancel()
		if err == nil || !errors.Is(err, context.DeadlineExceeded) {
			t.Fatalf("stale=%t: served with no recent sync while the read timed out: %v", stale, err)
		}
		select {
		case <-ended:
		default:
			t.Fatalf("stale=%t: refused start left its read running", stale)
		}
		if _, err := e.st.Chat().GetTenant(ctx, orgs[0].ID); !errors.Is(err, store.ErrNotFound) {
			t.Fatalf("stale=%t: refused start admitted an org: %v", stale, err)
		}
	}

	go func() {
		time.Sleep(200 * time.Millisecond)
		close(slow)
	}()
	rctx, rcancel := context.WithTimeout(ctx, time.Minute)
	defer rcancel()
	ended, err := e.kyid.StartupSyncWithin(rctx, 50*time.Millisecond)
	if err != nil {
		t.Fatalf("a read finishing past the wait budget refused the start: %v", err)
	}
	select {
	case <-ended:
	default:
		t.Fatal("start without a recent sync served before its read ended")
	}
	e.requireAdmitted(t, orgs)
}

// An org list over several pages is admitted whole; later full reads (daily, or at a start)
// apply no unchanged org and only the one that changed, so thousands of orgs fit the deadline.
func TestTenancyFullReadAppliesOnlyChangedOrgs(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	e := newSyncEnv(t)
	const n = 1010 // more than two of KyIdentity's 500-org pages
	orgs := listedAll(n)
	e.dir.mu.Lock()
	e.dir.page, e.dir.orgs = 500, orgs
	e.dir.mu.Unlock()
	if err := e.kyid.StartupSync(ctx); err != nil {
		t.Fatal(err)
	}
	if got := e.activeCount(t); got != n {
		t.Fatalf("admitted %d of %d paged orgs", got, n)
	}
	// A budget of zero fails any org applied, so these prove nothing is re-applied.
	if err := e.budgetClient(0).SyncTenancy(ctx, true, true); err != nil {
		t.Fatalf("start re-applied unchanged orgs: %v", err)
	}
	if !e.kyid.FullSyncDue(ctx) {
		t.Fatal("start renewed the daily full read")
	}
	if err := e.syncWithBudget(ctx, true, 0); err != nil {
		t.Fatalf("daily full read re-applied unchanged orgs: %v", err)
	}
	if e.kyid.FullSyncDue(ctx) {
		t.Fatal("daily full read did not finish")
	}
	changed := orgs[n-5]
	changed.Status, changed.Revision = "suspended", int64(10+n)
	orgs = append(slices.Delete(orgs, n-5, n-4), changed) // the list is in revision order
	e.dir.list(orgs...)
	if err := e.syncWithBudget(ctx, true, 1); err != nil {
		t.Fatalf("full read applied more than the changed org: %v", err)
	}
	if got := e.status(t, changed.ID); got != store.TenantStatusSuspended {
		t.Fatalf("changed org status %q", got)
	}
	if got := e.activeCount(t); got != n-1 {
		t.Fatalf("%d active after one suspension", got)
	}
	// A restore's suspended rows at unchanged revisions are applied again, not skipped.
	if err := e.st.InvalidateRestoredGrants(ctx); err != nil {
		t.Fatal(err)
	}
	if err := e.kyid.StartupSync(ctx); err != nil {
		t.Fatal(err)
	}
	if got := e.activeCount(t); got != n-1 {
		t.Fatalf("restored orgs not re-admitted: %d active", got)
	}
}

func (e *syncEnv) get(t *testing.T, path, tok string) *httptest.ResponseRecorder {
	t.Helper()
	return doBearerJSON(t, e.srv, http.MethodGet, path, tok, nil, nil)
}

// While serving, the start-up limit still holds: once no replica has recorded a KyIdentity sync
// for 24 hours, stored org admission is not trusted. An org KyIdentity suspended after the last
// sync, and every other org, is refused (503 tenancy_stale, /readyz 503) while KyIdentity stays
// unreachable; the next successful sync restores service and applies the suspension.
func TestTenancyStaleSyncFailsTenantTrafficClosed(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	e := newSyncEnv(t)
	revoked, kept := syncOrgID(0), syncOrgID(1)
	orgs := []listedOrg{
		{ID: revoked, Status: "active", Enabled: true, Revision: 10},
		{ID: kept, Status: "active", Enabled: true, Revision: 11},
	}
	e.dir.list(orgs...)
	if err := e.kyid.StartupSync(ctx); err != nil {
		t.Fatal(err)
	}
	_, revokedTok := createOrgUser(t, e.st, "usr_stale_revoked", "stalerevoked", "user", revoked)
	_, keptTok := createOrgUser(t, e.st, "usr_stale_kept", "stalekept", "user", kept)
	if err := e.srv.EnforceTenancyFreshness(ctx); err != nil {
		t.Fatal(err)
	}
	for _, tok := range []string{revokedTok, keptTok} {
		if rec := e.get(t, "/api/v1/rooms", tok); rec.Code != http.StatusOK {
			t.Fatalf("fresh sync refused a member: %d %s", rec.Code, rec.Body.String())
		}
	}
	readyz := func(want string) {
		t.Helper()
		api.ExpireTenancyFreshnessCacheForTest(e.srv)
		if rec := e.get(t, "/readyz", ""); strings.TrimSpace(rec.Body.String()) != want {
			t.Fatalf("readyz: %d %s, want %s", rec.Code, rec.Body.String(), want)
		}
	}
	readyz(`{"status":"ok"}`)

	// A sync refused for the staff org changes nothing here, but /readyz names it within minutes.
	e.dir.list(append(slices.Clone(orgs), listedOrg{ID: e.cfg.Tenancy.StaffOrgID, Status: "deleted", Revision: 12})...)
	if err := e.srv.SyncTenancy(ctx, false); err == nil {
		t.Fatal("the staff org's deletion was accepted")
	}
	e.setSyncedAt(t, time.Now().Add(-4*time.Minute))
	readyz(`{"status":"ok"}`)
	e.setSyncedAt(t, time.Now().Add(-6*time.Minute))
	readyz(`{"status":"ok","tenancy_sync":"failing"}`)
	if rec := e.get(t, "/api/v1/rooms", keptTok); rec.Code != http.StatusOK {
		t.Fatalf("a late sync refused a member: %d", rec.Code)
	}
	e.dir.list(orgs...)
	if err := e.srv.SyncTenancy(ctx, false); err != nil {
		t.Fatal(err)
	}
	readyz(`{"status":"ok"}`)

	// KyIdentity suspends one org, then cannot be reached; the last sync ages past the limit.
	orgs[0] = listedOrg{ID: revoked, Status: "suspended", Enabled: true, Revision: 12}
	e.dir.list(orgs[1], orgs[0])
	e.dir.mu.Lock()
	e.dir.down = true
	e.dir.mu.Unlock()
	if err := e.srv.SyncTenancy(ctx, false); err == nil {
		t.Fatal("sync succeeded with KyIdentity down")
	}
	e.setSyncedAt(t, time.Now().Add(-sso.StartupSyncMaxAge-time.Minute))
	api.ExpireTenancyFreshnessCacheForTest(e.srv)
	for _, tok := range []string{revokedTok, keptTok} {
		rec := e.get(t, "/api/v1/rooms", tok)
		var body struct{ Code string }
		_ = json.Unmarshal(rec.Body.Bytes(), &body)
		if rec.Code != http.StatusServiceUnavailable || body.Code != "tenancy_stale" || rec.Header().Get("Retry-After") == "" {
			t.Fatalf("stale sync served a member: %d %s", rec.Code, rec.Body.String())
		}
	}
	if rec := e.get(t, "/readyz", ""); rec.Code != http.StatusServiceUnavailable {
		t.Fatalf("readyz while stale: %d", rec.Code)
	}
	if rec := e.get(t, "/api/settings", ""); rec.Code != http.StatusOK {
		t.Fatalf("public settings refused while stale: %d", rec.Code)
	}
	// Live sockets and pushes use the same answer.
	if ok, err := api.IsTenantActiveForTest(e.srv, ctx, kept); ok || !errors.Is(err, chat.ErrUnavailable) {
		t.Fatalf("stale sync: %v %v, want refused as unavailable (not a definite inactive)", ok, err)
	}
	// A failed sync changes nothing.
	if err := e.srv.SyncTenancy(ctx, false); err == nil {
		t.Fatal("sync succeeded with KyIdentity down")
	}
	if rec := e.get(t, "/api/v1/rooms", keptTok); rec.Code != http.StatusServiceUnavailable {
		t.Fatalf("failed sync restored service: %d", rec.Code)
	}

	// KyIdentity answers again: the suspension applies and the other org serves.
	e.dir.mu.Lock()
	e.dir.down = false
	e.dir.mu.Unlock()
	if err := e.srv.SyncTenancy(ctx, false); err != nil {
		t.Fatal(err)
	}
	if rec := e.get(t, "/api/v1/rooms", keptTok); rec.Code != http.StatusOK {
		t.Fatalf("successful sync did not restore service: %d %s", rec.Code, rec.Body.String())
	}
	if rec := e.get(t, "/api/v1/rooms", revokedTok); requestAnswer(rec) != "403 org_not_active" {
		t.Fatalf("org suspended upstream served after the sync: %d %s", rec.Code, rec.Body.String())
	}
	if got := e.status(t, revoked); got != store.TenantStatusSuspended {
		t.Fatalf("upstream suspension not applied: %s", got)
	}
	if rec := e.get(t, "/readyz", ""); rec.Code != http.StatusOK {
		t.Fatalf("readyz after a successful sync: %d", rec.Code)
	}
}

// Single mode has no KyIdentity org list: the freshness limit never applies.
func TestTenancyFreshnessOffInSingleMode(t *testing.T) {
	t.Parallel()
	srv, _, _ := setupTestServer(t)
	if err := srv.EnforceTenancyFreshness(context.Background()); err != nil {
		t.Fatal(err)
	}
	for _, path := range []string{"/readyz", "/api/settings", "/api/auth/me"} {
		if rec := doBearerJSON(t, srv, http.MethodGet, path, "", nil, nil); rec.Code != http.StatusOK {
			t.Fatalf("%s in single mode: %d %s", path, rec.Code, rec.Body.String())
		}
	}
}

// Sync ages are measured on the database clock that stamped them: a replica whose own clock is
// 10 minutes slow or fast still finds a fresh stamp fresh and a 25-hour-old one stale, at a start
// and while serving. A stamp ahead of the database clock is not trusted, a future daily-sync
// time never postpones the daily read, and the next successful sync replaces a future stamp.
func TestTenancyFreshnessUsesTheDatabaseClock(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	e := newSyncEnv(t)
	org := syncOrgID(0)
	e.dir.list(listedOrg{ID: org, Status: "active", Enabled: true, Revision: 10})
	if err := e.kyid.StartupSync(ctx); err != nil {
		t.Fatal(err)
	}
	_, tok := createOrgUser(t, e.st, "usr_skew", "skewmember", "user", org)
	if err := e.srv.EnforceTenancyFreshness(ctx); err != nil {
		t.Fatal(err)
	}
	e.dir.mu.Lock()
	e.dir.down = true
	e.dir.mu.Unlock()
	// The test database runs on this machine's clock, so time.Now() stands for the database's.
	stamps := []struct {
		name  string
		set   func()
		fresh bool
	}{
		{"fresh", func() {
			if err := e.st.Chat().StampTenancySynced(ctx); err != nil {
				t.Fatal(err)
			}
		}, true},
		{"25h old", func() { e.setSyncedAt(t, time.Now().Add(-25*time.Hour)) }, false},
		{"10m ahead of the database", func() { e.setSyncedAt(t, time.Now().Add(10*time.Minute)) }, false},
	}
	for _, skew := range []time.Duration{-10 * time.Minute, 10 * time.Minute, 0} {
		e.srv.SetClock(func() time.Time { return time.Now().Add(skew) })
		for _, c := range stamps {
			c.set()
			if err := e.kyid.StartupSync(ctx); (err == nil) != c.fresh {
				t.Fatalf("reader clock %s, stamp %s: start error %v, want fresh=%t", skew, c.name, err, c.fresh)
			}
			api.ExpireTenancyFreshnessCacheForTest(e.srv)
			want := http.StatusOK
			if !c.fresh {
				want = http.StatusServiceUnavailable
			}
			if rec := e.get(t, "/api/v1/rooms", tok); rec.Code != want {
				t.Fatalf("reader clock %s, stamp %s: serving answered %d %s, want %d", skew, c.name, rec.Code, rec.Body.String(), want)
			}
			if rec := e.get(t, "/readyz", ""); rec.Code != want {
				t.Fatalf("reader clock %s, stamp %s: readyz %d, want %d", skew, c.name, rec.Code, want)
			}
		}
	}
	e.srv.SetClock(nil)
	if err := e.st.Settings().SetSetting(ctx, sso.SettingFullSyncAt, strconv.FormatInt(time.Now().Add(time.Hour).Unix(), 10)); err != nil {
		t.Fatal(err)
	}
	if !e.kyid.FullSyncDue(ctx) {
		t.Fatal("a future full-sync time postponed the daily full read")
	}
	e.dir.mu.Lock()
	e.dir.down = false
	e.dir.mu.Unlock()
	for _, full := range []bool{false, true} {
		e.setSyncedAt(t, time.Now().Add(time.Hour))
		if err := e.srv.SyncTenancy(ctx, full); err != nil {
			t.Fatal(err)
		}
		if age, err := e.st.Chat().TenancySettingAge(ctx, sso.SettingSyncedAt); err != nil || !sso.SyncAgeFresh(age) {
			t.Fatalf("full=%t: sync recorded age %s (%v), want the database's now", full, age, err)
		}
		if rec := e.get(t, "/api/v1/rooms", tok); rec.Code != http.StatusOK {
			t.Fatalf("full=%t: serving after a sane sync: %d", full, rec.Code)
		}
	}
	if e.kyid.FullSyncDue(ctx) {
		t.Fatal("a completed full read left the daily read due")
	}
	// An unparseable stamp fails closed.
	if err := e.st.Settings().SetSetting(ctx, sso.SettingSyncedAt, "soon"); err != nil {
		t.Fatal(err)
	}
	api.ExpireTenancyFreshnessCacheForTest(e.srv)
	if rec := e.get(t, "/api/v1/rooms", tok); rec.Code != http.StatusServiceUnavailable {
		t.Fatalf("unparseable sync time served: %d", rec.Code)
	}
}

// While stale, /api/settings answers with its public tier only, whatever session is presented.
func TestTenancyStaleSettingsServePublicTier(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	e := newSyncEnv(t)
	e.dir.list(listedOrg{ID: testStaffOrg, Status: "active", Enabled: true, Revision: 10})
	if err := e.kyid.StartupSync(ctx); err != nil {
		t.Fatal(err)
	}
	_, tok := createOrgUser(t, e.st, "usr_staff_settings", "staffsettings", "admin", testStaffOrg)
	if err := e.srv.EnforceTenancyFreshness(ctx); err != nil {
		t.Fatal(err)
	}
	settings := func() map[string]any {
		t.Helper()
		rec := e.get(t, "/api/settings", tok)
		var out map[string]any
		if rec.Code != http.StatusOK || json.Unmarshal(rec.Body.Bytes(), &out) != nil {
			t.Fatalf("/api/settings: %d %s", rec.Code, rec.Body.String())
		}
		return out
	}
	if out := settings(); out["extra_settings"] == nil || out["app_name"] == nil {
		t.Fatalf("fresh: staff admin settings missing their tier: %v", out)
	}
	e.setSyncedAt(t, time.Now().Add(-sso.StartupSyncMaxAge-time.Minute))
	api.ExpireTenancyFreshnessCacheForTest(e.srv)
	out := settings()
	for _, k := range []string{"extra_settings", "scim_enabled", "db_driver", "version"} {
		if _, ok := out[k]; ok {
			t.Fatalf("stale: /api/settings served %q beyond the public tier", k)
		}
	}
	if out["app_name"] == nil || out["sign_in_mode"] != "hosted" {
		t.Fatalf("stale: public tier missing: %v", out)
	}
	if err := e.st.Chat().StampTenancySynced(ctx); err != nil {
		t.Fatal(err)
	}
	api.ExpireTenancyFreshnessCacheForTest(e.srv)
	if out := settings(); out["extra_settings"] == nil {
		t.Fatal("fresh again: staff admin settings tier not restored")
	}
}
