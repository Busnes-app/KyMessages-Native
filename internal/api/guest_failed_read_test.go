package api_test

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/Busnes-app/ky_server_base/internal/api"
	"github.com/Busnes-app/ky_server_base/internal/chat"
	"github.com/Busnes-app/ky_server_base/internal/store"
	"github.com/Busnes-app/ky_server_base/internal/testdb"
	"github.com/coder/websocket"
)

// While guest sessions cannot be read, an admitted guest's socket closes as unavailable, and
// requests fail without saying the session is gone. Afterwards the same session reconnects.
func TestGuestSessionSurvivesAFailedRead(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	dbCfg := testdb.Config(t)
	srv, _, st, _ := newReplicasOn(t, dbCfg, func(st store.Store) store.Store { return st }, withKyCalendar)
	host, hostTok := createOrgUser(t, st, "usr_gfr_host", "gfrhost", "user", replicaOrgA)
	if _, _, err := st.Chat().SetTenantAllowMeetingGuests(ctx, replicaOrgA, true); err != nil {
		t.Fatal(err)
	}
	m := putMeeting(t, srv, "failed-read", replicaOrgA, host.SSOSubject)
	guestID, secret := guestKnock(t, srv, m.token)
	if rec := doBearerJSON(t, srv, http.MethodPost, "/api/v1/rooms/"+m.roomID+"/lobby/"+guestID+"/admit", hostTok, nil, nil); rec.Code != http.StatusOK {
		t.Fatalf("admit = %d: %s", rec.Code, rec.Body)
	}
	hub := api.ChatHubForTest(srv)
	hub.SetPingIntervalForTest(time.Hour) // only the sweep this test runs
	ts := httptest.NewServer(srv)
	t.Cleanup(ts.Close)
	wsURL := "ws" + strings.TrimPrefix(ts.URL, "http") + "/api/meet/" + m.token + "/ws"
	ctx, cancel := context.WithTimeout(ctx, 20*time.Second)
	t.Cleanup(cancel)
	next := func(c *websocket.Conn) (string, error) {
		_, data, err := c.Read(ctx)
		var ev struct {
			T string `json:"t"`
		}
		_ = json.Unmarshal(data, &ev)
		return ev.T, err
	}
	connect := func() *websocket.Conn {
		t.Helper()
		c, _, err := websocket.Dial(ctx, wsURL, &websocket.DialOptions{HTTPHeader: http.Header{"X-Guest-Session": {secret}}})
		if err != nil {
			t.Fatalf("guest dial: %v", err)
		}
		t.Cleanup(func() { _ = c.CloseNow() })
		if ev, err := next(c); err != nil || ev != chat.EventHello {
			t.Fatalf("first frame %q %v, want hello", ev, err)
		}
		return c
	}
	info := func() *httptest.ResponseRecorder {
		return goldenWithCookie(srv, http.MethodGet, "/api/meet/"+m.token, &http.Cookie{Name: "ky_guest_session", Value: secret}, "")
	}
	driver := "sqlite"
	if dbCfg.Driver == "postgres" {
		driver = "pgx"
	}
	db, err := sql.Open(driver, dbCfg.DSN)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = db.Close() })

	c := connect()
	if _, err := db.Exec(`ALTER TABLE meeting_guest_sessions RENAME TO unreadable`); err != nil {
		t.Fatal(err)
	}
	hub.SweepSessionsForTest(ctx)
	for {
		ev, err := next(c)
		if err == nil {
			if ev == chat.EventAuthRevoked {
				t.Fatal("a failed read revoked the guest")
			}
			continue
		}
		var ce websocket.CloseError
		if !errors.As(err, &ce) || ce.Code != websocket.StatusTryAgainLater || ce.Reason != chat.CloseReasonUnavailable {
			t.Fatalf("guest socket closed with %v, want 1013 %q", err, chat.CloseReasonUnavailable)
		}
		break
	}
	if code := guestMessages(srv, m.token, secret); code != http.StatusInternalServerError {
		t.Fatalf("messages during the failed read = %d, want 500 (not a session that ended)", code)
	}
	if rec := info(); rec.Code != http.StatusInternalServerError {
		t.Fatalf("meeting info during the failed read = %d %s, want 500 (not an answer without a session)", rec.Code, rec.Body)
	}

	if _, err := db.Exec(`ALTER TABLE unreadable RENAME TO meeting_guest_sessions`); err != nil {
		t.Fatal(err)
	}
	connect()
	if code := guestMessages(srv, m.token, secret); code != http.StatusOK {
		t.Fatalf("messages after the failed read = %d, want 200", code)
	}
	if rec := info(); rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), guestID) {
		t.Fatalf("meeting info after the failed read = %d %s, want the same session", rec.Code, rec.Body)
	}
}
