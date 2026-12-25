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
// the waiting room and the session of a guest who is in agree on that. Another time or a cancelled
// meeting counts at once.
func TestGuestsGetInAroundAMeeting(t *testing.T) {
	t.Parallel()
	const org = "00000000-0000-4000-8000-00000000000a"
	srv, _, st, _ := newReplicas(t, withKyCalendar)
	alice, aliceTok := createOrgUser(t, st, "usr_win_alice", "winalice", "user", org)
	if _, _, err := st.Chat().SetTenantAllowMeetingGuests(t.Context(), org, true); err != nil {
		t.Fatal(err)
	}
	change := func(t *testing.T, id string, from, to time.Duration) (link string) {
		t.Helper()
		body := putMeetingGuestsPayload(alice.SSOSubject, org, []map[string]string{{"key": "guest-" + id}})
		body["windows"] = []map[string]string{{"start": time.Now().Add(from).UTC().Format(time.RFC3339), "end": time.Now().Add(to).UTC().Format(time.RFC3339)}}
		rec := calSigned(srv, testMultiTenantHMAC, http.MethodPut, "/api/meetings/"+id, body)
		if rec.Code != http.StatusOK {
			t.Fatalf("meeting = %d %s", rec.Code, rec.Body)
		}
		var out struct {
			GuestURLs map[string]string `json:"guest_urls"`
		}
		_ = json.Unmarshal(rec.Body.Bytes(), &out)
		_, link, _ = strings.Cut(out.GuestURLs["guest-"+id], "/meet/")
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
			link := change(t, id, c.from, c.to)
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
			var guest struct {
				ID   string `json:"guest_id"`
				Room string `json:"room_id"`
			}
			_ = json.Unmarshal(knock.Body.Bytes(), &guest)
			if rec := doBearerJSON(t, srv, http.MethodPost, "/api/v1/rooms/"+guest.Room+"/lobby/"+guest.ID+"/admit", aliceTok, nil, nil); rec.Code != http.StatusOK {
				t.Fatalf("a host lets them in = %d %s", rec.Code, rec.Body)
			}
			in := func(when string, want bool) {
				t.Helper()
				if page := meet(srv, http.MethodGet, link, "", knock.Result().Cookies()[0]); strings.Contains(page.Body.String(), `"status":"admitted"`) != want {
					t.Fatalf("%s: page = %d %s, want the guest in: %t", when, page.Code, page.Body, want)
				}
			}
			in("let in", true)
			change(t, id, c.from, c.to)
			in("the same meeting sent again", true)
			change(t, id, 16*time.Minute, time.Hour)
			in("moved to later", false)
			if rec := calSigned(srv, testMultiTenantHMAC, http.MethodDelete, "/api/meetings/"+id, map[string]any{"org_id": org, "sub": alice.SSOSubject}); rec.Code != http.StatusOK {
				t.Fatalf("cancel = %d %s", rec.Code, rec.Body)
			}
			if knock := meet(srv, http.MethodPost, link, "/knock", nil); knock.Code < 400 || knock.Code >= 500 {
				t.Fatalf("knock after it was cancelled = %d %s", knock.Code, knock.Body)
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
