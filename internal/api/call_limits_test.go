package api_test

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/Busnes-app/ky_server_base/internal/config"
	"github.com/Busnes-app/ky_server_base/internal/store"
)

// Hosted: a member and a guest whom a full direct call refuses read why, with the numbers of this
// server. Leaving frees the place at once, unless the app says it lost the call.
func TestHostedCallFull(t *testing.T) {
	t.Parallel()
	srv, _, st, _ := newReplicas(t, withKyCalendar, func(c *config.Config) { c.RTC.DirectMaxVideo, c.RTC.DirectMaxVoice = 2, 3 })
	host, hostTok := createOrgUser(t, st, "full-host", "fullhost", "user", replicaOrgA)
	bob, bobTok := createOrgUser(t, st, "full-bob", "fullbob", "user", replicaOrgA)
	if _, _, err := st.Chat().SetTenantAllowMeetingGuests(context.Background(), replicaOrgA, true); err != nil {
		t.Fatal(err)
	}
	meeting := putMeeting(t, srv, "full-call", replicaOrgA, host.SSOSubject)
	if err := st.Chat().AddRoomMember(context.Background(), &store.RoomMember{TenantID: replicaOrgA, RoomID: meeting.roomID, UserID: bob.ID, Role: "member", NotifyMode: "all", JoinedAt: time.Now().UnixMilli()}, ""); err != nil {
		t.Fatal(err)
	}
	gid, secret := guestKnock(t, srv, meeting.token)
	calls := "/api/v1/rooms/" + meeting.roomID + "/calls/"
	member := func(tok, step, body string) *httptest.ResponseRecorder {
		r := httptest.NewRequest(http.MethodPost, calls+step, strings.NewReader(body))
		r.Header.Set("Authorization", "Bearer "+tok)
		w := httptest.NewRecorder()
		srv.ServeHTTP(w, r)
		return w
	}
	guest := func(step, body string) *httptest.ResponseRecorder {
		r := httptest.NewRequest(http.MethodPost, calls+"guest/"+meeting.token+"/"+step, strings.NewReader(body))
		r.Header.Set("X-Guest-Session", secret)
		w := httptest.NewRecorder()
		srv.ServeHTTP(w, r)
		return w
	}
	ok := func(step string, w *httptest.ResponseRecorder) {
		t.Helper()
		if w.Code != http.StatusOK {
			t.Fatalf("%s = %d %s", step, w.Code, w.Body)
		}
	}
	full := func(step string, w *httptest.ResponseRecorder) {
		t.Helper()
		const want = `{"code":"call_full","error":"This call is full. Up to 2 people can join with video, or 3 with voice only.","max_video":2,"max_voice":3}`
		if w.Code != http.StatusConflict || strings.TrimSpace(w.Body.String()) != want {
			t.Fatalf("%s = %d %s, want 409 %s", step, w.Code, w.Body, want)
		}
	}
	ok("admit", doBearerJSON(t, srv, http.MethodPost, "/api/v1/rooms/"+meeting.roomID+"/lobby/"+gid+"/admit", hostTok, nil, nil))
	// An app from before the rules for direct calls gets no seat, a member's or a guest's.
	for who, w := range map[string]*httptest.ResponseRecorder{"member": member(hostTok, "join", `{"audio":true}`), "guest": guest("join", ``)} {
		if w.Code != http.StatusConflict || !strings.Contains(w.Body.String(), `"code":"call_app_outdated"`) || !strings.Contains(w.Body.String(), "Reload the page") {
			t.Fatalf("an old app's %s = %d %s", who, w.Code, w.Body)
		}
	}
	if w := doBearerJSON(t, srv, http.MethodGet, calls+"state", hostTok, nil, nil); !strings.Contains(w.Body.String(), `"call":null`) {
		t.Fatalf("an old app started a call: %s", w.Body)
	}
	first := member(hostTok, "join", `{"direct_rules":1,"video":true}`)
	ok("host joins", first)
	if !strings.Contains(first.Body.String(), `"direct_max_video":2,"direct_max_voice":3`) {
		t.Errorf("the answer does not name the limits: %s", first.Body)
	}
	ok("guest joins", guest("join", `{"direct_rules":1}`))
	full("a member", member(bobTok, "join", `{"direct_rules":1}`))
	ok("the guest's app lost the call", guest("leave", `{"lost":true}`))
	full("a member, while the guest may come back", member(bobTok, "join", `{"direct_rules":1}`))
	ok("the guest leaves", guest("leave", `{}`))
	ok("a member, after the guest left", member(bobTok, "join", `{"direct_rules":1}`))
	full("the guest", guest("join", `{"direct_rules":1}`))
	ok("the member's app lost the call", member(bobTok, "leave", `{"lost":true}`))
	full("the guest, while the member may come back", guest("join", `{"direct_rules":1}`))
	ok("the member leaves", member(bobTok, "leave", ``))
	ok("the guest, after the member left", guest("join", `{"direct_rules":1}`))
	ok("the guest leaves again", guest("leave", `{}`))
	// The organization wants its guests on a call server and there is none.
	if _, err := st.Chat().UpdateTenantMediaPolicy(context.Background(), replicaOrgA, store.P2PPolicyHybrid, 2, 4, true); err != nil {
		t.Fatal(err)
	}
	const refused = `{"code":"sfu_unavailable","error":"Guests can't join this call right now. Please ask the person who invited you."}`
	if w := guest("join", `{"direct_rules":1}`); w.Code != http.StatusServiceUnavailable || strings.TrimSpace(w.Body.String()) != refused {
		t.Fatalf("the guest, without a call server = %d %s, want 503 %s", w.Code, w.Body, refused)
	}
	ok("a member, all the same", member(bobTok, "join", `{"direct_rules":1}`))
}
