package api_test

import (
	"database/sql"
	"net/http"
	"strings"
	"testing"

	"github.com/Busnes-app/ky_server_base/internal/store"
	"github.com/Busnes-app/ky_server_base/internal/testdb"
)

// A waiting guest whose stored presence ran out while nobody could refresh it (a database
// outage) is still waiting when they come back, on any replica: an answer without a session tells
// the guest page that the host declined. Only a guest who was declined gets that answer. An
// admission nobody refreshed still ends.
func TestWaitingGuestReturnsAfterItsPresenceRanOut(t *testing.T) {
	t.Parallel()
	dbCfg := testdb.Config(t)
	a, b, st, _ := newReplicasOn(t, dbCfg, func(st store.Store) store.Store { return st }, withKyCalendar)
	host, hostTok := createOrgUser(t, st, "usr_ret_host", "rethost", "user", replicaOrgA)
	if _, _, err := st.Chat().SetTenantAllowMeetingGuests(t.Context(), replicaOrgA, true); err != nil {
		t.Fatal(err)
	}
	m := putMeeting(t, a, "guest-return", replicaOrgA, host.SSOSubject)
	driver := "sqlite"
	if dbCfg.Driver == "postgres" {
		driver = "pgx"
	}
	db, err := sql.Open(driver, dbCfg.DSN)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = db.Close() })
	outage := func() {
		t.Helper()
		if _, err := db.Exec(`UPDATE meeting_guest_sessions SET seen_at = 0`); err != nil {
			t.Fatal(err)
		}
	}
	decide := func(guestID, decision string) {
		t.Helper()
		if rec := doBearerJSON(t, a, http.MethodPost, "/api/v1/rooms/"+m.roomID+"/lobby/"+guestID+"/"+decision, hostTok, nil, nil); rec.Code != http.StatusOK {
			t.Fatalf("%s = %d: %s", decision, rec.Code, rec.Body)
		}
	}
	session := func(secret string) bool {
		t.Helper()
		rec := goldenWithCookie(b, http.MethodGet, "/api/meet/"+m.token, &http.Cookie{Name: "ky_guest_session", Value: secret}, "")
		if rec.Code != http.StatusOK {
			t.Fatalf("meeting info = %d: %s", rec.Code, rec.Body)
		}
		return strings.Contains(rec.Body.String(), `"session"`)
	}

	guestID, secret := guestKnock(t, a, m.token)
	outage()
	if !session(secret) {
		t.Fatal("a guest still waiting got the answer of a declined one")
	}
	decide(guestID, "admit") // listed and admissible again
	if !session(secret) {
		t.Fatal("admitted guest without a session")
	}
	outage()
	if session(secret) {
		t.Fatal("an admission nobody refreshed was kept")
	}

	guestID, secret = guestKnock(t, a, m.token)
	decide(guestID, "deny")
	if session(secret) {
		t.Fatal("a declined guest still has a session")
	}
}
