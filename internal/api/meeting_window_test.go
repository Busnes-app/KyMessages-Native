package api_test

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/Busnes-app/ky_server_base/internal/api"
	"github.com/Busnes-app/ky_server_base/internal/chat"
)

// A guest gets in from 15 minutes before a scheduled meeting until 15 minutes after it, and the page,
// the waiting room and the session of a guest who is in agree on that.
func TestGuestsGetInAroundAMeeting(t *testing.T) {
	t.Parallel()
	const org = "00000000-0000-4000-8000-00000000000a"
	srv, _, st, _ := newReplicas(t, withKyCalendar)
	alice, _ := createOrgUser(t, st, "usr_win_alice", "winalice", "user", org)
	if _, _, err := st.Chat().SetTenantAllowMeetingGuests(t.Context(), org, true); err != nil {
		t.Fatal(err)
	}
	put := func(t *testing.T, id string, from, to time.Duration) (link string) {
		t.Helper()
		body := putMeetingGuestsPayload(alice.SSOSubject, org, []map[string]string{{"key": "guest-" + id}})
		body["windows"] = []map[string]string{{"start": time.Now().Add(from).UTC().Format(time.RFC3339), "end": time.Now().Add(to).UTC().Format(time.RFC3339)}}
		rec := calSigned(srv, testMultiTenantHMAC, http.MethodPut, "/api/meetings/"+id, body)
		var out struct {
			GuestURLs map[string]string `json:"guest_urls"`
		}
		_ = json.Unmarshal(rec.Body.Bytes(), &out)
		if _, link, _ = strings.Cut(out.GuestURLs["guest-"+id], "/meet/"); link == "" {
			t.Fatalf("meeting = %d %s", rec.Code, rec.Body)
		}
		return link
	}
	for id, c := range map[string]struct {
		from, to time.Duration
		open     bool
	}{
		"early":     {from: 14 * time.Minute, to: time.Hour, open: true},
		"too-early": {from: 16 * time.Minute, to: time.Hour},
		"late":      {from: -time.Hour, to: -14 * time.Minute, open: true},
		"too-late":  {from: -time.Hour, to: -16 * time.Minute},
	} {
		t.Run(id, func(t *testing.T) {
			link := put(t, id, c.from, c.to)
			if page := meet(srv, http.MethodGet, link, "", nil); page.Code != http.StatusOK || strings.Contains(page.Body.String(), `"in_window":true`) != c.open {
				t.Fatalf("page = %d %s, want open: %t", page.Code, page.Body, c.open)
			}
			knock := meet(srv, http.MethodPost, link, "/knock", nil)
			if !c.open {
				if knock.Code != http.StatusForbidden {
					t.Fatalf("knock = %d %s, want 403", knock.Code, knock.Body)
				}
				return
			}
			if knock.Code != http.StatusOK || len(knock.Result().Cookies()) == 0 {
				t.Fatalf("knock = %d %s", knock.Code, knock.Body)
			}
			if page := meet(srv, http.MethodGet, link, "", knock.Result().Cookies()[0]); !strings.Contains(page.Body.String(), `"status":"waiting"`) {
				t.Fatalf("the guest is no longer in: %s", page.Body)
			}
		})
	}
	if chat.WindowEarlyGrace != 15*time.Minute || chat.WindowLateGrace != 15*time.Minute {
		t.Fatal("the times above are out of date")
	}
}

func meet(srv *api.Server, method, link, path string, session *http.Cookie) *httptest.ResponseRecorder {
	r := httptest.NewRequest(method, "/api/meet/"+link+path, strings.NewReader(`{"display_name":"Visitor"}`))
	r.Header.Set("Content-Type", "application/json")
	if session != nil {
		r.AddCookie(session)
	}
	w := httptest.NewRecorder()
	srv.ServeHTTP(w, r)
	return w
}
