package api_test

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/Busnes-app/ky_server_base/internal/api"
	"github.com/Busnes-app/ky_server_base/internal/store"
	"github.com/Busnes-app/ky_server_base/internal/testdb"
)

// probedStore answers the readiness check with err and counts the looks.
type probedStore struct {
	store.Store
	err   error
	looks int
}

func (p *probedStore) Reachable(context.Context) error {
	p.looks++
	return p.err
}

func TestReadinessFollowsTheDatabase(t *testing.T) {
	t.Parallel()
	cfg := newTestConfig(t, testdb.Config(t))
	st := &probedStore{Store: openTestStore(t, cfg.Database)}
	srv := api.NewServer(cfg, st)
	t.Cleanup(srv.Close)
	now := time.Now()
	api.SetDatabaseClockForTest(srv, func() time.Time { return now })
	get := func(path string, want int, body string) {
		t.Helper()
		rec := httptest.NewRecorder()
		srv.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, path, nil))
		if rec.Code != want || strings.TrimSpace(rec.Body.String()) != body {
			t.Fatalf("%s: %d %s, want %d %s", path, rec.Code, rec.Body.String(), want, body)
		}
	}
	const ok, down = `{"status":"ok"}`, `{"status":"database_down"}`

	get("/readyz", 200, ok)
	get("/readyz", 200, ok)
	if st.looks != 1 {
		t.Fatalf("two probes at once looked %d times", st.looks)
	}

	// A failover: the replicas stay in service.
	st.err = errors.New("connection refused")
	now = now.Add(2 * time.Second)
	get("/readyz", 200, ok)
	now = now.Add(29 * time.Second)
	get("/readyz", 200, ok)
	st.err = nil
	now = now.Add(2 * time.Second)
	get("/readyz", 200, ok)

	// An outage: a new 30 seconds, then out of service until the database answers.
	st.err = errors.New("connection refused")
	now = now.Add(2 * time.Second)
	get("/readyz", 200, ok)
	now = now.Add(30 * time.Second)
	get("/readyz", 503, down)
	get("/livez", 200, ok)
	st.err = nil
	now = now.Add(2 * time.Second)
	get("/readyz", 200, ok)

	// Every connection in use: busy, not down.
	st.err = store.ErrPoolBusy
	for range 3 {
		now = now.Add(time.Minute)
		get("/readyz", 200, ok)
	}
}
