package api_test

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"

	"github.com/Busnes-app/ky_server_base/internal/api"
	"github.com/Busnes-app/ky_server_base/internal/config"
	"github.com/Busnes-app/ky_server_base/internal/store"
)

// A single-tenant guest revocation must fail closed when LiveKit cannot remove the guest:
// 503 while the removal is pending, the exact participant queued durably, and the removal
// drained once LiveKit recovers.
func TestSingleTenantGuestRevocationRetriesMediaCleanup(t *testing.T) {
	t.Parallel()
	const guestKey = "ext-single-evict-1"
	revokers := map[string]func(srv http.Handler, roomID, tok string) *httptest.ResponseRecorder{
		"revoke_link": func(srv http.Handler, roomID, tok string) *httptest.ResponseRecorder {
			return doBearerJSON(t, srv, http.MethodDelete, "/api/v1/rooms/"+roomID+"/meeting/guest-links/"+guestKey, tok, nil, nil)
		},
		"revoke_all": func(srv http.Handler, roomID, tok string) *httptest.ResponseRecorder {
			return doBearerJSON(t, srv, http.MethodDelete, "/api/v1/rooms/"+roomID+"/meeting/guest-link", tok, nil, nil)
		},
		"close_meeting": func(srv http.Handler, roomID, tok string) *httptest.ResponseRecorder {
			return doBearerJSON(t, srv, http.MethodPost, "/api/v1/rooms/"+roomID+"/meeting/close", tok, nil, nil)
		},
	}
	for name, revoke := range revokers {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			ctx := context.Background()

			var mu sync.Mutex
			failRemove := true
			var removed []string
			lk := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if strings.HasSuffix(r.URL.Path, "/RemoveParticipant") {
					var in struct {
						Identity string `json:"identity"`
					}
					_ = json.NewDecoder(r.Body).Decode(&in)
					mu.Lock()
					defer mu.Unlock()
					if failRemove {
						w.WriteHeader(http.StatusServiceUnavailable)
						return
					}
					removed = append(removed, in.Identity)
				}
				_, _ = w.Write([]byte(`{}`))
			}))
			defer lk.Close()

			srv, st, cfg := setupTestServer(t, withKyCalendar, func(c *config.Config) {
				c.RTC.LiveKitURL = lk.URL
				c.RTC.LiveKitAPIKey = "testkey"
				c.RTC.LiveKitAPISecret = "testsecret1234567890"
			})
			startChatBus(t, srv)
			defer srv.CloseChat()

			_, adminTok := createChatTestUser(t, st, "u_sev_admin", "sevadmin", "admin")
			host, hostTok := createChatTestUser(t, st, "u_sev_host", "sevhost", "user")
			host.SSOProvider, host.SSOSubject = "kyidentity", "sub-sev-host"
			if err := st.Users().UpdateUser(ctx, host); err != nil {
				t.Fatal(err)
			}
			if rec := setMeetingGuestsSFUPolicy(t, srv, adminTok, "", true, true); rec.Code != http.StatusOK {
				t.Fatalf("enable guests = %d %s", rec.Code, rec.Body.String())
			}
			putRec := calSigned(srv, testMultiTenantHMAC, http.MethodPut, "/api/meetings/sev-mtg-1",
				putMeetingGuestsPayload("sub-sev-host", "", []map[string]string{{"key": guestKey}}))
			if putRec.Code != http.StatusOK {
				t.Fatalf("PUT meeting = %d %s", putRec.Code, putRec.Body.String())
			}
			var put struct {
				RoomID    string            `json:"room_id"`
				GuestURLs map[string]string `json:"guest_urls"`
			}
			_ = json.Unmarshal(putRec.Body.Bytes(), &put)
			_, tok, _ := strings.Cut(put.GuestURLs[guestKey], "/meet/")

			knock := goldenWithCookie(srv, http.MethodPost, "/api/meet/"+tok+"/knock", nil, `{"display_name":"SFU Guest"}`)
			if knock.Code != http.StatusOK {
				t.Fatalf("knock = %d %s", knock.Code, knock.Body.String())
			}
			var knocked struct {
				GuestID string `json:"guest_id"`
			}
			_ = json.Unmarshal(knock.Body.Bytes(), &knocked)
			var cookie *http.Cookie
			for _, c := range knock.Result().Cookies() {
				if c.Name == "ky_guest_session" {
					cookie = c
				}
			}
			if cookie == nil {
				t.Fatal("missing ky_guest_session cookie")
			}
			if rec := doBearerJSON(t, srv, http.MethodPost, "/api/v1/rooms/"+put.RoomID+"/lobby/"+knocked.GuestID+"/admit", hostTok, nil, nil); rec.Code != http.StatusOK {
				t.Fatalf("admit = %d %s", rec.Code, rec.Body.String())
			}
			if rec := doBearerJSON(t, srv, http.MethodPost, "/api/v1/rooms/"+put.RoomID+"/calls/join", hostTok, map[string]any{"audio": true}, nil); rec.Code != http.StatusOK {
				t.Fatalf("host join = %d %s", rec.Code, rec.Body.String())
			}
			join := goldenWithCookie(srv, http.MethodPost, "/api/meet/"+tok+"/call/join", cookie, `{"audio":true}`)
			var joined struct {
				PeerID       string `json:"peer_id"`
				LiveKitToken string `json:"livekit_token"`
			}
			_ = json.Unmarshal(join.Body.Bytes(), &joined)
			if join.Code != http.StatusOK || joined.PeerID == "" || joined.LiveKitToken == "" {
				t.Fatalf("guest SFU join = %d %s", join.Code, join.Body.String())
			}
			room, _ := decodeLiveKitTokenRoom(t, joined.LiveKitToken)

			if rec := revoke(srv, put.RoomID, hostTok); rec.Code != http.StatusServiceUnavailable {
				t.Fatalf("revoke with failing LiveKit = %d %s, want 503", rec.Code, rec.Body.String())
			}
			pending, err := st.Chat().PendingCallEvictions(ctx, store.DefaultTenantID, "", 10)
			if err != nil || len(pending) != 1 || pending[0].LiveKitRoom != room || pending[0].PeerID != joined.PeerID {
				t.Fatalf("want one durable eviction of %q in %q, got %+v err=%v", joined.PeerID, room, pending, err)
			}

			mu.Lock()
			failRemove = false
			mu.Unlock()
			restarted := api.NewServer(cfg, st)
			defer restarted.CloseChat()
			if err := restarted.StartupDrainCallEvictions(ctx); err != nil {
				t.Fatalf("drain after recovery: %v", err)
			}
			pending, err = st.Chat().PendingCallEvictions(ctx, store.DefaultTenantID, "", 10)
			if err != nil || len(pending) != 0 {
				t.Fatalf("eviction not cleared after confirmed removal: %+v err=%v", pending, err)
			}
			mu.Lock()
			defer mu.Unlock()
			if len(removed) != 1 || removed[0] != joined.PeerID {
				t.Fatalf("LiveKit removed %v, want [%s]", removed, joined.PeerID)
			}
		})
	}
}
