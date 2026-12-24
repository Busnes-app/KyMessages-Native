package api_test

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/Busnes-app/ky_server_base/internal/api"
	"github.com/Busnes-app/ky_server_base/internal/chat"
	"github.com/Busnes-app/ky_server_base/internal/config"
	"github.com/Busnes-app/ky_server_base/internal/store"
	"github.com/Busnes-app/ky_server_base/internal/testdb"
	"github.com/coder/websocket"
)

func putMeetingGuestsPayload(sub, orgID string, guests []map[string]string) map[string]any {
	now := time.Now().UTC()
	body := map[string]any{
		"sub":         sub,
		"title":       "External Sync",
		"member_subs": []string{sub},
		"windows": []map[string]string{{
			"start": now.Add(-5 * time.Minute).Format(time.RFC3339),
			"end":   now.Add(45 * time.Minute).Format(time.RFC3339),
		}},
	}
	if orgID != "" {
		body["org_id"] = orgID
	}
	if guests != nil {
		body["guests"] = guests
	}
	return body
}

func setMeetingGuestsPolicy(t *testing.T, srv http.Handler, adminTok, orgID string, allow bool) *httptest.ResponseRecorder {
	t.Helper()
	payload := map[string]any{
		"p2p_policy":           store.P2PPolicyHybrid,
		"p2p_max_video":        2,
		"p2p_max_audio":        4,
		"guest_force_sfu":      false,
		"allow_meeting_guests": allow,
	}
	if orgID != "" {
		payload["org_id"] = orgID
	}
	return doBearerJSON(t, srv, http.MethodPut, "/api/admin/media-policy", adminTok, payload, nil)
}

// Self-hosted (single-tenant) installs default to outside meeting guests OFF.
// Every path that mints a guest link refuses with 422 guests_off while member-only
// KyCalendar meeting PUTs still succeed.
func TestMeetingGuestSwitchDefaultOffSingleTenant(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	srv, st, _ := setupTestServer(t, withKyCalendar)
	startChatBus(t, srv)
	defer srv.CloseChat()

	_, adminTok := createChatTestUser(t, st, "u_sw_admin", "swadmin", "admin")
	host, hostTok := createChatTestUser(t, st, "u_sw_host", "swhost", "user")
	host.SSOProvider, host.SSOSubject = "kyidentity", "sub-sw-host"
	if err := st.Users().UpdateUser(ctx, host); err != nil {
		t.Fatal(err)
	}

	// Admin policy and chat bootstrap report allow_meeting_guests=false by default.
	mpRec := doBearerJSON(t, srv, http.MethodGet, "/api/admin/media-policy", adminTok, nil, nil)
	if mpRec.Code != http.StatusOK {
		t.Fatalf("GET /api/admin/media-policy = %d %s", mpRec.Code, mpRec.Body.String())
	}
	var mpResp struct {
		Policy struct {
			AllowMeetingGuests bool `json:"allow_meeting_guests"`
		} `json:"policy"`
	}
	_ = json.Unmarshal(mpRec.Body.Bytes(), &mpResp)
	if mpResp.Policy.AllowMeetingGuests {
		t.Fatalf("expected allow_meeting_guests=false by default, got %s", mpRec.Body.String())
	}

	bootRec := doBearerJSON(t, srv, http.MethodGet, "/api/v1/bootstrap", hostTok, nil, nil)
	if bootRec.Code != http.StatusOK || !strings.Contains(bootRec.Body.String(), `"allow_meeting_guests":false`) {
		t.Fatalf("bootstrap = %d %s", bootRec.Code, bootRec.Body.String())
	}

	// Non-admin cannot change policy; org_id is refused in single-tenant mode.
	if rec := setMeetingGuestsPolicy(t, srv, hostTok, "", true); rec.Code != http.StatusForbidden {
		t.Fatalf("non-admin PUT media-policy = %d, want 403", rec.Code)
	}
	if rec := setMeetingGuestsPolicy(t, srv, adminTok, replicaOrgA, true); rec.Code != http.StatusBadRequest {
		t.Fatalf("single-tenant PUT media-policy with org_id = %d, want 400", rec.Code)
	}

	// 1. KyCalendar PUT with non-empty guests -> 422 guests_off and no meeting created.
	rec := calSigned(srv, testMultiTenantHMAC, http.MethodPut, "/api/meetings/sw-off-1",
		putMeetingGuestsPayload("sub-sw-host", "", []map[string]string{{"key": "ext-guest-00000001"}}))
	wantCode(t, rec, http.StatusUnprocessableEntity, "guests_off", "PUT with guests while off")
	if latest, err := st.Audit().LatestAuditRecord(ctx, "meeting.refused"); err != nil || !ipHashPattern.MatchString(latest.IPAddress) {
		t.Fatalf("expected a refusal audit with a hashed address, err=%v", err)
	}
	if _, _, _, err := st.Chat().GetMeeting(ctx, store.DefaultTenantID, "sw-off-1"); !errors.Is(err, store.ErrNotFound) {
		t.Fatalf("refused PUT created meeting: err=%v", err)
	}

	// 2. KyCalendar fallback PUT without guests -> 200 OK (member-only room).
	rec = calSigned(srv, testMultiTenantHMAC, http.MethodPut, "/api/meetings/sw-off-1",
		putMeetingGuestsPayload("sub-sw-host", "", nil))
	if rec.Code != http.StatusOK {
		t.Fatalf("member-only PUT while guests off = %d %s", rec.Code, rec.Body.String())
	}
	var mtgResp struct {
		RoomID    string            `json:"room_id"`
		GuestURLs map[string]string `json:"guest_urls"`
	}
	_ = json.Unmarshal(rec.Body.Bytes(), &mtgResp)
	if mtgResp.RoomID == "" || len(mtgResp.GuestURLs) != 0 {
		t.Fatalf("unexpected member-only meeting response: %s", rec.Body.String())
	}

	// 3. Instant meeting path (POST /api/v1/meetings) -> 422 guests_off, no room created.
	roomsBefore, err := st.Chat().ListUserRooms(ctx, store.DefaultTenantID, host.ID)
	if err != nil {
		t.Fatal(err)
	}
	rec = doBearerJSON(t, srv, http.MethodPost, "/api/v1/meetings", hostTok, map[string]any{"title": "Ad-hoc"}, nil)
	wantCode(t, rec, http.StatusUnprocessableEntity, "guests_off", "POST /api/v1/meetings while off")
	roomsAfter, err := st.Chat().ListUserRooms(ctx, store.DefaultTenantID, host.ID)
	if err != nil {
		t.Fatal(err)
	}
	if len(roomsAfter) != len(roomsBefore) {
		t.Fatalf("refused POST /api/v1/meetings created room: before=%d after=%d", len(roomsBefore), len(roomsAfter))
	}

	// 4. Room guest-link on existing meeting room -> 422 guests_off.
	rec = doBearerJSON(t, srv, http.MethodPost, "/api/v1/rooms/"+mtgResp.RoomID+"/meeting/guest-link", hostTok, nil, nil)
	wantCode(t, rec, http.StatusUnprocessableEntity, "guests_off", "guest-link on meeting room while off")

	// 5. Room guest-link on a plain channel -> 422 guests_off.
	chRoom := roomOf(t, doBearerJSON(t, srv, http.MethodPost, "/api/v1/rooms", hostTok, map[string]any{
		"kind": store.RoomKindChannel,
		"name": "general",
	}, nil))
	rec = doBearerJSON(t, srv, http.MethodPost, "/api/v1/rooms/"+chRoom+"/meeting/guest-link", hostTok, nil, nil)
	wantCode(t, rec, http.StatusUnprocessableEntity, "guests_off", "guest-link on channel while off")

	// 6. Store layer enforces ErrMeetingGuestsOff directly as well.
	if err := st.Chat().CreateMeetingGuest(ctx, &store.MeetingGuest{
		TenantID:  store.DefaultTenantID,
		MeetingID: "sw-off-1",
		GuestKey:  "direct-key",
		TokenHash: strings.Repeat("a", 64),
	}); !errors.Is(err, store.ErrMeetingGuestsOff) {
		t.Fatalf("CreateMeetingGuest while off = %v, want ErrMeetingGuestsOff", err)
	}
}

// Turning the switch ON allows guest links and lobby admission; turning it OFF revokes
// existing links, drops active guest sockets/calls (leaving members in the call), and
// turning it back ON keeps previously revoked links dead while allowing fresh links.
func TestMeetingGuestSwitchToggleOnAndOffKillsOldLinksSingleTenant(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	srv, st, _ := setupTestServer(t, withKyCalendar)
	startChatBus(t, srv)
	defer srv.CloseChat()

	ts := httptest.NewServer(srv)
	defer ts.Close()

	_, adminTok := createChatTestUser(t, st, "u_tg_admin", "tgadmin", "admin")
	host, hostTok := createChatTestUser(t, st, "u_tg_host", "tghost", "user")
	host.SSOProvider, host.SSOSubject = "kyidentity", "sub-tg-host"
	if err := st.Users().UpdateUser(ctx, host); err != nil {
		t.Fatal(err)
	}

	// Turn ON.
	if rec := setMeetingGuestsPolicy(t, srv, adminTok, "", true); rec.Code != http.StatusOK {
		t.Fatalf("enable guests = %d %s", rec.Code, rec.Body.String())
	}

	// Mint links via KyCalendar PUT, instant meeting, and room guest-link.
	putRec := calSigned(srv, testMultiTenantHMAC, http.MethodPut, "/api/meetings/tg-mtg-1",
		putMeetingGuestsPayload("sub-tg-host", "", []map[string]string{{"key": "ext-key-00000001"}}))
	if putRec.Code != http.StatusOK {
		t.Fatalf("PUT while on = %d %s", putRec.Code, putRec.Body.String())
	}
	var putResp struct {
		RoomID    string            `json:"room_id"`
		GuestURLs map[string]string `json:"guest_urls"`
	}
	_ = json.Unmarshal(putRec.Body.Bytes(), &putResp)
	_, calTok, ok := strings.Cut(putResp.GuestURLs["ext-key-00000001"], "/meet/")
	if !ok || calTok == "" {
		t.Fatalf("expected guest URL from PUT, got %s", putRec.Body.String())
	}

	instRec := doBearerJSON(t, srv, http.MethodPost, "/api/v1/meetings", hostTok, map[string]any{"title": "Quick"}, nil)
	if instRec.Code != http.StatusCreated {
		t.Fatalf("instant meeting while on = %d %s", instRec.Code, instRec.Body.String())
	}
	var instResp struct {
		GuestURL string `json:"guest_url"`
	}
	_ = json.Unmarshal(instRec.Body.Bytes(), &instResp)
	_, instTok, _ := strings.Cut(instResp.GuestURL, "/meet/")

	extraRec := doBearerJSON(t, srv, http.MethodPost, "/api/v1/rooms/"+putResp.RoomID+"/meeting/guest-link", hostTok, nil, nil)
	if extraRec.Code != http.StatusCreated {
		t.Fatalf("room guest-link while on = %d %s", extraRec.Code, extraRec.Body.String())
	}
	var extraResp struct {
		GuestURL string `json:"guest_url"`
	}
	_ = json.Unmarshal(extraRec.Body.Bytes(), &extraResp)
	_, extraTok, _ := strings.Cut(extraResp.GuestURL, "/meet/")

	// Lobby admission is still required while ON.
	knockRec := goldenWithCookie(srv, http.MethodPost, "/api/meet/"+calTok+"/knock", nil, `{"display_name":"Guest One"}`)
	if knockRec.Code != http.StatusOK {
		t.Fatalf("knock while on = %d %s", knockRec.Code, knockRec.Body.String())
	}
	var knocked struct {
		GuestID string `json:"guest_id"`
		Status  string `json:"status"`
	}
	_ = json.Unmarshal(knockRec.Body.Bytes(), &knocked)
	if knocked.Status != "waiting" {
		t.Fatalf("expected waiting status before admission, got %+v", knocked)
	}
	var guestCookie *http.Cookie
	for _, c := range knockRec.Result().Cookies() {
		if c.Name == "ky_guest_session" {
			guestCookie = c
		}
	}
	if guestCookie == nil {
		t.Fatal("missing ky_guest_session cookie")
	}
	if rec := goldenWithCookie(srv, http.MethodGet, "/api/meet/"+calTok+"/messages", guestCookie, ""); rec.Code != http.StatusForbidden {
		t.Fatalf("unadmitted guest messages = %d, want 403", rec.Code)
	}
	if rec := doBearerJSON(t, srv, http.MethodPost, "/api/v1/rooms/"+putResp.RoomID+"/lobby/"+knocked.GuestID+"/admit", hostTok, nil, nil); rec.Code != http.StatusOK {
		t.Fatalf("admit while on = %d %s", rec.Code, rec.Body.String())
	}
	if rec := goldenWithCookie(srv, http.MethodGet, "/api/meet/"+calTok+"/messages", guestCookie, ""); rec.Code != http.StatusOK {
		t.Fatalf("admitted guest messages = %d, want 200", rec.Code)
	}

	// Host and admitted guest both join the call; guest holds an open WebSocket.
	if rec := doBearerJSON(t, srv, http.MethodPost, "/api/v1/rooms/"+putResp.RoomID+"/calls/join", hostTok, map[string]any{"direct_rules": 1, "audio": true}, nil); rec.Code != http.StatusOK {
		t.Fatalf("host call join = %d %s", rec.Code, rec.Body.String())
	}
	if rec := goldenWithCookie(srv, http.MethodPost, "/api/meet/"+calTok+"/call/join", guestCookie, `{"direct_rules":1,"audio":true}`); rec.Code != http.StatusOK {
		t.Fatalf("guest call join = %d %s", rec.Code, rec.Body.String())
	}
	wsCtx, wsCancel := context.WithTimeout(ctx, 5*time.Second)
	defer wsCancel()
	wsHeaders := http.Header{}
	wsHeaders.Set("X-Guest-Session", guestCookie.Value)
	guestWS, _, err := websocket.Dial(wsCtx, "ws"+strings.TrimPrefix(ts.URL, "http")+"/api/meet/"+calTok+"/ws", &websocket.DialOptions{HTTPHeader: wsHeaders})
	if err != nil {
		t.Fatalf("guest ws dial: %v", err)
	}
	defer guestWS.CloseNow()
	if _, _, err := guestWS.Read(wsCtx); err != nil {
		t.Fatalf("guest ws hello: %v", err)
	}

	// Turn OFF: kills all existing links, closes the guest WS, and evicts the guest from the call.
	if rec := setMeetingGuestsPolicy(t, srv, adminTok, "", false); rec.Code != http.StatusOK {
		t.Fatalf("disable guests = %d %s", rec.Code, rec.Body.String())
	}

	// Guest WebSocket closes promptly (fail explicitly if the deadline expires instead of server close).
	readCtx, readCancel := context.WithTimeout(ctx, 3*time.Second)
	defer readCancel()
	for {
		_, _, err := guestWS.Read(readCtx)
		if err != nil {
			if errors.Is(err, context.DeadlineExceeded) || readCtx.Err() != nil {
				t.Fatalf("guest WebSocket did not close after disabling guests: %v", err)
			}
			break
		}
	}

	// Guest was removed from the call while the host remains.
	stateRec := doBearerJSON(t, srv, http.MethodGet, "/api/v1/rooms/"+putResp.RoomID+"/calls/state", hostTok, nil, nil)
	if stateRec.Code != http.StatusOK {
		t.Fatalf("call state = %d %s", stateRec.Code, stateRec.Body.String())
	}
	if strings.Contains(stateRec.Body.String(), knocked.GuestID) {
		t.Fatalf("guest still in call after switch turned off: %s", stateRec.Body.String())
	}
	if !strings.Contains(stateRec.Body.String(), host.ID) {
		t.Fatalf("host unexpectedly dropped from call when guests turned off: %s", stateRec.Body.String())
	}

	// All previously issued links fail immediately.
	for name, tok := range map[string]string{"kycalendar": calTok, "instant": instTok, "room-link": extraTok} {
		if rec := goldenWithCookie(srv, http.MethodGet, "/api/meet/"+tok, nil, ""); rec.Code != http.StatusNotFound {
			t.Fatalf("%s link info after off = %d, want 404", name, rec.Code)
		}
		if rec := goldenWithCookie(srv, http.MethodPost, "/api/meet/"+tok+"/knock", nil, `{"display_name":"Retry"}`); rec.Code != http.StatusNotFound {
			t.Fatalf("%s link knock after off = %d, want 404", name, rec.Code)
		}
	}
	if rec := goldenWithCookie(srv, http.MethodGet, "/api/meet/"+calTok+"/messages", guestCookie, ""); rec.Code != http.StatusNotFound {
		t.Fatalf("guest messages after off = %d, want 404", rec.Code)
	}
	if rec := doBearerJSON(t, srv, http.MethodPost, "/api/v1/rooms/"+putResp.RoomID+"/lobby/"+knocked.GuestID+"/admit", hostTok, nil, nil); rec.Code != http.StatusUnprocessableEntity {
		t.Fatalf("lobby admit while off = %d, want 422", rec.Code)
	}

	// Turn back ON: old links stay permanently revoked, while a fresh PUT issues a new rotated link.
	if rec := setMeetingGuestsPolicy(t, srv, adminTok, "", true); rec.Code != http.StatusOK {
		t.Fatalf("re-enable guests = %d %s", rec.Code, rec.Body.String())
	}
	if rec := goldenWithCookie(srv, http.MethodGet, "/api/meet/"+calTok, nil, ""); rec.Code != http.StatusNotFound {
		t.Fatalf("revoked link revived after re-enable: got %d, want 404", rec.Code)
	}
	rePutRec := calSigned(srv, testMultiTenantHMAC, http.MethodPut, "/api/meetings/tg-mtg-1",
		putMeetingGuestsPayload("sub-tg-host", "", []map[string]string{{"key": "ext-key-00000001"}}))
	if rePutRec.Code != http.StatusOK {
		t.Fatalf("re-PUT after re-enable = %d %s", rePutRec.Code, rePutRec.Body.String())
	}
	var rePutResp struct {
		GuestURLs map[string]string `json:"guest_urls"`
	}
	_ = json.Unmarshal(rePutRec.Body.Bytes(), &rePutResp)
	_, newTok, ok := strings.Cut(rePutResp.GuestURLs["ext-key-00000001"], "/meet/")
	if !ok || newTok == "" || newTok == calTok {
		t.Fatalf("expected rotated guest link after re-enable, got %q (old %q)", newTok, calTok)
	}
	if rec := goldenWithCookie(srv, http.MethodGet, "/api/meet/"+newTok, nil, ""); rec.Code != http.StatusOK {
		t.Fatalf("fresh link info after re-enable = %d, want 200", rec.Code)
	}
}

// Hosted (multi-tenant) mode scopes the switch strictly per org across replicas.
func TestMeetingGuestSwitchPerOrgMultiTenant(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	a, b, st, _ := newReplicas(t, withKyCalendar)

	_, staffTok := createOrgUser(t, st, "usr_sw_staff", "swstaff", "admin", testStaffOrg)
	hostA, tokA := createOrgUser(t, st, "usr_sw_a", "swa", "user", replicaOrgA)
	hostB, tokB := createOrgUser(t, st, "usr_sw_b", "swb", "user", replicaOrgB)

	// Customer org users cannot read or update admin media policy.
	if rec := doBearerJSON(t, a, http.MethodGet, "/api/admin/media-policy", tokA, nil, nil); rec.Code != http.StatusForbidden {
		t.Fatalf("customer GET media-policy = %d, want 403", rec.Code)
	}
	if rec := setMeetingGuestsPolicy(t, a, tokA, replicaOrgA, true); rec.Code != http.StatusForbidden {
		t.Fatalf("customer PUT media-policy = %d, want 403", rec.Code)
	}

	// Both orgs default OFF and appear in the staff admin's org list.
	listRec := doBearerJSON(t, a, http.MethodGet, "/api/admin/media-policy", staffTok, nil, nil)
	if listRec.Code != http.StatusOK {
		t.Fatalf("staff GET media-policy = %d %s", listRec.Code, listRec.Body.String())
	}
	var listResp struct {
		Orgs []struct {
			ID                 string `json:"id"`
			AllowMeetingGuests bool   `json:"allow_meeting_guests"`
		} `json:"orgs"`
	}
	_ = json.Unmarshal(listRec.Body.Bytes(), &listResp)
	seen := map[string]bool{}
	for _, o := range listResp.Orgs {
		seen[o.ID] = true
		if o.AllowMeetingGuests {
			t.Fatalf("org %s defaulted to allow_meeting_guests=true", o.ID)
		}
	}
	if !seen[replicaOrgA] || !seen[replicaOrgB] {
		t.Fatalf("expected both orgs in media-policy org list, got %+v", listResp.Orgs)
	}

	// Enable ONLY Org A.
	if rec := setMeetingGuestsPolicy(t, a, staffTok, replicaOrgA, true); rec.Code != http.StatusOK {
		t.Fatalf("enable org A = %d %s", rec.Code, rec.Body.String())
	}

	// Org A can mint guest links and seat guests across replicas.
	ma := putMeeting(t, a, "multi-sw-1", replicaOrgA, hostA.SSOSubject)
	gidA, secretA := guestKnock(t, a, ma.token)
	if rec := doBearerJSON(t, b, http.MethodPost, "/api/v1/rooms/"+ma.roomID+"/lobby/"+gidA+"/admit", tokA, nil, nil); rec.Code != http.StatusOK {
		t.Fatalf("org A admit on replica b = %d %s", rec.Code, rec.Body.String())
	}
	if code := guestMessages(b, ma.token, secretA); code != http.StatusOK {
		t.Fatalf("org A guest on replica b = %d, want 200", code)
	}

	// Org B stays OFF: all guest-minting paths answer 422 guests_off while member-only PUT succeeds.
	recB := calSigned(a, testMultiTenantHMAC, http.MethodPut, "/api/meetings/multi-sw-b",
		putMeetingGuestsPayload(hostB.SSOSubject, replicaOrgB, []map[string]string{{"key": "ext-b-0000000001"}}))
	wantCode(t, recB, http.StatusUnprocessableEntity, "guests_off", "org B PUT with guests")

	recBNoGuest := calSigned(a, testMultiTenantHMAC, http.MethodPut, "/api/meetings/multi-sw-b",
		putMeetingGuestsPayload(hostB.SSOSubject, replicaOrgB, nil))
	if recBNoGuest.Code != http.StatusOK {
		t.Fatalf("org B member-only PUT = %d %s", recBNoGuest.Code, recBNoGuest.Body.String())
	}
	wantCode(t, doBearerJSON(t, a, http.MethodPost, "/api/v1/meetings", tokB, map[string]any{"title": "B Quick"}, nil),
		http.StatusUnprocessableEntity, "guests_off", "org B instant meeting")

	roomB := roomOf(t, doBearerJSON(t, a, http.MethodPost, "/api/v1/rooms", tokB, map[string]any{"kind": store.RoomKindChannel, "name": "b-chan"}, nil))
	wantCode(t, doBearerJSON(t, a, http.MethodPost, "/api/v1/rooms/"+roomB+"/meeting/guest-link", tokB, nil, nil),
		http.StatusUnprocessableEntity, "guests_off", "org B room guest-link")

	// Turn Org A OFF via replica A -> replica B immediately rejects Org A's guest and deletes its shared session.
	if rec := setMeetingGuestsPolicy(t, a, staffTok, replicaOrgA, false); rec.Code != http.StatusOK {
		t.Fatalf("disable org A = %d %s", rec.Code, rec.Body.String())
	}
	if exists, err := st.GuestSessions().Exists(ctx, gidA); err != nil || exists {
		t.Fatalf("org A shared guest session survived toggle-off: exists=%v err=%v", exists, err)
	}
	for name, srv := range map[string]*api.Server{"a": a, "b": b} {
		if code := guestMessages(srv, ma.token, secretA); code != http.StatusNotFound {
			t.Fatalf("org A guest on replica %s after off = %d, want 404", name, code)
		}
		if rec := goldenWithCookie(srv, http.MethodGet, "/api/meet/"+ma.token, nil, ""); rec.Code != http.StatusNotFound {
			t.Fatalf("org A link info on replica %s after off = %d, want 404", name, rec.Code)
		}
	}
}

// Concurrent toggle-off vs guest link creation must never leave an unrevoked guest link on a disabled org.
func TestMeetingGuestSwitchConcurrentToggleOffAndMintLeavesNoActiveLink(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	srv, st, _ := setupTestServer(t, withKyCalendar)
	startChatBus(t, srv)
	defer srv.CloseChat()

	_, adminTok := createChatTestUser(t, st, "u_rc_admin", "rcadmin", "admin")
	host, hostTok := createChatTestUser(t, st, "u_rc_host", "rchost", "user")
	host.SSOProvider, host.SSOSubject = "kyidentity", "sub-rc-host"
	if err := st.Users().UpdateUser(ctx, host); err != nil {
		t.Fatal(err)
	}

	for i := range 8 {
		if rec := setMeetingGuestsPolicy(t, srv, adminTok, "", true); rec.Code != http.StatusOK {
			t.Fatalf("enable round %d: %d %s", i, rec.Code, rec.Body.String())
		}
		start := make(chan struct{})
		var mintRec *httptest.ResponseRecorder
		var offRec *httptest.ResponseRecorder
		var wg sync.WaitGroup
		wg.Add(2)
		go func() {
			defer wg.Done()
			<-start
			mintRec = doBearerJSON(t, srv, http.MethodPost, "/api/v1/meetings", hostTok, map[string]any{"title": "Race"}, nil)
		}()
		go func() {
			defer wg.Done()
			<-start
			offRec = setMeetingGuestsPolicy(t, srv, adminTok, "", false)
		}()
		close(start)
		wg.Wait()

		if offRec.Code != http.StatusOK {
			t.Fatalf("round %d off = %d %s", i, offRec.Code, offRec.Body.String())
		}
		if mintRec.Code != http.StatusCreated && mintRec.Code != http.StatusUnprocessableEntity {
			t.Fatalf("round %d mint = %d %s", i, mintRec.Code, mintRec.Body.String())
		}
		// Regardless of race outcome, once OFF has committed, any minted link MUST NOT work.
		if mintRec.Code == http.StatusCreated {
			var res struct {
				GuestURL string `json:"guest_url"`
			}
			_ = json.Unmarshal(mintRec.Body.Bytes(), &res)
			_, tok, _ := strings.Cut(res.GuestURL, "/meet/")
			if rec := goldenWithCookie(srv, http.MethodGet, "/api/meet/"+tok, nil, ""); rec.Code != http.StatusNotFound {
				t.Fatalf("round %d raced link stayed usable after off: %d %s", i, rec.Code, rec.Body.String())
			}
		}
	}
}

func setMeetingGuestsSFUPolicy(t *testing.T, srv http.Handler, adminTok, orgID string, guestForceSFU, allow bool) *httptest.ResponseRecorder {
	t.Helper()
	payload := map[string]any{
		"p2p_policy":           store.P2PPolicyHybrid,
		"p2p_max_video":        2,
		"p2p_max_audio":        4,
		"guest_force_sfu":      guestForceSFU,
		"allow_meeting_guests": allow,
	}
	if orgID != "" {
		payload["org_id"] = orgID
	}
	return doBearerJSON(t, srv, http.MethodPut, "/api/admin/media-policy", adminTok, payload, nil)
}

// Disabling outside meeting guests must fail closed when LiveKit eviction fails,
// retain durable cleanup state across retries (and server restarts), keep internal
// members in their call in single-tenant mode, and clear cleanup only once LiveKit
// confirms removal.
func TestMeetingGuestSwitchDisableRetriesFailedLiveKitEviction(t *testing.T) {
	t.Parallel()

	t.Run("single_tenant", func(t *testing.T) {
		t.Parallel()
		ctx := context.Background()

		var mu sync.Mutex
		failDelete := true
		var createdRooms []string
		var deletedRooms []string

		lk := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			switch {
			case strings.HasSuffix(r.URL.Path, "/CreateRoom"):
				var in struct {
					Name string `json:"name"`
				}
				_ = json.NewDecoder(r.Body).Decode(&in)
				mu.Lock()
				createdRooms = append(createdRooms, in.Name)
				mu.Unlock()
				_, _ = w.Write([]byte(`{}`))
			case strings.HasSuffix(r.URL.Path, "/DeleteRoom"):
				var in struct {
					Room string `json:"room"`
				}
				_ = json.NewDecoder(r.Body).Decode(&in)
				mu.Lock()
				deletedRooms = append(deletedRooms, in.Room)
				fail := failDelete
				mu.Unlock()
				if fail {
					w.WriteHeader(http.StatusServiceUnavailable)
					return
				}
				_, _ = w.Write([]byte(`{}`))
			case strings.HasSuffix(r.URL.Path, "/RemoveParticipant"):
				_, _ = w.Write([]byte(`{}`))
			default:
				w.WriteHeader(http.StatusNotFound)
			}
		}))
		defer lk.Close()

		srv, st, cfg := setupTestServer(t, withKyCalendar, func(c *config.Config) {
			c.RTC.LiveKitURL = lk.URL
			c.RTC.LiveKitAPIKey = "testkey"
			c.RTC.LiveKitAPISecret = "testsecret1234567890"
		})
		startChatBus(t, srv)
		defer srv.CloseChat()

		_, adminTok := createChatTestUser(t, st, "u_lkev_admin", "lkevadmin", "admin")
		host, hostTok := createChatTestUser(t, st, "u_lkev_host", "lkevhost", "user")
		host.SSOProvider, host.SSOSubject = "kyidentity", "sub-lkev-host"
		if err := st.Users().UpdateUser(ctx, host); err != nil {
			t.Fatal(err)
		}

		// Enable meeting guests with guest_force_sfu=true so the call uses LiveKit.
		if rec := setMeetingGuestsSFUPolicy(t, srv, adminTok, "", true, true); rec.Code != http.StatusOK {
			t.Fatalf("enable guests = %d %s", rec.Code, rec.Body.String())
		}

		putRec := calSigned(srv, testMultiTenantHMAC, http.MethodPut, "/api/meetings/lkev-mtg-1",
			putMeetingGuestsPayload("sub-lkev-host", "", []map[string]string{{"key": "ext-lkev-00000001"}}))
		if putRec.Code != http.StatusOK {
			t.Fatalf("PUT meeting = %d %s", putRec.Code, putRec.Body.String())
		}
		var putResp struct {
			RoomID    string            `json:"room_id"`
			GuestURLs map[string]string `json:"guest_urls"`
		}
		_ = json.Unmarshal(putRec.Body.Bytes(), &putResp)
		_, calTok, ok := strings.Cut(putResp.GuestURLs["ext-lkev-00000001"], "/meet/")
		if !ok || calTok == "" {
			t.Fatalf("missing guest token: %s", putRec.Body.String())
		}

		knockRec := goldenWithCookie(srv, http.MethodPost, "/api/meet/"+calTok+"/knock", nil, `{"display_name":"SFU Guest"}`)
		if knockRec.Code != http.StatusOK {
			t.Fatalf("knock = %d %s", knockRec.Code, knockRec.Body.String())
		}
		var knocked struct {
			GuestID string `json:"guest_id"`
		}
		_ = json.Unmarshal(knockRec.Body.Bytes(), &knocked)
		var guestCookie *http.Cookie
		for _, c := range knockRec.Result().Cookies() {
			if c.Name == "ky_guest_session" {
				guestCookie = c
			}
		}
		if guestCookie == nil {
			t.Fatal("missing ky_guest_session cookie")
		}
		if rec := doBearerJSON(t, srv, http.MethodPost, "/api/v1/rooms/"+putResp.RoomID+"/lobby/"+knocked.GuestID+"/admit", hostTok, nil, nil); rec.Code != http.StatusOK {
			t.Fatalf("admit = %d %s", rec.Code, rec.Body.String())
		}

		// Host and guest join the SFU call.
		if rec := doBearerJSON(t, srv, http.MethodPost, "/api/v1/rooms/"+putResp.RoomID+"/calls/join", hostTok, map[string]any{"direct_rules": 1, "audio": true}, nil); rec.Code != http.StatusOK {
			t.Fatalf("host join = %d %s", rec.Code, rec.Body.String())
		}
		guestJoinRec := goldenWithCookie(srv, http.MethodPost, "/api/meet/"+calTok+"/call/join", guestCookie, `{"direct_rules":1,"audio":true}`)
		if guestJoinRec.Code != http.StatusOK {
			t.Fatalf("guest join = %d %s", guestJoinRec.Code, guestJoinRec.Body.String())
		}
		var guestJoin struct {
			Mode         string `json:"mode"`
			PeerID       string `json:"peer_id"`
			Epoch        int    `json:"epoch"`
			LiveKitToken string `json:"livekit_token"`
		}
		_ = json.Unmarshal(guestJoinRec.Body.Bytes(), &guestJoin)
		if guestJoin.Mode != store.CallModeSFULiveKit || guestJoin.PeerID == "" || guestJoin.LiveKitToken == "" {
			t.Fatalf("expected SFU join with peer_id and token, got %s", guestJoinRec.Body.String())
		}
		oldRoom, _ := decodeLiveKitTokenRoom(t, guestJoin.LiveKitToken)

		// First disable attempt while LiveKit DeleteRoom returns 503 MUST fail closed (503, not 200)
		// and retain durable pending_call_evictions state for oldRoom.
		off1 := setMeetingGuestsSFUPolicy(t, srv, adminTok, "", true, false)
		if off1.Code != http.StatusServiceUnavailable {
			t.Fatalf("disable with failing LiveKit = %d %s, want 503", off1.Code, off1.Body.String())
		}
		if off1.Header().Get("Retry-After") == "" {
			t.Fatalf("expected Retry-After header on 503 response")
		}

		pending, err := st.Chat().PendingCallEvictions(ctx, store.DefaultTenantID, "", 10)
		if err != nil || len(pending) != 1 || pending[0].LiveKitRoom != oldRoom || pending[0].PeerID != "" {
			t.Fatalf("expected 1 durable room retirement for %q, got %+v err=%v", oldRoom, pending, err)
		}

		// Policy is already OFF, link is revoked, guest removed from call state, host stays in rotated call.
		if rec := goldenWithCookie(srv, http.MethodGet, "/api/meet/"+calTok, nil, ""); rec.Code != http.StatusNotFound {
			t.Fatalf("guest link after failed LiveKit disable = %d, want 404", rec.Code)
		}
		stateRec := doBearerJSON(t, srv, http.MethodGet, "/api/v1/rooms/"+putResp.RoomID+"/calls/state", hostTok, nil, nil)
		if stateRec.Code != http.StatusOK || strings.Contains(stateRec.Body.String(), knocked.GuestID) || !strings.Contains(stateRec.Body.String(), host.ID) {
			t.Fatalf("unexpected call state after disable: %d %s", stateRec.Code, stateRec.Body.String())
		}
		if latest, err := st.Audit().LatestAuditRecord(ctx, "admin.meeting_guests"); err != nil || !ipHashPattern.MatchString(latest.IPAddress) || !strings.Contains(latest.Details, `outcome="eviction_pending"`) {
			t.Fatalf("expected eviction_pending audit while LiveKit eviction failed, got %+v err=%v", latest, err)
		}

		// Re-enabling while LiveKit retirement is still failing must stay refused (503).
		if reOn := setMeetingGuestsSFUPolicy(t, srv, adminTok, "", true, true); reOn.Code != http.StatusServiceUnavailable {
			t.Fatalf("re-enable while LiveKit eviction still failing = %d %s, want 503", reOn.Code, reOn.Body.String())
		}
		if tenant, err := st.Chat().GetTenant(ctx, store.DefaultTenantID); err != nil || tenant.AllowMeetingGuests {
			t.Fatalf("allow_meeting_guests flipped back on while eviction pending: tenant=%+v err=%v", tenant, err)
		}

		// Recover LiveKit and verify retry succeeds even from a fresh server instance
		// (proving retry state is durable in the database, not in-memory only).
		mu.Lock()
		failDelete = false
		mu.Unlock()

		restarted := api.NewServer(cfg, st)
		defer restarted.CloseChat()

		off2 := setMeetingGuestsSFUPolicy(t, restarted, adminTok, "", true, false)
		if off2.Code != http.StatusOK {
			t.Fatalf("retry disable after LiveKit recovery = %d %s, want 200", off2.Code, off2.Body.String())
		}

		pending, err = st.Chat().PendingCallEvictions(ctx, store.DefaultTenantID, "", 10)
		if err != nil || len(pending) != 0 {
			t.Fatalf("pending evictions not cleared after confirmed retirement: %+v err=%v", pending, err)
		}
		if latest, err := st.Audit().LatestAuditRecord(ctx, "admin.meeting_guests"); err != nil || !strings.Contains(latest.Details, `outcome="disabled"`) {
			t.Fatalf("expected disabled audit after confirmed eviction, got %+v err=%v", latest, err)
		}

		mu.Lock()
		gotCreated := append([]string(nil), createdRooms...)
		gotDeleted := append([]string(nil), deletedRooms...)
		mu.Unlock()
		if len(gotCreated) < 2 || gotCreated[len(gotCreated)-1] == oldRoom {
			t.Fatalf("expected a rotated LiveKit room != %q to be created for surviving host, got %+v", oldRoom, gotCreated)
		}
		if len(gotDeleted) != 3 {
			t.Fatalf("expected 3 DeleteRoom calls (initial fail + blocked re-enable + retry success), got %d: %+v", len(gotDeleted), gotDeleted)
		}
		for _, room := range gotDeleted {
			if room != oldRoom {
				t.Fatalf("unexpected DeleteRoom target %q, want %q", room, oldRoom)
			}
		}
	})

	t.Run("multi_tenant", func(t *testing.T) {
		t.Parallel()
		ctx := context.Background()

		var mu sync.Mutex
		failDelete := true
		var deleted []string
		lk := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			switch {
			case strings.HasSuffix(r.URL.Path, "/CreateRoom"):
				_, _ = w.Write([]byte(`{}`))
			case strings.HasSuffix(r.URL.Path, "/DeleteRoom"):
				var in struct {
					Room string `json:"room"`
				}
				_ = json.NewDecoder(r.Body).Decode(&in)
				mu.Lock()
				deleted = append(deleted, in.Room)
				fail := failDelete
				mu.Unlock()
				if fail {
					w.WriteHeader(http.StatusServiceUnavailable)
					return
				}
				_, _ = w.Write([]byte(`{}`))
			default:
				_, _ = w.Write([]byte(`{}`))
			}
		}))
		defer lk.Close()

		a, b, st, _ := newReplicas(t, withKyCalendar, func(c *config.Config) {
			c.RTC.LiveKitURL = lk.URL
			c.RTC.LiveKitAPIKey = "testkey"
			c.RTC.LiveKitAPISecret = "testsecret1234567890"
		})

		_, staffTok := createOrgUser(t, st, "usr_mlkev_staff", "mlkevstaff", "admin", testStaffOrg)
		hostA, tokA := createOrgUser(t, st, "usr_mlkev_a", "mlkeva", "user", replicaOrgA)

		if rec := setMeetingGuestsSFUPolicy(t, a, staffTok, replicaOrgA, true, true); rec.Code != http.StatusOK {
			t.Fatalf("enable org A = %d %s", rec.Code, rec.Body.String())
		}
		ma := putMeeting(t, a, "multi-lkev-1", replicaOrgA, hostA.SSOSubject)
		gidA, secretA := guestKnock(t, a, ma.token)
		if rec := doBearerJSON(t, a, http.MethodPost, "/api/v1/rooms/"+ma.roomID+"/lobby/"+gidA+"/admit", tokA, nil, nil); rec.Code != http.StatusOK {
			t.Fatalf("admit org A guest = %d %s", rec.Code, rec.Body.String())
		}
		if rec := doBearerJSON(t, a, http.MethodPost, "/api/v1/rooms/"+ma.roomID+"/calls/join", tokA, map[string]any{"direct_rules": 1, "audio": true}, nil); rec.Code != http.StatusOK {
			t.Fatalf("host join = %d %s", rec.Code, rec.Body.String())
		}
		guestCookie := &http.Cookie{Name: "ky_guest_session", Value: secretA}
		guestJoinRec := goldenWithCookie(a, http.MethodPost, "/api/v1/rooms/"+ma.roomID+"/calls/guest/"+ma.token+"/join", guestCookie, `{"direct_rules":1,"audio":true}`)
		if guestJoinRec.Code != http.StatusOK {
			t.Fatalf("guest join = %d %s", guestJoinRec.Code, guestJoinRec.Body.String())
		}

		// Disable Org A from replica B (which does not hold the room's in-memory call) while LiveKit fails.
		off1 := setMeetingGuestsSFUPolicy(t, b, staffTok, replicaOrgA, true, false)
		if off1.Code != http.StatusServiceUnavailable {
			t.Fatalf("multi-tenant disable with failing LiveKit = %d %s, want 503", off1.Code, off1.Body.String())
		}
		if pending, err := st.Chat().PendingCallEvictions(ctx, replicaOrgA, "", 10); err != nil || len(pending) != 1 {
			t.Fatalf("expected 1 durable pending eviction for org A, got %+v err=%v", pending, err)
		}

		// Recover LiveKit and retry from replica B.
		mu.Lock()
		failDelete = false
		mu.Unlock()

		off2 := setMeetingGuestsSFUPolicy(t, b, staffTok, replicaOrgA, true, false)
		if off2.Code != http.StatusOK {
			t.Fatalf("multi-tenant retry disable = %d %s, want 200", off2.Code, off2.Body.String())
		}
		if pending, err := st.Chat().PendingCallEvictions(ctx, replicaOrgA, "", 10); err != nil || len(pending) != 0 {
			t.Fatalf("multi-tenant pending evictions not cleared: %+v err=%v", pending, err)
		}
		mu.Lock()
		gotDeleted := append([]string(nil), deleted...)
		mu.Unlock()
		if len(gotDeleted) != 2 || gotDeleted[0] != gotDeleted[1] || gotDeleted[0] == "" {
			t.Fatalf("expected 1 failed + 1 succeeded DeleteRoom on same SFU room, got %+v", gotDeleted)
		}
	})
}

func decodeLiveKitTokenRoom(t *testing.T, jwtToken string) (room, sub string) {
	t.Helper()
	parts := strings.Split(jwtToken, ".")
	if len(parts) != 3 {
		t.Fatalf("invalid JWT format: %q", jwtToken)
	}
	raw, err := base64.RawURLEncoding.DecodeString(parts[1])
	if err != nil {
		t.Fatalf("decode JWT payload: %v", err)
	}
	var claims struct {
		Sub   string `json:"sub"`
		Video struct {
			Room string `json:"room"`
		} `json:"video"`
	}
	if err := json.Unmarshal(raw, &claims); err != nil {
		t.Fatalf("unmarshal JWT claims: %v", err)
	}
	return claims.Video.Room, claims.Sub
}

// Disabling meeting guests during a single-tenant SFU call must rotate the media epoch
// and LiveKit room, migrate surviving internal members to the new room, and retire the
// old room so a guest's cached 15-minute LiveKit JWT cannot reconnect while members remain.
func TestMeetingGuestSwitchRejectsCachedSFUToken(t *testing.T) {
	t.Parallel()
	ctx := context.Background()

	var mu sync.Mutex
	liveRooms := map[string]bool{}

	// Stateful fake LiveKit server (auto_create off): CreateRoom opens a room, even one deleted
	// earlier, DeleteRoom removes it, and /rtc/connect accepts a LiveKit JWT only while its room is live.
	lk := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case strings.HasSuffix(r.URL.Path, "/CreateRoom"):
			var in struct {
				Name string `json:"name"`
			}
			_ = json.NewDecoder(r.Body).Decode(&in)
			mu.Lock()
			liveRooms[in.Name] = true
			mu.Unlock()
			_, _ = w.Write([]byte(`{}`))
		case strings.HasSuffix(r.URL.Path, "/DeleteRoom"):
			var in struct {
				Room string `json:"room"`
			}
			_ = json.NewDecoder(r.Body).Decode(&in)
			mu.Lock()
			delete(liveRooms, in.Room)
			mu.Unlock()
			_, _ = w.Write([]byte(`{}`))
		case strings.HasSuffix(r.URL.Path, "/RemoveParticipant"):
			// RemoveParticipant kicks an active connection but does not invalidate
			// the room or prevent reconnect with a still-valid 15-minute JWT.
			_, _ = w.Write([]byte(`{}`))
		case r.URL.Path == "/rtc/connect":
			tok := strings.TrimPrefix(r.Header.Get("Authorization"), "Bearer ")
			room, _ := decodeLiveKitTokenRoom(t, tok)
			mu.Lock()
			open := liveRooms[room]
			mu.Unlock()
			if !open {
				w.WriteHeader(http.StatusForbidden)
				return
			}
			_, _ = w.Write([]byte(`{"connected":true}`))
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer lk.Close()

	trySFUConnect := func(jwtToken string) int {
		t.Helper()
		req, err := http.NewRequestWithContext(ctx, http.MethodGet, lk.URL+"/rtc/connect", nil)
		if err != nil {
			t.Fatal(err)
		}
		req.Header.Set("Authorization", "Bearer "+jwtToken)
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		defer resp.Body.Close()
		return resp.StatusCode
	}

	srv, st, _ := setupTestServer(t, withKyCalendar, func(c *config.Config) {
		c.RTC.LiveKitURL = lk.URL
		c.RTC.LiveKitAPIKey = "testkey"
		c.RTC.LiveKitAPISecret = "testsecret1234567890"
	})
	startChatBus(t, srv)
	defer srv.CloseChat()

	ts := httptest.NewServer(srv)
	defer ts.Close()

	_, adminTok := createChatTestUser(t, st, "u_rot_admin", "rotadmin", "admin")
	host, hostTok := createChatTestUser(t, st, "u_rot_host", "rothost", "user")
	host.SSOProvider, host.SSOSubject = "kyidentity", "sub-rot-host"
	if err := st.Users().UpdateUser(ctx, host); err != nil {
		t.Fatal(err)
	}

	if rec := setMeetingGuestsSFUPolicy(t, srv, adminTok, "", true, true); rec.Code != http.StatusOK {
		t.Fatalf("enable guests = %d %s", rec.Code, rec.Body.String())
	}

	putRec := calSigned(srv, testMultiTenantHMAC, http.MethodPut, "/api/meetings/rot-mtg-1",
		putMeetingGuestsPayload("sub-rot-host", "", []map[string]string{{"key": "ext-rot-00000001"}}))
	if putRec.Code != http.StatusOK {
		t.Fatalf("PUT meeting = %d %s", putRec.Code, putRec.Body.String())
	}
	var putResp struct {
		RoomID    string            `json:"room_id"`
		GuestURLs map[string]string `json:"guest_urls"`
	}
	_ = json.Unmarshal(putRec.Body.Bytes(), &putResp)
	_, calTok, ok := strings.Cut(putResp.GuestURLs["ext-rot-00000001"], "/meet/")
	if !ok || calTok == "" {
		t.Fatalf("missing guest token: %s", putRec.Body.String())
	}

	// Host opens chat WS so we can observe call.migrate frames.
	wsCtx, wsCancel := context.WithTimeout(ctx, 5*time.Second)
	defer wsCancel()
	hostHeaders := http.Header{}
	hostHeaders.Set("Authorization", "Bearer "+hostTok)
	hostWS, _, err := websocket.Dial(wsCtx, "ws"+strings.TrimPrefix(ts.URL, "http")+"/api/v1/ws", &websocket.DialOptions{HTTPHeader: hostHeaders})
	if err != nil {
		t.Fatalf("host ws dial: %v", err)
	}
	defer hostWS.CloseNow()
	if _, _, err := hostWS.Read(wsCtx); err != nil {
		t.Fatalf("host ws hello: %v", err)
	}

	// Admit guest.
	knockRec := goldenWithCookie(srv, http.MethodPost, "/api/meet/"+calTok+"/knock", nil, `{"display_name":"Cached Token Guest"}`)
	if knockRec.Code != http.StatusOK {
		t.Fatalf("knock = %d %s", knockRec.Code, knockRec.Body.String())
	}
	var knocked struct {
		GuestID string `json:"guest_id"`
	}
	_ = json.Unmarshal(knockRec.Body.Bytes(), &knocked)
	var guestCookie *http.Cookie
	for _, c := range knockRec.Result().Cookies() {
		if c.Name == "ky_guest_session" {
			guestCookie = c
		}
	}
	if guestCookie == nil {
		t.Fatal("missing ky_guest_session cookie")
	}
	if rec := doBearerJSON(t, srv, http.MethodPost, "/api/v1/rooms/"+putResp.RoomID+"/lobby/"+knocked.GuestID+"/admit", hostTok, nil, nil); rec.Code != http.StatusOK {
		t.Fatalf("admit = %d %s", rec.Code, rec.Body.String())
	}

	// Host and guest join the SFU call.
	if rec := doBearerJSON(t, srv, http.MethodPost, "/api/v1/rooms/"+putResp.RoomID+"/calls/join", hostTok, map[string]any{"direct_rules": 1, "audio": true}, nil); rec.Code != http.StatusOK {
		t.Fatalf("host join = %d %s", rec.Code, rec.Body.String())
	}
	guestJoinRec := goldenWithCookie(srv, http.MethodPost, "/api/meet/"+calTok+"/call/join", guestCookie, `{"direct_rules":1,"audio":true}`)
	if guestJoinRec.Code != http.StatusOK {
		t.Fatalf("guest join = %d %s", guestJoinRec.Code, guestJoinRec.Body.String())
	}
	var guestJoin struct {
		Mode         string `json:"mode"`
		Epoch        int    `json:"epoch"`
		LiveKitToken string `json:"livekit_token"`
	}
	_ = json.Unmarshal(guestJoinRec.Body.Bytes(), &guestJoin)
	if guestJoin.Mode != store.CallModeSFULiveKit || guestJoin.LiveKitToken == "" {
		t.Fatalf("expected SFU guest join, got %s", guestJoinRec.Body.String())
	}
	oldRoom, _ := decodeLiveKitTokenRoom(t, guestJoin.LiveKitToken)
	if code := trySFUConnect(guestJoin.LiveKitToken); code != http.StatusOK {
		t.Fatalf("guest SFU connect before disable = %d, want 200", code)
	}

	// Disable meeting guests: must rotate the SFU room, migrate host, and retire oldRoom.
	if rec := setMeetingGuestsSFUPolicy(t, srv, adminTok, "", true, false); rec.Code != http.StatusOK {
		t.Fatalf("disable guests = %d %s", rec.Code, rec.Body.String())
	}

	// Cached guest LiveKit JWT must no longer be accepted on the SFU.
	if code := trySFUConnect(guestJoin.LiveKitToken); code == http.StatusOK {
		t.Fatalf("cached guest SFU JWT reconnected to %q after guests were disabled", oldRoom)
	}

	// Host must have received a call.migrate frame to a rotated room and remain connected.
	readCtx, readCancel := context.WithTimeout(ctx, 3*time.Second)
	defer readCancel()
	var hostNewToken string
	var hostNewEpoch int
	for {
		_, msg, err := hostWS.Read(readCtx)
		if err != nil {
			t.Fatalf("host did not receive call.migrate to rotated SFU room: %v", err)
		}
		var env struct {
			Type string          `json:"t"`
			Data json.RawMessage `json:"d"`
		}
		if err := json.Unmarshal(msg, &env); err != nil || env.Type != "call.migrate" {
			continue
		}
		var mig struct {
			Epoch        int    `json:"epoch"`
			TargetMode   string `json:"target_mode"`
			Reason       string `json:"reason"`
			LiveKitToken string `json:"livekit_token"`
		}
		if err := json.Unmarshal(env.Data, &mig); err != nil {
			t.Fatalf("unmarshal call.migrate: %v", err)
		}
		if mig.Reason == "guest_revoked" {
			hostNewToken = mig.LiveKitToken
			hostNewEpoch = mig.Epoch
			break
		}
	}
	if hostNewEpoch <= guestJoin.Epoch || hostNewToken == "" {
		t.Fatalf("expected rotated epoch (>%d) and fresh host token, got epoch=%d token=%q", guestJoin.Epoch, hostNewEpoch, hostNewToken)
	}
	newRoom, _ := decodeLiveKitTokenRoom(t, hostNewToken)
	if newRoom == "" || newRoom == oldRoom {
		t.Fatalf("expected rotated SFU room != %q, got %q", oldRoom, newRoom)
	}
	if code := trySFUConnect(hostNewToken); code != http.StatusOK {
		t.Fatalf("host could not connect to rotated SFU room %q: status %d", newRoom, code)
	}

	// Call state keeps host at the rotated epoch and excludes guest.
	stateRec := doBearerJSON(t, srv, http.MethodGet, "/api/v1/rooms/"+putResp.RoomID+"/calls/state", hostTok, nil, nil)
	if stateRec.Code != http.StatusOK || strings.Contains(stateRec.Body.String(), knocked.GuestID) || !strings.Contains(stateRec.Body.String(), host.ID) {
		t.Fatalf("unexpected call state after rotation: %d %s", stateRec.Code, stateRec.Body.String())
	}
	if pending, err := st.Chat().PendingCallEvictions(ctx, store.DefaultTenantID, "", 10); err != nil || len(pending) != 0 {
		t.Fatalf("expected empty pending_call_evictions after confirmed room retirement, got %+v err=%v", pending, err)
	}
}

// Disabling guests on a meeting room that had an unused guest link must still rotate and
// migrate surviving internal members before retiring the queued LiveKit room, and must
// preserve explicit retry state if creating the replacement room fails.
func TestMeetingGuestSwitchDisableProtectsMembersAndRetriesReplacementSetup(t *testing.T) {
	t.Parallel()

	t.Run("unused_guest_link_rotates_and_migrates_members", func(t *testing.T) {
		t.Parallel()
		ctx := context.Background()

		var mu sync.Mutex
		var ops []string
		lk := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			switch {
			case strings.HasSuffix(r.URL.Path, "/CreateRoom"):
				var in struct {
					Name string `json:"name"`
				}
				_ = json.NewDecoder(r.Body).Decode(&in)
				mu.Lock()
				ops = append(ops, "create:"+in.Name)
				mu.Unlock()
				_, _ = w.Write([]byte(`{}`))
			case strings.HasSuffix(r.URL.Path, "/DeleteRoom"):
				var in struct {
					Room string `json:"room"`
				}
				_ = json.NewDecoder(r.Body).Decode(&in)
				mu.Lock()
				ops = append(ops, "delete:"+in.Room)
				mu.Unlock()
				_, _ = w.Write([]byte(`{}`))
			default:
				_, _ = w.Write([]byte(`{}`))
			}
		}))
		defer lk.Close()

		srv, st, _ := setupTestServer(t, withKyCalendar, func(c *config.Config) {
			c.RTC.LiveKitURL = lk.URL
			c.RTC.LiveKitAPIKey = "testkey"
			c.RTC.LiveKitAPISecret = "testsecret1234567890"
		})
		startChatBus(t, srv)
		defer srv.CloseChat()

		ts := httptest.NewServer(srv)
		defer ts.Close()

		_, adminTok := createChatTestUser(t, st, "u_unused_admin", "unusedadmin", "admin")
		host, hostTok := createChatTestUser(t, st, "u_unused_host", "unusedhost", "user")
		host.SSOProvider, host.SSOSubject = "kyidentity", "sub-unused-host"
		if err := st.Users().UpdateUser(ctx, host); err != nil {
			t.Fatal(err)
		}

		if rec := setMeetingGuestsSFUPolicy(t, srv, adminTok, "", true, true); rec.Code != http.StatusOK {
			t.Fatalf("enable guests = %d %s", rec.Code, rec.Body.String())
		}

		// Create a meeting with an unused guest link (no guest ever knocks or joins).
		putRec := calSigned(srv, testMultiTenantHMAC, http.MethodPut, "/api/meetings/unused-mtg-1",
			putMeetingGuestsPayload("sub-unused-host", "", []map[string]string{{"key": "ext-unused-00001"}}))
		if putRec.Code != http.StatusOK {
			t.Fatalf("PUT meeting = %d %s", putRec.Code, putRec.Body.String())
		}
		var putResp struct {
			RoomID string `json:"room_id"`
		}
		_ = json.Unmarshal(putRec.Body.Bytes(), &putResp)

		wsCtx, wsCancel := context.WithTimeout(ctx, 5*time.Second)
		defer wsCancel()
		hostHeaders := http.Header{}
		hostHeaders.Set("Authorization", "Bearer "+hostTok)
		hostWS, _, err := websocket.Dial(wsCtx, "ws"+strings.TrimPrefix(ts.URL, "http")+"/api/v1/ws", &websocket.DialOptions{HTTPHeader: hostHeaders})
		if err != nil {
			t.Fatalf("host ws dial: %v", err)
		}
		defer hostWS.CloseNow()
		if _, _, err := hostWS.Read(wsCtx); err != nil {
			t.Fatalf("host ws hello: %v", err)
		}

		// Only the host joins the SFU call (protect_ip=true forces SFU without any guest).
		joinRec := doBearerJSON(t, srv, http.MethodPost, "/api/v1/rooms/"+putResp.RoomID+"/calls/join", hostTok, map[string]any{"direct_rules": 1, "audio": true, "protect_ip": true}, nil)
		if joinRec.Code != http.StatusOK {
			t.Fatalf("host join = %d %s", joinRec.Code, joinRec.Body.String())
		}
		var hostJoin struct {
			Epoch        int    `json:"epoch"`
			LiveKitToken string `json:"livekit_token"`
		}
		_ = json.Unmarshal(joinRec.Body.Bytes(), &hostJoin)
		oldRoom, _ := decodeLiveKitTokenRoom(t, hostJoin.LiveKitToken)

		if rec := setMeetingGuestsSFUPolicy(t, srv, adminTok, "", true, false); rec.Code != http.StatusOK {
			t.Fatalf("disable guests = %d %s", rec.Code, rec.Body.String())
		}

		// Host must receive call.migrate to a rotated room before oldRoom is deleted.
		readCtx, readCancel := context.WithTimeout(ctx, 3*time.Second)
		defer readCancel()
		var migratedRoom string
		for {
			_, msg, err := hostWS.Read(readCtx)
			if err != nil {
				t.Fatalf("host did not receive call.migrate: %v", err)
			}
			var env struct {
				Type string          `json:"t"`
				Data json.RawMessage `json:"d"`
			}
			if err := json.Unmarshal(msg, &env); err != nil || env.Type != "call.migrate" {
				continue
			}
			var mig struct {
				Epoch        int    `json:"epoch"`
				Reason       string `json:"reason"`
				LiveKitToken string `json:"livekit_token"`
			}
			_ = json.Unmarshal(env.Data, &mig)
			if mig.Reason == "guest_revoked" {
				migratedRoom, _ = decodeLiveKitTokenRoom(t, mig.LiveKitToken)
				break
			}
		}
		if migratedRoom == "" || migratedRoom == oldRoom {
			t.Fatalf("expected host migration to rotated room != %q, got %q", oldRoom, migratedRoom)
		}
		mu.Lock()
		gotOps := append([]string(nil), ops...)
		mu.Unlock()
		createIdx, deleteIdx := -1, -1
		for i, op := range gotOps {
			if op == "create:"+migratedRoom {
				createIdx = i
			}
			if op == "delete:"+oldRoom {
				deleteIdx = i
			}
		}
		if createIdx < 0 || deleteIdx < 0 || createIdx > deleteIdx {
			t.Fatalf("expected create:%s before delete:%s, got %+v", migratedRoom, oldRoom, gotOps)
		}
	})

	t.Run("failed_replacement_retires_old_room_before_retry", func(t *testing.T) {
		t.Parallel()
		ctx := context.Background()

		var mu sync.Mutex
		failCreateRoom := false
		rooms := make(map[string]map[string]bool)
		lk := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			switch {
			case strings.HasSuffix(r.URL.Path, "/CreateRoom"):
				var in struct {
					Name string `json:"name"`
				}
				_ = json.NewDecoder(r.Body).Decode(&in)
				mu.Lock()
				fail := failCreateRoom
				if !fail && rooms[in.Name] == nil {
					rooms[in.Name] = make(map[string]bool)
				}
				mu.Unlock()
				if fail {
					w.WriteHeader(http.StatusServiceUnavailable)
					return
				}
				_, _ = w.Write([]byte(`{}`))
			case strings.HasSuffix(r.URL.Path, "/DeleteRoom"):
				var in struct {
					Room string `json:"room"`
				}
				_ = json.NewDecoder(r.Body).Decode(&in)
				mu.Lock()
				_, live := rooms[in.Room]
				delete(rooms, in.Room)
				mu.Unlock()
				if !live {
					w.WriteHeader(http.StatusNotFound)
					_, _ = w.Write([]byte(`{"code":"not_found"}`))
					return
				}
				_, _ = w.Write([]byte(`{}`))
			default:
				_, _ = w.Write([]byte(`{}`))
			}
		}))
		defer lk.Close()

		srv, st, _ := setupTestServer(t, withKyCalendar, func(c *config.Config) {
			c.RTC.LiveKitURL = lk.URL
			c.RTC.LiveKitAPIKey = "testkey"
			c.RTC.LiveKitAPISecret = "testsecret1234567890"
		})
		startChatBus(t, srv)
		defer srv.CloseChat()

		ts := httptest.NewServer(srv)
		defer ts.Close()

		_, adminTok := createChatTestUser(t, st, "u_cr_admin", "cradmin", "admin")
		host, hostTok := createChatTestUser(t, st, "u_cr_host", "crhost", "user")
		host.SSOProvider, host.SSOSubject = "kyidentity", "sub-cr-host"
		if err := st.Users().UpdateUser(ctx, host); err != nil {
			t.Fatal(err)
		}

		if rec := setMeetingGuestsSFUPolicy(t, srv, adminTok, "", true, true); rec.Code != http.StatusOK {
			t.Fatalf("enable guests = %d %s", rec.Code, rec.Body.String())
		}
		putRec := calSigned(srv, testMultiTenantHMAC, http.MethodPut, "/api/meetings/cr-mtg-1",
			putMeetingGuestsPayload("sub-cr-host", "", []map[string]string{{"key": "ext-cr-00000001"}}))
		if putRec.Code != http.StatusOK {
			t.Fatalf("PUT meeting = %d %s", putRec.Code, putRec.Body.String())
		}
		var putResp struct {
			RoomID    string            `json:"room_id"`
			GuestURLs map[string]string `json:"guest_urls"`
		}
		_ = json.Unmarshal(putRec.Body.Bytes(), &putResp)
		_, calTok, _ := strings.Cut(putResp.GuestURLs["ext-cr-00000001"], "/meet/")

		wsCtx, wsCancel := context.WithTimeout(ctx, 5*time.Second)
		defer wsCancel()
		hostHeaders := http.Header{}
		hostHeaders.Set("Authorization", "Bearer "+hostTok)
		hostWS, _, err := websocket.Dial(wsCtx, "ws"+strings.TrimPrefix(ts.URL, "http")+"/api/v1/ws", &websocket.DialOptions{HTTPHeader: hostHeaders})
		if err != nil {
			t.Fatalf("host ws dial: %v", err)
		}
		defer hostWS.CloseNow()
		if _, _, err := hostWS.Read(wsCtx); err != nil {
			t.Fatalf("host ws hello: %v", err)
		}

		knockRec := goldenWithCookie(srv, http.MethodPost, "/api/meet/"+calTok+"/knock", nil, `{"display_name":"Retry Guest"}`)
		var knocked struct {
			GuestID string `json:"guest_id"`
		}
		_ = json.Unmarshal(knockRec.Body.Bytes(), &knocked)
		var guestCookie *http.Cookie
		for _, c := range knockRec.Result().Cookies() {
			if c.Name == "ky_guest_session" {
				guestCookie = c
			}
		}
		if rec := doBearerJSON(t, srv, http.MethodPost, "/api/v1/rooms/"+putResp.RoomID+"/lobby/"+knocked.GuestID+"/admit", hostTok, nil, nil); rec.Code != http.StatusOK {
			t.Fatalf("admit = %d %s", rec.Code, rec.Body.String())
		}
		hostJoinRec := doBearerJSON(t, srv, http.MethodPost, "/api/v1/rooms/"+putResp.RoomID+"/calls/join", hostTok, map[string]any{"direct_rules": 1, "audio": true, "protect_ip": true}, nil)
		if hostJoinRec.Code != http.StatusOK {
			t.Fatalf("host join = %d %s", hostJoinRec.Code, hostJoinRec.Body.String())
		}
		guestJoinRec := goldenWithCookie(srv, http.MethodPost, "/api/meet/"+calTok+"/call/join", guestCookie, `{"direct_rules":1,"audio":true}`)
		if guestJoinRec.Code != http.StatusOK {
			t.Fatalf("guest join = %d %s", guestJoinRec.Code, guestJoinRec.Body.String())
		}
		connect := func(rec *httptest.ResponseRecorder) string {
			t.Helper()
			var join struct {
				LiveKitToken string `json:"livekit_token"`
			}
			if err := json.Unmarshal(rec.Body.Bytes(), &join); err != nil {
				t.Fatal(err)
			}
			room, peer := decodeLiveKitTokenRoom(t, join.LiveKitToken)
			mu.Lock()
			defer mu.Unlock()
			if rooms[room] == nil || peer == "" {
				t.Fatal("join must target a live room and identify a participant")
			}
			rooms[room][peer] = true
			return room
		}
		oldRoom := connect(hostJoinRec)
		if connect(guestJoinRec) != oldRoom {
			t.Fatal("guest did not join the host's room")
		}
		mu.Lock()
		if len(rooms[oldRoom]) != 2 {
			mu.Unlock()
			t.Fatal("expected two connected participants before disable")
		}
		failCreateRoom = true
		mu.Unlock()

		off1 := setMeetingGuestsSFUPolicy(t, srv, adminTok, "", true, false)
		if off1.Code != http.StatusServiceUnavailable {
			t.Fatalf("disable with failing replacement CreateRoom = %d %s, want 503", off1.Code, off1.Body.String())
		}
		mu.Lock()
		remaining := len(rooms[oldRoom])
		mu.Unlock()
		if remaining != 0 {
			t.Fatalf("old room still has %d connected participants at 503", remaining)
		}
		pending, err := st.Chat().PendingCallEvictions(ctx, store.DefaultTenantID, "", 10)
		if err != nil || len(pending) != 1 || pending[0].LiveKitRoom != oldRoom {
			t.Fatalf("expected durable retirement of %q, got %+v err=%v", oldRoom, pending, err)
		}
		replacement, err := st.Chat().GetActiveCallSession(ctx, store.DefaultTenantID, putResp.RoomID)
		if err != nil || replacement.LiveKitRoom == "" || replacement.LiveKitRoom == oldRoom {
			t.Fatalf("expected a persisted replacement room, got %+v err=%v", replacement, err)
		}
		// Re-enabling while replacement setup is still failing must stay refused (503).
		if reOn := setMeetingGuestsSFUPolicy(t, srv, adminTok, "", true, true); reOn.Code != http.StatusServiceUnavailable {
			t.Fatalf("re-enable while replacement CreateRoom failing = %d %s, want 503", reOn.Code, reOn.Body.String())
		}

		// Recover CreateRoom and retry disable: the host moves to the persisted replacement.
		mu.Lock()
		failCreateRoom = false
		mu.Unlock()

		off2 := setMeetingGuestsSFUPolicy(t, srv, adminTok, "", true, false)
		if off2.Code != http.StatusOK {
			t.Fatalf("retry disable after CreateRoom recovery = %d %s, want 200", off2.Code, off2.Body.String())
		}

		readCtx, readCancel := context.WithTimeout(ctx, 3*time.Second)
		defer readCancel()
		var hostNewRoom string
		for {
			_, msg, err := hostWS.Read(readCtx)
			if err != nil {
				t.Fatalf("host did not receive call.migrate after CreateRoom retry: %v", err)
			}
			var env struct {
				Type string          `json:"t"`
				Data json.RawMessage `json:"d"`
			}
			if err := json.Unmarshal(msg, &env); err != nil || env.Type != "call.migrate" {
				continue
			}
			var mig struct {
				Reason       string `json:"reason"`
				LiveKitToken string `json:"livekit_token"`
			}
			_ = json.Unmarshal(env.Data, &mig)
			if mig.Reason == "guest_revoked" {
				hostNewRoom, _ = decodeLiveKitTokenRoom(t, mig.LiveKitToken)
				break
			}
		}
		mu.Lock()
		_, live := rooms[hostNewRoom]
		mu.Unlock()
		if !live || hostNewRoom != replacement.LiveKitRoom {
			t.Fatalf("expected migration to live replacement %q, got %q (live=%v)", replacement.LiveKitRoom, hostNewRoom, live)
		}
		if pending, err := st.Chat().PendingCallEvictions(ctx, store.DefaultTenantID, "", 10); err != nil || len(pending) != 0 {
			t.Fatalf("expected empty pending_call_evictions after retry, got %+v err=%v", pending, err)
		}
	})

	t.Run("hosted_member_only_meeting_with_unused_guest_link_keeps_sfu_room", func(t *testing.T) {
		t.Parallel()
		ctx := context.Background()

		var mu sync.Mutex
		var deleted []string
		lk := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if strings.HasSuffix(r.URL.Path, "/DeleteRoom") {
				var in struct {
					Room string `json:"room"`
				}
				_ = json.NewDecoder(r.Body).Decode(&in)
				mu.Lock()
				deleted = append(deleted, in.Room)
				mu.Unlock()
			}
			_, _ = w.Write([]byte(`{}`))
		}))
		defer lk.Close()

		a, b, st, _ := newReplicas(t, withKyCalendar, func(c *config.Config) {
			c.RTC.LiveKitURL = lk.URL
			c.RTC.LiveKitAPIKey = "testkey"
			c.RTC.LiveKitAPISecret = "testsecret1234567890"
		})
		_, staffTok := createOrgUser(t, st, "usr_hm_staff", "hmstaff", "admin", testStaffOrg)
		hostA, tokA := createOrgUser(t, st, "usr_hm_a", "hma", "user", replicaOrgA)

		if rec := setMeetingGuestsSFUPolicy(t, a, staffTok, replicaOrgA, true, true); rec.Code != http.StatusOK {
			t.Fatalf("enable org A = %d %s", rec.Code, rec.Body.String())
		}
		ma := putMeeting(t, a, "hosted-unused-1", replicaOrgA, hostA.SSOSubject)
		// Only the member joins the hosted SFU call; the guest link is unused.
		if rec := doBearerJSON(t, a, http.MethodPost, "/api/v1/rooms/"+ma.roomID+"/calls/join", tokA, map[string]any{"direct_rules": 1, "audio": true, "protect_ip": true}, nil); rec.Code != http.StatusOK {
			t.Fatalf("host join = %d %s", rec.Code, rec.Body.String())
		}
		if rec := setMeetingGuestsSFUPolicy(t, b, staffTok, replicaOrgA, true, false); rec.Code != http.StatusOK {
			t.Fatalf("disable org A = %d %s", rec.Code, rec.Body.String())
		}
		mu.Lock()
		gotDeleted := append([]string(nil), deleted...)
		mu.Unlock()
		if len(gotDeleted) != 0 {
			t.Fatalf("hosted member-only SFU call unexpectedly deleted when guest link was unused: %+v", gotDeleted)
		}
		stateRec := doBearerJSON(t, a, http.MethodGet, "/api/v1/rooms/"+ma.roomID+"/calls/state", tokA, nil, nil)
		if stateRec.Code != http.StatusOK || !strings.Contains(stateRec.Body.String(), hostA.ID) {
			t.Fatalf("hosted member dropped from call: %d %s", stateRec.Code, stateRec.Body.String())
		}
		if pending, err := st.Chat().PendingCallEvictions(ctx, replicaOrgA, "", 10); err != nil || len(pending) != 0 {
			t.Fatalf("unexpected pending evictions for hosted member-only call: %+v err=%v", pending, err)
		}
	})
}

type policyHookStore struct {
	store.Store
	beforeEnable func(tenantID string)
}

func (s *policyHookStore) Chat() store.ChatStore {
	return &policyHookChatStore{
		ChatStore:    s.Store.Chat(),
		beforeEnable: s.beforeEnable,
	}
}

type policyHookChatStore struct {
	store.ChatStore
	beforeEnable func(tenantID string)
}

func (c *policyHookChatStore) UpdateTenantPolicy(ctx context.Context, tenantID, policy string, maxVideo, maxAudio int, guestForceSFU bool, allowMeetingGuests *bool) (*store.Tenant, []string, error) {
	if allowMeetingGuests != nil && *allowMeetingGuests && c.beforeEnable != nil {
		c.beforeEnable(tenantID)
	}
	return c.ChatStore.UpdateTenantPolicy(ctx, tenantID, policy, maxVideo, maxAudio, guestForceSFU, allowMeetingGuests)
}

// Re-enabling meeting guests must check pending_call_evictions inside the same
// row-locked transaction that sets allow_meeting_guests=true, so a concurrent
// disable that commits a durable eviction (and fails LiveKit cleanup) between
// DrainPendingGuestCleanup and UpdateTenantPolicy cannot be overwritten.
func TestMeetingGuestSwitchConcurrentDisableBlocksReenable(t *testing.T) {
	t.Parallel()

	t.Run("single_tenant", func(t *testing.T) {
		t.Parallel()
		ctx := context.Background()

		var lkMu sync.Mutex
		failDelete := true
		lk := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if strings.HasSuffix(r.URL.Path, "/DeleteRoom") {
				lkMu.Lock()
				fail := failDelete
				lkMu.Unlock()
				if fail {
					w.WriteHeader(http.StatusServiceUnavailable)
					return
				}
			}
			_, _ = w.Write([]byte(`{}`))
		}))
		defer lk.Close()

		var hookMu sync.Mutex
		var hook func(string)
		cfg := newTestConfig(t, testdb.Config(t))
		withKyCalendar(cfg)
		cfg.RTC.LiveKitURL = lk.URL
		cfg.RTC.LiveKitAPIKey = "testkey"
		cfg.RTC.LiveKitAPISecret = "testsecret1234567890"
		base := openTestStore(t, cfg.Database)
		wrapped := &policyHookStore{
			Store: base,
			beforeEnable: func(tenantID string) {
				hookMu.Lock()
				fn := hook
				hookMu.Unlock()
				if fn != nil {
					fn(tenantID)
				}
			},
		}
		srv := api.NewServer(cfg, wrapped)
		startChatBus(t, srv)
		defer srv.CloseChat()

		_, adminTok := createChatTestUser(t, base, "u_race_re_admin", "racereadmin", "admin")
		host, hostTok := createChatTestUser(t, base, "u_race_re_host", "racerehost", "user")
		host.SSOProvider, host.SSOSubject = "kyidentity", "sub-race-re-host"
		if err := base.Users().UpdateUser(ctx, host); err != nil {
			t.Fatal(err)
		}

		if rec := setMeetingGuestsSFUPolicy(t, srv, adminTok, "", true, true); rec.Code != http.StatusOK {
			t.Fatalf("enable guests = %d %s", rec.Code, rec.Body.String())
		}
		putRec := calSigned(srv, testMultiTenantHMAC, http.MethodPut, "/api/meetings/race-re-mtg-1",
			putMeetingGuestsPayload("sub-race-re-host", "", []map[string]string{{"key": "ext-racere-00000001"}}))
		if putRec.Code != http.StatusOK {
			t.Fatalf("PUT meeting = %d %s", putRec.Code, putRec.Body.String())
		}
		var putResp struct {
			RoomID    string            `json:"room_id"`
			GuestURLs map[string]string `json:"guest_urls"`
		}
		_ = json.Unmarshal(putRec.Body.Bytes(), &putResp)
		_, calTok, ok := strings.Cut(putResp.GuestURLs["ext-racere-00000001"], "/meet/")
		if !ok || calTok == "" {
			t.Fatalf("missing guest token: %s", putRec.Body.String())
		}
		knockRec := goldenWithCookie(srv, http.MethodPost, "/api/meet/"+calTok+"/knock", nil, `{"display_name":"Race Guest"}`)
		if knockRec.Code != http.StatusOK {
			t.Fatalf("knock = %d %s", knockRec.Code, knockRec.Body.String())
		}
		var knocked struct {
			GuestID string `json:"guest_id"`
		}
		_ = json.Unmarshal(knockRec.Body.Bytes(), &knocked)
		var guestCookie *http.Cookie
		for _, c := range knockRec.Result().Cookies() {
			if c.Name == "ky_guest_session" {
				guestCookie = c
			}
		}
		if guestCookie == nil {
			t.Fatal("missing ky_guest_session cookie")
		}
		if rec := doBearerJSON(t, srv, http.MethodPost, "/api/v1/rooms/"+putResp.RoomID+"/lobby/"+knocked.GuestID+"/admit", hostTok, nil, nil); rec.Code != http.StatusOK {
			t.Fatalf("admit = %d %s", rec.Code, rec.Body.String())
		}
		if rec := doBearerJSON(t, srv, http.MethodPost, "/api/v1/rooms/"+putResp.RoomID+"/calls/join", hostTok, map[string]any{"direct_rules": 1, "audio": true}, nil); rec.Code != http.StatusOK {
			t.Fatalf("host join = %d %s", rec.Code, rec.Body.String())
		}
		guestJoinRec := goldenWithCookie(srv, http.MethodPost, "/api/meet/"+calTok+"/call/join", guestCookie, `{"direct_rules":1,"audio":true}`)
		if guestJoinRec.Code != http.StatusOK {
			t.Fatalf("guest join = %d %s", guestJoinRec.Code, guestJoinRec.Body.String())
		}

		// Pause an enabling request right after DrainPendingGuestCleanup returned nil
		// and before UpdateTenantPolicy takes the tenant row lock.
		enablePaused := make(chan struct{})
		releaseEnable := make(chan struct{})
		hookMu.Lock()
		hook = func(string) {
			close(enablePaused)
			<-releaseEnable
		}
		hookMu.Unlock()

		enableDone := make(chan *httptest.ResponseRecorder, 1)
		go func() {
			enableDone <- setMeetingGuestsSFUPolicy(t, srv, adminTok, "", true, true)
		}()

		select {
		case <-enablePaused:
		case <-time.After(5 * time.Second):
			t.Fatal("timed out waiting for re-enable to reach UpdateTenantPolicy")
		}

		// Clear hook before running the concurrent disable, which commits durable
		// pending_call_evictions and fails LiveKit DeleteRoom (503).
		hookMu.Lock()
		hook = nil
		hookMu.Unlock()

		offRec := setMeetingGuestsSFUPolicy(t, srv, adminTok, "", true, false)
		if offRec.Code != http.StatusServiceUnavailable {
			close(releaseEnable)
			t.Fatalf("concurrent disable with failing LiveKit = %d %s, want 503", offRec.Code, offRec.Body.String())
		}

		close(releaseEnable)
		enableRec := <-enableDone
		if enableRec.Code != http.StatusServiceUnavailable {
			t.Fatalf("raced re-enable while eviction pending = %d %s, want 503", enableRec.Code, enableRec.Body.String())
		}
		if enableRec.Header().Get("Retry-After") == "" {
			t.Fatalf("expected Retry-After header on refused re-enable")
		}

		if tenant, err := base.Chat().GetTenant(ctx, store.DefaultTenantID); err != nil || tenant.AllowMeetingGuests {
			t.Fatalf("allow_meeting_guests flipped back on while eviction pending: tenant=%+v err=%v", tenant, err)
		}
		if pending, err := base.Chat().PendingCallEvictions(ctx, store.DefaultTenantID, "", 10); err != nil || len(pending) != 1 {
			t.Fatalf("expected 1 pending eviction retained, got %+v err=%v", pending, err)
		}

		// Once LiveKit recovers, a retried re-enable drains cleanup and succeeds.
		lkMu.Lock()
		failDelete = false
		lkMu.Unlock()
		if rec := setMeetingGuestsSFUPolicy(t, srv, adminTok, "", true, true); rec.Code != http.StatusOK {
			t.Fatalf("re-enable after LiveKit recovery = %d %s, want 200", rec.Code, rec.Body.String())
		}
		if tenant, err := base.Chat().GetTenant(ctx, store.DefaultTenantID); err != nil || !tenant.AllowMeetingGuests {
			t.Fatalf("expected allow_meeting_guests=true after recovery, got %+v err=%v", tenant, err)
		}
		if pending, err := base.Chat().PendingCallEvictions(ctx, store.DefaultTenantID, "", 10); err != nil || len(pending) != 0 {
			t.Fatalf("expected pending evictions drained after recovery, got %+v err=%v", pending, err)
		}
	})

	t.Run("multi_tenant", func(t *testing.T) {
		t.Parallel()
		ctx := context.Background()

		var lkMu sync.Mutex
		failDelete := true
		lk := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if strings.HasSuffix(r.URL.Path, "/DeleteRoom") {
				lkMu.Lock()
				fail := failDelete
				lkMu.Unlock()
				if fail {
					w.WriteHeader(http.StatusServiceUnavailable)
					return
				}
			}
			_, _ = w.Write([]byte(`{}`))
		}))
		defer lk.Close()

		var hookMu sync.Mutex
		var hook func(string)
		a, b, st, _ := newReplicasWithStore(t, func(base store.Store) store.Store {
			return &policyHookStore{
				Store: base,
				beforeEnable: func(tenantID string) {
					hookMu.Lock()
					fn := hook
					hookMu.Unlock()
					if fn != nil {
						fn(tenantID)
					}
				},
			}
		}, withKyCalendar, func(c *config.Config) {
			c.RTC.LiveKitURL = lk.URL
			c.RTC.LiveKitAPIKey = "testkey"
			c.RTC.LiveKitAPISecret = "testsecret1234567890"
		})

		_, staffTok := createOrgUser(t, st, "usr_mre_staff", "mrestaff", "admin", testStaffOrg)
		hostA, tokA := createOrgUser(t, st, "usr_mre_a", "mrea", "user", replicaOrgA)

		if rec := setMeetingGuestsSFUPolicy(t, a, staffTok, replicaOrgA, true, true); rec.Code != http.StatusOK {
			t.Fatalf("enable org A = %d %s", rec.Code, rec.Body.String())
		}
		ma := putMeeting(t, a, "multi-race-re-1", replicaOrgA, hostA.SSOSubject)
		gidA, secretA := guestKnock(t, a, ma.token)
		if rec := doBearerJSON(t, a, http.MethodPost, "/api/v1/rooms/"+ma.roomID+"/lobby/"+gidA+"/admit", tokA, nil, nil); rec.Code != http.StatusOK {
			t.Fatalf("admit org A guest = %d %s", rec.Code, rec.Body.String())
		}
		if rec := doBearerJSON(t, a, http.MethodPost, "/api/v1/rooms/"+ma.roomID+"/calls/join", tokA, map[string]any{"direct_rules": 1, "audio": true}, nil); rec.Code != http.StatusOK {
			t.Fatalf("host join = %d %s", rec.Code, rec.Body.String())
		}
		guestCookie := &http.Cookie{Name: "ky_guest_session", Value: secretA}
		if rec := goldenWithCookie(a, http.MethodPost, "/api/v1/rooms/"+ma.roomID+"/calls/guest/"+ma.token+"/join", guestCookie, `{"direct_rules":1,"audio":true}`); rec.Code != http.StatusOK {
			t.Fatalf("guest join = %d %s", rec.Code, rec.Body.String())
		}

		enablePaused := make(chan struct{})
		releaseEnable := make(chan struct{})
		hookMu.Lock()
		hook = func(tid string) {
			if tid == replicaOrgA {
				close(enablePaused)
				<-releaseEnable
			}
		}
		hookMu.Unlock()

		enableDone := make(chan *httptest.ResponseRecorder, 1)
		go func() {
			enableDone <- setMeetingGuestsSFUPolicy(t, a, staffTok, replicaOrgA, true, true)
		}()

		select {
		case <-enablePaused:
		case <-time.After(5 * time.Second):
			t.Fatal("timed out waiting for replica A re-enable to reach UpdateTenantPolicy")
		}

		hookMu.Lock()
		hook = nil
		hookMu.Unlock()

		offRec := setMeetingGuestsSFUPolicy(t, b, staffTok, replicaOrgA, true, false)
		if offRec.Code != http.StatusServiceUnavailable {
			close(releaseEnable)
			t.Fatalf("replica B concurrent disable with failing LiveKit = %d %s, want 503", offRec.Code, offRec.Body.String())
		}

		close(releaseEnable)
		enableRec := <-enableDone
		if enableRec.Code != http.StatusServiceUnavailable {
			t.Fatalf("replica A raced re-enable while eviction pending = %d %s, want 503", enableRec.Code, enableRec.Body.String())
		}
		if enableRec.Header().Get("Retry-After") == "" {
			t.Fatalf("expected Retry-After header on refused multi-tenant re-enable")
		}

		if tenant, err := st.Chat().GetTenant(ctx, replicaOrgA); err != nil || tenant.AllowMeetingGuests {
			t.Fatalf("org A allow_meeting_guests flipped back on while eviction pending: tenant=%+v err=%v", tenant, err)
		}
		if pending, err := st.Chat().PendingCallEvictions(ctx, replicaOrgA, "", 10); err != nil || len(pending) != 1 {
			t.Fatalf("expected 1 pending eviction retained for org A, got %+v err=%v", pending, err)
		}

		lkMu.Lock()
		failDelete = false
		lkMu.Unlock()
		if rec := setMeetingGuestsSFUPolicy(t, a, staffTok, replicaOrgA, true, true); rec.Code != http.StatusOK {
			t.Fatalf("replica A re-enable after LiveKit recovery = %d %s, want 200", rec.Code, rec.Body.String())
		}
		if tenant, err := st.Chat().GetTenant(ctx, replicaOrgA); err != nil || !tenant.AllowMeetingGuests {
			t.Fatalf("expected org A allow_meeting_guests=true after recovery, got %+v err=%v", tenant, err)
		}
		if pending, err := st.Chat().PendingCallEvictions(ctx, replicaOrgA, "", 10); err != nil || len(pending) != 0 {
			t.Fatalf("expected org A pending evictions drained after recovery, got %+v err=%v", pending, err)
		}
	})
}

// StartupDrainCallEvictions must synchronously drain every queued SFU call eviction
// across all batches (>200 entries) before the server becomes ready, failing closed
// when LiveKit is unavailable or returns an error.
func TestStartupDrainsMeetingGuestEvictions(t *testing.T) {
	t.Parallel()

	t.Run("single_tenant", func(t *testing.T) {
		t.Parallel()
		ctx := context.Background()

		// Empty queue with no LiveKit configured succeeds immediately.
		noLK, st, cfg := setupTestServer(t)
		defer noLK.CloseChat()
		if err := noLK.StartupDrainCallEvictions(ctx); err != nil {
			t.Fatalf("empty queue without LiveKit: %v", err)
		}

		const totalRooms = 205 // exceeds one 200-entry global batch
		wantRooms := make(map[string]struct{}, totalRooms)
		for i := range totalRooms {
			room := fmt.Sprintf("lk_st_startup_%03d", i)
			wantRooms[room] = struct{}{}
			if err := st.Chat().QueueCallEviction(ctx, store.CallEviction{
				TenantID:    store.DefaultTenantID,
				LiveKitRoom: room,
			}); err != nil {
				t.Fatalf("QueueCallEviction(%s): %v", room, err)
			}
		}

		// Without LiveKit no server can confirm them: startup goes on (with a warning) and every
		// room stays queued for the server that can, as the drains after it report pending.
		if err := noLK.StartupDrainCallEvictions(ctx); err != nil {
			t.Fatalf("pending queue without LiveKit = %v, want startup to go on", err)
		}
		if pending, err := st.Chat().PendingCallEvictions(ctx, "", "", 200); err != nil || len(pending) != 200 {
			t.Fatalf("queue after a start without LiveKit: %d %v", len(pending), err)
		}
		if err := api.CallsForTest(noLK).DrainCleanup(ctx, store.DefaultTenantID, ""); !errors.Is(err, chat.ErrCallRetirementHeld) {
			t.Fatalf("org drain without LiveKit = %v, want ErrCallRetirementHeld", err)
		}

		var mu sync.Mutex
		failDelete := true
		deleted := make(map[string]struct{}, totalRooms)
		lk := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if strings.HasSuffix(r.URL.Path, "/DeleteRoom") {
				var in struct {
					Room string `json:"room"`
				}
				_ = json.NewDecoder(r.Body).Decode(&in)
				mu.Lock()
				fail := failDelete
				if !fail && in.Room != "" {
					deleted[in.Room] = struct{}{}
				}
				mu.Unlock()
				if fail {
					w.WriteHeader(http.StatusServiceUnavailable)
					return
				}
			}
			_, _ = w.Write([]byte(`{}`))
		}))
		defer lk.Close()

		cfg.RTC.LiveKitURL = lk.URL
		cfg.RTC.LiveKitAPIKey = "testkey"
		cfg.RTC.LiveKitAPISecret = "testsecret1234567890"
		srv := api.NewServer(cfg, st)
		defer srv.CloseChat()

		if err := srv.StartupDrainCallEvictions(ctx); err == nil {
			t.Fatal("expected StartupDrainCallEvictions to fail while LiveKit returns 503")
		}
		if pending, err := st.Chat().PendingCallEvictions(ctx, "", "", 200); err != nil || len(pending) != 200 {
			t.Fatalf("expected queued evictions retained after 503, got len=%d err=%v", len(pending), err)
		}

		mu.Lock()
		failDelete = false
		mu.Unlock()
		if err := srv.StartupDrainCallEvictions(ctx); err != nil {
			t.Fatalf("StartupDrainCallEvictions with healthy LiveKit: %v", err)
		}
		if pending, err := st.Chat().PendingCallEvictions(ctx, "", "", 200); err != nil || len(pending) != 0 {
			t.Fatalf("expected all queued evictions cleared, got len=%d err=%v", len(pending), err)
		}
		mu.Lock()
		gotCount := len(deleted)
		for room := range wantRooms {
			if _, ok := deleted[room]; !ok {
				mu.Unlock()
				t.Fatalf("room %q was not deleted before StartupDrainCallEvictions returned", room)
			}
		}
		mu.Unlock()
		if gotCount != totalRooms {
			t.Fatalf("deleted room count = %d, want %d", gotCount, totalRooms)
		}
	})

	t.Run("multi_tenant", func(t *testing.T) {
		t.Parallel()
		ctx := context.Background()

		var mu sync.Mutex
		failDelete := true
		deleted := make(map[string]struct{})
		lk := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if strings.HasSuffix(r.URL.Path, "/DeleteRoom") {
				var in struct {
					Room string `json:"room"`
				}
				_ = json.NewDecoder(r.Body).Decode(&in)
				mu.Lock()
				fail := failDelete
				if !fail && in.Room != "" {
					deleted[in.Room] = struct{}{}
				}
				mu.Unlock()
				if fail {
					w.WriteHeader(http.StatusServiceUnavailable)
					return
				}
			}
			_, _ = w.Write([]byte(`{}`))
		}))
		defer lk.Close()

		a, _, st, _ := newReplicas(t, func(c *config.Config) {
			c.RTC.LiveKitURL = lk.URL
			c.RTC.LiveKitAPIKey = "testkey"
			c.RTC.LiveKitAPISecret = "testsecret1234567890"
		})
		for _, org := range []string{replicaOrgA, replicaOrgB} {
			if _, err := st.Chat().EnsureTenant(ctx, org); err != nil {
				t.Fatalf("EnsureTenant(%s): %v", org, err)
			}
		}

		const totalRooms = 205
		wantRooms := make(map[string]struct{}, totalRooms)
		for i := range totalRooms {
			org := replicaOrgA
			if i%2 == 1 {
				org = replicaOrgB
			}
			room := fmt.Sprintf("lk_mt_startup_%03d", i)
			wantRooms[room] = struct{}{}
			if err := st.Chat().QueueCallEviction(ctx, store.CallEviction{
				TenantID:    org,
				LiveKitRoom: room,
				PeerID:      fmt.Sprintf("peer_%03d", i),
				UserID:      fmt.Sprintf("guest_%03d", i),
			}); err != nil {
				t.Fatalf("QueueCallEviction(%s): %v", room, err)
			}
		}

		if err := a.StartupDrainCallEvictions(ctx); err == nil {
			t.Fatal("expected multi-tenant StartupDrainCallEvictions to fail while LiveKit returns 503")
		}

		mu.Lock()
		failDelete = false
		mu.Unlock()
		if err := a.StartupDrainCallEvictions(ctx); err != nil {
			t.Fatalf("multi-tenant StartupDrainCallEvictions with healthy LiveKit: %v", err)
		}
		if pending, err := st.Chat().PendingCallEvictions(ctx, "", "", 200); err != nil || len(pending) != 0 {
			t.Fatalf("expected all multi-tenant queued evictions cleared, got len=%d err=%v", len(pending), err)
		}
		mu.Lock()
		gotCount := len(deleted)
		for room := range wantRooms {
			if _, ok := deleted[room]; !ok {
				mu.Unlock()
				t.Fatalf("multi-tenant room %q was not deleted before StartupDrainCallEvictions returned", room)
			}
		}
		mu.Unlock()
		if gotCount != totalRooms {
			t.Fatalf("multi-tenant deleted room count = %d, want %d", gotCount, totalRooms)
		}
	})
}
