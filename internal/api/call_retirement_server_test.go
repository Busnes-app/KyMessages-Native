package api_test

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/Busnes-app/ky_server_base/internal/api"
	"github.com/Busnes-app/ky_server_base/internal/rtc"
	"github.com/Busnes-app/ky_server_base/internal/store"
)

// A room's retirement is confirmed only by the LiveKit server that issued it (migration 86):
// a server switched off or replaced by another URL leaves it queued and the removal pending,
// never cleared by another server's 404.

// deletingLiveKit is a LiveKit server that records the rooms it is asked to delete.
func deletingLiveKit(t *testing.T) (*removalLiveKit, string) {
	t.Helper()
	lk := &removalLiveKit{}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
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
	wantRetirementPending(t, f.remove("alice", "bob"))
	if f.queued() == 0 || contains(f.lk.deletedRooms(), room) {
		t.Fatalf("queued %d, deleted %v", f.queued(), f.lk.deletedRooms())
	}
	ctx := context.Background()
	counted, err := f.st.Chat().ForgetCallServer(ctx, issuer, "test", false, true)
	if err != nil || counted.Rooms != 1 || counted.People != 2 {
		t.Fatalf("count = %+v %v, want 1 room naming alice and bob", counted, err)
	}
	if f.queued() == 0 {
		t.Fatal("counting dropped something")
	}
	if dropped, err := f.st.Chat().ForgetCallServer(ctx, issuer, "test", true, true); err != nil || dropped != counted {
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
	if _, err := f.st.Chat().ForgetCallServer(ctx, "", "test", true, true); err != store.ErrInvalidInput {
		t.Fatalf("an empty server: %v", err)
	}
}
