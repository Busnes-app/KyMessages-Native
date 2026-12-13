package api_test

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/Busnes-app/ky_server_base/internal/api"
	"github.com/Busnes-app/ky_server_base/internal/store"
	"github.com/coder/websocket"
)

// watchCallState runs the rig's event bus and opens tok's socket; next returns the raw data
// of the next call.state that socket receives.
func (r *ringRig) watchCallState(tok string) (next func() json.RawMessage) {
	r.t.Helper()
	ctx, cancel := context.WithCancel(context.Background())
	r.t.Cleanup(cancel)
	go func() { _ = r.srv.ChatHub().Run(ctx) }()
	ts := httptest.NewServer(r.srv)
	r.t.Cleanup(ts.Close)
	conn, _, err := websocket.Dial(ctx, "ws"+strings.TrimPrefix(ts.URL, "http")+"/api/v1/ws",
		&websocket.DialOptions{HTTPHeader: http.Header{"Authorization": []string{"Bearer " + tok}}})
	if err != nil {
		r.t.Fatal(err)
	}
	r.t.Cleanup(func() { conn.CloseNow() })
	return func() json.RawMessage {
		r.t.Helper()
		rctx, done := context.WithTimeout(ctx, 5*time.Second)
		defer done()
		for {
			_, raw, err := conn.Read(rctx)
			if err != nil {
				r.t.Fatalf("no call.state: %v", err)
			}
			var ev struct {
				T string          `json:"t"`
				D json.RawMessage `json:"d"`
			}
			if json.Unmarshal(raw, &ev) == nil && ev.T == "call.state" {
				return ev.D
			}
		}
	}
}

func (r *ringRig) callState(tok, room string) map[string]any {
	r.t.Helper()
	rec := doBearerJSON(r.t, r.srv, http.MethodGet, "/api/v1/rooms/"+room+"/calls/state", tok, nil, nil)
	var out struct {
		Call map[string]any `json:"call"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &out); err != nil || rec.Code != http.StatusOK {
		r.t.Fatalf("call state: %d %s", rec.Code, rec.Body.String())
	}
	return out.Call
}

// expireRings moves every open ring's expiry into the past and runs one ring tick.
func (r *ringRig) expireRings(where string, args ...any) {
	r.t.Helper()
	r.exec(`UPDATE call_rings SET expires_at = ? WHERE state IN ('pending','ringing') AND `+where,
		append([]any{time.Now().UnixMilli() - 1}, args...)...)
	r.tick()
}

func (r *ringRig) drainFCM() {
	for len(r.fcm) > 0 {
		<-r.fcm
	}
}

// The caller of a 1:1 call whose ring expires sees "No answer" through call.state; it goes
// once someone joins. Every other call.state stays without the field.
func TestRingNoAnswer(t *testing.T) {
	t.Parallel()
	r := newRingRig(t)
	alice, aliceTok := createChatTestUser(t, r.st, "usr_na_alice", "naalice", "user")
	bob, bobTok := createChatTestUser(t, r.st, "usr_na_bob", "nabob", "user")
	room := r.room(alice.ID, bob.ID)
	r.fcmDevice(bobTok, "tokNA")
	next := r.watchCallState(aliceTok)

	r.join(aliceTok, room, nil)
	if d := next(); strings.Contains(string(d), "no_answer") {
		t.Fatalf("join state: %s", d)
	}
	r.tick()
	r.drainFCM()
	r.expireRings(`target_user_id = ?`, bob.ID)
	if d := next(); !strings.Contains(string(d), `"no_answer":true`) {
		t.Fatalf("expired ring: %s", d)
	}
	if st := r.callState(aliceTok, room); st["no_answer"] != true {
		t.Fatalf("state read: %v", st)
	}
	r.join(bobTok, room, nil) // a late join without the ring: no longer alone
	if d := next(); strings.Contains(string(d), "no_answer") {
		t.Fatalf("after bob joined: %s", d)
	}
	r.leave(bobTok, room) // alone again, but someone came: not "No answer" any more
	if d := next(); strings.Contains(string(d), "no_answer") {
		t.Fatalf("after bob left: %s", d)
	}
	if st := r.callState(aliceTok, room); st["no_answer"] != nil {
		t.Fatalf("state read after bob left: %v", st)
	}
}

// The 30 s sweep expiring the last ring before the 1 s tick sees it still reports "No
// answer": the tick finds nothing left to expire afterwards.
func TestRingNoAnswerWhenSweepExpiresFirst(t *testing.T) {
	t.Parallel()
	r := newRingRig(t)
	alice, aliceTok := createChatTestUser(t, r.st, "usr_ns_alice", "nsalice", "user")
	bob, bobTok := createChatTestUser(t, r.st, "usr_ns_bob", "nsbob", "user")
	room := r.room(alice.ID, bob.ID)
	r.fcmDevice(bobTok, "tokNS")
	next := r.watchCallState(aliceTok)
	r.join(aliceTok, room, nil)
	_ = next()
	r.tick()
	r.drainFCM()
	r.exec(`UPDATE call_rings SET expires_at = ? WHERE target_user_id = ?`, time.Now().UnixMilli()-1, bob.ID)
	api.SweepRingsForTest(r.srv, context.Background())
	if d := next(); !strings.Contains(string(d), `"no_answer":true`) {
		t.Fatalf("swept ring: %s", d)
	}
}

// Someone who joined and left before the last ring expired (here an unrung member) means
// the caller was not left unanswered: the later expiry shows no "No answer".
func TestRingNoAnswerNotAfterSomeoneJoined(t *testing.T) {
	t.Parallel()
	r := newRingRig(t)
	alice, aliceTok := createChatTestUser(t, r.st, "usr_nj_alice", "njalice", "user")
	bob, bobTok := createChatTestUser(t, r.st, "usr_nj_bob", "njbob", "user")
	carol, carolTok := createChatTestUser(t, r.st, "usr_nj_carol", "njcarol", "user")
	room := r.room(alice.ID, bob.ID, carol.ID)
	r.fcmDevice(bobTok, "tokNJ")
	r.join(aliceTok, room, nil)
	r.tick()
	r.drainFCM()
	r.join(carolTok, room, nil)
	r.leave(carolTok, room)
	r.expireRings(`target_user_id = ?`, bob.ID)
	if st := r.callState(aliceTok, room); st["no_answer"] != nil {
		t.Fatalf("someone had joined: %v", st)
	}
}

// A ring answered (even by someone who left again), declined or ended never shows "No
// answer", nor does a report for a call that is no longer the room's.
func TestRingNoAnswerOnlyWhenUnanswered(t *testing.T) {
	t.Parallel()
	r := newRingRig(t)
	alice, aliceTok := createChatTestUser(t, r.st, "usr_nu_alice", "nualice", "user")
	bob, bobTok := createChatTestUser(t, r.st, "usr_nu_bob", "nubob", "user")
	carol, carolTok := createChatTestUser(t, r.st, "usr_nu_carol", "nucarol", "user")
	group := r.room(alice.ID, bob.ID, carol.ID)
	r.fcmDevice(bobTok, "tokNUB")
	r.fcmDevice(carolTok, "tokNUC")
	r.watchCallState(aliceTok)
	ringOf := func(user string) string {
		var id string
		if err := r.q(`SELECT id FROM call_rings WHERE target_user_id = ? AND state = 'ringing'`, user).Scan(&id); err != nil {
			t.Fatal(err)
		}
		return id
	}

	// Group: Carol answers, Bob's ring expires.
	r.join(aliceTok, group, nil)
	r.tick()
	r.drainFCM()
	if rec := r.join(carolTok, group, map[string]any{"audio": true, "ring_id": ringOf(carol.ID)}); rec.Code != http.StatusOK {
		t.Fatalf("carol answers: %d %s", rec.Code, rec.Body.String())
	}
	r.expireRings(`target_user_id = ?`, bob.ID)
	if st := r.callState(aliceTok, group); st["no_answer"] != nil {
		t.Fatalf("one answered: %v", st)
	}
	// Carol leaves again: Alice is alone, but the call was answered.
	r.leave(carolTok, group)
	r.tick()
	if st := r.callState(aliceTok, group); st["no_answer"] != nil {
		t.Fatalf("answered, then left: %v", st)
	}
	r.leave(aliceTok, group)
	r.tick()
	r.drainFCM()

	// 1:1: Bob declines; then the call ends before any expiry.
	dm := r.room(alice.ID, bob.ID)
	r.join(aliceTok, dm, nil)
	r.tick()
	r.drainFCM()
	if rec, _ := r.decline(bobTok, ringOf(bob.ID)); rec.Code != http.StatusOK {
		t.Fatalf("decline: %d", rec.Code)
	}
	r.expireRings(`1 = 1`)
	if st := r.callState(aliceTok, dm); st["no_answer"] != nil {
		t.Fatalf("declined: %v", st)
	}
	// A report naming another generation of the room is ignored.
	if err := r.srv.ChatHub().PublishCallNoAnswer(context.Background(), store.DefaultTenantID, dm, "call_stale"); err != nil {
		t.Fatal(err)
	}
	if st := r.callState(aliceTok, dm); st["no_answer"] != nil {
		t.Fatalf("stale report: %v", st)
	}
}
