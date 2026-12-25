package api_test

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"log"
	"net/http"
	"net/http/httptest"
	"os"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/Busnes-app/ky-primitives/syncauth"
	"github.com/Busnes-app/ky_server_base/internal/api"
	"github.com/Busnes-app/ky_server_base/internal/sso"
	"github.com/Busnes-app/ky_server_base/internal/store"
	"github.com/Busnes-app/ky_server_base/internal/testdb"
	"github.com/google/uuid"
)

// batchStore answers EraseNext for some people itself.
type batchStore struct {
	store.Store
	mu   sync.Mutex
	next map[string]func(context.Context) error // by owner; nil runs the batch
	open error                                  // of OpenErasures
}

type batchChat struct {
	store.ChatStore
	s *batchStore
}

func (s *batchStore) Chat() store.ChatStore { return batchChat{s.Store.Chat(), s} }

func (s *batchStore) set(owner string, fn func(context.Context) error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.next[owner] = fn
}

func (c batchChat) EraseNext(ctx context.Context, owner string) ([]store.BlobRef, bool, error) {
	c.s.mu.Lock()
	fn := c.s.next[owner]
	c.s.mu.Unlock()
	if fn != nil {
		return nil, true, fn(ctx)
	}
	return c.ChatStore.EraseNext(ctx, owner)
}

func (c batchChat) OpenErasures(ctx context.Context) ([]store.OpenErasure, error) {
	c.s.mu.Lock()
	err := c.s.open
	c.s.mu.Unlock()
	if err != nil {
		return nil, err
	}
	return c.ChatStore.OpenErasures(ctx)
}

// batchEnv is an org with alice and carol, to be erased, and bob, who shares a room with both.
func batchEnv(t *testing.T) (srv, other *api.Server, bs *batchStore, room, bobTok string, alice, carol *store.User) {
	t.Helper()
	bs = &batchStore{next: map[string]func(context.Context) error{}}
	srv, other, st, _ := newReplicasWithStore(t, func(st store.Store) store.Store {
		if bs.Store == nil {
			bs.Store = st
			return bs
		}
		return st
	})
	alice, aliceTok := createOrgUser(t, st, "usr_ba_alice", "baalice", "user", replicaOrgA)
	carol, carolTok := createOrgUser(t, st, "usr_ba_carol", "bacarol", "user", replicaOrgA)
	_, bobTok = createOrgUser(t, st, "usr_ba_bob", "babob", "user", replicaOrgA)
	room = roomOf(t, doBearerJSON(t, srv, http.MethodPost, "/api/v1/rooms", bobTok, map[string]any{"kind": store.RoomKindChannel, "name": "shared", "member_ids": []string{alice.ID, carol.ID}}, nil))
	for _, tok := range []string{aliceTok, carolTok, bobTok} {
		if rec := doBearerJSON(t, srv, http.MethodPost, "/api/v1/rooms/"+room+"/messages", tok, sealed("text", nil), nil); rec.Code != http.StatusCreated {
			t.Fatalf("send: %d %s", rec.Code, rec.Body)
		}
	}
	return srv, other, bs, room, bobTok, alice, carol
}

// textsLeft counts the messages of the room that bob still reads a text of.
func textsLeft(t *testing.T, srv http.Handler, room, tok string) int {
	t.Helper()
	rec := doBearerJSON(t, srv, http.MethodGet, "/api/v1/rooms/"+room+"/messages", tok, nil, nil)
	if rec.Code != http.StatusOK {
		t.Fatalf("read: %d %s", rec.Code, rec.Body)
	}
	return strings.Count(rec.Body.String(), "TESTDEVICE01")
}

// recorded counts the erasures recorded complete.
func recorded(t *testing.T, st store.Store) int {
	t.Helper()
	_, n, err := st.Audit().ListAuditRecords(t.Context(), 0, 100, "sso.user_erased")
	if err != nil {
		t.Fatal(err)
	}
	return n
}

// An erasure too large for one delivery is answered 503 in time, with everything hidden already.
// It goes on by itself on another replica, and only then a repeat is 200.
func TestErasureGoesOnAfterItsDelivery(t *testing.T) {
	t.Parallel()
	srv, other, bs, room, bobTok, alice, carol := batchEnv(t)
	batches, release := make(chan struct{}, 2), make(chan struct{})
	t.Cleanup(func() { close(release) })
	bs.set(alice.ID, func(context.Context) error { // a batch that does not even end with its context
		batches <- struct{}{}
		select {
		case <-release:
		case <-time.After(3 * senderWaits):
		}
		return errors.New("released")
	})
	before := textsLeft(t, other, room, bobTok)

	start := time.Now()
	meanwhile := make(chan error, 1)
	go func() { // the batches hold up no other directory change
		select {
		case <-batches:
		case <-time.After(3 * time.Second):
			meanwhile <- errors.New("the delivery did no batch")
			return
		}
		body := personBody(carol.SSOSubject, replicaOrgA, false, 2)
		h, err := syncauth.Sign([]byte(testMultiTenantHMAC), time.Now(), "user.updated", uuid.NewString(), body)
		if err != nil {
			meanwhile <- err
			return
		}
		req := httptest.NewRequest(http.MethodPost, directoryRoute, bytes.NewReader(body))
		h.Apply(req)
		rec, sent := httptest.NewRecorder(), time.Now()
		srv.ServeHTTP(rec, req)
		if rec.Code != http.StatusOK || time.Since(sent) > 2*time.Second {
			err = fmt.Errorf("another person's update = %d after %v", rec.Code, time.Since(sent))
		}
		meanwhile <- err
	}()
	rec := postErasedOnly(t, srv, alice.SSOSubject, replicaOrgA)
	if err := <-meanwhile; err != nil {
		t.Fatal(err)
	}
	if rec.Code != http.StatusServiceUnavailable || rec.Header().Get("Retry-After") == "" || time.Since(start) >= senderWaits {
		t.Fatalf("delivery = %d after %v: %s", rec.Code, time.Since(start), rec.Body)
	}
	if left := textsLeft(t, other, room, bobTok); left != before-1 {
		t.Fatalf("bob reads %d texts after the first step, want %d", left, before-1)
	}
	if rec := postErasedOnly(t, srv, alice.SSOSubject, replicaOrgA); rec.Code != http.StatusServiceUnavailable {
		t.Fatalf("a repeat with rows left = %d %s, want 503", rec.Code, rec.Body)
	}
	// A worker that lost its lease stops after the round it is in.
	rounds := 1
	if err := other.ContinueErasures(t.Context(), func() bool { rounds--; return rounds >= 0 }); err != nil {
		t.Fatal(err)
	}
	if open, err := bs.Store.Chat().OpenErasures(t.Context()); err != nil || len(open) != 1 {
		t.Fatalf("open after one round: %+v %v, want still one", open, err)
	}
	if err := other.ContinueErasures(t.Context(), func() bool { return true }); err != nil {
		t.Fatal(err)
	}
	if open, err := bs.Store.Chat().OpenErasures(t.Context()); err != nil || len(open) != 0 {
		t.Fatalf("open after the worker: %+v %v", open, err)
	}
	// Without files, both ways record it at once and leave nothing to the file sweep.
	if n := recorded(t, bs.Store); n != 1 {
		t.Fatalf("%d erasures recorded complete after the worker, want 1", n)
	}
	if rec := postErasedOnly(t, srv, carol.SSOSubject, replicaOrgA); rec.Code != http.StatusOK || recorded(t, bs.Store) != 2 {
		t.Fatalf("carol's delivery = %d %s, %d recorded complete, want 2", rec.Code, rec.Body, recorded(t, bs.Store))
	}
	bs.set(alice.ID, nil)
	if rec := postErasedOnly(t, srv, alice.SSOSubject, replicaOrgA); rec.Code != http.StatusOK {
		t.Fatalf("repeat = %d %s", rec.Code, rec.Body)
	}
}

// An erasure that keeps failing holds up no other, and the log and /readyz name it once it is late.
// Not parallel: it reads the log.
func TestFailingErasureIsReportedAndHoldsUpNoOther(t *testing.T) {
	db := testdb.Config(t)
	bs := &batchStore{next: map[string]func(context.Context) error{}}
	srv, _, st, _ := newReplicasOn(t, db, func(st store.Store) store.Store {
		if bs.Store == nil {
			bs.Store = st
			return bs
		}
		return st
	})
	raw := rawDB(t, db)
	broken := errors.New("batch failed")
	bs.set("usr_fe_a", func(context.Context) error { return broken })
	for _, id := range []string{"usr_fe_a", "usr_fe_b"} {
		u, _ := createOrgUser(t, st, id, strings.ReplaceAll(id, "_", ""), "user", replicaOrgA)
		if err := st.Chat().DeactivateForErasure(t.Context(), replicaOrgA, id); err != nil {
			t.Fatal(err)
		}
		if _, err := st.Chat().BeginErasure(t.Context(), replicaOrgA, u); err != nil {
			t.Fatal(err)
		}
	}
	readyz := func(want string) {
		t.Helper()
		api.ExpireTenancyFreshnessCacheForTest(srv)
		rec := httptest.NewRecorder()
		srv.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/readyz", nil))
		if got := strings.TrimSpace(rec.Body.String()); got != want {
			t.Fatalf("readyz: %d %s, want %s", rec.Code, got, want)
		}
	}
	if err := st.Settings().SetSetting(t.Context(), sso.SettingSyncedAt, strconv.FormatInt(time.Now().Unix(), 10)); err != nil {
		t.Fatal(err)
	}
	if err := srv.EnforceTenancyFreshness(t.Context()); err != nil {
		t.Fatal(err)
	}
	run := func(alerts int) {
		t.Helper()
		var logged bytes.Buffer
		log.SetOutput(&logged)
		err := srv.ContinueErasures(t.Context(), func() bool { return true })
		log.SetOutput(os.Stderr)
		if out := logged.String(); !errors.Is(err, broken) || strings.Count(out, "[ERASURE] ALERT: the erasure of user usr_fe_a") != alerts {
			t.Fatalf("run = %v with the log %q, want the failure and %d alerts", err, out, alerts)
		}
	}
	run(0)
	if open, err := st.Chat().OpenErasures(t.Context()); err != nil || len(open) != 1 || open[0].OwnerID != "usr_fe_a" {
		t.Fatalf("open: %+v %v, want only the failing one", open, err)
	}
	readyz(`{"status":"ok"}`)
	if _, err := raw.Exec(`UPDATE user_erasure_rooms SET created_at = created_at - 2 * 3600 * 1000`); err != nil {
		t.Fatal(err)
	}
	readyz(`{"erasures":"overdue","status":"ok"}`)
	unreadable := func(err error) { bs.mu.Lock(); defer bs.mu.Unlock(); bs.open = err }
	unreadable(broken) // a failed look is no news
	readyz(`{"erasures":"overdue","status":"ok"}`)
	unreadable(nil)
	run(1)
	run(0) // not again within erasureAlertEvery
	bs.set("usr_fe_a", nil)
	if err := srv.ContinueErasures(t.Context(), func() bool { return true }); err != nil {
		t.Fatal(err)
	}
	readyz(`{"status":"ok"}`)
}

// The alert names the oldest erasure that is still open after the run, and a run ends with its
// context. Not parallel: it reads the log.
func TestErasureAlertNamesOneStillOpen(t *testing.T) {
	db := testdb.Config(t)
	bs := &batchStore{next: map[string]func(context.Context) error{}}
	srv, _, st, _ := newReplicasOn(t, db, func(st store.Store) store.Store {
		if bs.Store == nil {
			bs.Store = st
			return bs
		}
		return st
	})
	broken := errors.New("batch failed")
	bs.set("usr_al_b", func(context.Context) error { return broken })
	for _, id := range []string{"usr_al_a", "usr_al_b"} {
		u, _ := createOrgUser(t, st, id, strings.ReplaceAll(id, "_", ""), "user", replicaOrgA)
		if err := st.Chat().DeactivateForErasure(t.Context(), replicaOrgA, id); err != nil {
			t.Fatal(err)
		}
		if _, err := st.Chat().BeginErasure(t.Context(), replicaOrgA, u); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := rawDB(t, db).Exec(`UPDATE user_erasure_rooms SET created_at = created_at - CASE WHEN owner_user_id = 'usr_al_a' THEN 3 ELSE 2 END * 3600 * 1000`); err != nil {
		t.Fatal(err)
	}
	var logged bytes.Buffer
	log.SetOutput(&logged)
	err := srv.ContinueErasures(t.Context(), func() bool { return true })
	log.SetOutput(os.Stderr)
	if out := logged.String(); !errors.Is(err, broken) || !strings.Contains(out, "the erasure of user usr_al_b has waited 2h0m0s (1 open)") {
		t.Fatalf("run = %v with the log %q, want only the second erasure named", err, out)
	}

	u, _ := createOrgUser(t, st, "usr_al_c", "usralc", "user", replicaOrgA)
	if _, err := st.Chat().BeginErasure(t.Context(), replicaOrgA, u); err != nil {
		t.Fatal(err)
	}
	ended, cancel := context.WithCancel(t.Context())
	bs.set("usr_al_b", func(context.Context) error { cancel(); return context.Canceled })
	bs.set("usr_al_c", func(context.Context) error { t.Error("another batch after the context ended"); return context.Canceled })
	done := make(chan struct{})
	go func() {
		defer close(done)
		_ = srv.ContinueErasures(ended, func() bool { return true })
	}()
	select {
	case <-done:
	case <-time.After(10 * time.Second):
		t.Fatal("the run goes on after its context ended")
	}
}
