package api_test

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"

	"github.com/Busnes-app/ky_server_base/internal/config"
	"github.com/Busnes-app/ky_server_base/internal/store"
)

// Call key rotation v2, owner decision Q4: a moderator removing a member from a room retires
// the call's SFU room in single mode; a member leaving the room themselves does not.
func TestRoomMemberRemovalRetiresSFUCall(t *testing.T) {
	t.Parallel()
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
	srv, st, _ := setupTestServer(t, func(c *config.Config) {
		c.RTC.LiveKitURL = lk.URL
		c.RTC.LiveKitAPIKey = "testkey"
		c.RTC.LiveKitAPISecret = "testsecret1234567890"
	})
	startChatBus(t, srv)
	defer srv.CloseChat()

	_, aliceTok := createChatTestUser(t, st, "usr_rot_0_alice", "rot_alice", "user")
	bob, bobTok := createChatTestUser(t, st, "usr_rot_1_bob", "rot_bob", "user")
	carol, carolTok := createChatTestUser(t, st, "usr_rot_2_carol", "rot_carol", "user")
	rec := doBearerJSON(t, srv, http.MethodPost, "/api/v1/rooms", aliceTok, map[string]any{"name": "rot"}, nil)
	var roomResp struct {
		Room store.Room `json:"room"`
	}
	_ = json.Unmarshal(rec.Body.Bytes(), &roomResp)
	room := "/api/v1/rooms/" + roomResp.Room.ID
	for _, id := range []string{bob.ID, carol.ID} {
		if rec = doBearerJSON(t, srv, http.MethodPost, room+"/members", aliceTok, map[string]any{"user_id": id, "role": "member"}, nil); rec.Code != http.StatusCreated {
			t.Fatalf("add %s = %d (%s)", id, rec.Code, rec.Body)
		}
	}
	livekitRoom := func() string {
		t.Helper()
		var resp struct {
			LiveKitToken string `json:"livekit_token"`
		}
		rec := doBearerJSON(t, srv, http.MethodPost, room+"/calls/join", aliceTok, map[string]any{"direct_rules": 1, "audio": true, "protect_ip": true}, nil)
		if rec.Code != http.StatusOK || json.Unmarshal(rec.Body.Bytes(), &resp) != nil || resp.LiveKitToken == "" {
			t.Fatalf("alice join = %d (%s)", rec.Code, rec.Body)
		}
		r, _ := decodeLiveKitTokenRoom(t, resp.LiveKitToken)
		return r
	}
	for _, tok := range []string{aliceTok, bobTok, carolTok} {
		if rec := doBearerJSON(t, srv, http.MethodPost, room+"/calls/join", tok, map[string]any{"direct_rules": 1, "audio": true, "protect_ip": true}, nil); rec.Code != http.StatusOK {
			t.Fatalf("join = %d (%s)", rec.Code, rec.Body)
		}
	}
	first := livekitRoom()

	// Carol leaves the room herself: a voluntary leave keeps the SFU room.
	if rec := doBearerJSON(t, srv, http.MethodDelete, room+"/members/"+carol.ID, carolTok, nil, nil); rec.Code != http.StatusOK {
		t.Fatalf("carol leaves = %d (%s)", rec.Code, rec.Body)
	}
	mu.Lock()
	if len(deleted) != 0 {
		t.Fatalf("a voluntary leave deleted rooms %v", deleted)
	}
	mu.Unlock()
	if got := livekitRoom(); got != first {
		t.Fatalf("a voluntary leave moved the call from %q to %q", first, got)
	}

	// Alice (the owner) removes bob: the room is retired and the call moves to a new one.
	if rec := doBearerJSON(t, srv, http.MethodDelete, room+"/members/"+bob.ID, aliceTok, nil, nil); rec.Code != http.StatusOK {
		t.Fatalf("remove bob = %d (%s)", rec.Code, rec.Body)
	}
	mu.Lock()
	gotDeleted := append([]string(nil), deleted...)
	mu.Unlock()
	if len(gotDeleted) != 1 || gotDeleted[0] != first {
		t.Fatalf("deleted rooms %v after a removal, want [%s]", gotDeleted, first)
	}
	if got := livekitRoom(); got == first || got == "" {
		t.Fatalf("the call stayed on the retired room %q", got)
	}
}

// A member who leaves a room takes the bots they own there with them (RemoveRoomMemberWithBots):
// the bots' departure is part of the voluntary leave, so the call keeps its SFU room and the
// leave answers 200. (Bots cannot join calls, so they never hold a seat or a token.)
func TestRoomSelfLeaveWithBotsKeepsSFUCall(t *testing.T) {
	t.Parallel()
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
	srv, st, _ := setupTestServer(t, func(c *config.Config) {
		c.RTC.LiveKitURL = lk.URL
		c.RTC.LiveKitAPIKey = "testkey"
		c.RTC.LiveKitAPISecret = "testsecret1234567890"
	})
	startChatBus(t, srv)
	defer srv.CloseChat()

	_, aliceTok := createChatTestUser(t, st, "usr_slb_0_alice", "slb_alice", "user")
	carol, carolTok := createChatTestUser(t, st, "usr_slb_1_carol", "slb_carol", "user")
	botTok := createChatTestBot(t, st, "usr_slb_2_bot", "slb_bot", carol.ID)
	rec := doBearerJSON(t, srv, http.MethodPost, "/api/v1/rooms", aliceTok, map[string]any{"name": "slb"}, nil)
	var roomResp struct {
		Room store.Room `json:"room"`
	}
	_ = json.Unmarshal(rec.Body.Bytes(), &roomResp)
	room := "/api/v1/rooms/" + roomResp.Room.ID
	for _, id := range []string{carol.ID, "usr_slb_2_bot"} {
		if rec = doBearerJSON(t, srv, http.MethodPost, room+"/members", aliceTok, map[string]any{"user_id": id, "role": "member"}, nil); rec.Code != http.StatusCreated {
			t.Fatalf("add %s = %d (%s)", id, rec.Code, rec.Body)
		}
	}
	join := func(tok, who string) string {
		t.Helper()
		var resp struct {
			LiveKitToken string `json:"livekit_token"`
		}
		rec := doBearerJSON(t, srv, http.MethodPost, room+"/calls/join", tok, map[string]any{"direct_rules": 1, "audio": true, "protect_ip": true}, nil)
		if rec.Code != http.StatusOK || json.Unmarshal(rec.Body.Bytes(), &resp) != nil || resp.LiveKitToken == "" {
			t.Fatalf("%s join = %d (%s)", who, rec.Code, rec.Body)
		}
		r, _ := decodeLiveKitTokenRoom(t, resp.LiveKitToken)
		return r
	}
	if rec := doBearerJSON(t, srv, http.MethodPost, room+"/calls/join", botTok, map[string]any{"direct_rules": 1, "audio": true}, nil); rec.Code != http.StatusForbidden {
		t.Fatalf("test setup: bot join = %d (%s), want 403", rec.Code, rec.Body)
	}
	join(carolTok, "carol")
	first := join(aliceTok, "alice")

	if rec := doBearerJSON(t, srv, http.MethodDelete, room+"/members/"+carol.ID, carolTok, nil, nil); rec.Code != http.StatusOK {
		t.Fatalf("carol leaves = %d (%s)", rec.Code, rec.Body)
	}
	mu.Lock()
	if len(deleted) != 0 {
		t.Fatalf("a voluntary leave with bots deleted rooms %v", deleted)
	}
	mu.Unlock()
	if got := join(aliceTok, "alice"); got != first {
		t.Fatalf("a voluntary leave with bots moved the call from %q to %q", first, got)
	}
}
