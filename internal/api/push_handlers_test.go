package api_test

import (
	"context"
	"crypto/ecdh"
	"crypto/rand"
	"encoding/base64"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"reflect"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/Busnes-app/ky-primitives/applysetup"
	"github.com/Busnes-app/ky_server_base/internal/api"
	"github.com/Busnes-app/ky_server_base/internal/config"
	"github.com/Busnes-app/ky_server_base/internal/crypto"
	"github.com/Busnes-app/ky_server_base/internal/push"
	"github.com/Busnes-app/ky_server_base/internal/store"
	"github.com/Busnes-app/ky_server_base/internal/testdb"
)

func newTestPushKeys(t *testing.T) (p256dh, auth string) {
	t.Helper()
	priv, err := ecdh.P256().GenerateKey(rand.Reader)
	if err != nil {
		t.Fatalf("generate p256dh: %v", err)
	}
	authBytes := make([]byte, 16)
	_, _ = rand.Read(authBytes)
	return base64.RawURLEncoding.EncodeToString(priv.PublicKey().Bytes()),
		base64.RawURLEncoding.EncodeToString(authBytes)
}

func newPushTestServer(t *testing.T, allowPrivate bool) (*api.Server, store.Store) {
	t.Helper()
	st := openTestStore(t, testdb.Config(t))

	cfg := &config.Config{
		Server: config.ServerConfig{
			AppName: "KyMessages",
			AppURL:  "https://chat.example.com",
		},
		Database: config.DatabaseConfig{
			DataDir: t.TempDir(),
		},
		Security: config.SecurityConfig{
			SessionTTL: 24 * time.Hour,
		},
		Push: config.PushConfig{
			AllowPrivate: allowPrivate,
		},
	}
	srv := api.NewServer(cfg, st)
	t.Cleanup(func() { srv.WaitDetached() })
	return srv, st
}

func TestPushBootstrapAndSSRFRejection(t *testing.T) {
	t.Parallel()
	srv, st := newPushTestServer(t, false)
	_, aliceTok := createChatTestUser(t, st, "usr_p_alice", "alice", "user")

	// Bootstrap exposes VAPID public key.
	rec := doBearerJSON(t, srv, http.MethodGet, "/api/v1/bootstrap", aliceTok, nil, nil)
	if rec.Code != http.StatusOK {
		t.Fatalf("bootstrap status %d: %s", rec.Code, rec.Body.String())
	}
	var boot struct {
		Push struct {
			Available      bool   `json:"available"`
			VAPIDPublicKey string `json:"vapid_public_key"`
		} `json:"push"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &boot); err != nil {
		t.Fatalf("decode bootstrap: %v", err)
	}
	if !boot.Push.Available || len(boot.Push.VAPIDPublicKey) < 80 {
		t.Fatalf("expected valid VAPID key in bootstrap, got %+v", boot.Push)
	}

	p256dh, auth := newTestPushKeys(t)

	// SSRF / bad endpoints MUST be rejected with 400.
	badEndpoints := []string{
		"http://fcm.googleapis.com/fcm/send/abc",
		"https://127.0.0.1/push",
		"https://169.254.169.254/latest/meta-data/",
		"https://10.0.0.1/push",
		"https://localhost/push",
		"https://fcm.googleapis.com:8443/fcm/send/abc",
	}
	for _, ep := range badEndpoints {
		rec := doBearerJSON(t, srv, http.MethodPost, "/api/v1/push/subscriptions", aliceTok, map[string]any{
			"endpoint": ep,
			"keys":     map[string]string{"p256dh": p256dh, "auth": auth},
		}, nil)
		if rec.Code != http.StatusBadRequest {
			t.Errorf("endpoint %q: expected 400, got %d (%s)", ep, rec.Code, rec.Body.String())
		}
	}

	// Bad keys MUST be rejected with 400.
	rec = doBearerJSON(t, srv, http.MethodPost, "/api/v1/push/subscriptions", aliceTok, map[string]any{
		"endpoint": "https://fcm.googleapis.com/fcm/send/valid-ep",
		"keys":     map[string]string{"p256dh": "not-a-key", "auth": auth},
	}, nil)
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("bad p256dh: expected 400, got %d", rec.Code)
	}

	// Valid public push endpoint succeeds and hides secrets in JSON response.
	rec = doBearerJSON(t, srv, http.MethodPost, "/api/v1/push/subscriptions", aliceTok, map[string]any{
		"endpoint": "https://fcm.googleapis.com/fcm/send/valid-ep",
		"keys":     map[string]string{"p256dh": p256dh, "auth": auth},
	}, nil)
	if rec.Code != http.StatusCreated {
		t.Fatalf("valid register: expected 201, got %d (%s)", rec.Code, rec.Body.String())
	}
	if strings.Contains(rec.Body.String(), p256dh) || strings.Contains(rec.Body.String(), auth) {
		t.Fatalf("push response leaked p256dh or auth secret: %s", rec.Body.String())
	}
}

func TestPushMessageNotifyModesCallsAndGonePruning(t *testing.T) {
	t.Parallel()
	srv, st := newPushTestServer(t, true)
	alice, aliceTok := createChatTestUser(t, st, "usr_pd_alice", "alice", "user")
	bob, bobTok := createChatTestUser(t, st, "usr_pd_bob", "bob", "user")

	// Start fake TLS Web Push endpoint.
	type receivedPush struct {
		Path    string
		Urgency string
		TTL     string
		Enc     string
		Auth    string
	}
	gotCh := make(chan receivedPush, 16)
	var returnGone atomic.Bool

	pushSrv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if returnGone.Load() {
			w.WriteHeader(http.StatusGone)
			return
		}
		gotCh <- receivedPush{
			Path:    r.URL.Path,
			Urgency: r.Header.Get("Urgency"),
			TTL:     r.Header.Get("TTL"),
			Enc:     r.Header.Get("Content-Encoding"),
			Auth:    r.Header.Get("Authorization"),
		}
		w.WriteHeader(http.StatusCreated)
	}))
	defer pushSrv.Close()

	vapidKey, err := push.GenerateVAPIDKey()
	if err != nil {
		t.Fatalf("GenerateVAPIDKey: %v", err)
	}
	sender := push.NewSender(push.SenderOptions{
		VAPID:        vapidKey,
		Subject:      "mailto:ops@example.com",
		AllowPrivate: true,
		TLSConfig:    pushSrv.Client().Transport.(*http.Transport).TLSClientConfig,
	})
	disp := push.NewDispatcher(sender, func(ctx context.Context, subID string) {
		_ = st.Chat().DeletePushSubscriptionInternal(ctx, subID)
	}, nil)
	srv.SetPushDispatcher(disp)

	// Create channel with Alice + Bob.
	rm := &store.Room{
		TenantID:  store.DefaultTenantID,
		Kind:      store.RoomKindChannel,
		Name:      "engineering",
		CreatedBy: alice.ID,
	}
	if err := st.Chat().CreateRoom(context.Background(), rm, []string{alice.ID, bob.ID}); err != nil {
		t.Fatalf("CreateRoom: %v", err)
	}

	// Register push subscription for Bob.
	p256dh, auth := newTestPushKeys(t)
	rec := doBearerJSON(t, srv, http.MethodPost, "/api/v1/push/subscriptions", bobTok, map[string]any{
		"endpoint": pushSrv.URL + "/bob",
		"keys":     map[string]string{"p256dh": p256dh, "auth": auth},
	}, nil)
	if rec.Code != http.StatusCreated {
		t.Fatalf("register bob sub: %d %s", rec.Code, rec.Body.String())
	}

	// 1. Default notify_mode ("all"): Alice sends message -> Bob receives Web Push.
	rec = doBearerJSON(t, srv, http.MethodPost, "/api/v1/rooms/"+rm.ID+"/messages", aliceTok, map[string]any{
		"body":     testEnvelope("Hello engineering!"),
		"encoding": "e2ee_room_v1",
	}, nil)
	if rec.Code != http.StatusCreated {
		t.Fatalf("send msg 1: %d %s", rec.Code, rec.Body.String())
	}
	select {
	case p := <-gotCh:
		if p.Path != "/bob" || p.Enc != "aes128gcm" || !strings.HasPrefix(p.Auth, "vapid t=") {
			t.Fatalf("unexpected push headers: %+v", p)
		}
	case <-time.After(3 * time.Second):
		t.Fatalf("timed out waiting for message push")
	}

	// 2. Switch Bob to "mentions": plain message without @bob -> NO push.
	rec = doBearerJSON(t, srv, http.MethodPut, "/api/v1/rooms/"+rm.ID+"/notifications", bobTok, map[string]any{
		"notify_mode": "mentions",
	}, nil)
	if rec.Code != http.StatusOK {
		t.Fatalf("update notify_mode mentions: %d %s", rec.Code, rec.Body.String())
	}
	rec = doBearerJSON(t, srv, http.MethodPost, "/api/v1/rooms/"+rm.ID+"/messages", aliceTok, map[string]any{
		"body":     testEnvelope("Just chatting without mentioning anyone"),
		"encoding": "e2ee_room_v1",
	}, nil)
	if rec.Code != http.StatusCreated {
		t.Fatalf("send msg 2: %d", rec.Code)
	}
	select {
	case p := <-gotCh:
		t.Fatalf("unexpected push when notify_mode=mentions and not mentioned: %+v", p)
	case <-time.After(200 * time.Millisecond):
	}

	// The server cannot read an encrypted message, so it cannot see an @bob inside one: in
	// "mentions" mode an encrypted channel message never pushes. (Plaintext mention matching,
	// still used for bot messages, is covered by TestBodyHasMention.)
	rec = doBearerJSON(t, srv, http.MethodPost, "/api/v1/rooms/"+rm.ID+"/messages", aliceTok, sealed("Hey @Bob, can you check this?", nil), nil)
	if rec.Code != http.StatusCreated {
		t.Fatalf("send msg 3: %d", rec.Code)
	}
	select {
	case p := <-gotCh:
		t.Fatalf("unexpected push for an encrypted message in mentions mode: %+v", p)
	case <-time.After(200 * time.Millisecond):
	}

	// 3. Incoming call start -> high-urgency TTL=60 push!
	rec = doBearerJSON(t, srv, http.MethodPost, "/api/v1/rooms/"+rm.ID+"/calls/join", aliceTok, map[string]any{
		"audio": true,
	}, nil)
	if rec.Code != http.StatusOK {
		t.Fatalf("call join: %d %s", rec.Code, rec.Body.String())
	}
	select {
	case p := <-gotCh:
		if p.Urgency != "high" || p.TTL != "60" {
			t.Fatalf("expected high urgency TTL=60 for call push, got %+v", p)
		}
	case <-time.After(3 * time.Second):
		t.Fatalf("timed out waiting for call push")
	}

	// 4. Switch Bob to "mute" -> even @bob does NOT trigger push!
	rec = doBearerJSON(t, srv, http.MethodPut, "/api/v1/rooms/"+rm.ID+"/notifications", bobTok, map[string]any{
		"notify_mode": "mute",
	}, nil)
	if rec.Code != http.StatusOK {
		t.Fatalf("update notify_mode mute: %d", rec.Code)
	}
	rec = doBearerJSON(t, srv, http.MethodPost, "/api/v1/rooms/"+rm.ID+"/messages", aliceTok, map[string]any{
		"body":     testEnvelope("Hey @bob are you there?"),
		"encoding": "e2ee_room_v1",
	}, nil)
	if rec.Code != http.StatusCreated {
		t.Fatalf("send msg 4: %d", rec.Code)
	}
	select {
	case p := <-gotCh:
		t.Fatalf("unexpected push when room is muted: %+v", p)
	case <-time.After(200 * time.Millisecond):
	}

	// 5. HTTP 410 Gone automatically prunes Bob's stale subscription from DB.
	_ = doBearerJSON(t, srv, http.MethodPut, "/api/v1/rooms/"+rm.ID+"/notifications", bobTok, map[string]any{
		"notify_mode": "all",
	}, nil)
	returnGone.Store(true)
	_ = doBearerJSON(t, srv, http.MethodPost, "/api/v1/rooms/"+rm.ID+"/messages", aliceTok, map[string]any{
		"body":     testEnvelope("Trigger 410 cleanup"),
		"encoding": "e2ee_room_v1",
	}, nil)

	deadline := time.Now().Add(3 * time.Second)
	for time.Now().Before(deadline) {
		subs, _ := st.Chat().ListPushSubscriptions(context.Background(), store.DefaultTenantID, bob.ID)
		if len(subs) == 0 {
			return
		}
		time.Sleep(30 * time.Millisecond)
	}
	t.Fatalf("expected 410 Gone to prune Bob's push subscription")
}

func attachTestPushDispatcher(t *testing.T, srv *api.Server, st store.Store, pushSrv *httptest.Server) {
	t.Helper()
	vapidKey, err := push.GenerateVAPIDKey()
	if err != nil {
		t.Fatalf("GenerateVAPIDKey: %v", err)
	}
	sender := push.NewSender(push.SenderOptions{
		VAPID:        vapidKey,
		Subject:      "mailto:ops@example.com",
		AllowPrivate: true,
		TLSConfig:    pushSrv.Client().Transport.(*http.Transport).TLSClientConfig,
	})
	disp := push.NewDispatcher(sender, func(ctx context.Context, subID string) {
		_ = st.Chat().DeletePushSubscriptionInternal(ctx, subID)
	}, nil)
	srv.SetPushDispatcher(disp)
}

// P1 verify: installer-managed deactivation deletes push_subscriptions AND ListPushRecipients
// excludes non-active accounts so neither message nor call pushes reach revoked users.
func TestPushExcludedForRevokedAndInstallerDeactivatedUsers(t *testing.T) {
	t.Parallel()
	srv, st := newPushTestServer(t, true)
	ctx := context.Background()

	gotPaths := make(chan string, 16)
	fakePush := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotPaths <- r.URL.Path
		w.WriteHeader(http.StatusCreated)
	}))
	t.Cleanup(fakePush.Close)
	attachTestPushDispatcher(t, srv, st, fakePush)

	// Provision installer-managed user ("daily") alongside regular users.
	bundle := applysetup.Common{
		Schema:  applysetup.Schema,
		Service: "kymessage",
		SetupID: "12345678-1234-1234-1234-123456789abc",
		SSO: &applysetup.SSO{
			IssuerURL:           "https://identity.example",
			ClientID:            "message",
			ClientSecretFile:    "/data/installer/client.secret",
			DirectorySecretFile: "/data/installer/directory.secret",
			RedirectURI:         "https://message.example/api/sso/kyidentity/callback",
		},
		Admins:   []applysetup.Identity{{Issuer: "https://identity.example", Subject: "owner", Username: "owner-admin"}},
		Everyday: []applysetup.Identity{{Issuer: "https://identity.example", Subject: "daily", Username: "everyday"}},
	}
	if _, err := st.ApplyInstaller(ctx, bundle, false); err != nil {
		t.Fatalf("ApplyInstaller: %v", err)
	}
	managedUser, err := st.Users().GetUserBySSO(ctx, "kyidentity", "daily")
	if err != nil {
		t.Fatalf("GetUserBySSO(daily): %v", err)
	}

	alice, aliceTok := createChatTestUser(t, st, "usr_rev_alice", "alice-rev", "user")
	inactiveUser, _ := createChatTestUser(t, st, "usr_rev_bob", "bob-rev", "user")
	activeUser, _ := createChatTestUser(t, st, "usr_rev_carol", "carol-rev", "user")
	botUser, botTok := createChatTestUser(t, st, "usr_rev_bot", "bot-rev", "bot")

	rm := &store.Room{
		TenantID:  store.DefaultTenantID,
		Kind:      store.RoomKindChannel,
		Name:      "revocation-room",
		CreatedBy: alice.ID,
	}
	if err := st.Chat().CreateRoom(ctx, rm, []string{alice.ID, managedUser.ID, inactiveUser.ID, activeUser.ID, botUser.ID}); err != nil {
		t.Fatalf("CreateRoom: %v", err)
	}

	register := func(uid, suffix string) {
		p256dh, auth := newTestPushKeys(t)
		hash := "sess_" + uid + "_" + suffix
		owner, err := st.Users().GetUserByID(ctx, uid)
		if err != nil {
			t.Fatal(err)
		}
		if err := st.Sessions().CreateSession(ctx, &store.Session{TokenHash: hash, UserID: uid, CreatedAt: time.Now(), ExpiresAt: time.Now().Add(time.Hour)}, owner.PasswordHash); err != nil {
			t.Fatalf("CreateSession(%s): %v", suffix, err)
		}
		if _, err := st.Chat().UpsertPushSubscription(ctx, hash, &store.PushSubscription{
			TenantID:   store.DefaultTenantID,
			UserID:     uid,
			Endpoint:   fakePush.URL + "/push/" + suffix,
			P256DH:     p256dh,
			AuthSecret: auth,
		}, 10); err != nil {
			t.Fatalf("UpsertPushSubscription(%s): %v", suffix, err)
		}
	}
	register(managedUser.ID, "managed")
	register(inactiveUser.ID, "inactive")
	register(activeUser.ID, "active")
	// A bot holding an ordinary member role and a subscription stored before bots were refused.
	register(botUser.ID, "bot")
	p256dh, auth := newTestPushKeys(t)
	rec := doBearerJSON(t, srv, http.MethodPost, "/api/v1/push/subscriptions", botTok, map[string]any{
		"endpoint": fakePush.URL + "/push/bot-new",
		"keys":     map[string]string{"p256dh": p256dh, "auth": auth},
	}, nil)
	if rec.Code != http.StatusForbidden {
		t.Fatalf("bot push registration: expected 403, got %d (%s)", rec.Code, rec.Body.String())
	}

	// 1. Deactivate installer-managed user via ApplyInstallerDirectory -> must delete push_subscriptions.
	revokedID, _, err := st.ApplyInstallerDirectory(ctx, bundle.SSO.IssuerURL, "daily", "user.deactivated", "1", "digest-deact", false, false, false, "", 0)
	if err != nil || revokedID != managedUser.ID {
		t.Fatalf("ApplyInstallerDirectory deactivation = (%q, %v), want (%q, nil)", revokedID, err, managedUser.ID)
	}
	managedSubs, err := st.Chat().ListPushSubscriptions(ctx, store.DefaultTenantID, managedUser.ID)
	if err != nil {
		t.Fatalf("ListPushSubscriptions(managed): %v", err)
	}
	if len(managedSubs) != 0 {
		t.Fatalf("expected installer deactivation to delete push_subscriptions, still had %d", len(managedSubs))
	}

	// 2. Defense-in-depth: mark inactiveUser inactive directly without clearing push_subscriptions.
	inactiveUser.Status = "inactive"
	if err := st.Users().UpdateUser(ctx, inactiveUser); err != nil {
		t.Fatalf("UpdateUser(inactive): %v", err)
	}

	// 3. Send a message: ONLY activeUser should receive a push.
	rec = doBearerJSON(t, srv, http.MethodPost, "/api/v1/rooms/"+rm.ID+"/messages", aliceTok, map[string]any{
		"body":     testEnvelope("Secret message after revocation"),
		"encoding": "e2ee_room_v1",
	}, nil)
	if rec.Code != http.StatusCreated {
		t.Fatalf("send msg: %d %s", rec.Code, rec.Body.String())
	}
	select {
	case path := <-gotPaths:
		if path != "/push/active" {
			t.Fatalf("expected push only for /push/active, got %q", path)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("timed out waiting for active user's message push")
	}
	select {
	case extra := <-gotPaths:
		t.Fatalf("unexpected message push delivered to revoked user: %q", extra)
	case <-time.After(200 * time.Millisecond):
	}

	// 4. Start a call: ONLY activeUser should receive a call push.
	rec = doBearerJSON(t, srv, http.MethodPost, "/api/v1/rooms/"+rm.ID+"/calls/join", aliceTok, map[string]any{
		"audio": true,
	}, nil)
	if rec.Code != http.StatusOK {
		t.Fatalf("call join: %d %s", rec.Code, rec.Body.String())
	}
	select {
	case path := <-gotPaths:
		if path != "/push/active" {
			t.Fatalf("expected call push only for /push/active, got %q", path)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("timed out waiting for active user's call push")
	}
	select {
	case extra := <-gotPaths:
		t.Fatalf("unexpected call push delivered to revoked user: %q", extra)
	case <-time.After(200 * time.Millisecond):
	}
}

// P2 verify: reusing a browser push endpoint under a new account transfers ownership atomically
// and stops delivering the previous account's messages to the shared browser.
func TestPushEndpointOwnershipTransfersOnAccountSwitch(t *testing.T) {
	t.Parallel()
	srv, st := newPushTestServer(t, true)
	ctx := context.Background()

	gotPaths := make(chan string, 16)
	fakePush := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotPaths <- r.URL.Path
		w.WriteHeader(http.StatusCreated)
	}))
	t.Cleanup(fakePush.Close)
	attachTestPushDispatcher(t, srv, st, fakePush)

	userA, tokA := createChatTestUser(t, st, "usr_sw_a", "shared-a", "user")
	userB, tokB := createChatTestUser(t, st, "usr_sw_b", "shared-b", "user")
	sender, senderTok := createChatTestUser(t, st, "usr_sw_sender", "shared-sender", "user")

	roomA := &store.Room{TenantID: store.DefaultTenantID, Kind: store.RoomKindChannel, Name: "private-a", CreatedBy: sender.ID}
	if err := st.Chat().CreateRoom(ctx, roomA, []string{sender.ID, userA.ID}); err != nil {
		t.Fatalf("CreateRoom(roomA): %v", err)
	}
	roomB := &store.Room{TenantID: store.DefaultTenantID, Kind: store.RoomKindChannel, Name: "private-b", CreatedBy: sender.ID}
	if err := st.Chat().CreateRoom(ctx, roomB, []string{sender.ID, userB.ID}); err != nil {
		t.Fatalf("CreateRoom(roomB): %v", err)
	}

	sharedEndpoint := fakePush.URL + "/push/shared-browser"
	p256dhA, authA := newTestPushKeys(t)
	rec := doBearerJSON(t, srv, http.MethodPost, "/api/v1/push/subscriptions", tokA, map[string]any{
		"endpoint": sharedEndpoint,
		"keys":     map[string]string{"p256dh": p256dhA, "auth": authA},
	}, nil)
	if rec.Code != http.StatusCreated {
		t.Fatalf("subscribe userA: %d %s", rec.Code, rec.Body.String())
	}
	subsA, _ := st.Chat().ListPushSubscriptions(ctx, store.DefaultTenantID, userA.ID)
	if len(subsA) != 1 {
		t.Fatalf("expected 1 sub for userA, got %d", len(subsA))
	}
	oldID := subsA[0].ID

	// The browser retains its subscription keys when switching accounts.
	p256dhB, authB := p256dhA, authA
	rec = doBearerJSON(t, srv, http.MethodPost, "/api/v1/push/subscriptions", tokB, map[string]any{
		"endpoint": sharedEndpoint,
		"keys":     map[string]string{"p256dh": p256dhB, "auth": authB},
	}, nil)
	if rec.Code != http.StatusCreated {
		t.Fatalf("subscribe userB: %d %s", rec.Code, rec.Body.String())
	}

	subsA, err := st.Chat().ListPushSubscriptions(ctx, store.DefaultTenantID, userA.ID)
	if err != nil {
		t.Fatalf("ListPushSubscriptions(userA): %v", err)
	}
	if len(subsA) != 0 {
		t.Fatalf("expected userA to lose endpoint on account switch, still has %d rows", len(subsA))
	}
	subsB, err := st.Chat().ListPushSubscriptions(ctx, store.DefaultTenantID, userB.ID)
	if err != nil {
		t.Fatalf("ListPushSubscriptions(userB): %v", err)
	}
	if len(subsB) != 1 || subsB[0].ID == oldID || subsB[0].P256DH != p256dhB || subsB[0].AuthSecret != authB {
		t.Fatalf("expected fresh subscription owned by userB, got %+v (oldID=%q)", subsB, oldID)
	}

	// Posting to user A's private room MUST NOT push to the shared browser.
	rec = doBearerJSON(t, srv, http.MethodPost, "/api/v1/rooms/"+roomA.ID+"/messages", senderTok, map[string]any{
		"body":     testEnvelope("Confidential for User A only"),
		"encoding": "e2ee_room_v1",
	}, nil)
	if rec.Code != http.StatusCreated {
		t.Fatalf("send roomA: %d %s", rec.Code, rec.Body.String())
	}
	select {
	case leaked := <-gotPaths:
		t.Fatalf("User A's message leaked to User B's shared browser endpoint: %q", leaked)
	case <-time.After(250 * time.Millisecond):
	}

	// Posting to user B's private room MUST push to the shared browser.
	rec = doBearerJSON(t, srv, http.MethodPost, "/api/v1/rooms/"+roomB.ID+"/messages", senderTok, map[string]any{
		"body":     testEnvelope("Hello User B"),
		"encoding": "e2ee_room_v1",
	}, nil)
	if rec.Code != http.StatusCreated {
		t.Fatalf("send roomB: %d %s", rec.Code, rec.Body.String())
	}
	select {
	case path := <-gotPaths:
		if path != "/push/shared-browser" {
			t.Fatalf("unexpected push path: %q", path)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("timed out waiting for User B's push notification")
	}
}

// Signing out removes the push subscription the browser names, in the same request, and no other.
func TestLogoutDropsTheNamedPushSubscription(t *testing.T) {
	t.Parallel()
	srv, st := newPushTestServer(t, true)
	ctx := context.Background()
	alice, aliceTok := createChatTestUser(t, st, "usr_lo_alice", "alice-lo", "user")
	for _, ep := range []string{"https://push.example/this-browser", "https://push.example/other-device"} {
		p256dh, auth := newTestPushKeys(t)
		if _, err := st.Chat().UpsertPushSubscription(ctx, crypto.SHA256Hex([]byte(aliceTok)), &store.PushSubscription{
			TenantID: store.DefaultTenantID, UserID: alice.ID, Endpoint: ep, P256DH: p256dh, AuthSecret: auth,
		}, 10); err != nil {
			t.Fatalf("UpsertPushSubscription(%s): %v", ep, err)
		}
	}
	rec := doBearerJSON(t, srv, http.MethodPost, "/api/auth/logout", aliceTok, map[string]any{"push_endpoint": "https://push.example/this-browser"}, nil)
	if rec.Code != http.StatusOK {
		t.Fatalf("logout = %d: %s", rec.Code, rec.Body.String())
	}
	subs, err := st.Chat().ListPushSubscriptions(ctx, store.DefaultTenantID, alice.ID)
	if err != nil {
		t.Fatal(err)
	}
	if len(subs) != 1 || subs[0].Endpoint != "https://push.example/other-device" {
		t.Fatalf("subscriptions after logout = %+v, want only the other device", subs)
	}
}

func TestPushEndpointTransferRequiresBothKeys(t *testing.T) {
	t.Parallel()
	for _, multi := range []bool{false, true} {
		name := "single"
		if multi {
			name = "multi"
		}
		t.Run(name, func(t *testing.T) {
			var srv *api.Server
			var st store.Store
			var owner, next *store.User
			var ownerToken, nextToken string
			ownerTenant, nextTenant := store.DefaultTenantID, store.DefaultTenantID
			if multi {
				srv, st, _ = newMultiTenantTestServer(t)
				ownerTenant = "00000000-0000-4000-8000-00000000000b"
				nextTenant = "00000000-0000-4000-8000-00000000000a"
				owner, ownerToken = createOrgUser(t, st, "push_owner", "push-owner", "user", ownerTenant)
				next, nextToken = createOrgUser(t, st, "push_next", "push-next", "user", nextTenant)
			} else {
				srv, st = newPushTestServer(t, false)
				owner, ownerToken = createChatTestUser(t, st, "push_owner", "push-owner", "user")
				next, nextToken = createChatTestUser(t, st, "push_next", "push-next", "user")
			}
			ctx := context.Background()
			endpoint := "https://push.example/shared-browser"
			p256dh, authSecret := newTestPushKeys(t)
			register := func(token, key, secret string) *httptest.ResponseRecorder {
				t.Helper()
				return doBearerJSON(t, srv, http.MethodPost, "/api/v1/push/subscriptions", token, map[string]any{
					"endpoint": endpoint, "keys": map[string]string{"p256dh": key, "auth": secret},
				}, nil)
			}
			if rec := register(ownerToken, p256dh, authSecret); rec.Code != http.StatusCreated {
				t.Fatalf("register owner: %d %s", rec.Code, rec.Body.String())
			}
			before, err := st.Chat().ListPushSubscriptions(ctx, ownerTenant, owner.ID)
			if err != nil || len(before) != 1 {
				t.Fatalf("owner subscriptions: %v %v", before, err)
			}
			otherKey, otherSecret := newTestPushKeys(t)
			for _, keys := range [][2]string{{otherKey, otherSecret}, {p256dh, otherSecret}, {otherKey, authSecret}} {
				rec := register(nextToken, keys[0], keys[1])
				if rec.Code != http.StatusBadRequest || rec.Body.String() != "{\"error\":\"Invalid push subscription\"}\n" {
					t.Fatalf("refusal: %d %s", rec.Code, rec.Body.String())
				}
				after, err := st.Chat().ListPushSubscriptions(ctx, ownerTenant, owner.ID)
				if err != nil || !reflect.DeepEqual(before, after) {
					t.Fatalf("owner subscription changed: before=%+v after=%+v err=%v", before, after, err)
				}
				if subs, err := st.Chat().ListPushSubscriptions(ctx, nextTenant, next.ID); err != nil || len(subs) != 0 {
					t.Fatalf("refused registration created a row: %+v %v", subs, err)
				}
			}
			// A sign-in to another account on this browser retains the same keys.
			// Padded base64url represents the same subscription as the original encoding.
			if rec := register(nextToken, p256dh+"=", authSecret+"=="); rec.Code != http.StatusCreated {
				t.Fatalf("same-key account switch: %d %s", rec.Code, rec.Body.String())
			}
			if subs, err := st.Chat().ListPushSubscriptions(ctx, ownerTenant, owner.ID); err != nil || len(subs) != 0 {
				t.Fatalf("previous owner retains subscription: %+v %v", subs, err)
			}
			subs, err := st.Chat().ListPushSubscriptions(ctx, nextTenant, next.ID)
			if err != nil || len(subs) != 1 {
				t.Fatalf("new owner subscriptions: %+v %v", subs, err)
			}
			if subs[0].ID == before[0].ID || subs[0].UserID != next.ID || subs[0].TenantID != nextTenant || subs[0].P256DH != p256dh+"=" || subs[0].AuthSecret != authSecret+"==" {
				t.Fatalf("unexpected transferred subscription: %+v", subs[0])
			}
		})
	}
}

// D11: a notification's title and body never name the room; only the payload carries it, for
// the service worker to show by the user's choice.
func TestPushTitlesNameNoRoom(t *testing.T) {
	t.Parallel()
	room := &store.Room{ID: "rm_d11", Kind: store.RoomKindChannel, Name: "Project Nightjar"}
	msg, call := api.PushPayloadsForTest(room, "Alice")
	for _, p := range []push.Payload{msg, call} {
		if strings.Contains(p.Title+p.Body, "Nightjar") {
			t.Fatalf("notification text names the room: %+v", p)
		}
		if p.RoomName != "Project Nightjar" || p.RoomID != "rm_d11" {
			t.Fatalf("payload lost the room for an opted-in worker: %+v", p)
		}
	}
	if msg.Title != "Alice" || call.Title != "Incoming call from Alice" {
		t.Fatalf("titles = %q, %q", msg.Title, call.Title)
	}
}

func TestPushFanoutTenantActiveAndUserFilters(t *testing.T) {
	t.Parallel()

	newMultiPushEnv := func(t *testing.T, orgID string, admit bool) (*api.Server, store.Store, *httptest.Server, chan string) {
		t.Helper()
		ctx := context.Background()
		st := openTestStore(t, testdb.Config(t))
		cfg := &config.Config{
			Server:   config.ServerConfig{AppName: "KyMessages", AppURL: "https://chat.example.com"},
			Database: config.DatabaseConfig{DataDir: t.TempDir()},
			Security: config.SecurityConfig{SessionTTL: 24 * time.Hour, SessionIdleTTL: 8 * time.Hour, SessionSecret: "0123456789abcdef0123456789abcdef", CookieSecure: true},
			Tenancy:  config.TenancyConfig{Mode: config.TenancyMulti, StaffOrgID: testStaffOrg},
		}
		if err := api.EnsureTenancyMode(ctx, st, cfg.Tenancy); err != nil {
			t.Fatal(err)
		}
		if admit {
			admitOrg(t, st, orgID)
		} else {
			if _, err := st.Chat().EnsureTenant(ctx, orgID); err != nil {
				t.Fatal(err)
			}
		}
		srv := api.NewServer(cfg, st)
		t.Cleanup(func() { srv.CloseChat(); srv.WaitDetached() })

		gotPaths := make(chan string, 32)
		fakePush := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			gotPaths <- r.URL.Path
			w.WriteHeader(http.StatusCreated)
		}))
		t.Cleanup(fakePush.Close)
		attachTestPushDispatcher(t, srv, st, fakePush)
		return srv, st, fakePush, gotPaths
	}

	registerSub := func(t *testing.T, st store.Store, orgID, uid, baseURL, suffix string) {
		t.Helper()
		ctx := context.Background()
		p256dh, auth := newTestPushKeys(t)
		hash := "sess_pf_" + uid + "_" + suffix
		owner, err := st.Users().GetUserByID(ctx, uid)
		if err != nil {
			t.Fatal(err)
		}
		if err := st.Sessions().CreateSession(ctx, &store.Session{
			TokenHash: hash, UserID: uid, CreatedAt: time.Now(), ExpiresAt: time.Now().Add(time.Hour),
		}, owner.PasswordHash); err != nil {
			t.Fatalf("CreateSession(%s): %v", suffix, err)
		}
		if _, err := st.Chat().UpsertPushSubscription(ctx, hash, &store.PushSubscription{
			TenantID:   orgID,
			UserID:     uid,
			Endpoint:   baseURL + "/push/" + suffix,
			P256DH:     p256dh,
			AuthSecret: auth,
		}, 10); err != nil {
			t.Fatalf("UpsertPushSubscription(%s): %v", suffix, err)
		}
	}

	expectZeroPushes := func(t *testing.T, ch <-chan string, label string) {
		t.Helper()
		select {
		case got := <-ch:
			t.Fatalf("%s: expected 0 pushes, got %q", label, got)
		case <-time.After(200 * time.Millisecond):
		}
	}

	expectOnePush := func(t *testing.T, ch <-chan string, wantPath, label string) {
		t.Helper()
		select {
		case got := <-ch:
			if got != wantPath {
				t.Fatalf("%s: got push %q, want %q", label, got, wantPath)
			}
		case <-time.After(3 * time.Second):
			t.Fatalf("%s: timed out waiting for push %q", label, wantPath)
		}
		expectZeroPushes(t, ch, label+" extra")
	}

	t.Run("suspended_org_sends_zero_pushes", func(t *testing.T) {
		t.Parallel()
		ctx := context.Background()
		const orgID = "00000000-0000-4000-8000-00000000a101"
		srv, st, fakePush, gotPaths := newMultiPushEnv(t, orgID, true)

		sender, _ := createOrgUser(t, st, "u_ps_s1", "pss1", "user", orgID)
		target, _ := createOrgUser(t, st, "u_ps_t1", "pst1", "user", orgID)
		rm := &store.Room{TenantID: orgID, Kind: store.RoomKindChannel, Name: "susp-push", CreatedBy: sender.ID}
		if err := st.Chat().CreateRoom(ctx, rm, []string{sender.ID, target.ID}); err != nil {
			t.Fatal(err)
		}
		registerSub(t, st, orgID, target.ID, fakePush.URL, "target")

		// Active org baseline: both message push and call push deliver.
		api.DispatchMessagePushForTest(srv, ctx, orgID, rm.ID, &store.Message{
			ID: "m1", RoomID: rm.ID, SenderID: sender.ID, SenderName: "Sender", Encoding: store.MessageEncodingE2EERoomV1,
		})
		expectOnePush(t, gotPaths, "/push/target", "active message push")

		api.DispatchCallPushForTest(srv, ctx, orgID, rm.ID, sender.ID, "Sender")
		expectOnePush(t, gotPaths, "/push/target", "active call push")

		// Suspend the org -> 0 pushes for both message and call dispatch.
		if _, err := st.Chat().ApplyTenantLifecycle(ctx, orgID, store.TenantStatusSuspended, 2); err != nil {
			t.Fatal(err)
		}
		api.DispatchMessagePushForTest(srv, ctx, orgID, rm.ID, &store.Message{
			ID: "m2", RoomID: rm.ID, SenderID: sender.ID, SenderName: "Sender", Encoding: store.MessageEncodingE2EERoomV1,
		})
		expectZeroPushes(t, gotPaths, "suspended org message push")

		api.DispatchCallPushForTest(srv, ctx, orgID, rm.ID, sender.ID, "Sender")
		expectZeroPushes(t, gotPaths, "suspended org call push")
	})

	t.Run("pending_revocation_and_unready_org_send_zero_pushes", func(t *testing.T) {
		t.Parallel()
		ctx := context.Background()
		const pendingOrg = "00000000-0000-4000-8000-00000000a102"
		srv, st, fakePush, gotPaths := newMultiPushEnv(t, pendingOrg, true)

		sender, _ := createOrgUser(t, st, "u_pp_s1", "pps1", "user", pendingOrg)
		target, _ := createOrgUser(t, st, "u_pp_t1", "ppt1", "user", pendingOrg)
		rm := &store.Room{TenantID: pendingOrg, Kind: store.RoomKindChannel, Name: "pend-push", CreatedBy: sender.ID}
		if err := st.Chat().CreateRoom(ctx, rm, []string{sender.ID, target.ID}); err != nil {
			t.Fatal(err)
		}
		registerSub(t, st, pendingOrg, target.ID, fakePush.URL, "pend-target")

		// Queue pending revocation and flip raw tenant status back to active.
		if err := st.Chat().ApplyTenantDirectory(ctx, store.TenantDirectoryEntry{
			TenantID: pendingOrg, Status: store.TenantStatusSuspended, Enabled: true, Valid: true, Revision: 11,
		}); err != nil {
			t.Fatal(err)
		}
		if err := st.Chat().SetTenantStatus(ctx, pendingOrg, store.TenantStatusActive); err != nil {
			t.Fatal(err)
		}
		if pending, err := st.Chat().PendingTenantRevocations(ctx); err != nil || len(pending) == 0 {
			t.Fatalf("setup pending revocations = (%v, %v)", pending, err)
		}

		api.DispatchMessagePushForTest(srv, ctx, pendingOrg, rm.ID, &store.Message{
			ID: "m_pend", RoomID: rm.ID, SenderID: sender.ID, SenderName: "Sender", Encoding: store.MessageEncodingE2EERoomV1,
		})
		expectZeroPushes(t, gotPaths, "pending revocation message push")

		api.DispatchCallPushForTest(srv, ctx, pendingOrg, rm.ID, sender.ID, "Sender")
		expectZeroPushes(t, gotPaths, "pending revocation call push")

		// Unready org: admit at rev=1 to register push subscription, then advance lifecycle_revision
		// while keeping raw status=active and no pending revocation so ONLY !DirectoryReady gates it.
		const unreadyOrg = "00000000-0000-4000-8000-00000000a103"
		srv2, st2, fakePush2, gotPaths2 := newMultiPushEnv(t, unreadyOrg, true)
		uSender, _ := createOrgUser(t, st2, "u_pu_s1", "pus1", "user", unreadyOrg)
		uTarget, _ := createOrgUser(t, st2, "u_pu_t1", "put1", "user", unreadyOrg)
		rm2 := &store.Room{TenantID: unreadyOrg, Kind: store.RoomKindChannel, Name: "unready-push", CreatedBy: uSender.ID}
		if err := st2.Chat().CreateRoom(ctx, rm2, []string{uSender.ID, uTarget.ID}); err != nil {
			t.Fatal(err)
		}
		registerSub(t, st2, unreadyOrg, uTarget.ID, fakePush2.URL, "unready-target")
		if _, err := st2.Chat().ApplyTenantLifecycle(ctx, unreadyOrg, store.TenantStatusActive, 50); err != nil {
			t.Fatal(err)
		}
		if tn, err := st2.Chat().GetTenant(ctx, unreadyOrg); err != nil || tn.DirectoryReady {
			t.Fatalf("setup unready org GetTenant = (%+v, %v), want DirectoryReady=false", tn, err)
		}

		api.DispatchMessagePushForTest(srv2, ctx, unreadyOrg, rm2.ID, &store.Message{
			ID: "m_unready", RoomID: rm2.ID, SenderID: uSender.ID, SenderName: "Sender", Encoding: store.MessageEncodingE2EERoomV1,
		})
		expectZeroPushes(t, gotPaths2, "unready org message push")

		api.DispatchCallPushForTest(srv2, ctx, unreadyOrg, rm2.ID, uSender.ID, "Sender")
		expectZeroPushes(t, gotPaths2, "unready org call push")
	})

	t.Run("active_org_filters_bots_and_inactive_users_including_mentions", func(t *testing.T) {
		t.Parallel()
		ctx := context.Background()
		const orgID = "00000000-0000-4000-8000-00000000a104"
		srv, st, fakePush, gotPaths := newMultiPushEnv(t, orgID, true)

		sender, _ := createOrgUser(t, st, "u_pf_sender", "pfsender", "user", orgID)
		activeUser, _ := createOrgUser(t, st, "u_pf_active", "pfactive", "user", orgID)
		botUser, _ := createOrgUser(t, st, "u_pf_bot", "pfbot", "bot", orgID)
		if err := st.Agents().CreateAgent(ctx, &store.Agent{
			ID: "agt_pf_bot", UserID: botUser.ID, Username: botUser.Username,
			OwnerUserID: sender.ID, TokenHash: crypto.SHA256Hex([]byte("pf-bot-tok")),
			TokenState: store.AgentTokenActive, CreatedBy: "admin", CreatedAt: time.Now(),
		}); err != nil {
			t.Fatal(err)
		}
		inactiveUser, _ := createOrgUser(t, st, "u_pf_inactive", "pfinactive", "user", orgID)
		disabledUser, _ := createOrgUser(t, st, "u_pf_disabled", "pfdisabled", "user", orgID)
		deletedUser, _ := createOrgUser(t, st, "u_pf_deleted", "pfdeleted", "user", orgID)

		rm := &store.Room{TenantID: orgID, Kind: store.RoomKindChannel, Name: "filter-push", CreatedBy: sender.ID}
		if err := st.Chat().CreateRoom(ctx, rm, []string{
			sender.ID, activeUser.ID, botUser.ID, inactiveUser.ID, disabledUser.ID, deletedUser.ID,
		}); err != nil {
			t.Fatal(err)
		}

		// Register push subscriptions for every non-sender member BEFORE deactivating users.
		registerSub(t, st, orgID, activeUser.ID, fakePush.URL, "active")
		registerSub(t, st, orgID, botUser.ID, fakePush.URL, "bot")
		registerSub(t, st, orgID, inactiveUser.ID, fakePush.URL, "inactive")
		registerSub(t, st, orgID, disabledUser.ID, fakePush.URL, "disabled")
		registerSub(t, st, orgID, deletedUser.ID, fakePush.URL, "deleted")

		// Put all recipients in mentions mode first to test mention filtering.
		for _, uid := range []string{activeUser.ID, botUser.ID, inactiveUser.ID, disabledUser.ID, deletedUser.ID} {
			if err := st.Chat().UpdateRoomNotifyMode(ctx, orgID, rm.ID, uid, store.NotifyModeMentions); err != nil {
				t.Fatal(err)
			}
		}

		// Mark inactive/disabled/deleted users without clearing push_subscriptions (defense in depth).
		for _, pair := range []struct {
			u      *store.User
			status string
		}{
			{inactiveUser, "inactive"},
			{disabledUser, "disabled"},
			{deletedUser, "deleted"},
		} {
			pair.u.Status = pair.status
			if err := st.Users().UpdateUser(ctx, pair.u); err != nil {
				t.Fatalf("UpdateUser(%s): %v", pair.status, err)
			}
		}

		// 1. Plaintext message mentioning ONLY bots & inactive/disabled/deleted users -> 0 pushes.
		api.DispatchMessagePushForTest(srv, ctx, orgID, rm.ID, &store.Message{
			ID: "m_only_bad", RoomID: rm.ID, SenderID: sender.ID, SenderName: "Sender",
			Encoding: store.MessageEncodingPlainV1,
			Body:     "hi @pfbot @pfinactive @pfdisabled @pfdeleted",
		})
		expectZeroPushes(t, gotPaths, "mention only bot/inactive users")

		// 2. Plaintext message mentioning everyone including @pfactive -> ONLY active receives push.
		api.DispatchMessagePushForTest(srv, ctx, orgID, rm.ID, &store.Message{
			ID: "m_all_mentions", RoomID: rm.ID, SenderID: sender.ID, SenderName: "Sender",
			Encoding: store.MessageEncodingPlainV1,
			Body:     "hi @pfbot @pfinactive @pfdisabled @pfdeleted @pfactive",
		})
		expectOnePush(t, gotPaths, "/push/active", "mention active+bot+inactive")

		// 3. Switch everyone to NotifyModeAll and send E2EE message + call push -> ONLY active receives each.
		for _, uid := range []string{activeUser.ID, botUser.ID, inactiveUser.ID, disabledUser.ID, deletedUser.ID} {
			if err := st.Chat().UpdateRoomNotifyMode(ctx, orgID, rm.ID, uid, store.NotifyModeAll); err != nil {
				t.Fatal(err)
			}
		}
		api.DispatchMessagePushForTest(srv, ctx, orgID, rm.ID, &store.Message{
			ID: "m_e2ee", RoomID: rm.ID, SenderID: sender.ID, SenderName: "Sender",
			Encoding: store.MessageEncodingE2EERoomV1,
			Body:     testEnvelope("all-mode"),
		})
		expectOnePush(t, gotPaths, "/push/active", "all-mode message push")

		api.DispatchCallPushForTest(srv, ctx, orgID, rm.ID, sender.ID, "Sender")
		expectOnePush(t, gotPaths, "/push/active", "call push")
	})
}
