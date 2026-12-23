package api_test

import (
	"database/sql"
	"encoding/json"
	"net/http"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/Busnes-app/ky_server_base/internal/config"
	"github.com/Busnes-app/ky_server_base/internal/store"
	"github.com/Busnes-app/ky_server_base/internal/testdb"
)

// outageEnv is two replicas whose org has a stored grant, and pass, which lets time go by for it.
type outageEnv struct {
	*poolEnv
	fail *atomic.Bool  // grant writes fail
	late *atomic.Int64 // failPoolStore.late
	db   *sql.DB
	pg   bool
}

func newOutageEnv(t *testing.T) *outageEnv { return newOutageEnvOn(t, testdb.Config(t)) }

func newOutageEnvOn(t *testing.T, dbCfg config.DatabaseConfig) *outageEnv {
	t.Helper()
	e := &outageEnv{fail: new(atomic.Bool), late: new(atomic.Int64), pg: dbCfg.Driver == "postgres"}
	pool := &fakePool{headroom: 4000}
	a, b, st, cfg := newReplicasOn(t, dbCfg, func(s store.Store) store.Store { return failPoolStore{Store: s, fail: e.fail, late: e.late} }, withPool(t, pool), func(cfg *config.Config) {
		cfg.Attachments.MaxUploadBytes = 8192
		cfg.Attachments.MaxPendingUserBytes = 1 << 20
		cfg.Attachments.PendingTTL = time.Hour
	})
	_, tok := createOrgUser(t, st, "usr_outage", "outage", "user", replicaOrgA)
	room := roomOf(t, doBearerJSON(t, a, http.MethodPost, "/api/v1/rooms", tok, map[string]any{"kind": store.RoomKindChannel, "name": "outage"}, nil))
	e.poolEnv = &poolEnv{a: a, b: b, st: st, cfg: cfg, pool: pool, tok: tok, roomID: room}
	driver := "sqlite"
	if e.pg {
		driver = "pgx"
	}
	db, err := sql.Open(driver, dbCfg.DSN)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = db.Close() })
	e.db = db
	if err := a.RefreshPool(t.Context(), time.Now()); err != nil {
		t.Fatal(err)
	}
	return e
}

func (e *outageEnv) pass(t *testing.T, d time.Duration) {
	t.Helper()
	q := `UPDATE tenants SET pool_answered_at = pool_answered_at - ?, pool_expires_at = pool_expires_at - ?`
	if e.pg {
		q = `UPDATE tenants SET pool_answered_at = pool_answered_at - $1, pool_expires_at = pool_expires_at - $2`
	}
	if _, err := e.db.Exec(q, d.Milliseconds(), d.Milliseconds()); err != nil {
		t.Fatal(err)
	}
}

// With KyIdentity down, uploads go on up to the last ceiling for 24 hours, on both replicas.
// After that they get 503, while reading and deleting go on. The next grant ends it.
func TestPoolUploadsGoOnForADayWithoutKyIdentity(t *testing.T) {
	t.Parallel()
	e := newOutageEnv(t)
	e.pool.set("down", 0)
	e.pass(t, 23*time.Hour)
	if err := e.b.RefreshPool(t.Context(), time.Now()); err == nil {
		t.Fatal("the failed report was not reported")
	}
	rec := e.upload(t, e.a, 1500)
	wantPool(t, rec, http.StatusCreated, "", "first upload after 23 hours")
	var att struct {
		Attachment store.Attachment `json:"attachment"`
	}
	_ = json.Unmarshal(rec.Body.Bytes(), &att)
	wantPool(t, e.upload(t, e.b, 1500), http.StatusCreated, "", "second upload after 23 hours")
	wantPool(t, e.upload(t, e.b, 1500), http.StatusRequestEntityTooLarge, "org_storage_full", "upload above the last ceiling")

	e.pass(t, 2*time.Hour)
	wantPool(t, e.upload(t, e.a, 10), http.StatusServiceUnavailable, "pool_unavailable", "upload after 25 hours")
	if rec := doBearerJSON(t, e.a, http.MethodGet, "/api/v1/rooms/"+e.roomID+"/messages", e.tok, nil, nil); rec.Code != http.StatusOK {
		t.Fatalf("reading after 25 hours = %d", rec.Code)
	}
	if rec := doBearerJSON(t, e.a, http.MethodDelete, "/api/v1/attachments/"+att.Attachment.ID, e.tok, nil, nil); rec.Code != http.StatusNoContent {
		t.Fatalf("delete after 25 hours = %d", rec.Code)
	}
	e.pool.set("", 4000)
	wantPool(t, e.upload(t, e.b, 1500), http.StatusCreated, "", "upload once KyIdentity answers")
}

// Only no answer is an outage. An answer without a usable grant leaves the last grant its own 15
// minutes, and a withdrawn one applies at once.
func TestPoolRefusalIsNotAnOutage(t *testing.T) {
	t.Parallel()
	for answer, want := range map[string]struct {
		status int
		code   string
	}{
		"down":        {http.StatusCreated, ""},
		"garbled":     {http.StatusCreated, ""},
		"null":        {http.StatusCreated, ""},
		"no_results":  {http.StatusCreated, ""},
		"proxy_page":  {http.StatusCreated, ""},
		"redirect":    {http.StatusCreated, ""},
		"refused":     {http.StatusServiceUnavailable, "pool_unavailable"},
		"omitted":     {http.StatusServiceUnavailable, "pool_unavailable"},
		"wrong_seq":   {http.StatusServiceUnavailable, "pool_unavailable"},
		"unknown_org": {http.StatusRequestEntityTooLarge, "org_storage_full"},
	} {
		t.Run(answer, func(t *testing.T) {
			t.Parallel()
			e := newOutageEnv(t)
			e.pass(t, 20*time.Minute)
			e.pool.set(answer, 4000)
			_ = e.a.RefreshPool(t.Context(), time.Now())
			e.pool.set("down", 0) // and then no answer at all
			wantPool(t, e.upload(t, e.b, 100), want.status, want.code, "upload after "+answer)
		})
	}
}

// A lower ceiling outlives the replica that got it, for the whole outage: it is in the database
// as soon as it arrives, also while an upload holds the org's quota lock.
func TestPoolLowerCeilingOutlivesItsReplica(t *testing.T) {
	t.Parallel()
	e := newOutageEnv(t)
	if e.pg {
		upload, err := e.db.Begin()
		if err != nil {
			t.Fatal(err)
		}
		defer func() { _ = upload.Rollback() }()
		if _, err := upload.Exec(`SELECT pg_advisory_xact_lock(hashtext('kymessages:attachment-quota:' || current_schema()), hashtext($1))`, replicaOrgA); err != nil {
			t.Fatal(err)
		}
		e.pool.set("", 1000)
		if err := e.a.RefreshPoolEarly(t.Context()); err != nil {
			t.Fatal(err)
		}
		_ = upload.Rollback()
	} else {
		e.pool.set("", 1000)
		if err := e.a.RefreshPoolEarly(t.Context()); err != nil {
			t.Fatal(err)
		}
	}
	// Replica a is gone; KyIdentity is down from now on.
	e.pool.set("down", 0)
	e.pass(t, 23*time.Hour)
	wantPool(t, e.upload(t, e.b, 900), http.StatusCreated, "", "upload up to the lower ceiling")
	wantPool(t, e.upload(t, e.b, 900), http.StatusRequestEntityTooLarge, "org_storage_full", "upload above the lower ceiling")
}

// Replica a got a lower ceiling, could not write it and is gone: once its report lease ends,
// the next answered report brings the ceiling again.
func TestPoolUnstoredCeilingOfALostReplicaIsAskedForAgain(t *testing.T) {
	t.Parallel()
	e := newOutageEnv(t)
	e.pool.set("", 1000)
	e.fail.Store(true)
	if err := e.a.RefreshPoolEarly(t.Context()); err == nil {
		t.Fatal("the failed write was not reported")
	}
	e.fail.Store(false)
	wantCeiling(t, e.st, replicaOrgA, 4000, "write failed")
	if _, err := e.db.Exec(`UPDATE job_leases SET expires_at = 0`); err != nil {
		t.Fatal(err)
	}
	if err := e.b.RefreshPoolEarly(t.Context()); err != nil {
		t.Fatal(err)
	}
	wantCeiling(t, e.st, replicaOrgA, 1000, "the other replica's report")
}

// A grant counts from when its report was numbered, by the database clock: one stored a day later,
// by a replica that was suspended meanwhile and whose own clock stood still, is not fresh.
func TestPoolGrantStoredADayLateIsNotFresh(t *testing.T) {
	t.Parallel()
	const day = 25 * time.Hour
	refused := func(t *testing.T, e *outageEnv) {
		t.Helper()
		e.pool.set("down", 0)
		wantPool(t, e.upload(t, e.b, 10), http.StatusServiceUnavailable, "pool_unavailable", "upload")
	}
	t.Run("answered late", func(t *testing.T) {
		t.Parallel()
		e := newOutageEnv(t)
		e.late.Store(day.Milliseconds())
		if err := e.a.RefreshPoolEarly(t.Context()); err != nil {
			t.Fatal(err)
		}
		refused(t, e)
	})
	t.Run("held and stored late", func(t *testing.T) {
		t.Parallel()
		e := newOutageEnv(t)
		e.late.Store(day.Milliseconds())
		e.fail.Store(true)
		if err := e.a.RefreshPoolEarly(t.Context()); err == nil {
			t.Fatal("the failed write was not reported")
		}
		e.fail.Store(false)
		if err := e.a.StoreHeldPoolGrants(t.Context()); err != nil {
			t.Fatal(err)
		}
		refused(t, e)
	})
	t.Run("database clock moves on", func(t *testing.T) {
		t.Parallel()
		dbCfg := testdb.Config(t)
		if dbCfg.Driver != "postgres" {
			t.Skip("PostgreSQL only: SQLite's clock is the replica's")
		}
		advance := testdb.MovableClock(t, dbCfg)
		e := newOutageEnvOn(t, dbCfg)
		var once sync.Once
		e.pool.beforeReply = func(int64) { once.Do(func() { advance(day) }) }
		if err := e.a.RefreshPoolEarly(t.Context()); err != nil {
			t.Fatal(err)
		}
		refused(t, e)
	})
}

// Whether a grant is due depends on the database clock only: a replica whose clock is six minutes
// off does not report a fresh grant again each minute.
func TestPoolFreshGrantIsNotReportedAgainByAWrongClock(t *testing.T) {
	t.Parallel()
	for name, off := range map[string]time.Duration{"behind": 6 * time.Minute, "ahead": -6 * time.Minute} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			dbCfg := testdb.Config(t)
			if dbCfg.Driver != "postgres" {
				t.Skip("PostgreSQL only: SQLite's clock is the replica's")
			}
			advance := testdb.MovableClock(t, dbCfg)
			advance(off)
			e := newOutageEnvOn(t, dbCfg)
			calls := e.pool.calls.Load()
			if err := e.a.RefreshPool(t.Context(), time.Now()); err != nil || e.pool.calls.Load() != calls {
				t.Fatalf("a fresh grant was reported again (%v)", err)
			}
			advance(6 * time.Minute)
			if err := e.a.RefreshPool(t.Context(), time.Now()); err != nil || e.pool.calls.Load() != calls+1 {
				t.Fatalf("a grant with 9 minutes left was not reported again (%v)", err)
			}
		})
	}
}

// A grant that expires later than any grant can was dated by a wrong clock: its org is reported
// again at the next tick, not when that time comes.
func TestPoolGrantWithAFarExpiryIsReportedAgain(t *testing.T) {
	t.Parallel()
	e := newOutageEnv(t)
	calls := e.pool.calls.Load()
	if err := e.a.RefreshPool(t.Context(), time.Now()); err != nil || e.pool.calls.Load() != calls {
		t.Fatalf("a fresh grant was reported again (%v)", err)
	}
	e.pass(t, -24*time.Hour)
	if err := e.a.RefreshPool(t.Context(), time.Now()); err != nil {
		t.Fatal(err)
	}
	if e.pool.calls.Load() != calls+1 {
		t.Fatal("the grant with a far expiry was not reported again")
	}
	e.pool.set("down", 0)
	wantPool(t, e.upload(t, e.b, 100), http.StatusCreated, "", "upload on the new grant")
}
