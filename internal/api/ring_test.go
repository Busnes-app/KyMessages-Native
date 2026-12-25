package api_test

import (
	"context"
	"crypto/aes"
	"crypto/cipher"
	"crypto/ecdh"
	"crypto/hkdf"
	"crypto/rand"
	"crypto/sha256"
	"database/sql"
	"encoding/base64"
	"encoding/binary"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/Busnes-app/ky_server_base/internal/api"
	"github.com/Busnes-app/ky_server_base/internal/config"
	"github.com/Busnes-app/ky_server_base/internal/crypto"
	"github.com/Busnes-app/ky_server_base/internal/push"
	"github.com/Busnes-app/ky_server_base/internal/store"
	"github.com/Busnes-app/ky_server_base/internal/testdb"
)

// ringRig is a single-mode server with a UnifiedPush test endpoint (TLS on loopback, allowed
// by KY_PUSH_ALLOW_PRIVATE in tests only), a fake FCM sender and the raw database.
type ringRig struct {
	t   *testing.T
	srv *api.Server
	st  store.Store
	cfg *config.Config
	idp *fakeIdP
	db  *sql.DB

	endpoint string
	up       chan wakePush
	fcm      chan wakePush

	mu      sync.Mutex
	upCode  int                          // status the UnifiedPush endpoint answers (0: 201)
	fcmErr  error                        // what the fake FCM answers
	fcmHook func(wake string, high bool) // runs inside the fake FCM send
	upBlock chan struct{}                // when set, the UnifiedPush endpoint waits for it
}

// wakePush is one delivery as the device (or FCM) received it.
type wakePush struct {
	path, token, urgency string
	ttl                  time.Duration
	high                 bool
	body                 []byte // UnifiedPush ciphertext
	wake                 string // FCM data.w
}

func newRingRig(t *testing.T) *ringRig {
	t.Helper()
	cfg := newTestConfig(t, testdb.Config(t))
	cfg.Push.AllowPrivate = true
	r := &ringRig{t: t, cfg: cfg, up: make(chan wakePush, 32), fcm: make(chan wakePush, 32)}
	r.idp = makeFakeIdP(t, cfg, true)
	r.st = openTestStore(t, cfg.Database)
	r.srv = api.NewServer(cfg, r.st)
	t.Cleanup(r.srv.WaitDetached)

	ep := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		body, _ := io.ReadAll(req.Body)
		secs, _ := strconv.Atoi(req.Header.Get("TTL"))
		r.mu.Lock()
		code, block := r.upCode, r.upBlock
		r.mu.Unlock()
		if block != nil {
			<-block
		}
		if code == 0 {
			code = http.StatusCreated
			r.up <- wakePush{path: req.URL.Path, urgency: req.Header.Get("Urgency"), ttl: time.Duration(secs) * time.Second, body: body}
		}
		w.WriteHeader(code)
	}))
	t.Cleanup(ep.Close)
	r.endpoint = ep.URL
	vapid, err := push.GenerateVAPIDKey()
	if err != nil {
		t.Fatal(err)
	}
	sender := push.NewSender(push.SenderOptions{VAPID: vapid, Subject: "mailto:ops@example.com", AllowPrivate: true,
		TLSConfig: ep.Client().Transport.(*http.Transport).TLSClientConfig})
	r.srv.SetPushDispatcher(push.NewDispatcher(sender, nil, nil))
	api.SetFCMForTest(r.srv, r.fakeFCM)

	driver := cfg.Database.Driver
	if driver == "postgres" {
		driver = "pgx"
	}
	if r.db, err = sql.Open(driver, cfg.Database.DSN); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = r.db.Close() })
	return r
}

func (r *ringRig) fakeFCM(_ context.Context, token, wake string, ttl time.Duration, high bool) error {
	r.mu.Lock()
	hook, err := r.fcmHook, r.fcmErr
	r.mu.Unlock()
	if hook != nil {
		hook(wake, high)
	}
	if err == nil {
		r.fcm <- wakePush{token: token, wake: wake, ttl: ttl, high: high}
	}
	return err
}

// q runs a raw statement with ? placeholders on either engine.
func (r *ringRig) q(query string, args ...any) *sql.Row {
	return r.db.QueryRowContext(context.Background(), r.rebind(query), args...)
}

func (r *ringRig) exec(query string, args ...any) {
	r.t.Helper()
	if _, err := r.db.ExecContext(context.Background(), r.rebind(query), args...); err != nil {
		r.t.Fatal(err)
	}
}

func (r *ringRig) rebind(query string) string {
	if r.cfg.Database.Driver != "postgres" {
		return query
	}
	var b strings.Builder
	n := 0
	for _, c := range query {
		if c == '?' {
			n++
			b.WriteString("$" + strconv.Itoa(n))
			continue
		}
		b.WriteRune(c)
	}
	return b.String()
}

func (r *ringRig) count(query string, args ...any) int {
	r.t.Helper()
	var n int
	if err := r.q(query, args...).Scan(&n); err != nil {
		r.t.Fatal(err)
	}
	return n
}

// signIn signs a KyIdentity member in (so a back-channel logout can name its sid) and
// returns the user ID and the session token, used as a bearer token.
func (r *ringRig) signIn(sub, sid string) (string, string) {
	r.t.Helper()
	w := r.idp.signIn(r.srv, map[string]any{"sub": sub, "sid": sid, "preferred_username": sub})
	c := sessionCookie(w)
	if c == nil {
		r.t.Fatalf("sign-in: %d %s", w.Code, w.Body.String())
	}
	u, err := r.st.Users().GetUserBySSO(context.Background(), "kyidentity", sub)
	if err != nil {
		r.t.Fatal(err)
	}
	return u.ID, c.Value
}

// session opens another session (device) of userID.
func (r *ringRig) session(userID string, expires time.Time) string {
	r.t.Helper()
	raw := "tok_" + crypto.RandomHex(24)
	u, err := r.st.Users().GetUserByID(context.Background(), userID)
	if err != nil {
		r.t.Fatal(err)
	}
	if err := r.st.Sessions().CreateSession(context.Background(), &store.Session{TokenHash: crypto.SHA256Hex([]byte(raw)), UserID: userID,
		CreatedAt: time.Now(), ExpiresAt: expires}, u.PasswordHash); err != nil {
		r.t.Fatal(err)
	}
	return raw
}

func (r *ringRig) room(members ...string) string {
	r.t.Helper()
	rm := &store.Room{TenantID: store.DefaultTenantID, Kind: store.RoomKindChannel, Name: "ring-" + crypto.RandomHex(4), CreatedBy: members[0]}
	if err := r.st.Chat().CreateRoom(context.Background(), rm, members); err != nil {
		r.t.Fatal(err)
	}
	return rm.ID
}

// upDevice is a UnifiedPush device: its own P-256 key and auth secret.
type upDevice struct {
	priv *ecdh.PrivateKey
	auth []byte
	path string
}

func (r *ringRig) upDevice(token string) *upDevice {
	r.t.Helper()
	priv, err := ecdh.P256().GenerateKey(rand.Reader)
	if err != nil {
		r.t.Fatal(err)
	}
	d := &upDevice{priv: priv, auth: make([]byte, 16), path: "/up/" + crypto.RandomHex(6)}
	_, _ = rand.Read(d.auth)
	rec := doBearerJSON(r.t, r.srv, http.MethodPut, "/api/v1/push/native", token, map[string]any{
		"transport": "unifiedpush", "token": r.endpoint + d.path,
		"p256dh": base64.RawURLEncoding.EncodeToString(priv.PublicKey().Bytes()), "auth": base64.RawURLEncoding.EncodeToString(d.auth),
		"capabilities": []string{"ring.v1"},
	}, nil)
	if rec.Code != http.StatusNoContent {
		r.t.Fatalf("register unifiedpush: %d %s", rec.Code, rec.Body.String())
	}
	return d
}

func (r *ringRig) fcmDevice(token, fcmToken string) {
	r.t.Helper()
	rec := doBearerJSON(r.t, r.srv, http.MethodPut, "/api/v1/push/native", token, map[string]any{
		"transport": "fcm", "token": fcmToken, "capabilities": []string{"ring.v1"}}, nil)
	if rec.Code != http.StatusNoContent {
		r.t.Fatalf("register fcm: %d %s", rec.Code, rec.Body.String())
	}
}

// open decrypts a delivery as the device does (RFC 8291, aes128gcm).
func (d *upDevice) open(t *testing.T, body []byte) []byte {
	t.Helper()
	if len(body) < 21+65+17 || body[20] != 65 {
		t.Fatalf("not an aes128gcm body: %d bytes", len(body))
	}
	salt, asPubRaw, ct := body[:16], body[21:86], body[86:]
	if binary.BigEndian.Uint32(body[16:20]) != 4096 {
		t.Fatal("unexpected record size")
	}
	asPub, err := ecdh.P256().NewPublicKey(asPubRaw)
	if err != nil {
		t.Fatal(err)
	}
	secret, err := d.priv.ECDH(asPub)
	if err != nil {
		t.Fatal(err)
	}
	info := append(append([]byte("WebPush: info\x00"), d.priv.PublicKey().Bytes()...), asPubRaw...)
	ikm, _ := hkdf.Key(sha256.New, secret, d.auth, string(info), 32)
	cek, _ := hkdf.Key(sha256.New, ikm, salt, "Content-Encoding: aes128gcm\x00", 16)
	nonce, _ := hkdf.Key(sha256.New, ikm, salt, "Content-Encoding: nonce\x00", 12)
	block, _ := aes.NewCipher(cek)
	gcm, _ := cipher.NewGCM(block)
	plain, err := gcm.Open(nil, nonce, ct, nil)
	if err != nil || len(plain) == 0 || plain[len(plain)-1] != 2 {
		t.Fatalf("decrypt: %v", err)
	}
	return plain[:len(plain)-1]
}

var wakeBody = regexp.MustCompile(`^\{"w":"([A-Za-z0-9_-]{43})"\}$`)

// delivered takes the next wake for dev (nil: FCM), checks its priority and TTL for kind and
// returns the plaintext body and the wake id.
func (r *ringRig) delivered(dev *upDevice, ring bool) ([]byte, string) {
	r.t.Helper()
	limit := 60 * time.Second
	if ring {
		limit = 45 * time.Second
	}
	var plain []byte
	var p wakePush
	ch := r.fcm
	if dev != nil {
		ch = r.up
	}
	select {
	case p = <-ch:
	case <-time.After(3 * time.Second):
		r.t.Fatal("no wake delivered")
	}
	if dev != nil {
		if p.path != dev.path {
			r.t.Fatalf("UnifiedPush delivery to %q", p.path)
		}
		plain = dev.open(r.t, p.body)
		if want := map[bool]string{true: "high", false: "normal"}[ring]; p.urgency != want {
			r.t.Fatalf("urgency %q, want %q", p.urgency, want)
		}
	} else {
		plain = store.WakePayload(p.wake)
		if p.high != ring {
			r.t.Fatalf("FCM high=%v for ring=%v", p.high, ring)
		}
	}
	if p.ttl <= 0 || p.ttl > limit {
		r.t.Fatalf("TTL %s for ring=%v", p.ttl, ring)
	}
	m := wakeBody.FindSubmatch(plain)
	if m == nil {
		r.t.Fatalf("wake body %q", plain)
	}
	return plain, string(m[1])
}

func (r *ringRig) nothingDelivered() {
	r.t.Helper()
	select {
	case p := <-r.up:
		r.t.Fatalf("unexpected UnifiedPush delivery to %s", p.path)
	case p := <-r.fcm:
		r.t.Fatalf("unexpected FCM delivery to %s", p.token)
	default:
	}
}

func (r *ringRig) tick() { api.RingTickForTest(r.srv, context.Background()) }

func (r *ringRig) join(token, room string, body map[string]any) *httptest.ResponseRecorder {
	if body == nil {
		body = map[string]any{"audio": true}
	}
	return doBearerJSON(r.t, r.srv, http.MethodPost, "/api/v1/rooms/"+room+"/calls/join", token, body, nil)
}

func (r *ringRig) leave(token, room string) {
	r.t.Helper()
	if rec := doBearerJSON(r.t, r.srv, http.MethodPost, "/api/v1/rooms/"+room+"/calls/leave", token, nil, nil); rec.Code != http.StatusOK {
		r.t.Fatalf("leave: %d %s", rec.Code, rec.Body.String())
	}
}

func (r *ringRig) claim(token, w string) (*httptest.ResponseRecorder, map[string]any) {
	r.t.Helper()
	rec := doBearerJSON(r.t, r.srv, http.MethodPost, "/api/v1/wakes/"+w+"/claim", token, nil, nil)
	var out map[string]any
	_ = json.Unmarshal(rec.Body.Bytes(), &out)
	if rec.Header().Get("Cache-Control") != "no-store" {
		r.t.Fatalf("claim without no-store: %d", rec.Code)
	}
	return rec, out
}

func (r *ringRig) decline(token, ringID string) (*httptest.ResponseRecorder, map[string]any) {
	r.t.Helper()
	rec := doBearerJSON(r.t, r.srv, http.MethodPost, "/api/v1/rings/"+ringID+"/decline", token, nil, nil)
	var out map[string]any
	_ = json.Unmarshal(rec.Body.Bytes(), &out)
	if rec.Header().Get("Cache-Control") != "no-store" {
		r.t.Fatalf("decline without no-store: %d", rec.Code)
	}
	return rec, out
}

func (r *ringRig) ringState(id string) string {
	r.t.Helper()
	var state string
	if err := r.q(`SELECT state FROM call_rings WHERE id = ?`, id).Scan(&state); err != nil {
		r.t.Fatal(err)
	}
	return state
}

func hasMetadata(out map[string]any) bool {
	for _, k := range []string{"room_id", "caller", "video", "expires_at", "guests"} {
		if _, ok := out[k]; ok {
			return true
		}
	}
	return false
}

func hashOf(raw string) string { return crypto.SHA256Hex([]byte(raw)) }

// A device ringing over UnifiedPush (and, separately, FCM) whose session is revoked by a
// back-channel logout, a device removal or a 401 still gets the end: the ring is cancelled in
// the revoking transaction, its end carries a sealed delivery snapshot (nothing in clear),
// the server encrypts the end from it, the device decrypts {"w":...}, and its claim is a 401
// with no metadata. The sealed values are gone once sent; an unsent end's are swept at expiry.
func TestUnifiedPushRevocationDeliversRingEnd(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	for _, transport := range []string{"unifiedpush", "fcm"} {
		for _, how := range []string{"back-channel logout", "device removal", "401"} {
			t.Run(transport+"/"+how, func(t *testing.T) {
				t.Parallel()
				r := newRingRig(t)
				alice, aliceTok := createChatTestUser(t, r.st, "usr_rv_alice", "rvalice", "user")
				bob, bobTok := r.signIn("rv-bob", "sid-rv-bob")
				room := r.room(alice.ID, bob)
				var dev *upDevice
				secrets := []string{testFCMToken}
				if transport == "unifiedpush" {
					dev = r.upDevice(bobTok)
					secrets = []string{r.endpoint + dev.path, base64.RawURLEncoding.EncodeToString(dev.auth),
						base64.RawURLEncoding.EncodeToString(dev.priv.PublicKey().Bytes())}
				} else {
					r.fcmDevice(bobTok, testFCMToken)
				}
				if rec := r.join(aliceTok, room, nil); rec.Code != http.StatusOK {
					t.Fatalf("start: %d %s", rec.Code, rec.Body.String())
				}
				r.tick()
				ringBody, w := r.delivered(dev, true)
				rec, out := r.claim(bobTok, w)
				if rec.Code != http.StatusOK || out["state"] != "ringing" || out["room_id"] != room {
					t.Fatalf("live claim: %d %s", rec.Code, rec.Body.String())
				}
				ringID := out["ring_id"].(string)

				wantCode := "session_revoked"
				switch how {
				case "back-channel logout":
					if w := r.idp.logout(r.srv, r.idp.logoutToken(t, map[string]any{"sub": "rv-bob", "sid": "sid-rv-bob", "org_id": nil}, nil)); w.Code != http.StatusOK {
						t.Fatalf("logout: %d %s", w.Code, w.Body.String())
					}
				case "device removal":
					if err := r.st.Sessions().DeleteUserSessions(ctx, bob); err != nil {
						t.Fatal(err)
					}
					wantCode = ""
				case "401":
					r.exec(`UPDATE sessions SET expires_at = ? WHERE token_hash = ?`, time.Now().Add(-time.Minute).UTC(), hashOf(bobTok))
					if rec := doBearerJSON(t, r.srv, http.MethodGet, "/api/v1/bootstrap", bobTok, nil, nil); rec.Code != http.StatusUnauthorized {
						t.Fatalf("expired bearer: %d", rec.Code)
					}
					wantCode = "session_expired"
				}
				if got := r.ringState(ringID); got != store.RingCancelled {
					t.Fatalf("ring %s after %s", got, how)
				}
				var wake, snap sql.NullString
				if err := r.q(`SELECT wake_sealed, target_snapshot_sealed FROM push_wakes WHERE ring_id = ? AND kind = 'ring_end'`, ringID).Scan(&wake, &snap); err != nil {
					t.Fatal(err)
				}
				if !wake.Valid || !snap.Valid || !strings.HasPrefix(snap.String, "v1:") {
					t.Fatalf("end not sealed with a snapshot: wake %v snapshot %q", wake.Valid, snap.String)
				}
				for _, s := range secrets {
					if strings.Contains(snap.String, s) || strings.Contains(wake.String, s) {
						t.Fatal("a delivery secret is in the outbox row in clear")
					}
				}

				r.tick()
				endBody, w2 := r.delivered(dev, false)
				if w2 == w || len(endBody) != len(ringBody) {
					t.Fatalf("end %q vs ring %q", endBody, ringBody)
				}
				rec, out = r.claim(bobTok, w2)
				if rec.Code != http.StatusUnauthorized || !strings.Contains(rec.Body.String(), wantCode) || hasMetadata(out) || out["state"] != nil {
					t.Fatalf("revoked claim: %d %s", rec.Code, rec.Body.String())
				}
				if err := r.q(`SELECT wake_sealed, target_snapshot_sealed FROM push_wakes WHERE ring_id = ? AND kind = 'ring_end'`, ringID).Scan(&wake, &snap); err != nil {
					t.Fatal(err)
				}
				if wake.Valid || snap.Valid {
					t.Fatal("sealed values outlived the send")
				}
			})
		}
	}

	t.Run("unsent end swept at expiry", func(t *testing.T) {
		t.Parallel()
		r := newRingRig(t)
		alice, aliceTok := createChatTestUser(t, r.st, "usr_rs_alice", "rsalice", "user")
		bob, bobTok := r.signIn("rs-bob", "sid-rs-bob")
		room := r.room(alice.ID, bob)
		dev := r.upDevice(bobTok)
		r.join(aliceTok, room, nil)
		r.tick()
		_, w := r.delivered(dev, true)
		_, out := r.claim(bobTok, w)
		ringID := out["ring_id"].(string)
		if err := r.st.Sessions().DeleteUserSessions(ctx, bob); err != nil {
			t.Fatal(err)
		}
		// 60 s pass without a send.
		r.exec(`UPDATE push_wakes SET expires_at = ? WHERE ring_id = ? AND kind = 'ring_end'`, time.Now().UnixMilli()-1, ringID)
		api.SweepRingsForTest(r.srv, ctx)
		var wake, snap sql.NullString
		if err := r.q(`SELECT wake_sealed, target_snapshot_sealed FROM push_wakes WHERE ring_id = ? AND kind = 'ring_end'`, ringID).Scan(&wake, &snap); err != nil {
			t.Fatal(err)
		}
		if wake.Valid || snap.Valid {
			t.Fatal("the sweep kept an expired end's sealed values")
		}
		r.tick()
		r.nothingDelivered()
	})
}

// The bytes on the wire: a ring and its end are exactly {"w":"<43 base64url>"} and the same
// length, over UnifiedPush (decrypted) and FCM (the data.w handed to the sender, whose body
// TestFCMSenderBodyGolden pins), with no room, user, ring or call id in them.
func TestRingWakePayloadGolden(t *testing.T) {
	t.Parallel()
	r := newRingRig(t)
	alice, aliceTok := createChatTestUser(t, r.st, "usr_pg_alice", "pgalice", "user")
	bob, bobTok := createChatTestUser(t, r.st, "usr_pg_bob", "pgbob", "user")
	bobFCM := r.session(bob.ID, time.Now().Add(time.Hour))
	room := r.room(alice.ID, bob.ID)
	dev := r.upDevice(bobTok)
	r.fcmDevice(bobFCM, testFCMToken)
	join := r.join(aliceTok, room, nil)
	var call struct {
		CallID string `json:"call_id"`
	}
	_ = json.Unmarshal(join.Body.Bytes(), &call)
	r.tick()
	upRing, w := r.delivered(dev, true)
	fcmRing, wf := r.delivered(nil, true)
	_, out := r.claim(bobTok, w)
	ringID, _ := out["ring_id"].(string)
	_, outF := r.claim(bobFCM, wf)
	r.leave(aliceTok, room) // the call ends: both rings end
	r.tick()
	upEnd, _ := r.delivered(dev, false)
	fcmEnd, _ := r.delivered(nil, false)
	for _, b := range [][]byte{upRing, fcmRing, upEnd, fcmEnd} {
		if len(b) != len(upRing) || len(b) != len(`{"w":""}`)+43 {
			t.Fatalf("wake lengths differ: %q", b)
		}
		for _, id := range []string{room, alice.ID, bob.ID, call.CallID, ringID, outF["ring_id"].(string), store.DefaultTenantID} {
			if id == "" || strings.Contains(string(b), id) {
				t.Fatalf("wake %q carries %q", b, id)
			}
		}
	}
}

// Claims: another session gets 404; the same session may repeat (idempotent); room and caller
// only while live; a final ring comes back unchanged (answered on A, B's end says answered).
func TestRingClaims(t *testing.T) {
	t.Parallel()
	r := newRingRig(t)
	alice, aliceTok := createChatTestUser(t, r.st, "usr_cl_alice", "clalice", "user")
	bob, bobA := createChatTestUser(t, r.st, "usr_cl_bob", "clbob", "user")
	_, carol := createChatTestUser(t, r.st, "usr_cl_carol", "clcarol", "user")
	bobB := r.session(bob.ID, time.Now().Add(time.Hour))
	room := r.room(alice.ID, bob.ID, "usr_cl_carol")
	r.fcmDevice(bobA, "tokA")
	r.fcmDevice(bobB, "tokB")
	r.join(aliceTok, room, map[string]any{"audio": true, "video": true})
	r.tick()
	wakes := map[string]string{}
	for range 2 {
		_, w := r.delivered(nil, true)
		_, outA := r.claim(bobA, w)
		if outA["state"] != nil {
			wakes["A"] = w
		} else {
			wakes["B"] = w
		}
	}
	for _, other := range []string{carol, bobB, aliceTok} {
		if rec, out := r.claim(other, wakes["A"]); rec.Code != http.StatusNotFound || out["state"] != nil {
			t.Fatalf("other session claimed: %d %s", rec.Code, rec.Body.String())
		}
	}
	if rec, _ := r.claim(bobA, strings.Repeat("A", 43)); rec.Code != http.StatusNotFound {
		t.Fatalf("unknown wake: %d", rec.Code)
	}
	var first map[string]any
	for i := range 2 {
		rec, out := r.claim(bobA, wakes["A"])
		caller, _ := out["caller"].(map[string]any)
		if rec.Code != http.StatusOK || out["kind"] != "ring" || out["state"] != "ringing" || out["room_id"] != room ||
			out["video"] != true || out["guests"] != false || caller["user_id"] != alice.ID || caller["display_name"] != "Clalice" || out["expires_at"] == nil {
			t.Fatalf("claim %d: %d %s", i, rec.Code, rec.Body.String())
		}
		if i == 1 && out["ring_id"] != first["ring_id"] {
			t.Fatal("a repeat claim named another ring")
		}
		first = out
	}

	// Bob answers on device A: B's ring is answered and B gets an end whose claim says so.
	if rec := r.join(bobA, room, map[string]any{"audio": true, "ring_id": first["ring_id"]}); rec.Code != http.StatusOK {
		t.Fatalf("answer: %d %s", rec.Code, rec.Body.String())
	}
	r.tick()
	_, end := r.delivered(nil, false)
	r.nothingDelivered() // A, the answering device, gets no end
	rec, out := r.claim(bobB, end)
	if rec.Code != http.StatusOK || out["kind"] != "ring_end" || out["state"] != "answered" || hasMetadata(out) {
		t.Fatalf("end claim: %d %s", rec.Code, rec.Body.String())
	}
	if rec, out := r.claim(bobB, wakes["B"]); rec.Code != http.StatusOK || out["state"] != "answered" || hasMetadata(out) {
		t.Fatalf("final ring claim: %d %s", rec.Code, rec.Body.String())
	}
}

// Stale wake: the send guard commits, then the target answers before FCM takes the wake. The
// wake is still delivered; its claim returns the final state with no metadata.
func TestRingStaleWakeClaimReturnsFinalState(t *testing.T) {
	t.Parallel()
	r := newRingRig(t)
	alice, aliceTok := createChatTestUser(t, r.st, "usr_sw_alice", "swalice", "user")
	bob, bobTok := createChatTestUser(t, r.st, "usr_sw_bob", "swbob", "user")
	room := r.room(alice.ID, bob.ID)
	r.fcmDevice(bobTok, "tokS")
	r.join(aliceTok, room, nil)
	r.mu.Lock()
	r.fcmHook = func(string, bool) {
		r.mu.Lock()
		r.fcmHook = nil
		r.mu.Unlock()
		// Bob joins from the web meanwhile (no ring_id): his rings are answered.
		web := r.session(bob.ID, time.Now().Add(time.Hour))
		if rec := r.join(web, room, nil); rec.Code != http.StatusOK {
			t.Errorf("web join: %d %s", rec.Code, rec.Body.String())
		}
	}
	r.mu.Unlock()
	r.tick()
	_, w := r.delivered(nil, true)
	if rec, out := r.claim(bobTok, w); rec.Code != http.StatusOK || out["state"] != "answered" || hasMetadata(out) {
		t.Fatalf("stale claim: %d %s", rec.Code, rec.Body.String())
	}
}

// Decline by ring_id (§4.6, §7).
func TestRingDecline(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	r := newRingRig(t)
	alice, aliceTok := createChatTestUser(t, r.st, "usr_dc_alice", "dcalice", "user")
	bob, bobA := createChatTestUser(t, r.st, "usr_dc_bob", "dcbob", "user")
	_, carol := createChatTestUser(t, r.st, "usr_dc_carol", "dccarol", "user")
	bobB := r.session(bob.ID, time.Now().Add(time.Hour))
	room := r.room(alice.ID, bob.ID, "usr_dc_carol")
	r.fcmDevice(bobA, "tokA")
	r.fcmDevice(bobB, "tokB")
	r.fcmDevice(carol, "tokC")
	r.join(aliceTok, room, nil)
	r.tick()
	ids := map[string]string{} // session -> ring id
	for range 3 {
		_, w := r.delivered(nil, true)
		for name, tok := range map[string]string{"A": bobA, "B": bobB, "C": carol} {
			if rec, out := r.claim(tok, w); rec.Code == http.StatusOK {
				ids[name] = out["ring_id"].(string)
			}
		}
	}
	if len(ids) != 3 {
		t.Fatalf("rings %v", ids)
	}
	for name, tok := range map[string]string{"another device": bobB, "another user": carol, "the caller": aliceTok} {
		if rec, _ := r.decline(tok, ids["A"]); rec.Code != http.StatusNotFound {
			t.Fatalf("%s declined: %d", name, rec.Code)
		}
	}
	if rec, _ := r.decline(bobA, "00000000000000000000000000000000"); rec.Code != http.StatusNotFound {
		t.Fatalf("unknown ring: %d", rec.Code)
	}
	for i := range 2 { // a retry is idempotent
		rec, out := r.decline(bobA, ids["A"])
		if rec.Code != http.StatusOK || out["state"] != "declined" || out["ring_id"] != ids["A"] || len(out) != 2 {
			t.Fatalf("decline %d: %d %s", i, rec.Code, rec.Body.String())
		}
	}
	if r.ringState(ids["B"]) != store.RingDeclined || r.ringState(ids["C"]) != store.RingRinging {
		t.Fatal("decline did not cover exactly Bob's rings")
	}
	r.tick() // an end to each of Bob's ringing devices, none to Carol
	for range 2 {
		_, end := r.delivered(nil, false)
		if rec, out := r.claim(bobB, end); rec.Code == http.StatusOK && (out["state"] != "declined" || hasMetadata(out)) {
			t.Fatalf("B's end: %v", out)
		}
	}
	r.nothingDelivered()
	// Carol answers; declining her answered ring returns answered and sets no cooldown.
	if rec := r.join(carol, room, map[string]any{"audio": true, "ring_id": ids["C"]}); rec.Code != http.StatusOK {
		t.Fatalf("carol answers: %d %s", rec.Code, rec.Body.String())
	}
	if rec, out := r.decline(carol, ids["C"]); rec.Code != http.StatusOK || out["state"] != "answered" {
		t.Fatalf("decline answered: %d %s", rec.Code, rec.Body.String())
	}
	// More than 60 s after the end: 404.
	r.exec(`UPDATE call_rings SET ended_at = ? WHERE id = ?`, time.Now().UnixMilli()-61_000, ids["A"])
	if rec, _ := r.decline(bobA, ids["A"]); rec.Code != http.StatusNotFound {
		t.Fatalf("decline long after the end: %d", rec.Code)
	}
	// The 2-minute cooldown: Alice's next call rings Carol, never Bob.
	r.leave(carol, room)
	r.leave(aliceTok, room)
	r.tick()
	for len(r.fcm) > 0 {
		<-r.fcm
	}
	r.join(aliceTok, room, nil)
	if n := r.count(`SELECT COUNT(*) FROM call_rings WHERE target_user_id = ? AND state = 'pending'`, bob.ID); n != 0 {
		t.Fatalf("bob rung within the decline cooldown: %d", n)
	}
	if n := r.count(`SELECT COUNT(*) FROM call_rings WHERE target_user_id = ? AND state = 'pending'`, "usr_dc_carol"); n != 1 {
		t.Fatalf("carol rings: %d", n)
	}

	// A revoked session's decline is a 401 that declines none of the user's other rings.
	r.tick()
	var cw []string
	for len(r.fcm) > 0 {
		cw = append(cw, (<-r.fcm).wake)
	}
	if len(cw) != 1 {
		t.Fatalf("carol wakes: %d", len(cw))
	}
	_, out := r.claim(carol, cw[0])
	carolRing := out["ring_id"].(string)
	if err := r.st.Sessions().RevokeSessionToken(ctx, hashOf(carol)); err != nil {
		t.Fatal(err)
	}
	if rec, _ := r.decline(carol, carolRing); rec.Code != http.StatusUnauthorized {
		t.Fatalf("revoked decline: %d", rec.Code)
	}
	if n := r.count(`SELECT COUNT(*) FROM call_rings WHERE target_user_id = ? AND state = 'declined'`, "usr_dc_carol"); n != 0 {
		t.Fatal("a revoked session declined")
	}
}

// Each 401 tier removes the session's target, and a later call never rings that session.
func TestRing401TiersNeverRingAgain(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	r := newRingRig(t)
	alice, aliceTok := createChatTestUser(t, r.st, "usr_tr_alice", "tralice", "user")
	bob, _ := createChatTestUser(t, r.st, "usr_tr_bob", "trbob", "user")
	room := r.room(alice.ID, bob.ID)
	for _, tier := range []string{"session_revoked", "session_expired", "plain"} {
		tok := r.session(bob.ID, time.Now().Add(time.Hour))
		r.fcmDevice(tok, "tok-"+tier)
		switch tier {
		case "session_revoked":
			if err := r.st.Sessions().RevokeSessionToken(ctx, hashOf(tok)); err != nil {
				t.Fatal(err)
			}
		case "session_expired":
			r.exec(`UPDATE sessions SET expires_at = ? WHERE token_hash = ?`, time.Now().Add(-time.Minute).UTC(), hashOf(tok))
		case "plain":
			if err := r.st.Sessions().DeleteSession(ctx, hashOf(tok)); err != nil {
				t.Fatal(err)
			}
		}
		if rec := doBearerJSON(t, r.srv, http.MethodGet, "/api/v1/bootstrap", tok, nil, nil); rec.Code != http.StatusUnauthorized {
			t.Fatalf("%s: %d", tier, rec.Code)
		}
		if nativeTargetOf(t, r.st, tok) != nil {
			t.Fatalf("%s: target kept", tier)
		}
		r.join(aliceTok, room, nil)
		r.tick()
		r.nothingDelivered()
		r.leave(aliceTok, room)
		r.tick()
	}
}

// Single mode: a ring_id join binds to exactly its call generation (§4.6).
func TestRingAnswerRejectsChangedGeneration(t *testing.T) {
	t.Parallel()
	t.Run("single", func(t *testing.T) {
		t.Parallel()
		r := newRingRig(t)
		alice, aliceTok := createChatTestUser(t, r.st, "usr_gn_alice", "gnalice", "user")
		bob, bobA := createChatTestUser(t, r.st, "usr_gn_bob", "gnbob", "user")
		_, carol := createChatTestUser(t, r.st, "usr_gn_carol", "gncarol", "user")
		bobB := r.session(bob.ID, time.Now().Add(time.Hour))
		room := r.room(alice.ID, bob.ID, "usr_gn_carol")
		other := r.room(alice.ID, bob.ID)
		r.fcmDevice(bobA, "tokA")
		r.fcmDevice(bobB, "tokB")
		state := func() map[string]any {
			rec := doBearerJSON(t, r.srv, http.MethodGet, "/api/v1/rooms/"+room+"/calls/state", aliceTok, nil, nil)
			var out map[string]any
			_ = json.Unmarshal(rec.Body.Bytes(), &out)
			c, _ := out["call"].(map[string]any)
			return c
		}
		ring := func() (callID string, rings map[string]string) {
			rec := r.join(aliceTok, room, nil)
			var j struct {
				CallID string `json:"call_id"`
			}
			_ = json.Unmarshal(rec.Body.Bytes(), &j)
			r.tick()
			rings = map[string]string{}
			for range 2 {
				_, w := r.delivered(nil, true)
				for name, tok := range map[string]string{"A": bobA, "B": bobB} {
					if rec, out := r.claim(tok, w); rec.Code == http.StatusOK {
						rings[name] = out["ring_id"].(string)
					}
				}
			}
			return j.CallID, rings
		}
		counts := func() [2]int {
			return [2]int{r.count(`SELECT COUNT(*) FROM call_rings`), r.count(`SELECT COUNT(*) FROM push_wakes WHERE kind = 'ring'`)}
		}
		answer := func(tok, room, ringID string) *httptest.ResponseRecorder {
			return r.join(tok, room, map[string]any{"audio": true, "ring_id": ringID})
		}

		// Generation 1 ends with no replacement: 409, and no call is started.
		_, g1 := ring()
		r.leave(aliceTok, room)
		before := counts()
		if rec := answer(bobA, room, g1["A"]); rec.Code != http.StatusConflict || !strings.Contains(rec.Body.String(), "ring_ended") {
			t.Fatalf("ended generation: %d %s", rec.Code, rec.Body.String())
		}
		if state() != nil || counts() != before {
			t.Fatal("a ring_id join started a call or rang")
		}

		// Generation 2 replaces it: the old ring_id still gets 409 and no seat in generation 2.
		r.tick()
		for len(r.fcm) > 0 {
			<-r.fcm
		}
		g2call, g2 := ring()
		before = counts()
		if rec := answer(bobB, room, g1["B"]); rec.Code != http.StatusConflict {
			t.Fatalf("replaced generation: %d %s", rec.Code, rec.Body.String())
		}
		if peers, _ := state()["peers"].([]any); len(peers) != 1 || counts() != before {
			t.Fatalf("the old ring joined generation 2: %v", state())
		}

		// Another session's, user's or room's ring_id: 404, nothing admitted.
		for name, c := range map[string]struct{ tok, room, ring string }{
			"another session": {bobB, room, g2["A"]},
			"another user":    {carol, room, g2["A"]},
			"another room":    {bobA, other, g2["A"]},
			"unknown":         {bobA, room, "0123456789abcdef0123456789abcdef"},
		} {
			if rec := answer(c.tok, c.room, c.ring); rec.Code != http.StatusNotFound {
				t.Fatalf("%s: %d %s", name, rec.Code, rec.Body.String())
			}
		}
		if peers, _ := state()["peers"].([]any); len(peers) != 1 {
			t.Fatal("a 404 admitted a seat")
		}

		// The live generation admits the seat and answers all of Bob's rings together.
		rec := answer(bobA, room, g2["A"])
		var j struct {
			CallID string `json:"call_id"`
			PeerID string `json:"peer_id"`
		}
		_ = json.Unmarshal(rec.Body.Bytes(), &j)
		if rec.Code != http.StatusOK || j.CallID != g2call {
			t.Fatalf("answer: %d %s", rec.Code, rec.Body.String())
		}
		if r.ringState(g2["A"]) != store.RingAnswered || r.ringState(g2["B"]) != store.RingAnswered {
			t.Fatal("rings not answered")
		}
		// A retry after a lost response: 200, same generation, nothing new.
		r.tick()
		before = counts()
		ends := r.count(`SELECT COUNT(*) FROM push_wakes`)
		if rec := answer(bobA, room, g2["A"]); rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), g2call) {
			t.Fatalf("retry: %d %s", rec.Code, rec.Body.String())
		}
		if counts() != before || r.count(`SELECT COUNT(*) FROM push_wakes`) != ends {
			t.Fatal("a retry rang or queued wakes")
		}
		// Bob's other device with its own (answered, unseated) ring: 409.
		if rec := answer(bobB, room, g2["B"]); rec.Code != http.StatusConflict {
			t.Fatalf("other device: %d %s", rec.Code, rec.Body.String())
		}
		// After leaving, the retry is over too.
		r.leave(bobA, room)
		if rec := answer(bobA, room, g2["A"]); rec.Code != http.StatusConflict {
			t.Fatalf("after leaving: %d %s", rec.Code, rec.Body.String())
		}
	})

	t.Run("multi", func(t *testing.T) {
		t.Parallel()
		a, _, st, _ := newReplicas(t)
		var fcm []string
		var mu sync.Mutex
		api.SetFCMForTest(a, func(_ context.Context, _, wake string, _ time.Duration, high bool) error {
			if high {
				mu.Lock()
				fcm = append(fcm, wake)
				mu.Unlock()
			}
			return nil
		})
		_, aliceTok := createOrgUser(t, st, "gm-alice", "gmalice", "user", replicaOrgA)
		bob, bobTok := createOrgUser(t, st, "gm-bob", "gmbob", "user", replicaOrgA)
		_, outsider := createOrgUser(t, st, "gm-out", "gmout", "user", replicaOrgB)
		room := roomOf(t, doBearerJSON(t, a, http.MethodPost, "/api/v1/rooms", aliceTok, map[string]any{"kind": "channel", "name": "gens", "member_ids": []string{bob.ID}}, nil))
		path := "/api/v1/rooms/" + room + "/calls/"
		if rec := doBearerJSON(t, a, http.MethodPut, "/api/v1/push/native", bobTok, map[string]any{"transport": "fcm", "token": "tokM", "capabilities": []string{"ring.v1"}}, nil); rec.Code != http.StatusNoContent {
			t.Fatalf("register: %d %s", rec.Code, rec.Body.String())
		}
		ring := func() string {
			if rec := doBearerJSON(t, a, http.MethodPost, path+"join", aliceTok, map[string]any{"direct_rules": 1, "audio": true}, nil); rec.Code != http.StatusOK {
				t.Fatalf("start: %d %s", rec.Code, rec.Body.String())
			}
			api.RingTickForTest(a, context.Background())
			mu.Lock()
			defer mu.Unlock()
			if len(fcm) == 0 {
				t.Fatal("no ring sent")
			}
			w := fcm[len(fcm)-1]
			fcm = nil
			rec := doBearerJSON(t, a, http.MethodPost, "/api/v1/wakes/"+w+"/claim", bobTok, nil, nil)
			var out map[string]any
			_ = json.Unmarshal(rec.Body.Bytes(), &out)
			if rec.Code != http.StatusOK || out["state"] != "ringing" {
				t.Fatalf("claim: %d %s", rec.Code, rec.Body.String())
			}
			return out["ring_id"].(string)
		}
		answer := func(tok, ringID string) *httptest.ResponseRecorder {
			return doBearerJSON(t, a, http.MethodPost, path+"join", tok, map[string]any{"direct_rules": 1, "audio": true, "ring_id": ringID}, nil)
		}
		g1 := ring()
		if rec := doBearerJSON(t, a, http.MethodPost, path+"leave", aliceTok, nil, nil); rec.Code != http.StatusOK {
			t.Fatalf("leave: %d", rec.Code)
		}
		if rec := answer(bobTok, g1); rec.Code != http.StatusConflict || !strings.Contains(rec.Body.String(), "ring_ended") {
			t.Fatalf("ended generation: %d %s", rec.Code, rec.Body.String())
		}
		if rec := doBearerJSON(t, a, http.MethodGet, path+"state", bobTok, nil, nil); !strings.Contains(rec.Body.String(), `"call":null`) {
			t.Fatalf("a ring_id join started a call: %s", rec.Body.String())
		}
		g2 := ring()
		if rec := answer(bobTok, g1); rec.Code != http.StatusConflict {
			t.Fatalf("replaced generation: %d %s", rec.Code, rec.Body.String())
		}
		seats, err := st.Chat().CallSeats(context.Background(), replicaOrgA, room)
		if err != nil || len(seats) != 1 {
			t.Fatalf("seats after the stale answer: %v %v", seats, err)
		}
		if rec := answer(outsider, g2); rec.Code != http.StatusNotFound && rec.Code != http.StatusForbidden {
			t.Fatalf("another org: %d %s", rec.Code, rec.Body.String())
		}
		rec := answer(bobTok, g2)
		if rec.Code != http.StatusOK {
			t.Fatalf("answer: %d %s", rec.Code, rec.Body.String())
		}
		var j struct {
			CallID string `json:"call_id"`
		}
		_ = json.Unmarshal(rec.Body.Bytes(), &j)
		if rec := answer(bobTok, g2); rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), j.CallID) {
			t.Fatalf("retry: %d %s", rec.Code, rec.Body.String())
		}
		if seats, _ := st.Chat().CallSeats(context.Background(), replicaOrgA, room); len(seats) != 2 {
			t.Fatalf("seats: %v", seats)
		}
	})
}

// Hosted: an admitted guest's call (calls/guest/{token}) rings no member: no wake is queued.
func TestRingGuestCallRingsNobody(t *testing.T) {
	t.Parallel()
	lk := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { _, _ = w.Write([]byte(`{}`)) }))
	defer lk.Close()
	a, _, st, _ := newReplicas(t, withKyCalendar, func(c *config.Config) {
		c.RTC.LiveKitURL, c.RTC.LiveKitAPIKey, c.RTC.LiveKitAPISecret = lk.URL, "test", "test-secret"
	})
	sent := 0
	api.SetFCMForTest(a, func(context.Context, string, string, time.Duration, bool) error { sent++; return nil })
	host, token := createOrgUser(t, st, "ring-guest-host", "ringguesthost", "user", replicaOrgA)
	if rec := doBearerJSON(t, a, http.MethodPut, "/api/v1/push/native", token, map[string]any{"transport": "fcm", "token": "tokG", "capabilities": []string{"ring.v1"}}, nil); rec.Code != http.StatusNoContent {
		t.Fatalf("register: %d %s", rec.Code, rec.Body.String())
	}
	if _, _, err := st.Chat().SetTenantAllowMeetingGuests(context.Background(), replicaOrgA, true); err != nil {
		t.Fatal(err)
	}
	meeting := putMeeting(t, a, "ring-guest", replicaOrgA, host.SSOSubject)
	gid, secret := guestKnock(t, a, meeting.token)
	if rec := doBearerJSON(t, a, http.MethodPost, "/api/v1/rooms/"+meeting.roomID+"/lobby/"+gid+"/admit", token, nil, nil); rec.Code != http.StatusOK {
		t.Fatalf("admit: %d %s", rec.Code, rec.Body.String())
	}
	req := httptest.NewRequest(http.MethodPost, "/api/v1/rooms/"+meeting.roomID+"/calls/guest/"+meeting.token+"/join", strings.NewReader(`{"direct_rules":1,"audio":true}`))
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("X-Guest-Session", secret)
	rec := httptest.NewRecorder()
	a.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("guest join: %d %s", rec.Code, rec.Body.String())
	}
	if due, err := st.Chat().DueWakes(context.Background(), 10, 0, 0); err != nil || len(due) != 0 {
		t.Fatalf("wakes after a guest start: %v %v", due, err)
	}
	api.RingTickForTest(a, context.Background())
	if sent != 0 {
		t.Fatal("a guest's call rang a member")
	}
}

// The sender settles every wake: a transport with no sender drops it, a transient failure is
// retried and dropped after three attempts, and FCM UNREGISTERED or a UnifiedPush 410 drops
// it and deletes the target (fenced by its generation).
func TestRingWorkerOutcomes(t *testing.T) {
	t.Parallel()
	setup := func(t *testing.T, fcm bool) (*ringRig, string, string) {
		r := newRingRig(t)
		alice, aliceTok := createChatTestUser(t, r.st, "usr_wo_alice", "woalice", "user")
		bob, bobTok := createChatTestUser(t, r.st, "usr_wo_bob", "wobob", "user")
		room := r.room(alice.ID, bob.ID)
		if fcm {
			r.fcmDevice(bobTok, "tokW")
		} else {
			r.upDevice(bobTok)
		}
		r.join(aliceTok, room, nil)
		return r, bobTok, bob.ID
	}
	wakeLeft := func(r *ringRig) (sealed, sent bool) {
		var w sql.NullString
		var at sql.NullInt64
		if err := r.q(`SELECT wake_sealed, sent_at FROM push_wakes WHERE kind = 'ring'`).Scan(&w, &at); err != nil {
			r.t.Fatal(err)
		}
		return w.Valid, at.Valid
	}
	t.Run("no sender", func(t *testing.T) {
		t.Parallel()
		r, _, _ := setup(t, true)
		api.SetFCMForTest(r.srv, nil)
		r.tick()
		if sealed, sent := wakeLeft(r); sealed || sent {
			t.Fatalf("wake kept (sealed %v, sent %v)", sealed, sent)
		}
	})
	t.Run("transient", func(t *testing.T) {
		t.Parallel()
		r, _, _ := setup(t, true)
		r.mu.Lock()
		r.fcmErr = errors.New("fcm send failed: status 503 UNAVAILABLE")
		r.mu.Unlock()
		for i := 1; i <= 3; i++ {
			r.exec(`UPDATE push_wakes SET send_after = 0`)
			r.tick()
			if sealed, _ := wakeLeft(r); sealed != (i < 3) {
				t.Fatalf("attempt %d: sealed %v", i, sealed)
			}
		}
	})
	t.Run("fcm unregistered", func(t *testing.T) {
		t.Parallel()
		r, bobTok, _ := setup(t, true)
		r.mu.Lock()
		r.fcmErr = push.ErrFCMUnregistered
		r.mu.Unlock()
		r.tick()
		if nativeTargetOf(t, r.st, bobTok) != nil {
			t.Fatal("dead token's target kept")
		}
		if sealed, _ := wakeLeft(r); sealed || r.count(`SELECT COUNT(*) FROM call_rings WHERE state = 'cancelled'`) != 1 {
			t.Fatal("wake or ring left open")
		}
	})
	t.Run("unifiedpush gone", func(t *testing.T) {
		t.Parallel()
		r, bobTok, _ := setup(t, false)
		r.mu.Lock()
		r.upCode = http.StatusGone
		r.mu.Unlock()
		r.tick()
		if nativeTargetOf(t, r.st, bobTok) != nil {
			t.Fatal("gone endpoint's target kept")
		}
	})
	t.Run("sent", func(t *testing.T) {
		t.Parallel()
		r, bobTok, _ := setup(t, true)
		before := nativeTargetOf(t, r.st, bobTok)
		time.Sleep(5 * time.Millisecond)
		r.tick()
		r.delivered(nil, true)
		if sealed, sent := wakeLeft(r); sealed || !sent {
			t.Fatalf("sealed %v sent %v", sealed, sent)
		}
		if after := nativeTargetOf(t, r.st, bobTok); after == nil || after.LastOKAt <= before.LastOKAt {
			t.Fatal("last_ok_at not recorded")
		}
	})
}

// A slow UnifiedPush endpoint holds only its own send: the tick returns at once, and other
// devices' wakes go out while it hangs.
func TestRingWorkerSlowTenantDoesNotStarveOthers(t *testing.T) {
	t.Parallel()
	r := newRingRig(t)
	alice, aliceTok := createChatTestUser(t, r.st, "usr_sl_alice", "slalice", "user")
	bob, bobTok := createChatTestUser(t, r.st, "usr_sl_bob", "slbob", "user")
	carol, carolTok := createChatTestUser(t, r.st, "usr_sl_carol", "slcarol", "user")
	room := r.room(alice.ID, bob.ID, carol.ID)
	dev := r.upDevice(bobTok)
	r.fcmDevice(carolTok, "tokC")
	block := make(chan struct{})
	var once sync.Once
	unblock := func() { once.Do(func() { close(block) }) }
	t.Cleanup(unblock)
	r.mu.Lock()
	r.upBlock = block
	r.mu.Unlock()

	r.join(aliceTok, room, map[string]any{"audio": true})
	done := make(chan struct{})
	go func() { api.RingTickNoWaitForTest(r.srv, context.Background()); close(done) }()
	select {
	case <-done:
	case <-time.After(2 * time.Second):
		t.Fatal("the tick waited on a hung push endpoint")
	}
	r.delivered(nil, true)                                 // carol's FCM wake, while bob's endpoint hangs
	api.RingTickNoWaitForTest(r.srv, context.Background()) // passes bob's in-flight wake by
	unblock()
	api.WaitWakeSendsForTest(r.srv)
	r.delivered(dev, true)
	r.nothingDelivered() // the in-flight wake was not sent twice
}

// One member's hung UnifiedPush devices hold at most wakeUserMax sends: another member of
// the same org still gets rung while they hang.
func TestRingWorkerSlowMemberDoesNotStarveOrg(t *testing.T) {
	t.Parallel()
	r := newRingRig(t)
	alice, aliceTok := createChatTestUser(t, r.st, "usr_sm_alice", "smalice", "user")
	bob, bobTok := createChatTestUser(t, r.st, "usr_sm_bob", "smbob", "user")
	carol, carolTok := createChatTestUser(t, r.st, "usr_sm_carol", "smcarol", "user")
	room := r.room(alice.ID, bob.ID, carol.ID)
	r.upDevice(bobTok)
	for range 3 {
		r.upDevice(r.session(bob.ID, time.Now().Add(time.Hour)))
	}
	r.fcmDevice(carolTok, "tokC")
	block := make(chan struct{})
	var once sync.Once
	unblock := func() { once.Do(func() { close(block) }) }
	t.Cleanup(unblock)
	r.mu.Lock()
	r.upBlock = block
	r.mu.Unlock()

	r.join(aliceTok, room, map[string]any{"audio": true})
	// Bob's wakes are the oldest, so a batch capped only per org would pick all four.
	r.exec(`UPDATE push_wakes SET send_after = send_after - 1000 WHERE ring_id IN (SELECT id FROM call_rings WHERE target_user_id = ?)`, bob.ID)
	api.RingTickNoWaitForTest(r.srv, context.Background())
	r.delivered(nil, true) // carol's FCM wake, while bob's four endpoints hang
	unblock()
	api.WaitWakeSendsForTest(r.srv)
}
