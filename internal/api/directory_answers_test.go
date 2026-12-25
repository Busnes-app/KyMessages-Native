package api_test

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"
	"time"

	"github.com/Busnes-app/ky-primitives/syncauth"
	"github.com/Busnes-app/ky_server_base/internal/api"
	"github.com/Busnes-app/ky_server_base/internal/config"
	"github.com/Busnes-app/ky_server_base/internal/store"
	"github.com/Busnes-app/ky_server_base/internal/testdb"
	"github.com/google/uuid"
)

// senderWaits is how long KyIdentity waits for an answer.
const senderWaits = 5 * time.Second

const directoryRoute = "/api/sso/kyidentity/sync"

// answersEnv is a hosted server that people and organizations are delivered to.
type answersEnv struct {
	srv *api.Server
	st  store.Store
	db  config.DatabaseConfig
}

func newAnswersEnv(t *testing.T, db config.DatabaseConfig) *answersEnv {
	t.Helper()
	cfg := hostedConfig(db)
	cfg.Database.DataDir = t.TempDir()
	st := openTestStore(t, db)
	if err := api.EnsureTenancyMode(context.Background(), st, cfg.Tenancy); err != nil {
		t.Fatal(err)
	}
	srv := api.NewServer(cfg, st)
	t.Cleanup(srv.Close)
	return &answersEnv{srv: srv, st: st, db: db}
}

// delivery is one event about a person of their own, in an org of its own, sent again under the
// same ID each time.
type delivery struct {
	e                   *answersEnv
	kind, id, sub, org  string
	sess, before, after string
	body                []byte
}

// directoryEvents are the kinds KyIdentity sends to this app.
var directoryEvents = []string{"user.created", "user.updated", "user.mfa_reset", "user.deleted", "user.erased", "org.suspended"}

func (e *answersEnv) delivery(t *testing.T, kind string) *delivery {
	t.Helper()
	ctx := context.Background()
	d := &delivery{e: e, kind: kind, id: uuid.NewString(), sub: "kid-" + uuid.NewString(), org: uuid.NewString()}
	if kind != "user.created" {
		if rec := e.post(t, "user.created", uuid.NewString(), personBody(d.sub, d.org, true, 1)); rec.Code != http.StatusOK {
			t.Fatalf("user.created = %d %s", rec.Code, rec.Body)
		}
		// The org is listed only once it exists: a sign-in needs its directory snapshot.
		if err := e.st.Chat().ApplyTenantDirectory(ctx, store.TenantDirectoryEntry{TenantID: d.org, Revision: 1, Status: store.TenantStatusActive, Enabled: true, Valid: true}); err != nil {
			t.Fatal(err)
		}
		u, err := e.st.Users().GetUserBySSO(ctx, "kyidentity", d.sub)
		if err != nil {
			t.Fatal(err)
		}
		d.sess = "sess-" + d.sub
		gen, err := e.st.Sessions().SSOGeneration(ctx)
		if err != nil {
			t.Fatal(err)
		}
		if err := e.st.Sessions().CreateSession(ctx, &store.Session{SSOSession: store.SSOSession{SID: d.sub, IssuedAt: time.Now().Unix(), Generation: gen}, TokenHash: d.sess, UserID: u.ID, CreatedAt: time.Now(), ExpiresAt: time.Now().Add(time.Hour)}, u.PasswordHash); err != nil {
			t.Fatal(err)
		}
		// A bot, so that ending its token is among the statements.
		bot := &store.User{ID: "bot-" + d.sub, Username: "agent-" + d.sub, Role: "bot", Status: "active", SSOProvider: "bot", OrgID: d.org}
		if err := e.st.Users().CreateUser(ctx, bot); err != nil {
			t.Fatal(err)
		}
		if err := e.st.Agents().CreateAgent(ctx, &store.Agent{ID: uuid.NewString(), UserID: bot.ID, Username: bot.Username, OwnerUserID: u.ID, TokenHash: "bot-" + d.sess, TokenState: store.AgentTokenActive, CreatedBy: "admin"}); err != nil {
			t.Fatal(err)
		}
	}
	switch kind {
	case "user.created":
		d.body, d.before, d.after = personBody(d.sub, d.org, true, 1), "none, signed out, org active", "active, signed out, org active"
	case "user.updated":
		d.body, d.after = personBody(d.sub, d.org, false, 2), "inactive, signed out, org active"
	case "user.mfa_reset":
		d.body, d.after = personBody(d.sub, d.org, true, 2), "active, to sign in again, org active"
	case "user.deleted":
		d.body, d.after = personBody(d.sub, d.org, false, 2), "none, signed out, org active"
	case "user.erased":
		d.body, _ = json.Marshal(map[string]any{"id": d.sub, "active": false, "org_id": d.org})
		d.after = "none, signed out, org active"
	case "org.suspended":
		d.body, _ = json.Marshal(map[string]any{"id": d.org, "org_id": d.org, "revision": 2})
		d.after = "active, signed in, org suspended"
	default:
		t.Fatalf("no body for %s", kind)
	}
	if d.before == "" {
		d.before = "active, signed in, org active"
	}
	if got := d.state(t); got != d.before {
		t.Fatalf("%s: before the delivery: %s, want %s", kind, got, d.before)
	}
	return d
}

func personBody(sub, org string, active bool, revision int) []byte {
	return []byte(fmt.Sprintf(`{"id":%q,"userName":%q,"active":%t,"org_id":%q,"roles":[],"meta":{"version":"W/\"%d\""}}`, sub, sub, active, org, revision))
}

// state is what the database holds of the delivery's person and org.
func (d *delivery) state(t *testing.T) string {
	t.Helper()
	ctx := context.Background()
	person, signedIn, org := "none", "signed out", "active"
	if u, err := d.e.st.Users().GetUserBySSO(ctx, "kyidentity", d.sub); err == nil {
		person = u.Status
	} else if !errors.Is(err, store.ErrNotFound) {
		t.Fatal(err)
	}
	if _, err := d.e.st.Sessions().GetSession(ctx, d.sess); err == nil {
		signedIn = "signed in"
	} else if errors.Is(err, store.ErrSessionExpired) {
		signedIn = "to sign in again"
	} else if !errors.Is(err, store.ErrNotFound) {
		t.Fatal(err)
	}
	// The bot's token never outlives its owner's session.
	if _, err := d.e.st.Agents().GetAgentByTokenHash(ctx, "bot-"+d.sess); signedIn != "signed in" && !errors.Is(err, store.ErrNotFound) {
		t.Fatalf("%s: the person's session ended, their bot's token: %v, want it gone", d.kind, err)
	}
	if d.kind == "org.suspended" {
		tenant, err := d.e.st.Chat().GetTenant(ctx, d.org)
		if err != nil {
			t.Fatal(err)
		}
		org = tenant.Status
	}
	return person + ", " + signedIn + ", org " + org
}

func (e *answersEnv) post(t *testing.T, kind, id string, body []byte) *httptest.ResponseRecorder {
	t.Helper()
	req := httptest.NewRequest(http.MethodPost, directoryRoute, bytes.NewReader(body))
	h, err := syncauth.Sign([]byte(testMultiTenantHMAC), time.Now(), kind, id, body)
	if err != nil {
		t.Fatal(err)
	}
	h.Apply(req)
	rec := httptest.NewRecorder()
	e.srv.ServeHTTP(rec, req)
	return rec
}

func (d *delivery) send(t *testing.T) *httptest.ResponseRecorder {
	t.Helper()
	return d.e.post(t, d.kind, d.id, d.body)
}

func sendAgain(rec *httptest.ResponseRecorder) bool {
	return rec.Code == http.StatusServiceUnavailable && rec.Header().Get("Retry-After") != ""
}

// block keeps every other connection from writing (SQLite), or from writing the tables named
// (PostgreSQL), until release.
func (e *answersEnv) block(t *testing.T, tables string) (release func()) {
	t.Helper()
	ctx := context.Background()
	conn, err := rawDB(t, e.db).Conn(ctx)
	if err != nil {
		t.Fatal(err)
	}
	for _, q := range map[string][]string{
		"sqlite":   {"BEGIN IMMEDIATE"},
		"postgres": {"BEGIN", "LOCK TABLE " + tables + " IN EXCLUSIVE MODE"},
	}[e.db.Driver] {
		if _, err := conn.ExecContext(ctx, q); err != nil {
			t.Fatal(err)
		}
	}
	return func() {
		if _, err := conn.ExecContext(ctx, "ROLLBACK"); err != nil {
			t.Error(err)
		}
		_ = conn.Close()
	}
}

// A database that is blocked for longer than KyIdentity waits: the answer comes in time, says that
// the delivery is to be sent again, and is true, also once the block is gone. The repeat applies it.
func TestDirectoryDeliveryAnswersBeforeTheSenderGivesUp(t *testing.T) {
	t.Parallel()
	for _, kind := range directoryEvents {
		t.Run(kind, func(t *testing.T) {
			t.Parallel()
			e := newAnswersEnv(t, testdb.Config(t))
			d := e.delivery(t, kind)
			release := e.block(t, "directory_sync_events, tenants, erased_subjects")
			began := time.Now()
			rec := d.send(t)
			took := time.Since(began)
			release()
			if !sendAgain(rec) || took >= senderWaits-300*time.Millisecond {
				t.Fatalf("blocked delivery = %d %s after %s, want 503 with Retry-After well before %s", rec.Code, rec.Body, took, senderWaits)
			}
			time.Sleep(500 * time.Millisecond) // what was still under way would land now
			if got := d.state(t); got != d.before {
				t.Fatalf("after the 503: %s, want %s", got, d.before)
			}
			for _, step := range []string{"repeat", "second repeat"} {
				if rec := d.send(t); rec.Code != http.StatusOK {
					t.Fatalf("%s = %d %s", step, rec.Code, rec.Body)
				}
				if got := d.state(t); got != d.after {
					t.Fatalf("after the %s: %s, want %s", step, got, d.after)
				}
			}
		})
	}
}

// Whichever statement fails, the delivery is applied or to be sent again; only a commit whose
// outcome is open answers 500. The repeat always ends in the same state.
func TestDirectoryDeliveryAnswersEveryDatabaseError(t *testing.T) {
	db := testdb.Config(t)
	if db.Driver != "sqlite" {
		t.Skip("statements fail through the SQLite test driver")
	}
	registerFaultyDriver()
	db.SQLiteDriver = faultyDriver
	e := newAnswersEnv(t, db)
	for _, kind := range directoryEvents {
		clean := e.delivery(t, kind)
		faults.arm(0)
		rec := clean.send(t)
		total := faults.disarm()
		if rec.Code != http.StatusOK || total == 0 {
			t.Fatalf("%s = %d %s after %d statements", kind, rec.Code, rec.Body, total)
		}
		unknown, again := 0, 0
		for n := 1; n <= total; n++ {
			d := e.delivery(t, kind)
			faults.arm(n)
			rec := d.send(t)
			faults.disarm()
			switch {
			case sendAgain(rec):
				again++
			case rec.Code == http.StatusInternalServerError && faults.inCommit:
				unknown++
			case rec.Code != http.StatusOK || d.state(t) != d.after:
				t.Errorf("%s, statement %d of %d failing: %d %s, %s", kind, n, total, rec.Code, rec.Body, d.state(t))
			}
			if rec := d.send(t); rec.Code != http.StatusOK || d.state(t) != d.after {
				t.Errorf("%s, repeat after statement %d failed: %d %s, %s, want %s", kind, n, rec.Code, rec.Body, d.state(t), d.after)
			}
		}
		if unknown != 1 || again == 0 {
			t.Errorf("%s: %d of %d failures left the outcome open, %d were to be sent again; want 1 and some", kind, unknown, total, again)
		}
	}
}

// The commit reached PostgreSQL and its answer was lost: nobody knows, so 500. The repeat finds it.
func TestDirectoryDeliveryWhoseCommitAnswerIsLost(t *testing.T) {
	t.Parallel()
	for kind, insert := range map[string]string{
		"user.created":   "INSERT INTO directory_sync_state",
		"user.updated":   "INSERT INTO directory_sync_state",
		"user.mfa_reset": "INSERT INTO directory_mfa_resets",
		"user.deleted":   "INSERT INTO directory_sync_state",
		"user.erased":    "INSERT INTO erased_subjects",
		"org.suspended":  "UPDATE tenants SET status",
	} {
		t.Run(kind, func(t *testing.T) {
			t.Parallel()
			db := testdb.Config(t)
			if db.Driver != "postgres" {
				t.Skip("PostgreSQL through a link that ends at the commit")
			}
			direct := newAnswersEnv(t, db)
			d := direct.delivery(t, kind)
			u, err := url.Parse(db.DSN)
			if err != nil {
				t.Fatal(err)
			}
			cutter, addr := newCommitCutter(t, u.Host, insert)
			u.Host = addr
			cut := db
			cut.DSN = u.String()
			d.e = newAnswersEnv(t, cut)
			if rec := d.send(t); rec.Code != http.StatusInternalServerError || cutter.cuts.Load() != 1 {
				t.Fatalf("delivery = %d %s after %d cuts, want 500 after 1", rec.Code, rec.Body, cutter.cuts.Load())
			}
			if rec := d.send(t); rec.Code != http.StatusOK {
				t.Fatalf("repeat = %d %s", rec.Code, rec.Body)
			}
			if got := d.state(t); got != d.after {
				t.Fatalf("after the repeat: %s, want %s", got, d.after)
			}
		})
	}
}

// Ending live connections that takes too long does not hold the answer back, and neither does a
// record beside the delivery.
func TestDirectoryDeliveryDoesNotWaitForWhatFollows(t *testing.T) {
	t.Parallel()
	inTime := func(t *testing.T, send func() *httptest.ResponseRecorder) *httptest.ResponseRecorder {
		t.Helper()
		began := time.Now()
		rec := send()
		if took := time.Since(began); took >= senderWaits-300*time.Millisecond {
			t.Errorf("answered after %s, want well before %s", took, senderWaits)
		}
		return rec
	}
	t.Run("live connections", func(t *testing.T) {
		t.Parallel()
		e := newSuspendEnv(t)
		hang := make(chan struct{})
		api.OnPauseForTest(e.srv, func() error {
			select {
			case <-hang:
			case <-time.After(2 * senderWaits):
			}
			return nil
		})
		off := directoryDelivery(t, directoryRoute, testMultiTenantHMAC, e.user.SSOSubject, e.user.Username, suspendOrg, "", false, "org_not_active", 2)
		if rec := inTime(t, func() *httptest.ResponseRecorder { return off(e.srv) }); !sendAgain(rec) {
			t.Fatalf("delivery = %d %s, want 503 with Retry-After", rec.Code, rec.Body)
		}
		close(hang)
		if rec := off(e.srv); rec.Code != http.StatusOK {
			t.Fatalf("repeat = %d %s", rec.Code, rec.Body)
		}
	})
	t.Run("the delivery's own record", func(t *testing.T) {
		t.Parallel()
		e := newAnswersEnv(t, testdb.Config(t))
		if e.db.Driver != "postgres" {
			t.Skip("SQLite has one lock for all tables")
		}
		d := e.delivery(t, "user.updated")
		defer e.block(t, "server_settings")()
		if rec := inTime(t, func() *httptest.ResponseRecorder { return d.send(t) }); rec.Code != http.StatusOK || d.state(t) != d.after {
			t.Fatalf("delivery = %d %s, %s, want 200, %s", rec.Code, rec.Body, d.state(t), d.after)
		}
	})
	t.Run("the audit record of a refusal", func(t *testing.T) {
		t.Parallel()
		e := newAnswersEnv(t, testdb.Config(t))
		if e.db.Driver != "postgres" {
			t.Skip("SQLite has one lock for all tables")
		}
		d := e.delivery(t, "user.updated")
		defer e.block(t, "audit_records")()
		if rec := inTime(t, func() *httptest.ResponseRecorder {
			return e.post(t, "user.updated", uuid.NewString(), personBody(d.sub, uuid.NewString(), false, 3))
		}); rec.Code != http.StatusConflict {
			t.Fatalf("another org's delivery = %d %s, want 409", rec.Code, rec.Body)
		}
	})
}

// A 400 is final for KyIdentity, so a body that did not arrive is not one.
func TestDirectoryDeliveryWhoseBodyDoesNotArrive(t *testing.T) {
	t.Parallel()
	e := newAnswersEnv(t, testdb.Config(t))
	ts := httptest.NewServer(e.srv)
	defer ts.Close()
	conn, err := net.Dial("tcp", strings.TrimPrefix(ts.URL, "http://"))
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	began := time.Now()
	if _, err := fmt.Fprintf(conn, "POST %s HTTP/1.1\r\nHost: chat.example.com\r\nContent-Length: 100\r\n\r\n{", directoryRoute); err != nil {
		t.Fatal(err)
	}
	_ = conn.SetReadDeadline(began.Add(2 * senderWaits))
	resp, err := http.ReadResponse(bufio.NewReader(conn), nil)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	if took := time.Since(began); resp.StatusCode != http.StatusServiceUnavailable || resp.Header.Get("Retry-After") == "" || took >= senderWaits-300*time.Millisecond {
		t.Fatalf("half a body = %d after %s, want 503 with Retry-After well before %s", resp.StatusCode, took, senderWaits)
	}
	if rec := e.post(t, "user.created", uuid.NewString(), bytes.Repeat([]byte(" "), 1<<20+1)); rec.Code != http.StatusBadRequest {
		t.Fatalf("too large a body = %d, want 400", rec.Code)
	}
}
