package api_test

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/Busnes-app/ky-primitives/syncauth"
	"github.com/Busnes-app/ky_server_base/internal/api"
	"github.com/Busnes-app/ky_server_base/internal/config"
	"github.com/Busnes-app/ky_server_base/internal/store"
	"github.com/coder/websocket"
)

// H-13: Removing a bot's owner from a room removes the owned bot too and blocks
// the bot token from reading subsequent messages.
func TestAuditH13BotRemovedWithOwner(t *testing.T) {
	t.Parallel()
	srv, st, _ := setupTestServer(t)
	startChatBus(t, srv)
	defer srv.CloseChat()

	alice, _ := createChatTestUser(t, st, "u_h13_alice", "h13alice", "user")
	bob, bobTok := createChatTestUser(t, st, "u_h13_bob", "h13bob", "user")
	botTok := createChatTestBot(t, st, "bot_h13_helper", "agent-h13", alice.ID)

	// Bob creates a channel containing Alice and Alice's bot.
	rec := doBearerJSON(t, srv, http.MethodPost, "/api/v1/rooms", bobTok, map[string]any{
		"kind":       store.RoomKindChannel,
		"name":       "h13-room",
		"member_ids": []string{alice.ID, "bot_h13_helper"},
	}, nil)
	if rec.Code != http.StatusCreated {
		t.Fatalf("create room = %d: %s", rec.Code, rec.Body.String())
	}
	var created struct {
		Room store.Room `json:"room"`
	}
	decodeBody(t, rec.Body.Bytes(), &created)
	roomID := created.Room.ID

	// Sanity check: while Alice is a member, her bot can list messages.
	if rec := doBearerJSON(t, srv, http.MethodGet, "/api/v1/rooms/"+roomID+"/messages", botTok, nil, nil); rec.Code != http.StatusOK {
		t.Fatalf("bot list before owner removal = %d: %s", rec.Code, rec.Body.String())
	}

	// Bob removes Alice from the room.
	if rec := doBearerJSON(t, srv, http.MethodDelete, "/api/v1/rooms/"+roomID+"/members/"+alice.ID, bobTok, nil, nil); rec.Code != http.StatusOK {
		t.Fatalf("remove owner = %d: %s", rec.Code, rec.Body.String())
	}

	// Bob posts a message after Alice was removed.
	if rec := doBearerJSON(t, srv, http.MethodPost, "/api/v1/rooms/"+roomID+"/messages", bobTok, map[string]any{
		"body":     testEnvelope("after-owner-removal"),
		"encoding": store.MessageEncodingE2EERoomV1,
	}, nil); rec.Code != http.StatusCreated {
		t.Fatalf("bob send = %d: %s", rec.Code, rec.Body.String())
	}

	// Alice's bot must no longer be able to read the room.
	rec = doBearerJSON(t, srv, http.MethodGet, "/api/v1/rooms/"+roomID+"/messages", botTok, nil, nil)
	if rec.Code == http.StatusOK {
		t.Fatalf("H-13: bot still read messages after owner removal: %d %s", rec.Code, rec.Body.String())
	}
	// Adding Alice's bot back while Alice is not in the room must be refused.
	if rec := doBearerJSON(t, srv, http.MethodPost, "/api/v1/rooms/"+roomID+"/members", bobTok, map[string]any{
		"user_id": "bot_h13_helper",
	}, nil); rec.Code != http.StatusBadRequest {
		t.Fatalf("H-13: add bot without owner in room = %d %s, want 400", rec.Code, rec.Body.String())
	}
	// Bob cannot DM Alice's bot.
	if rec := doBearerJSON(t, srv, http.MethodPost, "/api/v1/rooms", bobTok, map[string]any{
		"kind":       store.RoomKindDM,
		"dm_user_id": "bot_h13_helper",
	}, nil); rec.Code != http.StatusForbidden {
		t.Fatalf("H-13: non-owner DM with bot = %d %s, want 403", rec.Code, rec.Body.String())
	}
	// Seed an old room with a stale grant independently of AddRoomMember.
	stale := &store.Room{Kind: store.RoomKindChannel, CreatedBy: bob.ID}
	if err := st.Chat().CreateRoom(t.Context(), stale, []string{"bot_h13_helper"}); err != nil {
		t.Fatal(err)
	}
	rec = doBearerJSON(t, srv, http.MethodGet, "/api/v1/rooms/"+stale.ID+"/messages", botTok, nil, nil)
	if rec.Code == http.StatusOK {
		t.Fatalf("H-13 defense-in-depth: bot read room without owner membership: %d %s", rec.Code, rec.Body.String())
	}
}

// H-14: Guest-link creation produces distinct keys within 1s (no 500 collision),
// enforces a rate limit, and does not spawn a new room on every channel call.
func TestAuditH14GuestLinkDistinctKeysRateLimitAndNoRoomSpam(t *testing.T) {
	t.Parallel()
	srv, st, _ := setupTestServer(t)
	startChatBus(t, srv)
	defer srv.CloseChat()

	alice, aliceTok := createChatTestUser(t, st, "u_h14_alice", "h14alice", "user")
	allowGuests(t, st, store.DefaultTenantID)

	// 1. Instant meeting: two back-to-back guest-link calls within 1s must succeed with distinct links.
	mRec := doBearerJSON(t, srv, http.MethodPost, "/api/v1/meetings", aliceTok, map[string]any{
		"title": "H14 Instant",
	}, nil)
	if mRec.Code != http.StatusCreated {
		t.Fatalf("create instant meeting = %d: %s", mRec.Code, mRec.Body.String())
	}
	var mResp struct {
		Room     store.Room `json:"room"`
		GuestURL string     `json:"guest_url"`
	}
	decodeBody(t, mRec.Body.Bytes(), &mResp)

	l1 := doBearerJSON(t, srv, http.MethodPost, "/api/v1/rooms/"+mResp.Room.ID+"/meeting/guest-link", aliceTok, nil, nil)
	l2 := doBearerJSON(t, srv, http.MethodPost, "/api/v1/rooms/"+mResp.Room.ID+"/meeting/guest-link", aliceTok, nil, nil)
	if l1.Code != http.StatusCreated || l2.Code != http.StatusCreated {
		t.Fatalf("H-14 collision: back-to-back guest links = (%d, %d): %s / %s", l1.Code, l2.Code, l1.Body.String(), l2.Body.String())
	}
	var g1, g2 struct {
		GuestURL string `json:"guest_url"`
		GuestKey string `json:"guest_key"`
	}
	decodeBody(t, l1.Body.Bytes(), &g1)
	decodeBody(t, l2.Body.Bytes(), &g2)
	if g1.GuestURL == "" || g2.GuestURL == "" || g1.GuestURL == g2.GuestURL {
		t.Fatalf("expected two distinct guest URLs, got %q and %q", g1.GuestURL, g2.GuestURL)
	}

	// 2. Channel guest-link: repeated calls must reuse one guest meeting room and hit rate limit.
	cRec := doBearerJSON(t, srv, http.MethodPost, "/api/v1/rooms", aliceTok, map[string]any{
		"kind": store.RoomKindChannel,
		"name": "h14-channel",
	}, nil)
	if cRec.Code != http.StatusCreated {
		t.Fatalf("create channel = %d: %s", cRec.Code, cRec.Body.String())
	}
	var cResp struct {
		Room store.Room `json:"room"`
	}
	decodeBody(t, cRec.Body.Bytes(), &cResp)

	beforeRooms, err := st.Chat().ListUserRooms(context.Background(), store.DefaultTenantID, alice.ID)
	if err != nil {
		t.Fatal(err)
	}
	hit429 := false
	createdCount := 0
	for range 20 {
		r := doBearerJSON(t, srv, http.MethodPost, "/api/v1/rooms/"+cResp.Room.ID+"/meeting/guest-link", aliceTok, nil, nil)
		switch r.Code {
		case http.StatusCreated:
			createdCount++
		case http.StatusTooManyRequests:
			hit429 = true
		default:
			t.Fatalf("unexpected channel guest-link status %d: %s", r.Code, r.Body.String())
		}
	}
	if !hit429 {
		t.Fatalf("H-14: expected 429 rate limit on channel guest-link burst, got %d created and 0 throttled", createdCount)
	}
	afterRooms, err := st.Chat().ListUserRooms(context.Background(), store.DefaultTenantID, alice.ID)
	if err != nil {
		t.Fatal(err)
	}
	if added := len(afterRooms) - len(beforeRooms); added > 1 {
		t.Fatalf("H-14: channel guest-link spawned %d rooms (want at most 1)", added)
	}
}

// H-16: POST /api/v1/keys/upload must refuse a curve25519 (or ed25519) key already
// registered to another (user, device).
func TestAuditH16DuplicateCurve25519Refused(t *testing.T) {
	t.Parallel()
	srv, st, _ := newMultiTenantTestServer(t)
	org := "00000000-0000-4000-8000-000000000016"
	alice, aliceTok := createOrgUser(t, st, "usr_h16_alice", "h16alice", "user", org)
	bob, bobTok := createOrgUser(t, st, "usr_h16_bob", "h16bob", "user", org)

	aliceDev := newTestDevice(t, alice.ID, "DEV_H16_ALICE")
	rec := doBearerJSON(t, srv, http.MethodPost, "/api/v1/keys/upload", aliceTok, map[string]any{
		"device_id":   aliceDev.id,
		"device_keys": aliceDev.keys(),
	}, nil)
	if rec.Code != http.StatusOK {
		t.Fatalf("alice upload = %d: %s", rec.Code, rec.Body.String())
	}

	// Bob generates his own Ed25519 signing key but reuses Alice's Curve25519 key.
	bobDev := newTestDevice(t, bob.ID, "DEV_H16_BOB")
	bobDev.curve = aliceDev.curve
	rec = doBearerJSON(t, srv, http.MethodPost, "/api/v1/keys/upload", bobTok, map[string]any{
		"device_id":   bobDev.id,
		"device_keys": bobDev.keys(),
	}, nil)
	if rec.Code != http.StatusConflict {
		t.Fatalf("H-16: duplicate curve25519 by another user = %d %s, want 409", rec.Code, rec.Body.String())
	}

	// Same user trying to register a second device with the same curve25519 key is also refused.
	aliceDev2 := newTestDevice(t, alice.ID, "DEV_H16_ALICE_2")
	aliceDev2.curve = aliceDev.curve
	rec = doBearerJSON(t, srv, http.MethodPost, "/api/v1/keys/upload", aliceTok, map[string]any{
		"device_id":   aliceDev2.id,
		"device_keys": aliceDev2.keys(),
	}, nil)
	if rec.Code != http.StatusConflict {
		t.Fatalf("H-16: duplicate curve25519 on second device = %d %s, want 409", rec.Code, rec.Body.String())
	}

	// Identical re-upload of Alice's own device must still succeed.
	rec = doBearerJSON(t, srv, http.MethodPost, "/api/v1/keys/upload", aliceTok, map[string]any{
		"device_id":   aliceDev.id,
		"device_keys": aliceDev.keys(),
	}, nil)
	if rec.Code != http.StatusOK {
		t.Fatalf("identical re-upload = %d: %s", rec.Code, rec.Body.String())
	}
}

// H-23: The staff org cannot be marked deleted via webhook or directory sync, and
// cannot be purged by PurgeDeletedOrgs or PurgeTenantRows.
func TestAuditH23StaffOrgDeleteAndPurgeRefused(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	e := newSyncEnv(t)
	e.cfg.SSO.KyIdentityHMACSecret = testMultiTenantHMAC
	// Re-create server/client with HMAC secret so webhook path runs against the same store.
	srv, st, cfg := newMultiTenantTestServer(t)
	staffID := cfg.Tenancy.StaffOrgID
	if _, err := st.Chat().EnsureTenant(ctx, staffID); err != nil {
		t.Fatal(err)
	}
	if err := st.Chat().ApplyTenantDirectory(ctx, store.TenantDirectoryEntry{
		TenantID: staffID, Revision: 1, Status: store.TenantStatusActive, Enabled: true, Valid: true,
	}); err != nil {
		t.Fatal(err)
	}

	// 1. Signed org.deleted webhook for the staff org must be refused.
	body, _ := json.Marshal(map[string]any{"org_id": staffID, "revision": 2})
	req := httptest.NewRequest(http.MethodPost, "/api/sso/kyidentity/sync", strings.NewReader(string(body)))
	req.Header.Set("Content-Type", "application/json")
	h, err := syncauth.Sign([]byte(testMultiTenantHMAC), time.Now(), "org.deleted", "ev-h23-staff-del", body)
	if err != nil {
		t.Fatal(err)
	}
	h.Apply(req)
	rec := httptest.NewRecorder()
	srv.ServeHTTP(rec, req)
	if rec.Code == http.StatusOK {
		t.Fatalf("H-23: org.deleted webhook for staff org returned 200: %s", rec.Body.String())
	}
	tn, err := st.Chat().GetTenant(ctx, staffID)
	if err != nil {
		t.Fatal(err)
	}
	if tn.Status == store.TenantStatusDeleted {
		t.Fatalf("H-23: staff org marked deleted after webhook")
	}

	// 2. Directory poll listing the staff org as deleted must refuse and keep it active.
	e.dir.list(listedOrg{ID: e.cfg.Tenancy.StaffOrgID, Status: "active", Enabled: true, Revision: 1})
	if err := e.kyid.SyncTenancy(ctx, true, false); err != nil {
		t.Fatalf("initial sync: %v", err)
	}
	e.dir.list(listedOrg{ID: e.cfg.Tenancy.StaffOrgID, Status: "deleted", Enabled: false, Revision: 2})
	if err := e.kyid.SyncTenancy(ctx, false, false); err == nil {
		t.Fatalf("H-23: SyncTenancy accepted deleted status for staff org")
	}
	if got := e.status(t, e.cfg.Tenancy.StaffOrgID); got == store.TenantStatusDeleted {
		t.Fatalf("H-23: staff org became deleted via directory sync")
	}

	// 3. Store-level PurgeTenantRows and Server.PurgeDeletedOrgs must refuse/skip the staff org.
	if err := st.Chat().PurgeTenantRows(ctx, staffID); err == nil {
		t.Fatalf("H-23: PurgeTenantRows did not refuse staff org")
	}
	if err := st.Chat().SetTenantStatus(ctx, staffID, store.TenantStatusDeleted); err != nil {
		t.Fatalf("force deleted status for purge guard test: %v", err)
	}
	if err := srv.PurgeDeletedOrgs(ctx, func() bool { return true }); err != nil {
		t.Fatalf("PurgeDeletedOrgs: %v", err)
	}
	if ids, err := st.Chat().DeletedUnpurgedTenants(ctx); err != nil {
		t.Fatalf("DeletedUnpurgedTenants: %v", err)
	} else {
		for _, id := range ids {
			if id == staffID {
				t.Fatalf("H-23: staff org appeared in DeletedUnpurgedTenants")
			}
		}
	}
}

// H-29: A guest admitted at seq N cannot read messages with seq <= N (both single and multi mode).
func TestAuditH29GuestCannotReadPreAdmissionHistory(t *testing.T) {
	t.Parallel()
	runCase := func(t *testing.T, multi bool) {
		var (
			srv     *httptest.Server
			handler http.Handler
			st      store.Store
			hostTok string
		)
		if multi {
			s, storeInst, _ := newMultiTenantTestServer(t)
			startChatBus(t, s)
			t.Cleanup(s.CloseChat)
			handler, st = s, storeInst
			_, hostTok = createOrgUser(t, st, "usr_h29_m_host", "h29mhost", "user", "00000000-0000-4000-8000-000000000029")
			allowGuests(t, st, "00000000-0000-4000-8000-000000000029")
		} else {
			s, storeInst, _ := setupTestServer(t)
			startChatBus(t, s)
			t.Cleanup(s.CloseChat)
			handler, st = s, storeInst
			_, hostTok = createChatTestUser(t, st, "usr_h29_s_host", "h29shost", "user")
			allowGuests(t, st, store.DefaultTenantID)
		}
		_ = srv

		// Create instant meeting.
		mRec := doBearerJSON(t, handler, http.MethodPost, "/api/v1/meetings", hostTok, map[string]any{
			"title": "H29 Meeting",
		}, nil)
		if mRec.Code != http.StatusCreated {
			t.Fatalf("create meeting = %d: %s", mRec.Code, mRec.Body.String())
		}
		var mResp struct {
			Room     store.Room `json:"room"`
			GuestURL string     `json:"guest_url"`
		}
		decodeBody(t, mRec.Body.Bytes(), &mResp)
		_, token, _ := strings.Cut(mResp.GuestURL, "/meet/")

		// Post message seq=1 BEFORE guest is admitted.
		preEnv := testEnvelope("BEFORE_GUEST_ADMITTED_SECRET")
		if rec := doBearerJSON(t, handler, http.MethodPost, "/api/v1/rooms/"+mResp.Room.ID+"/messages", hostTok, map[string]any{
			"body":     preEnv,
			"encoding": store.MessageEncodingE2EERoomV1,
		}, nil); rec.Code != http.StatusCreated {
			t.Fatalf("post pre-admission msg = %d: %s", rec.Code, rec.Body.String())
		}

		// Guest knocks and is admitted at seq=1.
		knockReq := httptest.NewRequest(http.MethodPost, "/api/meet/"+token+"/knock", strings.NewReader(`{"display_name":"Guest H29"}`))
		knockReq.Header.Set("Content-Type", "application/json")
		knockRec := httptest.NewRecorder()
		handler.ServeHTTP(knockRec, knockReq)
		if knockRec.Code != http.StatusOK {
			t.Fatalf("knock = %d: %s", knockRec.Code, knockRec.Body.String())
		}
		var knocked struct {
			GuestID string `json:"guest_id"`
		}
		decodeBody(t, knockRec.Body.Bytes(), &knocked)
		var gc *http.Cookie
		for _, c := range knockRec.Result().Cookies() {
			if c.Name == "ky_guest_session" {
				gc = c
			}
		}
		if gc == nil {
			t.Fatal("missing guest session cookie")
		}

		if rec := doBearerJSON(t, handler, http.MethodPost, "/api/v1/rooms/"+mResp.Room.ID+"/lobby/"+knocked.GuestID+"/admit", hostTok, nil, nil); rec.Code != http.StatusOK {
			t.Fatalf("admit = %d: %s", rec.Code, rec.Body.String())
		}

		// Post message seq=2 AFTER guest is admitted.
		postEnv := testEnvelope("AFTER_GUEST_ADMITTED")
		if rec := doBearerJSON(t, handler, http.MethodPost, "/api/v1/rooms/"+mResp.Room.ID+"/messages", hostTok, map[string]any{
			"body":     postEnv,
			"encoding": store.MessageEncodingE2EERoomV1,
		}, nil); rec.Code != http.StatusCreated {
			t.Fatalf("post post-admission msg = %d: %s", rec.Code, rec.Body.String())
		}

		// Guest fetches messages with no after_seq and with after_seq=0.
		for _, qs := range []string{"", "?after_seq=0"} {
			req := httptest.NewRequest(http.MethodGet, "/api/meet/"+token+"/messages"+qs, nil)
			req.AddCookie(gc)
			rec := httptest.NewRecorder()
			handler.ServeHTTP(rec, req)
			if rec.Code != http.StatusOK {
				t.Fatalf("guest list messages (%s) = %d: %s", qs, rec.Code, rec.Body.String())
			}
			var list struct {
				Messages []store.Message `json:"messages"`
			}
			decodeBody(t, rec.Body.Bytes(), &list)
			if len(list.Messages) != 1 || list.Messages[0].Seq != 2 {
				t.Fatalf("H-29 (%s): got %d messages (%+v), want only seq=2", qs, len(list.Messages), list.Messages)
			}
		}
	}

	t.Run("single", func(t *testing.T) { runCase(t, false) })
	t.Run("multi", func(t *testing.T) { runCase(t, true) })
}

// H-30: Instant and channel guest links carry bounded default windows and can be
// revoked or closed by an authenticated room moderator/organizer, after which
// the old token returns 404.
func TestAuditH30InstantAndChannelGuestLinkWindowAndRevoke(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	srv, st, _ := setupTestServer(t)
	startChatBus(t, srv)
	defer srv.CloseChat()

	_, hostTok := createChatTestUser(t, st, "u_h30_host", "h30host", "user")
	member, memberTok := createChatTestUser(t, st, "u_h30_member", "h30member", "user")
	allowGuests(t, st, store.DefaultTenantID)

	// 1. Instant meeting has a bounded window and supports single-link revoke + meeting close.
	mRec := doBearerJSON(t, srv, http.MethodPost, "/api/v1/meetings", hostTok, map[string]any{
		"title":      "H30 Instant",
		"member_ids": []string{member.ID},
	}, nil)
	if mRec.Code != http.StatusCreated {
		t.Fatalf("create instant meeting = %d: %s", mRec.Code, mRec.Body.String())
	}
	var mResp struct {
		Meeting  store.Meeting `json:"meeting"`
		Room     store.Room    `json:"room"`
		GuestURL string        `json:"guest_url"`
		GuestKey string        `json:"guest_key"`
	}
	decodeBody(t, mRec.Body.Bytes(), &mResp)
	_, tok1, _ := strings.Cut(mResp.GuestURL, "/meet/")

	_, windows, err := st.Chat().GetMeetingByRoomID(ctx, store.DefaultTenantID, mResp.Room.ID)
	if err != nil {
		t.Fatalf("GetMeetingByRoomID: %v", err)
	}
	if len(windows) == 0 {
		t.Fatalf("H-30: instant meeting stored 0 windows, want bounded default window")
	}

	// Non-moderator member cannot revoke or close.
	if rec := doBearerJSON(t, srv, http.MethodDelete, "/api/v1/rooms/"+mResp.Room.ID+"/meeting/guest-links/"+mResp.GuestKey, memberTok, nil, nil); rec.Code != http.StatusForbidden {
		t.Fatalf("non-moderator revoke = %d, want 403", rec.Code)
	}
	if rec := doBearerJSON(t, srv, http.MethodPost, "/api/v1/rooms/"+mResp.Room.ID+"/meeting/close", memberTok, nil, nil); rec.Code != http.StatusForbidden {
		t.Fatalf("non-moderator close = %d, want 403", rec.Code)
	}

	// Mint a second link so we test revoking one link while the second stays live, then close.
	l2Rec := doBearerJSON(t, srv, http.MethodPost, "/api/v1/rooms/"+mResp.Room.ID+"/meeting/guest-link", hostTok, nil, nil)
	if l2Rec.Code != http.StatusCreated {
		t.Fatalf("second guest link = %d: %s", l2Rec.Code, l2Rec.Body.String())
	}
	var l2 struct {
		GuestURL string `json:"guest_url"`
		GuestKey string `json:"guest_key"`
	}
	decodeBody(t, l2Rec.Body.Bytes(), &l2)
	_, tok2, _ := strings.Cut(l2.GuestURL, "/meet/")

	// List guest links returns metadata without leaking raw tokens or hashes.
	listRec := doBearerJSON(t, srv, http.MethodGet, "/api/v1/rooms/"+mResp.Room.ID+"/meeting/guest-links", hostTok, nil, nil)
	if listRec.Code != http.StatusOK {
		t.Fatalf("list guest links = %d: %s", listRec.Code, listRec.Body.String())
	}
	if strings.Contains(listRec.Body.String(), tok1) || strings.Contains(listRec.Body.String(), "token_hash") {
		t.Fatalf("list guest links leaked token material: %s", listRec.Body.String())
	}

	// Admit a live guest on tok1, then revoke tok1 and confirm both /api/meet and /messages return 404.
	knockReq := httptest.NewRequest(http.MethodPost, "/api/meet/"+tok1+"/knock", strings.NewReader(`{"display_name":"Live Guest"}`))
	knockReq.Header.Set("Content-Type", "application/json")
	knockRec := httptest.NewRecorder()
	srv.ServeHTTP(knockRec, knockReq)
	if knockRec.Code != http.StatusOK {
		t.Fatalf("knock tok1 = %d: %s", knockRec.Code, knockRec.Body.String())
	}
	var knocked struct {
		GuestID string `json:"guest_id"`
	}
	decodeBody(t, knockRec.Body.Bytes(), &knocked)
	var gc *http.Cookie
	for _, c := range knockRec.Result().Cookies() {
		if c.Name == "ky_guest_session" {
			gc = c
		}
	}
	if rec := doBearerJSON(t, srv, http.MethodPost, "/api/v1/rooms/"+mResp.Room.ID+"/lobby/"+knocked.GuestID+"/admit", hostTok, nil, nil); rec.Code != http.StatusOK {
		t.Fatalf("admit tok1 guest = %d: %s", rec.Code, rec.Body.String())
	}

	// Revoke first link: old token returns 404 (including live guest session), second token still returns 200.
	if rec := doBearerJSON(t, srv, http.MethodDelete, "/api/v1/rooms/"+mResp.Room.ID+"/meeting/guest-links/"+mResp.GuestKey, hostTok, nil, nil); rec.Code != http.StatusOK {
		t.Fatalf("H-30: revoke guest link = %d: %s", rec.Code, rec.Body.String())
	}
	if rec := doBearerJSON(t, srv, http.MethodGet, "/api/meet/"+tok1, "", nil, nil); rec.Code != http.StatusNotFound {
		t.Fatalf("H-30: revoked token GET /api/meet = %d, want 404", rec.Code)
	}
	msgReq := httptest.NewRequest(http.MethodGet, "/api/meet/"+tok1+"/messages", nil)
	msgReq.AddCookie(gc)
	msgRec := httptest.NewRecorder()
	srv.ServeHTTP(msgRec, msgReq)
	if msgRec.Code != http.StatusNotFound {
		t.Fatalf("H-30: revoked live guest GET /messages = %d, want 404", msgRec.Code)
	}
	if rec := doBearerJSON(t, srv, http.MethodGet, "/api/meet/"+tok2, "", nil, nil); rec.Code != http.StatusOK {
		t.Fatalf("unrevoked second token GET /api/meet = %d, want 200", rec.Code)
	}

	// Close meeting: second token also returns 404.
	if rec := doBearerJSON(t, srv, http.MethodPost, "/api/v1/rooms/"+mResp.Room.ID+"/meeting/close", hostTok, nil, nil); rec.Code != http.StatusOK {
		t.Fatalf("H-30: close meeting = %d: %s", rec.Code, rec.Body.String())
	}
	if rec := doBearerJSON(t, srv, http.MethodGet, "/api/meet/"+tok2, "", nil, nil); rec.Code != http.StatusNotFound {
		t.Fatalf("H-30: closed meeting token GET /api/meet = %d, want 404", rec.Code)
	}

	// 2. Channel guest link also has a bounded window and can be revoked via DELETE /guest-link.
	cRec := doBearerJSON(t, srv, http.MethodPost, "/api/v1/rooms", hostTok, map[string]any{
		"kind": store.RoomKindChannel,
		"name": "h30-chan",
	}, nil)
	if cRec.Code != http.StatusCreated {
		t.Fatalf("create channel = %d: %s", cRec.Code, cRec.Body.String())
	}
	var cResp struct {
		Room store.Room `json:"room"`
	}
	decodeBody(t, cRec.Body.Bytes(), &cResp)
	clRec := doBearerJSON(t, srv, http.MethodPost, "/api/v1/rooms/"+cResp.Room.ID+"/meeting/guest-link", hostTok, nil, nil)
	if clRec.Code != http.StatusCreated {
		t.Fatalf("channel guest link = %d: %s", clRec.Code, clRec.Body.String())
	}
	var cl struct {
		GuestURL  string `json:"guest_url"`
		MeetingID string `json:"meeting_id"`
	}
	decodeBody(t, clRec.Body.Bytes(), &cl)
	_, cTok, _ := strings.Cut(cl.GuestURL, "/meet/")

	if cl.MeetingID != "" {
		_, cWins, _, err := st.Chat().GetMeeting(ctx, store.DefaultTenantID, cl.MeetingID)
		if err != nil {
			t.Fatalf("GetMeeting(%s): %v", cl.MeetingID, err)
		}
		if len(cWins) == 0 {
			t.Fatalf("H-30: channel guest meeting stored 0 windows")
		}
	}

	if rec := doBearerJSON(t, srv, http.MethodDelete, "/api/v1/rooms/"+cResp.Room.ID+"/meeting/guest-link", hostTok, nil, nil); rec.Code != http.StatusOK {
		t.Fatalf("H-30: revoke channel guest links = %d: %s", rec.Code, rec.Body.String())
	}
	if rec := doBearerJSON(t, srv, http.MethodGet, "/api/meet/"+cTok, "", nil, nil); rec.Code != http.StatusNotFound {
		t.Fatalf("H-30: revoked channel token GET /api/meet = %d, want 404", rec.Code)
	}
}

func TestExpiredMeetingGuestLink(t *testing.T) {
	t.Parallel()
	srv, st, _ := setupTestServer(t)
	host, token := createChatTestUser(t, st, "expired-host", "expiredhost", "user")
	allowGuests(t, st, store.DefaultTenantID)
	now := time.Now().UnixMilli()
	past := store.MeetingWindow{StartsAt: now - 20000, EndsAt: now - 10000}
	future := store.MeetingWindow{StartsAt: now + 10000, EndsAt: now + 20000}
	for _, tc := range []struct {
		id      string
		windows []store.MeetingWindow
		want    int
	}{
		{"expired", []store.MeetingWindow{past}, http.StatusConflict},
		{"recurring", []store.MeetingWindow{past, future}, http.StatusCreated},
		{"open", nil, http.StatusCreated},
	} {
		m, err := st.Chat().UpsertMeeting(t.Context(), store.UpsertMeetingParams{
			ID: tc.id, TenantID: store.DefaultTenantID, OrganizerID: host.ID, OrganizerSub: host.ID,
			MemberUserIDs: []string{host.ID}, Windows: tc.windows,
		})
		if err != nil {
			t.Fatal(err)
		}
		r := doBearerJSON(t, srv, http.MethodPost, "/api/v1/rooms/"+m.Room.ID+"/meeting/guest-link", token, nil, nil)
		if r.Code != tc.want {
			t.Errorf("%s: status %d, want %d", tc.id, r.Code, tc.want)
		}
		if tc.want == http.StatusConflict {
			_, _, guests, err := st.Chat().GetMeeting(t.Context(), store.DefaultTenantID, tc.id)
			if err != nil || len(guests) != 0 {
				t.Fatalf("expired meeting has %d guest links (%v)", len(guests), err)
			}
		}
	}
}

func TestGuestLinkRevocationRetriesCleanup(t *testing.T) {
	t.Parallel()
	for _, suffix := range []string{"guest-links/client", "guest-link"} {
		t.Run(suffix, func(t *testing.T) {
			var unavailable atomic.Bool
			unavailable.Store(true)
			sfu := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if unavailable.Load() {
					w.WriteHeader(http.StatusServiceUnavailable)
					return
				}
				_, _ = w.Write([]byte(`{}`))
			}))
			defer sfu.Close()
			a, b, st, _ := newReplicas(t, withKyCalendar, func(c *config.Config) {
				c.RTC.LiveKitURL = sfu.URL
				c.RTC.LiveKitAPIKey = "test"
				c.RTC.LiveKitAPISecret = "test-secret"
			})
			host, token := createOrgUser(t, st, "retry-host", "retryhost", "user", replicaOrgA)
			allowGuests(t, st, replicaOrgA)
			m := putMeeting(t, a, "retry", replicaOrgA, host.SSOSubject)
			gid, _ := guestKnock(t, a, m.token)
			room := "/api/v1/rooms/" + m.roomID
			if r := doBearerJSON(t, a, http.MethodPost, room+"/lobby/"+gid+"/admit", token, nil, nil); r.Code != http.StatusOK {
				t.Fatal(r.Code)
			}
			ctx := t.Context()
			lease, err := st.Chat().AcquireCallRoom(ctx, replicaOrgA, m.roomID, "owner", time.Minute)
			if err != nil {
				t.Fatal(err)
			}
			call := &store.CallSession{ID: "guest-call", TenantID: replicaOrgA, RoomID: m.roomID, Mode: store.CallModeSFULiveKit,
				Epoch: 1, LiveKitRoom: "retired", StartedBy: host.ID, OwnerID: lease.Holder, OwnerGeneration: lease.Generation}
			if err := st.Chat().CreateOwnedCallSession(ctx, call, store.CallSeat{UserID: gid, PeerID: "peer", Guest: true}); err != nil {
				t.Fatal(err)
			}
			path := room + "/meeting/" + suffix
			for _, srv := range []http.Handler{a, b} {
				if r := doBearerJSON(t, srv, http.MethodDelete, path, token, nil, nil); r.Code != http.StatusServiceUnavailable {
					t.Fatalf("pending cleanup: got %d, want 503", r.Code)
				}
			}
			unavailable.Store(false)
			if r := doBearerJSON(t, b, http.MethodDelete, path, token, nil, nil); r.Code != http.StatusOK {
				t.Fatalf("retry: got %d, want 200", r.Code)
			}
			if pending, err := st.Chat().PendingCallEvictions(ctx, replicaOrgA, gid, 10); err != nil || len(pending) != 0 {
				t.Fatalf("pending after retry: %v (%v)", pending, err)
			}
		})
	}
}

func issueChannelLink(t *testing.T, srv *api.Server, channel, tok string) string {
	t.Helper()
	r := doBearerJSON(t, srv, http.MethodPost, "/api/v1/rooms/"+channel+"/meeting/guest-link", tok, nil, nil)
	if r.Code != http.StatusCreated {
		t.Fatalf("create link: %d", r.Code)
	}
	var link struct {
		RoomID string `json:"room_id"`
	}
	decodeBody(t, r.Body.Bytes(), &link)
	return link.RoomID
}

func TestRemovedChannelMemberLosesGuestMeetingAccess(t *testing.T) {
	t.Parallel()
	srv, st, _ := setupTestServer(t)
	startChatBus(t, srv)
	defer srv.CloseChat()
	_, owner := createChatTestUser(t, st, "source-owner", "sourceowner", "user")
	member, token := createChatTestUser(t, st, "source-member", "sourcemember", "user")
	allowGuests(t, st, store.DefaultTenantID)
	channel := roomOf(t, doBearerJSON(t, srv, http.MethodPost, "/api/v1/rooms", owner, map[string]any{
		"kind": store.RoomKindChannel, "name": "source", "member_ids": []string{member.ID},
	}, nil))
	source := "/api/v1/rooms/" + channel
	derived := issueChannelLink(t, srv, channel, token)
	if r := doBearerJSON(t, srv, http.MethodDelete, source+"/members/"+member.ID, owner, nil, nil); r.Code != http.StatusOK {
		t.Fatal(r.Code)
	}
	if issueChannelLink(t, srv, channel, owner) != derived {
		t.Fatal("channel stopped reusing its meeting room")
	}
	if members, err := st.Chat().ListRoomMembers(t.Context(), store.DefaultTenantID, derived); err != nil || len(members) != 1 || members[0].Role != store.RoomRoleOwner {
		t.Errorf("expected one remaining owner, got %+v (%v)", members, err)
	}
	room := "/api/v1/rooms/" + derived
	for _, op := range []struct{ method, path string }{
		{http.MethodGet, "/messages"}, {http.MethodPost, "/meeting/guest-link"}, {http.MethodPost, "/meeting/close"},
	} {
		if r := doBearerJSON(t, srv, op.method, room+op.path, token, nil, nil); r.Code != http.StatusNotFound {
			t.Errorf("%s: got %d, want 404", op.path, r.Code)
		}
	}
	if r := doBearerJSON(t, srv, http.MethodPost, room+"/members", owner, map[string]string{"user_id": member.ID}, nil); r.Code != http.StatusNotFound {
		t.Fatalf("direct guest-room add: got %d, want 404", r.Code)
	}
	if r := doBearerJSON(t, srv, http.MethodPost, source+"/members", owner, map[string]string{"user_id": member.ID}, nil); r.Code != http.StatusCreated {
		t.Fatal(r.Code)
	}
	if r := doBearerJSON(t, srv, http.MethodPost, source+"/meeting/close", token, nil, nil); r.Code != http.StatusForbidden {
		t.Fatalf("rejoined channel member retained organizer role: %d", r.Code)
	}
}

func TestGuestSocketClosesAfterMeetingWindow(t *testing.T) {
	t.Parallel()
	srv, st, _ := setupTestServer(t)
	startChatBus(t, srv)
	defer srv.CloseChat()
	host, token := createChatTestUser(t, st, "socket-host", "sockethost", "user")
	allowGuests(t, st, store.DefaultTenantID)
	r := doBearerJSON(t, srv, http.MethodPost, "/api/v1/meetings", token, nil, nil)
	var m struct {
		Room     store.Room    `json:"room"`
		Meeting  store.Meeting `json:"meeting"`
		GuestURL string        `json:"guest_url"`
		GuestKey string        `json:"guest_key"`
	}
	decodeBody(t, r.Body.Bytes(), &m)
	_, invite, _ := strings.Cut(m.GuestURL, "/meet/")
	gid, secret := guestKnock(t, srv, invite)
	if r := doBearerJSON(t, srv, http.MethodPost, "/api/v1/rooms/"+m.Room.ID+"/lobby/"+gid+"/admit", token, nil, nil); r.Code != http.StatusOK {
		t.Fatal(r.Code)
	}
	ts := httptest.NewServer(srv)
	defer ts.Close()
	ctx, cancel := context.WithTimeout(t.Context(), 40*time.Second)
	defer cancel()
	ws, _, err := websocket.Dial(ctx, "ws"+strings.TrimPrefix(ts.URL, "http")+"/api/meet/"+invite+"/ws", &websocket.DialOptions{
		HTTPHeader: http.Header{"X-Guest-Session": []string{secret}},
	})
	if err != nil {
		t.Fatal(err)
	}
	defer ws.CloseNow()
	if _, _, err := ws.Read(ctx); err != nil {
		t.Fatalf("guest hello: %v", err)
	}
	// Keep the invitation and change only the schedule after the socket opens.
	_, err = st.Chat().UpsertMeeting(ctx, store.UpsertMeetingParams{
		ID: m.Meeting.ID, TenantID: store.DefaultTenantID, OrganizerID: host.ID, OrganizerSub: host.ID,
		MemberUserIDs: []string{host.ID}, KeepGuestKeys: map[string]struct{}{m.GuestKey: {}},
		Windows: []store.MeetingWindow{{StartsAt: 1, EndsAt: 2}},
	})
	if err != nil {
		t.Fatal(err)
	}
	for {
		if _, _, err := ws.Read(ctx); err != nil {
			if websocket.CloseStatus(err) != websocket.StatusPolicyViolation {
				t.Fatalf("guest socket after end of window: %v", err)
			}
			break
		}
	}
}

type beforeMemberInsert struct {
	store.ChatStore
	before func()
}

func (s beforeMemberInsert) AddRoomMember(ctx context.Context, member *store.RoomMember, actorID string) error {
	s.before()
	return s.ChatStore.AddRoomMember(ctx, member, actorID)
}

type memberInsertStore struct {
	store.Store
	chat store.ChatStore
}

func (s memberInsertStore) Chat() store.ChatStore { return s.chat }

func TestConcurrentBotAddAndOwnerRemoval(t *testing.T) {
	t.Parallel()
	srv, st, cfg := setupTestServer(t)
	defer srv.CloseChat()
	_, token := createChatTestUser(t, st, "moderator", "moderator", "user")
	owner, _ := createChatTestUser(t, st, "bot-owner", "botowner", "user")
	createChatTestBot(t, st, "bot-race", "agent-race", owner.ID)
	room := roomOf(t, doBearerJSON(t, srv, http.MethodPost, "/api/v1/rooms", token, map[string]any{
		"kind": store.RoomKindChannel, "name": "membership", "member_ids": []string{owner.ID},
	}, nil))
	path := "/api/v1/rooms/" + room + "/members"
	// Commit the removal through a second handler after all HTTP checks,
	// immediately before the first handler enters the real store.
	interleaved := api.NewServer(cfg, memberInsertStore{st, beforeMemberInsert{st.Chat(), func() {
		if r := doBearerJSON(t, srv, http.MethodDelete, path+"/"+owner.ID, token, nil, nil); r.Code != http.StatusOK {
			t.Fatalf("remove owner: %d", r.Code)
		}
	}}})
	t.Cleanup(interleaved.Close)
	defer interleaved.CloseChat()
	if r := doBearerJSON(t, interleaved, http.MethodPost, path, token, map[string]string{
		"user_id": "bot-race", "role": store.RoomRoleAdmin,
	}, nil); r.Code != http.StatusBadRequest {
		t.Errorf("bot add: got %d, want 400", r.Code)
	}
	if r := doBearerJSON(t, srv, http.MethodPost, path, token, map[string]string{"user_id": owner.ID}, nil); r.Code != http.StatusCreated {
		t.Fatalf("owner rejoin: %d", r.Code)
	}
	if _, err := st.Chat().GetRoomMember(t.Context(), store.DefaultTenantID, room, "bot-race"); !errors.Is(err, store.ErrNotFound) {
		t.Fatalf("bot membership after owner rejoin: got %v, want ErrNotFound", err)
	}
}

func TestReturningChannelHostBecomesGuestRoomOwner(t *testing.T) {
	t.Parallel()
	srv, st, _ := setupTestServer(t)
	defer srv.CloseChat()
	first, firstToken := createChatTestUser(t, st, "first-host", "firsthost", "user")
	next, nextToken := createChatTestUser(t, st, "next-host", "nexthost", "user")
	allowGuests(t, st, store.DefaultTenantID)
	channel := roomOf(t, doBearerJSON(t, srv, http.MethodPost, "/api/v1/rooms", firstToken, map[string]any{
		"kind": store.RoomKindChannel, "name": "hosts", "member_ids": []string{next.ID},
	}, nil))
	room := issueChannelLink(t, srv, channel, firstToken)
	issueChannelLink(t, srv, channel, nextToken)
	checkRole := func(userID, want string) {
		t.Helper()
		m, err := st.Chat().GetRoomMember(t.Context(), store.DefaultTenantID, room, userID)
		if err != nil || m.Role != want {
			t.Fatalf("membership for %s: got %+v, %v, want %s", userID, m, err, want)
		}
	}
	checkRole(next.ID, store.RoomRoleMember)
	// Nobody is eligible to succeed the departing moderator.
	next.Status = "suspended"
	if err := st.Users().UpdateUser(t.Context(), next); err != nil {
		t.Fatal(err)
	}
	if _, err := st.Chat().RemoveRoomMember(t.Context(), store.DefaultTenantID, channel, first.ID); err != nil {
		t.Fatal(err)
	}
	next.Status = "active"
	if err := st.Users().UpdateUser(t.Context(), next); err != nil {
		t.Fatal(err)
	}
	issueChannelLink(t, srv, channel, nextToken)
	checkRole(next.ID, store.RoomRoleOwner)
	// A subsequent link must leave the moderator role intact.
	issueChannelLink(t, srv, channel, nextToken)
	checkRole(next.ID, store.RoomRoleOwner)
}

// allowGuests turns the outside-guest switch on for tenant (it defaults off).
func allowGuests(t *testing.T, st store.Store, tenant string) {
	t.Helper()
	if _, _, err := st.Chat().SetTenantAllowMeetingGuests(t.Context(), tenant, true); err != nil {
		t.Fatal(err)
	}
}
