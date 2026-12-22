package api_test

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/Busnes-app/ky_server_base/internal/api"
	"github.com/Busnes-app/ky_server_base/internal/chat"
	"github.com/Busnes-app/ky_server_base/internal/rtc"
	"github.com/Busnes-app/ky_server_base/internal/store"
)

// A room's retirement is confirmed only by the LiveKit server that issued it (migration 86):
// a server switched off or replaced by another URL leaves it queued and the removal pending,
// never cleared by another server's 404.

// deletingLiveKit is a LiveKit server that records the rooms it is asked to delete; with missing
// set it answers 404, as a server that never had the room does.
func deletingLiveKit(t *testing.T) (*removalLiveKit, string) {
	t.Helper()
	lk := &removalLiveKit{}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if strings.HasSuffix(r.URL.Path, "/DeleteRoom") && lk.missing.Load() {
			http.Error(w, `{"code":"not_found"}`, http.StatusNotFound)
			return
		}
		if strings.HasSuffix(r.URL.Path, "/DeleteRoom") {
			var in struct {
				Room string `json:"room"`
			}
			_ = json.NewDecoder(r.Body).Decode(&in)
			lk.mu.Lock()
			lk.deleted = append(lk.deleted, in.Room)
			lk.mu.Unlock()
		}
		_, _ = w.Write([]byte(`{}`))
	}))
	t.Cleanup(srv.Close)
	return lk, srv.URL
}

// restart starts the fixture's server again on the same database with LiveKit at url ("" for
// none), as a restart with a changed KY_LIVEKIT_URL does, and runs its startup drain.
func (f *removalFixture) restart(url string) {
	f.t.Helper()
	f.srv.CloseChat()
	cfg := *f.cfg
	cfg.RTC.LiveKitURL, cfg.RTC.LiveKitAPIKey, cfg.RTC.LiveKitAPISecret = url, "testkey", "testsecret1234567890"
	if url == "" {
		cfg.RTC.LiveKitAPIKey, cfg.RTC.LiveKitAPISecret = "", ""
	}
	srv := api.NewServer(&cfg, f.st)
	f.t.Cleanup(srv.Close)
	if err := srv.StartupDrainCallEvictions(context.Background()); err != nil {
		f.t.Fatalf("start with LiveKit %q: %v", url, err)
	}
	startChatBus(f.t, srv)
	f.t.Cleanup(srv.CloseChat)
	f.srv = srv
}

func (f *removalFixture) queued() int {
	f.t.Helper()
	pending, err := f.st.Chat().PendingCallEvictions(context.Background(), "", "", 200)
	if err != nil {
		f.t.Fatal(err)
	}
	return len(pending)
}

func wantRetirementPending(t *testing.T, rec *httptest.ResponseRecorder) {
	t.Helper()
	if rec.Code != http.StatusServiceUnavailable || !strings.Contains(rec.Body.String(), `"call_retirement_pending"`) || !strings.Contains(rec.Body.String(), `"removed":true`) {
		t.Fatalf("removal = %d (%s), want 503 call_retirement_pending with removed:true", rec.Code, rec.Body)
	}
}

// Pointed at another server, a start leaves the old server's rooms queued (it does not wait for
// that server either), and a removal from such a call reports pending: the other server's
// answer never clears them. The same server again, written another way, retires them.
func TestCallRetirementWaitsForTheServerThatIssuedTheRoom(t *testing.T) {
	t.Parallel()
	f := newRemovalFixture(t, map[string]string{"bob": "member"}, nil)
	issuer := f.cfg.RTC.LiveKitURL
	f.join("alice")
	room := f.join("bob")
	other, otherURL := deletingLiveKit(t)

	f.restart(otherURL)
	// The start records the server it retires rooms on (forget-call-server refuses that one).
	if got, err := f.st.Settings().GetSetting(context.Background(), store.CallServerSettingKey); err != nil || got != rtc.ServerID(otherURL) {
		t.Fatalf("recorded server %q %v, want %q", got, err, rtc.ServerID(otherURL))
	}
	if contains(f.lk.deletedRooms(), room) || contains(other.deletedRooms(), room) {
		t.Fatalf("room %s retired without its own server: issuer %v, other %v", room, f.lk.deletedRooms(), other.deletedRooms())
	}
	if f.queued() == 0 {
		t.Fatal("the old server's room is no longer queued")
	}
	wantRetirementPending(t, f.remove("alice", "bob"))
	if issued, err := f.st.Chat().CallIssuedRooms(context.Background(), f.ids["bob"]); err != nil || len(issued) == 0 || issued[0].Server != rtc.ServerID(issuer) {
		t.Fatalf("bob's record after the removal: %+v %v", issued, err)
	}
	if contains(other.deletedRooms(), room) {
		t.Fatal("the removal asked another server to delete the room")
	}

	// The issuing server again, written with an upper-case scheme and a trailing slash: the same
	// server (rtc.ServerID), though the client keeps the URL as written.
	f.restart(strings.Replace(issuer, "http://", "HTTP://", 1) + "/")
	if !contains(f.lk.deletedRooms(), room) {
		t.Fatalf("issuer deleted %v, want %s", f.lk.deletedRooms(), room)
	}
	if n := f.queued(); n != 0 {
		t.Fatalf("%d retirements still queued", n)
	}
	if issued, err := f.st.Chat().CallIssuedRooms(context.Background(), f.ids["bob"]); err != nil || len(issued) != 0 {
		t.Fatalf("bob still recorded: %+v %v", issued, err)
	}
}

// With LiveKit switched off a start no longer fails on queued rooms, and a removal reports
// pending rather than done. Only the operator's statement that the old server is gone for good
// (forget-call-server) drops them, counting first.
func TestCallRetirementWithLiveKitOffWaitsUntilTheServerIsForgotten(t *testing.T) {
	t.Parallel()
	f := newRemovalFixture(t, map[string]string{"bob": "member"}, nil)
	issuer := rtc.ServerID(f.cfg.RTC.LiveKitURL)
	f.join("alice")
	room := f.join("bob")

	f.restart("")
	if got, err := f.st.Settings().GetSetting(context.Background(), store.CallServerSettingKey); err != nil || got != "" {
		t.Fatalf("recorded server %q %v, want none", got, err)
	}
	wantRetirementPending(t, f.remove("alice", "bob"))
	if f.queued() == 0 || contains(f.lk.deletedRooms(), room) {
		t.Fatalf("queued %d, deleted %v", f.queued(), f.lk.deletedRooms())
	}
	ctx := context.Background()
	lease := f.forgetLease()
	counted, err := f.st.Chat().ForgetCallRooms(ctx, store.CallRoomSet{Server: issuer}, lease, "test", false)
	if err != nil || counted.Rooms != 1 || counted.People != 2 {
		t.Fatalf("count = %+v %v, want 1 room naming alice and bob", counted, err)
	}
	if f.queued() == 0 {
		t.Fatal("counting dropped something")
	}
	if dropped, err := f.st.Chat().ForgetCallRooms(ctx, store.CallRoomSet{Server: issuer}, lease, "test", true); err != nil || dropped != counted {
		t.Fatalf("drop = %+v %v, want %+v", dropped, err, counted)
	}
	if n := f.queued(); n != 0 {
		t.Fatalf("%d retirements still queued", n)
	}
	for _, name := range []string{"alice", "bob"} {
		if issued, err := f.st.Chat().CallIssuedRooms(ctx, f.ids[name]); err != nil || len(issued) != 0 {
			t.Fatalf("%s still recorded: %+v %v", name, issued, err)
		}
	}
	if rec, err := f.st.Audit().LatestAuditRecord(ctx, "call.server_forgotten"); err != nil || rec.Resource != issuer {
		t.Fatalf("audit %+v %v", rec, err)
	}
	if _, err := f.st.Chat().ForgetCallRooms(ctx, store.CallRoomSet{}, lease, "test", true); err != store.ErrInvalidInput {
		t.Fatalf("an empty server: %v", err)
	}
}

// rawDB opens the fixture's database directly, to write what an older version wrote.
func (f *removalFixture) rawDB() (*sql.DB, func(string) string) {
	f.t.Helper()
	driver := f.cfg.Database.Driver
	if driver == "postgres" {
		driver = "pgx"
	}
	db, err := sql.Open(driver, f.cfg.Database.DSN)
	if err != nil {
		f.t.Fatal(err)
	}
	f.t.Cleanup(func() { _ = db.Close() })
	rebind := func(q string) string {
		if driver != "pgx" {
			return q
		}
		for i := 1; strings.Contains(q, "?"); i++ {
			q = strings.Replace(q, "?", fmt.Sprintf("$%d", i), 1)
		}
		return q
	}
	return db, rebind
}

// olderRoom writes what the version before migration 86 left: rooms users were handed tokens
// for, recorded with no server, and a guest room queued with no record at all.
func (f *removalFixture) olderRoom(issued, guest string, users ...string) {
	f.t.Helper()
	db, rebind := f.rawDB()
	ctx := context.Background()
	for _, u := range users {
		if _, err := db.ExecContext(ctx, rebind(`INSERT INTO call_issued_rooms(tenant_id,livekit_room,user_id,room_id,call_id) VALUES(?,?,?,?,?)`), store.DefaultTenantID, issued, f.ids[u], strings.TrimPrefix(f.room, "/api/v1/rooms/"), "call_older"); err != nil {
			f.t.Fatal(err)
		}
	}
	if _, err := db.ExecContext(ctx, rebind(`INSERT INTO pending_call_evictions(tenant_id,livekit_room,peer_id,user_id) VALUES(?,?,'','')`), store.DefaultTenantID, guest); err != nil {
		f.t.Fatal(err)
	}
}

// letTimePass makes every deferred try due, as if every pause had passed.
func (f *removalFixture) letTimePass() {
	f.t.Helper()
	db, _ := f.rawDB()
	if _, err := db.ExecContext(context.Background(), `UPDATE pending_call_evictions SET retry_at=0`); err != nil {
		f.t.Fatal(err)
	}
}

// forgetLease takes the single_instance lease, as forget-call-server does with KyMessages stopped.
func (f *removalFixture) forgetLease() store.LeaseHold {
	f.t.Helper()
	if ok, err := f.st.AcquireLease(context.Background(), "single_instance", "forget-test", time.Minute); err != nil || !ok {
		f.t.Fatalf("lease: %v %v", ok, err)
	}
	return store.LeaseHold{Name: "single_instance", Holder: "forget-test", TTL: time.Minute}
}

func (f *removalFixture) queuedRoom(lk string) bool {
	f.t.Helper()
	pending, err := f.st.Chat().PendingCallEvictions(context.Background(), "", "", 200)
	if err != nil {
		f.t.Fatal(err)
	}
	for _, e := range pending {
		if e.LiveKitRoom == lk {
			return true
		}
	}
	return false
}

// Upgraded and switched from server A to server B in one step, while someone is still connected
// to A: what the older version recorded names no server, and B's "not found" (B never had those
// rooms) proves nothing for it, however often and however long it is repeated. The start goes
// on; the room, the removed member's block and the guest room stay queued; a new call in the
// same chat room and another member's removal are not held up. Only the operator's explicit
// forget-call-server -unrecorded drops them.
func TestUpgradeAndServerSwitchKeepOlderRoomsUntilForgotten(t *testing.T) {
	t.Parallel()
	f := newRemovalFixture(t, map[string]string{"bob": "member", "carol": "member"}, nil)
	f.olderRoom("ky_older_e2", "ky_older_guest_e2", "alice", "bob")
	other, otherURL := deletingLiveKit(t)
	other.missing.Store(true)

	f.restart(otherURL)
	wantRetirementPending(t, f.remove("alice", "bob"))
	ctx := context.Background()
	room := strings.TrimPrefix(f.room, "/api/v1/rooms/")
	blocked := func() bool {
		t.Helper()
		got, err := f.st.Chat().CallRemovalsPending(ctx, store.DefaultTenantID, room, []string{f.ids["bob"]})
		if err != nil {
			t.Fatal(err)
		}
		return got[f.ids["bob"]]
	}
	// A long time passes: every pause runs out again and again, and B keeps saying not found.
	for range 12 {
		f.letTimePass()
		if err := api.CallsForTest(f.srv).DrainCleanup(ctx, store.DefaultTenantID, ""); !errors.Is(err, chat.ErrCallRetirementHeld) {
			t.Fatalf("drain = %v, want held", err)
		}
	}
	f.restart(otherURL) // and a restart does not clear them either
	for _, lk := range []string{"ky_older_e2", "ky_older_guest_e2"} {
		if !f.queuedRoom(lk) {
			t.Fatalf("%s cleared by another server's not found", lk)
		}
	}
	if !blocked() {
		t.Fatal("bob's block went without its room")
	}
	if contains(f.lk.deletedRooms(), "ky_older_e2") {
		t.Fatal("the old server was asked though it is not configured")
	}
	// Nothing else waits on them: a new call in the same chat room, and carol's removal from it.
	f.join("alice")
	f.join("carol")
	if rec := f.remove("alice", "carol"); rec.Code != http.StatusOK {
		t.Fatalf("carol's removal = %d %s", rec.Code, rec.Body)
	}

	// The operator confirms every earlier server is shut down for good.
	if n, err := f.st.Chat().ForgetCallRooms(ctx, store.CallRoomSet{Unrecorded: true}, f.forgetLease(), "test", true); err != nil || n.Rooms != 2 {
		t.Fatalf("forget unrecorded = %+v %v, want the 2 older rooms", n, err)
	}
	if f.queuedRoom("ky_older_e2") || f.queuedRoom("ky_older_guest_e2") || blocked() {
		t.Fatal("still queued or blocked after the forget")
	}
	if issued, err := f.st.Chat().CallIssuedRooms(ctx, f.ids["bob"]); err != nil || len(issued) != 0 {
		t.Fatalf("bob still recorded: %+v %v", issued, err)
	}
}

// A normal upgrade (same server): an older room the server still has is deleted and cleared at
// once; one it no longer has (its call ended while the older version ran) stays queued, since
// "not found" proves nothing for a room whose server nobody knows.
func TestNormalUpgradeClearsOlderRoomsTheServerStillHas(t *testing.T) {
	t.Parallel()
	f := newRemovalFixture(t, map[string]string{"bob": "member"}, nil)
	f.olderRoom("ky_live_e2", "ky_live_guest_e2", "bob")
	f.restart(f.cfg.RTC.LiveKitURL)
	if n := f.queued(); n != 0 || !contains(f.lk.deletedRooms(), "ky_live_e2") || !contains(f.lk.deletedRooms(), "ky_live_guest_e2") {
		t.Fatalf("queued %d, deleted %v", n, f.lk.deletedRooms())
	}

	f.lk.missing.Store(true) // the calls ended: the server has neither room
	f.olderRoom("ky_ended_e2", "ky_ended_guest_e2", "bob")
	f.restart(f.cfg.RTC.LiveKitURL)
	f.letTimePass()
	if err := api.CallsForTest(f.srv).DrainCleanup(context.Background(), store.DefaultTenantID, ""); !errors.Is(err, chat.ErrCallRetirementHeld) {
		t.Fatalf("drain = %v, want held", err)
	}
	if !f.queuedRoom("ky_ended_e2") || !f.queuedRoom("ky_ended_guest_e2") {
		t.Fatal("cleared by a not found")
	}
}

// The configured server that issued a room does not answer, or answers too slowly: the start
// fails as it always has, and nothing is cleared.
func TestStartupFailsWhileTheIssuingServerDoesNotAnswer(t *testing.T) {
	t.Parallel()
	for name, url := range map[string]func(t *testing.T) string{
		"unreachable": func(t *testing.T) string {
			srv := httptest.NewServer(http.NotFoundHandler())
			srv.Close()
			return srv.URL
		},
		"slow": func(t *testing.T) string {
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				select {
				case <-r.Context().Done():
				case <-time.After(2 * time.Second):
				}
			}))
			t.Cleanup(srv.Close)
			return srv.URL
		},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			f := newRemovalFixture(t, map[string]string{"bob": "member"}, nil)
			f.join("alice")
			room := f.join("bob")
			f.srv.CloseChat()
			cfg := *f.cfg
			cfg.RTC.LiveKitURL = url(t)
			// The room was issued by this server: record it as such.
			db, rebind := f.rawDB()
			if _, err := db.ExecContext(context.Background(), rebind(`UPDATE call_issued_rooms SET sfu_server=?`), rtc.ServerID(cfg.RTC.LiveKitURL)); err != nil {
				t.Fatal(err)
			}
			srv := api.NewServer(&cfg, f.st)
			t.Cleanup(srv.Close)
			ctx, cancel := context.WithTimeout(context.Background(), time.Second)
			defer cancel()
			if err := srv.StartupDrainCallEvictions(ctx); err == nil {
				t.Fatal("started while the issuing server did not answer")
			}
			if !f.queuedRoom(room) {
				t.Fatal("the room was cleared without its server")
			}
		})
	}
}

// A room retirement held in one meeting's room (here one an older version recorded without its
// server, which the configured server does not have) holds up only changes to that meeting:
// issuing or revoking guest links and closing a meeting elsewhere are confirmed. Closing the meeting in that chat room is
// stored and stays in force, and only its confirmation waits: until the operator drops the room
// with forget-call-server -unrecorded, after which the repeat is confirmed.
func TestMeetingChangesWaitOnlyForTheirOwnChatRoom(t *testing.T) {
	t.Parallel()
	f := newRemovalFixture(t, nil, nil)
	ctx := context.Background()
	allowGuests(t, f.st, store.DefaultTenantID)
	roomA := strings.TrimPrefix(f.room, "/api/v1/rooms/")
	roomB := roomOf(t, doBearerJSON(t, f.srv, http.MethodPost, "/api/v1/rooms", f.tok["alice"], map[string]any{"name": "elsewhere"}, nil))
	meetingIn := func(room string) (string, string) {
		t.Helper()
		rec := doBearerJSON(t, f.srv, http.MethodPost, "/api/v1/rooms/"+room+"/meeting/guest-link", f.tok["alice"], nil, nil)
		if rec.Code != http.StatusCreated {
			t.Fatalf("guest link in %s = %d %s", room, rec.Code, rec.Body)
		}
		var link struct {
			MeetingID string `json:"meeting_id"`
			RoomID    string `json:"room_id"`
		}
		decodeBody(t, rec.Body.Bytes(), &link)
		return link.MeetingID, link.RoomID
	}
	meetingA, meetingRoomA := meetingIn(roomA)
	meetingB, _ := meetingIn(roomB)
	links := func(meeting string) int {
		t.Helper()
		_, _, guests, err := f.st.Chat().GetMeeting(ctx, store.DefaultTenantID, meeting)
		if err != nil {
			t.Fatal(err)
		}
		return len(guests)
	}
	closeIn := func(room string) *httptest.ResponseRecorder {
		return doBearerJSON(t, f.srv, http.MethodPost, "/api/v1/rooms/"+room+"/meeting/close", f.tok["alice"], nil, nil)
	}

	db, rebind := f.rawDB()
	if _, err := db.ExecContext(ctx, rebind(`INSERT INTO call_issued_rooms(tenant_id,livekit_room,user_id,room_id,call_id) VALUES(?,?,?,?,?)`), store.DefaultTenantID, "ky_stuck_e1", f.ids["alice"], meetingRoomA, "call_stuck"); err != nil {
		t.Fatal(err)
	}
	if _, err := db.ExecContext(ctx, rebind(`INSERT INTO pending_call_evictions(tenant_id,livekit_room,peer_id,user_id) VALUES(?,?,'','')`), store.DefaultTenantID, "ky_stuck_e1"); err != nil {
		t.Fatal(err)
	}
	f.lk.missing.Store(true) // the configured server never had it

	// Issuing and revoking guest links wait the same way; a refused link is not stored.
	before := links(meetingA)
	for room, want := range map[string]int{roomB: http.StatusCreated, roomA: http.StatusServiceUnavailable} {
		if rec := doBearerJSON(t, f.srv, http.MethodPost, "/api/v1/rooms/"+room+"/meeting/guest-link", f.tok["alice"], nil, nil); rec.Code != want {
			t.Fatalf("guest link in %s = %d %s, want %d", room, rec.Code, rec.Body, want)
		}
	}
	if n := links(meetingA); n != before {
		t.Fatalf("links in the held meeting: %d, want %d (a refused link was stored)", n, before)
	}
	for room, want := range map[string]int{roomB: http.StatusOK, roomA: http.StatusServiceUnavailable} {
		if rec := doBearerJSON(t, f.srv, http.MethodDelete, "/api/v1/rooms/"+room+"/meeting/guest-link", f.tok["alice"], nil, nil); rec.Code != want {
			t.Fatalf("revoking the guest links in %s = %d %s, want %d", room, rec.Code, rec.Body, want)
		}
	}
	if rec := closeIn(roomB); rec.Code != http.StatusOK {
		t.Fatalf("closing the meeting in another chat room = %d %s, want 200", rec.Code, rec.Body)
	}
	if rec := closeIn(roomA); rec.Code != http.StatusServiceUnavailable {
		t.Fatalf("closing the meeting in the held chat room = %d %s, want 503", rec.Code, rec.Body)
	}
	for _, id := range []string{meetingA, meetingB} {
		if m, _, _, err := f.st.Chat().GetMeeting(ctx, store.DefaultTenantID, id); err != nil || m.ClosedAt == nil {
			t.Fatalf("meeting %s after its close: %+v %v, want closed", id, m, err)
		}
	}
	if !f.queuedRoom("ky_stuck_e1") {
		t.Fatal("the held room was cleared by a not found")
	}

	if _, err := f.st.Chat().ForgetCallRooms(ctx, store.CallRoomSet{Unrecorded: true}, f.forgetLease(), "test", true); err != nil {
		t.Fatal(err)
	}
	if rec := closeIn(roomA); rec.Code != http.StatusOK {
		t.Fatalf("closing again after the room was forgotten = %d %s, want 200", rec.Code, rec.Body)
	}
}
