package api_test

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/Busnes-app/ky_server_base/internal/api"
	"github.com/Busnes-app/ky_server_base/internal/config"
	"github.com/Busnes-app/ky_server_base/internal/store"
)

// fakePool is KyIdentity's POST /api/suite/storage: it grants up to headroom bytes beyond the
// reported usage, or answers as configured.
type fakePool struct {
	mu          sync.Mutex
	headroom    int64
	answer      string // "" (ok), "stale", "held" (stale up to staleSeq), "unknown_org", "wrong_seq", "omitted", "down", "refused", "proxy_page", "redirect", "garbled", "null", "no_results"
	staleSeq    int64
	staleOrg    string // with answer "", only this org's report answers stale
	reports     []map[string]any
	calls       atomic.Int64
	beforeReply func(int64) // optional controlled ordering of report responses
}

func (f *fakePool) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	f.calls.Add(1)
	if r.URL.Path != "/api/suite/storage" || r.Method != http.MethodPost {
		http.NotFound(w, r)
		return
	}
	if u, p, ok := r.BasicAuth(); !ok || u != "kymessages" || p != "client-secret" {
		w.WriteHeader(http.StatusUnauthorized)
		return
	}
	var body struct {
		Reports []map[string]any `json:"reports"`
	}
	_ = json.NewDecoder(r.Body).Decode(&body)
	if f.beforeReply != nil {
		for _, rep := range body.Reports {
			f.beforeReply(int64(rep["seq"].(float64)))
		}
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.answer == "down" {
		w.WriteHeader(http.StatusServiceUnavailable)
		return
	}
	for answer, reply := range map[string]struct {
		status int
		body   string
	}{
		"refused":    {http.StatusUnauthorized, `{"error":"invalid_client"}`}, // as KyIdentity answers a wrong secret
		"proxy_page": {http.StatusForbidden, "<html>forbidden</html>"},
		"redirect":   {http.StatusFound, ""}, // without Location
		"garbled":    {http.StatusOK, "<html>maintenance</html>"},
		"null":       {http.StatusOK, "null"},
		"no_results": {http.StatusOK, `{"results":null}`},
	} {
		if f.answer == answer {
			w.WriteHeader(reply.status)
			_, _ = w.Write([]byte(reply.body))
			return
		}
	}
	results := []map[string]any{} // never null: an org left out is missing from a real list
	for _, rep := range body.Reports {
		f.reports = append(f.reports, rep)
		used, seq := int64(rep["used_bytes"].(float64)), int64(rep["seq"].(float64))
		answer := f.answer
		if f.staleOrg != "" && rep["org_id"] == f.staleOrg {
			answer = "stale"
		}
		switch answer {
		case "omitted":
		case "held":
			res := map[string]any{"org_id": rep["org_id"], "result": "ok", "seq": seq, "ceiling_bytes": used + f.headroom, "ttl_seconds": 900}
			if seq <= f.staleSeq {
				res["result"], res["seq"] = "stale", f.staleSeq
			}
			results = append(results, res)
		case "stale":
			results = append(results, map[string]any{"org_id": rep["org_id"], "result": "stale", "seq": f.staleSeq, "ceiling_bytes": used + f.headroom, "ttl_seconds": 900})
		case "unknown_org":
			results = append(results, map[string]any{"org_id": rep["org_id"], "result": "unknown_org"})
		case "wrong_seq":
			seq++
			fallthrough
		default:
			results = append(results, map[string]any{"org_id": rep["org_id"], "result": "ok", "seq": seq, "ceiling_bytes": used + f.headroom, "ttl_seconds": 900})
		}
	}
	_ = json.NewEncoder(w).Encode(map[string]any{"results": results})
}

func (f *fakePool) set(answer string, headroom int64) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.answer, f.headroom = answer, headroom
}

type poolEnv struct {
	a, b   *api.Server
	st     store.Store
	cfg    *config.Config
	pool   *fakePool
	tok    string
	roomID string
}

// withPool points the replicas at a fake KyIdentity storage pool.
func withPool(t *testing.T, pool *fakePool) func(*config.Config) {
	idp := httptest.NewServer(pool)
	t.Cleanup(idp.Close)
	return func(cfg *config.Config) {
		cfg.SSO.Enabled = true
		cfg.SSO.KyIdentityIssuer = idp.URL
		cfg.SSO.KyIdentityClientID = "kymessages"
		cfg.SSO.KyIdentitySecret = "client-secret"
	}
}

func newPoolEnv(t *testing.T) *poolEnv {
	t.Helper()
	pool := &fakePool{headroom: 4096}
	a, b, st, cfg := newReplicas(t, withPool(t, pool), func(cfg *config.Config) {
		cfg.Attachments.MaxUploadBytes = 8192
		cfg.Attachments.MaxPendingUserBytes = 1 << 20
		cfg.Attachments.MaxTotalBytes = 1024 // ignored in multi mode
		cfg.Attachments.PendingTTL = time.Hour
	})
	_, tok := createOrgUser(t, st, "usr_pool", "pooluser", "user", replicaOrgA)
	rec := doBearerJSON(t, a, http.MethodPost, "/api/v1/rooms", tok, map[string]any{"kind": store.RoomKindChannel, "name": "pool"}, nil)
	var room struct {
		Room store.Room `json:"room"`
	}
	_ = json.Unmarshal(rec.Body.Bytes(), &room)
	return &poolEnv{a: a, b: b, st: st, cfg: cfg, pool: pool, tok: tok, roomID: room.Room.ID}
}

func (e *poolEnv) upload(t *testing.T, srv *api.Server, n int) *httptest.ResponseRecorder {
	t.Helper()
	return doMultipartUpload(t, srv, "/api/v1/rooms/"+e.roomID+"/attachments", e.tok, "file", "f.txt", bytes.Repeat([]byte("p"), n))
}

func wantPool(t *testing.T, rec *httptest.ResponseRecorder, status int, code, what string) {
	t.Helper()
	var body struct {
		Code string `json:"code"`
	}
	_ = json.Unmarshal(rec.Body.Bytes(), &body)
	if rec.Code != status || body.Code != code {
		t.Fatalf("%s = %d %s, want %d %q", what, rec.Code, rec.Body.String(), status, code)
	}
}

// A new org has no grant: its first upload reports once and is admitted; with KyIdentity down
// it is refused (503), never admitted unchecked.
func TestPoolFirstUploadFetchesAGrant(t *testing.T) {
	t.Parallel()
	e := newPoolEnv(t)
	e.pool.set("down", 0)
	wantPool(t, e.upload(t, e.a, 100), http.StatusServiceUnavailable, "pool_unavailable", "first upload with KyIdentity down")
	e.pool.set("", 4096)
	if rec := e.upload(t, e.a, 2000); rec.Code != http.StatusCreated {
		t.Fatalf("first upload with KyIdentity up = %d: %s", rec.Code, rec.Body.String())
	}
	if len(e.pool.reports) != 1 || e.pool.reports[0]["org_id"] != replicaOrgA || e.pool.reports[0]["used_bytes"].(float64) != 0 {
		t.Fatalf("reports: %v", e.pool.reports)
	}
}

// The ceiling is exact: an upload that reaches it passes, one byte over is refused, and the
// per-tenant install cap (1 KiB here) does not apply in multi mode.
func TestPoolCeilingIsExact(t *testing.T) {
	t.Parallel()
	e := newPoolEnv(t)
	e.pool.set("", 3000)
	if rec := e.upload(t, e.a, 2000); rec.Code != http.StatusCreated {
		t.Fatalf("upload under the ceiling = %d: %s", rec.Code, rec.Body.String())
	}
	// 1000 bytes of room are left in the pool; an upload of exactly that fits.
	e.pool.set("", 1000)
	if rec := e.upload(t, e.a, 1000); rec.Code != http.StatusCreated {
		t.Fatalf("upload to the ceiling = %d: %s", rec.Code, rec.Body.String())
	}
	e.pool.set("", 0) // KyIdentity has no more room
	wantPool(t, e.upload(t, e.a, 1), http.StatusRequestEntityTooLarge, "org_storage_full", "one byte over")
}

// A grant is trusted until it expires; after that, with KyIdentity unreachable, writes that add
// bytes are refused and writes that free bytes still pass.
func TestPoolStaleGrantFailsClosed(t *testing.T) {
	t.Parallel()
	e := newPoolEnv(t)
	ctx := context.Background()
	e.pool.set("", 1<<20)
	rec := e.upload(t, e.a, 500)
	if rec.Code != http.StatusCreated {
		t.Fatalf("upload = %d", rec.Code)
	}
	var att struct {
		Attachment store.Attachment `json:"attachment"`
	}
	_ = json.Unmarshal(rec.Body.Bytes(), &att)
	e.pool.set("down", 0)
	if rec := e.upload(t, e.b, 500); rec.Code != http.StatusCreated {
		t.Fatalf("upload within the grant's lifetime, KyIdentity down = %d", rec.Code)
	}
	// Age the grant past its lifetime.
	seq, _, _ := e.st.Chat().NextPoolReport(ctx, replicaOrgA)
	if err := e.st.Chat().SetPoolGrant(ctx, replicaOrgA, seq, 1000, 1<<20, time.Now().Add(-time.Second).UnixMilli()); err != nil {
		t.Fatal(err)
	}
	wantPool(t, e.upload(t, e.a, 10), http.StatusServiceUnavailable, "pool_unavailable", "upload on an expired grant")
	if rec := doBearerJSON(t, e.a, http.MethodDelete, "/api/v1/attachments/"+att.Attachment.ID, e.tok, nil, nil); rec.Code != http.StatusNoContent {
		t.Fatalf("delete on an expired grant = %d", rec.Code)
	}
	if rec := doBearerJSON(t, e.a, http.MethodGet, "/api/v1/rooms/"+e.roomID+"/messages", e.tok, nil, nil); rec.Code != http.StatusOK {
		t.Fatalf("reading on an expired grant = %d", rec.Code)
	}
	if rec := doBearerJSON(t, e.a, http.MethodPost, "/api/v1/rooms/"+e.roomID+"/messages", e.tok, sealed("text still works", nil), nil); rec.Code != http.StatusCreated {
		t.Fatalf("sending text on an expired grant = %d", rec.Code)
	}
}

// Two replicas uploading at once cannot together pass the ceiling: the tenant lock serialises
// their checks.
func TestPoolConcurrentUploadsOnTwoReplicas(t *testing.T) {
	t.Parallel()
	e := newPoolEnv(t)
	e.pool.set("", 1500)
	if rec := e.upload(t, e.a, 1); rec.Code != http.StatusCreated { // takes the grant: ceiling 1501
		t.Fatalf("seed upload = %d", rec.Code)
	}
	e.pool.set("", 0)
	var wg sync.WaitGroup
	codes := make([]int, 2)
	for i, srv := range []*api.Server{e.a, e.b} {
		wg.Add(1)
		go func() {
			defer wg.Done()
			codes[i] = e.upload(t, srv, 1000).Code
		}()
	}
	wg.Wait()
	created := 0
	for _, c := range codes {
		if c == http.StatusCreated {
			created++
		}
	}
	if created != 1 {
		t.Fatalf("concurrent uploads = %v, want exactly one 201", codes)
	}
}

// The reporter sends absolute totals and fences stale sequences until explicit operator
// reconciliation; an org KyIdentity does not know receives no growth grant.
func TestPoolReporter(t *testing.T) {
	t.Parallel()
	e := newPoolEnv(t)
	ctx := context.Background()
	e.pool.set("", 4096)
	if rec := e.upload(t, e.a, 700); rec.Code != http.StatusCreated {
		t.Fatal(rec.Code)
	}
	if err := e.a.RefreshPool(ctx, time.Now()); err != nil {
		t.Fatal(err)
	}
	last := e.pool.reports[len(e.pool.reports)-1]
	if last["used_bytes"].(float64) != 700 || last["want_bytes"].(float64) <= 0 {
		t.Fatalf("report: %v", last)
	}
	n := len(e.pool.reports)
	if err := e.b.RefreshPool(ctx, time.Now()); err != nil {
		t.Fatal(err)
	}
	if len(e.pool.reports) != n {
		t.Fatal("an unchanged org with a fresh grant was reported again")
	}
	// A report answered for another sequence is not this report's grant.
	e.pool.set("wrong_seq", 1<<30)
	if err := e.b.RefreshPoolEarly(ctx); err != nil {
		t.Fatal(err)
	}
	wantPool(t, e.upload(t, e.a, 8000), http.StatusRequestEntityTooLarge, "org_storage_full", "upload after a mismatched answer")
	// Stale reports fence growth and do not follow the newer writer automatically.
	e.pool.mu.Lock()
	e.pool.answer, e.pool.staleSeq = "stale", 1000
	e.pool.mu.Unlock()
	if err := e.a.RefreshPoolEarly(ctx); err != nil {
		t.Fatal(err)
	}
	n = len(e.pool.reports)
	e.pool.set("", 4096)
	for range 3 {
		if err := e.a.RefreshPoolEarly(ctx); !errors.Is(err, store.ErrPoolUnavailable) {
			t.Fatalf("stale sequence did not pause reporting: %v", err)
		}
	}
	if len(e.pool.reports) != n {
		t.Fatal("restored writer kept advancing automatically")
	}
	wantPool(t, e.upload(t, e.a, 10), http.StatusServiceUnavailable, "pool_unavailable", "upload before operator reconciliation")
	// The offline restore procedure explicitly advances the sequence after reconciling usage.
	if err := e.st.Chat().RaisePoolSeq(ctx, replicaOrgA, 1000); err != nil {
		t.Fatal(err)
	}
	if err := e.a.RefreshPoolEarly(ctx); err != nil {
		t.Fatal(err)
	}
	if seq := e.pool.reports[len(e.pool.reports)-1]["seq"].(float64); seq <= 1000 {
		t.Fatalf("reconciled sequence %v", seq)
	}
	// unknown_org: nothing may be added.
	e.pool.set("unknown_org", 0)
	if err := e.a.RefreshPoolEarly(ctx); err != nil {
		t.Fatal(err)
	}
	wantPool(t, e.upload(t, e.a, 10), http.StatusRequestEntityTooLarge, "org_storage_full", "upload for an org KyIdentity does not know")
}

// After a restore every org's sequence lies below the one KyIdentity holds: its report is stale and
// uploads stop. One offline step (`resume-storage-reports`) starts them all again.
func TestPoolReportsResumeAfterARestore(t *testing.T) {
	t.Parallel()
	e := newPoolEnv(t)
	ctx := context.Background()
	held := time.Now().Add(-time.Minute).UnixMilli() // KyIdentity's sequence, from an earlier resume
	e.pool.mu.Lock()
	e.pool.answer, e.pool.staleSeq = "stale", held
	e.pool.mu.Unlock()
	if err := e.a.RefreshPool(ctx, time.Now()); err != nil {
		t.Fatal(err)
	}
	e.pool.set("", 4096)
	wantPool(t, e.upload(t, e.a, 10), http.StatusServiceUnavailable, "pool_unavailable", "upload after a stale report")
	// An org that has not reported since the restore isn't marked, but lies below as well.
	createOrgUser(t, e.st, "usr_pool_b", "poolb", "user", replicaOrgB)
	if err := e.st.ResumePoolReports(ctx); err != nil {
		t.Fatal(err)
	}
	n := len(e.pool.reports)
	if err := e.b.RefreshPool(ctx, time.Now()); err != nil {
		t.Fatal(err)
	}
	resumed := map[string]bool{}
	for _, rep := range e.pool.reports[n:] {
		if seq := int64(rep["seq"].(float64)); seq <= held {
			t.Errorf("report %v is not above KyIdentity's sequence %d", rep, held)
		}
		resumed[rep["org_id"].(string)] = true
	}
	if !resumed[replicaOrgA] || !resumed[replicaOrgB] {
		t.Errorf("orgs reported after the resume: %v, want every one", resumed)
	}
	if rec := e.upload(t, e.a, 10); rec.Code != http.StatusCreated {
		t.Errorf("upload after the resume = %d %s", rec.Code, rec.Body.String())
	}
}

// KyIdentity can hold a number above the database's clock. The first report after the command is then
// refused once more, which records that number, and the command run again goes above it.
func TestPoolReportsResumeAboveTheClock(t *testing.T) {
	t.Parallel()
	e := newPoolEnv(t)
	ctx := context.Background()
	e.pool.mu.Lock()
	e.pool.answer, e.pool.staleSeq, e.pool.headroom = "held", time.Now().Add(time.Hour).UnixMilli(), 4096
	e.pool.mu.Unlock()
	for _, run := range []struct {
		name string
		want int
	}{{"first", http.StatusServiceUnavailable}, {"second", http.StatusCreated}} {
		if err := e.st.ResumePoolReports(ctx); err != nil {
			t.Fatal(err)
		}
		if err := e.a.RefreshPool(ctx, time.Now()); err != nil {
			t.Fatal(err)
		}
		if rec := e.upload(t, e.a, 10); rec.Code != run.want {
			t.Fatalf("upload after the %s run = %d %s, want %d", run.name, rec.Code, rec.Body.String(), run.want)
		}
	}
}

// The staff org is in no pool: it is never reported and its uploads are not checked.
func TestPoolSkipsTheStaffOrg(t *testing.T) {
	t.Parallel()
	e := newPoolEnv(t)
	e.pool.set("down", 0)
	_, staffTok := createOrgUser(t, e.st, "usr_pool_staff", "poolstaff", "user", testStaffOrg)
	rec := doBearerJSON(t, e.a, http.MethodPost, "/api/v1/rooms", staffTok, map[string]any{"kind": store.RoomKindChannel, "name": "ops"}, nil)
	var room struct {
		Room store.Room `json:"room"`
	}
	_ = json.Unmarshal(rec.Body.Bytes(), &room)
	if rec := doMultipartUpload(t, e.a, "/api/v1/rooms/"+room.Room.ID+"/attachments", staffTok, "file", "s.txt", []byte("staff file")); rec.Code != http.StatusCreated {
		t.Fatalf("staff upload with KyIdentity down = %d: %s", rec.Code, rec.Body.String())
	}
	e.pool.set("", 4096)
	if err := e.a.RefreshPool(context.Background(), time.Now()); err != nil {
		t.Fatal(err)
	}
	for _, r := range e.pool.reports {
		if r["org_id"] == testStaffOrg {
			t.Fatal("staff org reported")
		}
	}
}

// A grant with some room but less than the file needs is refreshed before the upload is
// refused, so a file that fits the pool is not turned away by a small grant.
func TestPoolShortGrantIsRefreshed(t *testing.T) {
	t.Parallel()
	e := newPoolEnv(t)
	e.pool.set("", 1000) // first grant: 1000 bytes
	if rec := e.upload(t, e.a, 500); rec.Code != http.StatusCreated {
		t.Fatalf("seed = %d", rec.Code)
	}
	e.pool.set("", 1<<20) // KyIdentity now has room
	if rec := e.upload(t, e.a, 2000); rec.Code != http.StatusCreated {
		t.Fatalf("upload larger than the remaining grant = %d: %s", rec.Code, rec.Body.String())
	}
}

// failStaleStore fails the stale-sequence fence for one org.
type failStaleStore struct {
	store.Store
	org string
}

func (s failStaleStore) Chat() store.ChatStore {
	return failStaleChat{ChatStore: s.Store.Chat(), org: s.org}
}

type failStaleChat struct {
	store.ChatStore
	org string
}

func (c failStaleChat) RecordStalePoolReport(ctx context.Context, tenantID string, sentSeq, heldSeq int64) error {
	if tenantID == c.org {
		return errors.New("stale fence write failed")
	}
	return c.ChatStore.RecordStalePoolReport(ctx, tenantID, sentSeq, heldSeq)
}

// An org whose stale fence cannot be written (between two healthy orgs in one batch) costs
// only its own report: the others' grants are stored and the error is still reported.
func TestPoolBatchKeepsOtherGrantsWhenAStaleFenceFails(t *testing.T) {
	t.Parallel()
	const stale = "00000000-0000-4000-8000-0000000000a5" // sorts between replicaOrgA (…a1) and replicaOrgB (…b1)
	pool := &fakePool{headroom: 4096, staleOrg: stale, staleSeq: 1000}
	a, _, st, _ := newReplicasWithStore(t, func(s store.Store) store.Store { return failStaleStore{Store: s, org: stale} }, withPool(t, pool))
	for i, org := range []string{replicaOrgA, stale, replicaOrgB} {
		createOrgUser(t, st, fmt.Sprintf("usr_stalefence_%d", i), fmt.Sprintf("stalefence%d", i), "user", org)
	}
	ctx := context.Background()
	if err := a.RefreshPool(ctx, time.Now()); err == nil || !strings.Contains(err.Error(), "stale fence write failed") {
		t.Fatalf("refresh = %v, want the failed fence reported", err)
	}
	if pool.calls.Load() != 1 {
		t.Fatalf("%d storage requests, want the three orgs in one batch", pool.calls.Load())
	}
	for _, org := range []string{replicaOrgA, replicaOrgB} {
		usage, err := st.Chat().PoolUsages(ctx, time.Now().UnixMilli(), org)
		if err != nil || len(usage) != 1 || usage[0].CeilingBytes == nil {
			t.Fatalf("%s's grant was not stored: %+v %v", org, usage, err)
		}
	}
}
