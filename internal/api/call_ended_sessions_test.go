package api_test

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/Busnes-app/ky_server_base/internal/chat"
	"github.com/Busnes-app/ky_server_base/internal/crypto"
	"github.com/Busnes-app/ky_server_base/internal/store"
	"github.com/coder/websocket"
	"github.com/google/uuid"
)

// A session that ends leaves a running call at once, not after the grace of a lost connection, and
// the others are told who is left. On that roster they make new call keys, for those still there only
// (web/src/rtc/callRotation.test.ts, §1.3).
func TestEndedSessionsLeaveTheCallAtOnce(t *testing.T) {
	t.Parallel()
	logout := func(sid any) func(*testing.T, *suspendEnv, string) {
		return func(t *testing.T, e *suspendEnv, _ string) {
			t.Helper()
			claims := map[string]any{"sub": e.user.SSOSubject, "org_id": suspendOrg, "sid": sid}
			if rec := e.idp.logout(e.srv, e.idp.logoutToken(t, claims, nil)); rec.Code != http.StatusOK {
				t.Fatalf("logout = %d %s", rec.Code, rec.Body)
			}
		}
	}
	for name, end := range map[string]func(*testing.T, *suspendEnv, string){
		"every session revoked": logout(nil),
		"one session revoked":   logout("sid-call"),
		"signed out in Chat": func(t *testing.T, e *suspendEnv, tok string) {
			t.Helper()
			if rec := doBearerJSON(t, e.srv, http.MethodPost, "/api/auth/logout", tok, nil, nil); rec.Code != http.StatusOK {
				t.Fatalf("sign-out = %d %s", rec.Code, rec.Body)
			}
		},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			e := newSuspendEnv(t)
			alice, aliceTok := createOrgUser(t, e.st, "usr_call_alice", "callalice", "user", suspendOrg)
			bob, bobTok := createOrgUser(t, e.st, "usr_call_bob", "callbob", "user", suspendOrg)
			generation, err := e.st.Sessions().SSOGeneration(t.Context())
			if err != nil {
				t.Fatal(err)
			}
			tok, now := "tok_"+uuid.NewString(), time.Now().UTC()
			if err := e.st.Sessions().CreateSession(t.Context(), &store.Session{
				TokenHash: crypto.SHA256Hex([]byte(tok)), UserID: e.user.ID, CreatedAt: now, ExpiresAt: now.Add(time.Hour), HardExpiresAt: now.Add(time.Hour),
				SSOSession: store.SSOSession{SID: "sid-call", IssuedAt: now.Unix() + 1, Generation: generation, Issuer: e.idp.issuer},
			}, e.user.PasswordHash); err != nil {
				t.Fatal(err)
			}
			room := roomOf(t, doBearerJSON(t, e.srv, http.MethodPost, "/api/v1/rooms", aliceTok, map[string]any{"kind": "channel", "name": "Three", "member_ids": []string{bob.ID, e.user.ID}}, nil))
			path := "/api/v1/rooms/" + room + "/calls/"
			join := func(tok string) int {
				return doBearerJSON(t, e.srv, http.MethodPost, path+"join", tok, map[string]any{"direct_rules": 1, "audio": true}, nil).Code
			}
			for _, tok := range []string{aliceTok, bobTok, tok} {
				if code := join(tok); code != http.StatusOK {
					t.Fatalf("join = %d", code)
				}
			}
			server := httptest.NewServer(e.srv)
			defer server.Close()
			ctx, cancel := context.WithTimeout(t.Context(), 15*time.Second)
			defer cancel()
			dial := func(tok string) *websocket.Conn {
				t.Helper()
				socket, _, err := websocket.Dial(ctx, "ws"+strings.TrimPrefix(server.URL, "http")+path+"ws", &websocket.DialOptions{HTTPHeader: http.Header{"Authorization": []string{"Bearer " + tok}}})
				if err != nil {
					t.Fatal(err)
				}
				t.Cleanup(func() { _ = socket.CloseNow() })
				if event := readWSEvent(t, socket); event.Type != chat.EventHello {
					t.Fatalf("hello: %+v", event)
				}
				return socket
			}
			stays, ended := dial(aliceTok), dial(tok)

			end(t, e, tok)
			for left := []string(nil); !slices.Equal(left, []string{alice.ID, bob.ID}); {
				event := readWSEvent(t, stays) // fails when nothing comes for 3 seconds
				if event.Type != chat.EventCallState {
					continue
				}
				var state chat.CallStatePayload
				if err := json.Unmarshal(event.Data, &state); err != nil {
					t.Fatal(err)
				}
				left = nil
				for _, p := range state.Peers {
					left = append(left, p.UserID)
				}
				slices.Sort(left)
			}
			for {
				if _, _, err := ended.Read(ctx); err != nil {
					if ctx.Err() != nil {
						t.Error("the ended session's call socket stayed open")
					}
					break
				}
			}
			if code := join(tok); code != http.StatusUnauthorized {
				t.Errorf("the ended session joined again: %d, want 401", code)
			}
		})
	}
}
