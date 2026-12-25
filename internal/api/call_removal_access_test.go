package api_test

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/Busnes-app/ky_server_base/internal/api"
	"github.com/Busnes-app/ky_server_base/internal/config"
	"github.com/Busnes-app/ky_server_base/internal/store"
	"github.com/Busnes-app/ky_server_base/internal/testdb"
)

// Council round 2 on call key rotation v2 (Q4), through the HTTP routes: a removal retires
// every LiveKit room the removed member can still reach (also after they left the call),
// a failed retirement is reported, a removed member cannot rejoin, and only room owners and
// admins or account admins can remove someone else.

type removalLiveKit struct {
	mu         sync.Mutex
	created    []string
	deleted    []string
	failDelete atomic.Bool
	// missing answers DeleteRoom with 404, as a server that does not have the room does.
	missing atomic.Bool
}

func (f *removalLiveKit) deletedRooms() []string {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]string(nil), f.deleted...)
}

type removalFixture struct {
	t    *testing.T
	srv  *api.Server
	cfg  *config.Config
	st   store.Store
	lk   *removalLiveKit
	room string
	tok  map[string]string // name -> session token
	ids  map[string]string // name -> user ID
}

// newRemovalFixture creates a single-mode server with LiveKit, a room owned by "alice" and the
// given members (name -> room role), plus account roles (name -> "user" or "admin").
func newRemovalFixture(t *testing.T, members map[string]string, accountRoles map[string]string) *removalFixture {
	t.Helper()
	return newRemovalFixtureWith(t, members, accountRoles, nil)
}

// newRemovalFixtureWith is newRemovalFixture with the server's store wrapped by wrap (when set).
func newRemovalFixtureWith(t *testing.T, members map[string]string, accountRoles map[string]string, wrap func(store.Store) store.Store) *removalFixture {
	t.Helper()
	f := &removalFixture{t: t, lk: &removalLiveKit{}, tok: map[string]string{}, ids: map[string]string{}}
	lk := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if strings.HasSuffix(r.URL.Path, "/CreateRoom") {
			var in struct {
				Name string `json:"name"`
			}
			_ = json.NewDecoder(r.Body).Decode(&in)
			f.lk.mu.Lock()
			f.lk.created = append(f.lk.created, in.Name)
			f.lk.mu.Unlock()
		}
		if strings.HasSuffix(r.URL.Path, "/DeleteRoom") {
			if f.lk.failDelete.Load() {
				http.Error(w, "unavailable", http.StatusInternalServerError)
				return
			}
			if f.lk.missing.Load() {
				http.Error(w, `{"code":"not_found"}`, http.StatusNotFound)
				return
			}
			var in struct {
				Room string `json:"room"`
			}
			_ = json.NewDecoder(r.Body).Decode(&in)
			f.lk.mu.Lock()
			f.lk.deleted = append(f.lk.deleted, in.Room)
			f.lk.mu.Unlock()
		}
		_, _ = w.Write([]byte(`{}`))
	}))
	t.Cleanup(lk.Close)
	cfg := newTestConfig(t, testdb.Config(t))
	cfg.SSO.KyIdentityHMACSecret = testMultiTenantHMAC
	cfg.RTC.LiveKitURL = lk.URL
	cfg.RTC.LiveKitAPIKey = "testkey"
	cfg.RTC.LiveKitAPISecret = "testsecret1234567890"
	st := openTestStore(t, cfg.Database)
	served := st
	if wrap != nil {
		served = wrap(st)
	}
	srv := api.NewServer(cfg, served)
	t.Cleanup(srv.Close)
	startChatBus(t, srv)
	t.Cleanup(srv.CloseChat)
	f.srv, f.st, f.cfg = srv, st, cfg
	names := []string{"alice"}
	for n := range members {
		names = append(names, n)
	}
	for i, n := range names {
		role := accountRoles[n]
		if role == "" {
			role = "user"
		}
		u, tok := createChatTestUser(t, st, "usr_rmacc_"+string(rune('a'+i))+"_"+n, "rmacc_"+n, role)
		f.ids[n], f.tok[n] = u.ID, tok
	}
	rec := doBearerJSON(t, srv, http.MethodPost, "/api/v1/rooms", f.tok["alice"], map[string]any{"name": "rmacc"}, nil)
	var roomResp struct {
		Room store.Room `json:"room"`
	}
	if rec.Code != http.StatusCreated || json.Unmarshal(rec.Body.Bytes(), &roomResp) != nil {
		t.Fatalf("create room = %d (%s)", rec.Code, rec.Body)
	}
	f.room = "/api/v1/rooms/" + roomResp.Room.ID
	for n, role := range members {
		if rec := doBearerJSON(t, srv, http.MethodPost, f.room+"/members", f.tok["alice"], map[string]any{"user_id": f.ids[n], "role": role}, nil); rec.Code != http.StatusCreated {
			t.Fatalf("add %s = %d (%s)", n, rec.Code, rec.Body)
		}
	}
	return f
}

// join joins name to the call and returns the LiveKit room its token names.
func (f *removalFixture) join(name string) string {
	f.t.Helper()
	var resp struct {
		LiveKitToken string `json:"livekit_token"`
	}
	rec := doBearerJSON(f.t, f.srv, http.MethodPost, f.room+"/calls/join", f.tok[name], map[string]any{"direct_rules": 1, "audio": true, "protect_ip": true}, nil)
	if rec.Code != http.StatusOK || json.Unmarshal(rec.Body.Bytes(), &resp) != nil || resp.LiveKitToken == "" {
		f.t.Fatalf("%s join = %d (%s)", name, rec.Code, rec.Body)
	}
	room, _ := decodeLiveKitTokenRoom(f.t, resp.LiveKitToken)
	return room
}

func (f *removalFixture) remove(actor, target string) *httptest.ResponseRecorder {
	f.t.Helper()
	return doBearerJSON(f.t, f.srv, http.MethodDelete, f.room+"/members/"+f.ids[target], f.tok[actor], nil, nil)
}

func contains(list []string, s string) bool {
	for _, v := range list {
		if v == s {
			return true
		}
	}
	return false
}

func TestRoomMemberRemovalAfterCallLeaveRetiresAndRejoinIsDenied(t *testing.T) {
	t.Parallel()
	f := newRemovalFixture(t, map[string]string{"bob": "member", "carol": "member"}, nil)
	f.join("alice")
	f.join("carol")
	bobRoom := f.join("bob")

	// Bob leaves the call himself (keeping his token), then alice removes him from the room.
	if rec := doBearerJSON(t, f.srv, http.MethodPost, f.room+"/calls/leave", f.tok["bob"], nil, nil); rec.Code/100 != 2 {
		t.Fatalf("bob leaves the call = %d (%s)", rec.Code, rec.Body)
	}
	if got := f.lk.deletedRooms(); len(got) != 0 {
		t.Fatalf("a voluntary call leave deleted rooms %v", got)
	}
	if rec := f.remove("alice", "bob"); rec.Code != http.StatusOK {
		t.Fatalf("remove bob = %d (%s)", rec.Code, rec.Body)
	}
	if got := f.lk.deletedRooms(); !contains(got, bobRoom) {
		t.Fatalf("deleted rooms %v after removing a member who had left the call, want %s", got, bobRoom)
	}
	if now := f.join("alice"); now == bobRoom {
		t.Fatalf("the call stayed on the retired room %q", now)
	}

	// Bob cannot get back in through the authenticated join route.
	rec := doBearerJSON(t, f.srv, http.MethodPost, f.room+"/calls/join", f.tok["bob"], map[string]any{"direct_rules": 1, "audio": true, "protect_ip": true}, nil)
	if rec.Code == http.StatusOK || strings.Contains(rec.Body.String(), "livekit_token") {
		t.Fatalf("removed member rejoined: %d (%s)", rec.Code, rec.Body)
	}
}

func TestRoomMemberRemovalReportsPendingRetirement(t *testing.T) {
	t.Parallel()
	f := newRemovalFixture(t, map[string]string{"bob": "member"}, nil)
	f.join("alice")
	f.join("bob")
	f.lk.failDelete.Store(true)
	rec := f.remove("alice", "bob")
	var body struct {
		Code    string `json:"code"`
		Removed bool   `json:"removed"`
	}
	if rec.Code != http.StatusServiceUnavailable || json.Unmarshal(rec.Body.Bytes(), &body) != nil || body.Code != "call_retirement_pending" || !body.Removed {
		t.Fatalf("remove with LiveKit down = %d (%s), want 503 call_retirement_pending with removed", rec.Code, rec.Body)
	}
	// The membership removal stands.
	rec = doBearerJSON(t, f.srv, http.MethodPost, f.room+"/calls/join", f.tok["bob"], map[string]any{"direct_rules": 1, "audio": true, "protect_ip": true}, nil)
	if rec.Code == http.StatusOK {
		t.Fatalf("removed member rejoined while the retirement is pending: %s", rec.Body)
	}
	// Added back while the old room still lives, bob is refused until its deletion succeeds.
	if rec := doBearerJSON(t, f.srv, http.MethodPost, f.room+"/members", f.tok["alice"], map[string]any{"user_id": f.ids["bob"], "role": "member"}, nil); rec.Code != http.StatusCreated {
		t.Fatalf("re-add bob = %d (%s)", rec.Code, rec.Body)
	}
	rec = doBearerJSON(t, f.srv, http.MethodPost, f.room+"/calls/join", f.tok["bob"], map[string]any{"direct_rules": 1, "audio": true, "protect_ip": true}, nil)
	if rec.Code != http.StatusServiceUnavailable || json.Unmarshal(rec.Body.Bytes(), &body) != nil || body.Code != "call_retirement_pending" || strings.Contains(rec.Body.String(), "livekit_token") {
		t.Fatalf("re-added bob joins while the retirement is pending = %d (%s), want 503 call_retirement_pending", rec.Code, rec.Body)
	}
	// LiveKit recovers: the retry deletes the room within its bounded delay, and bob can join.
	f.lk.failDelete.Store(false)
	deadline := time.Now().Add(30 * time.Second)
	for {
		rec = doBearerJSON(t, f.srv, http.MethodPost, f.room+"/calls/join", f.tok["bob"], map[string]any{"direct_rules": 1, "audio": true, "protect_ip": true}, nil)
		if rec.Code == http.StatusOK {
			break
		}
		if rec.Code != http.StatusServiceUnavailable || time.Now().After(deadline) {
			t.Fatalf("re-added bob joins after LiveKit recovered = %d (%s)", rec.Code, rec.Body)
		}
		time.Sleep(100 * time.Millisecond)
	}
	if len(f.lk.deletedRooms()) == 0 {
		t.Fatal("bob joined but the old room was never deleted")
	}
}

func TestOnlyModeratorsRetireSFURoom(t *testing.T) {
	t.Parallel()
	f := newRemovalFixture(t,
		map[string]string{"bob": "member", "carol": "member", "dave": "admin", "erin": "member"},
		map[string]string{"erin": "admin"})
	for _, n := range []string{"alice", "bob", "carol", "dave", "erin"} {
		f.join(n)
	}
	first := f.join("alice")

	// An ordinary participant cannot remove anyone, so cannot retire the room.
	if rec := f.remove("bob", "carol"); rec.Code != http.StatusForbidden {
		t.Fatalf("member removes member = %d (%s), want 403", rec.Code, rec.Body)
	}
	if got := f.lk.deletedRooms(); len(got) != 0 {
		t.Fatalf("a refused removal deleted rooms %v", got)
	}
	if now := f.join("alice"); now != first {
		t.Fatalf("a refused removal moved the call from %q to %q", first, now)
	}

	// A room admin can.
	if rec := f.remove("dave", "carol"); rec.Code != http.StatusOK {
		t.Fatalf("room admin removes member = %d (%s)", rec.Code, rec.Body)
	}
	if got := f.lk.deletedRooms(); !contains(got, first) {
		t.Fatalf("deleted %v after a room admin's removal, want %s", got, first)
	}
	second := f.join("alice")
	if second == first {
		t.Fatal("the call stayed on the retired room")
	}

	// So can an account admin who is an ordinary member of the room.
	if rec := f.remove("erin", "bob"); rec.Code != http.StatusOK {
		t.Fatalf("account admin removes member = %d (%s)", rec.Code, rec.Body)
	}
	if got := f.lk.deletedRooms(); !contains(got, second) {
		t.Fatalf("deleted %v after an account admin's removal, want %s", got, second)
	}
}
