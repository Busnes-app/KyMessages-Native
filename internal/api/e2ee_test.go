package api_test

import (
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"maps"
	"net/http"
	"strconv"
	"strings"
	"testing"

	"github.com/Busnes-app/ky_server_base/internal/api"
	"github.com/Busnes-app/ky_server_base/internal/config"
	"github.com/Busnes-app/ky_server_base/internal/store"
)

var b64 = base64.RawStdEncoding

// testDevice is a client device: an Ed25519 signing key and a Curve25519 public key.
type testDevice struct {
	userID, id, curve string
	priv              ed25519.PrivateKey
}

func newTestDevice(t *testing.T, userID, id string) *testDevice {
	t.Helper()
	pub, priv, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	_ = pub
	curve := make([]byte, 32)
	_, _ = rand.Read(curve)
	return &testDevice{userID: userID, id: id, curve: b64.EncodeToString(curve), priv: priv}
}

func (d *testDevice) ed() string { return b64.EncodeToString(d.priv.Public().(ed25519.PublicKey)) }

func (d *testDevice) sign(msg string) string {
	return b64.EncodeToString(ed25519.Sign(d.priv, []byte(msg)))
}

func (d *testDevice) keys() map[string]string {
	return map[string]string{"curve25519": d.curve, "ed25519": d.ed(), "signature": d.sign(api.E2EEDeviceSigned(d.userID, d.id, d.curve, d.ed()))}
}

func (d *testDevice) otk(id string) map[string]string {
	k := make([]byte, 32)
	_, _ = rand.Read(k)
	key := b64.EncodeToString(k)
	return map[string]string{"key_id": id, "key": key, "signature": d.sign(api.E2EEOneTimeKeySigned(d.userID, d.id, id, key))}
}

func TestE2EEKeyUpload(t *testing.T) {
	t.Parallel()
	srv, st, _ := newMultiTenantTestServer(t)
	alice, tok := createOrgUser(t, st, "usr_e2_alice", "e2alice", "user", "00000000-0000-4000-8000-00000000000a")
	dev := newTestDevice(t, alice.ID, "DEVICE_ALICE_1")
	upload := func(body map[string]any) int {
		return doBearerJSON(t, srv, http.MethodPost, "/api/v1/keys/upload", tok, body, nil).Code
	}

	bad := dev.keys()
	bad["signature"] = dev.sign("something else")
	if c := upload(map[string]any{"device_id": dev.id, "device_keys": bad}); c != http.StatusBadRequest {
		t.Fatalf("bad self-signature = %d", c)
	}
	// Signed for another user: a device cannot be registered under someone else's name.
	other := newTestDevice(t, "usr_someone_else", dev.id)
	if c := upload(map[string]any{"device_id": dev.id, "device_keys": other.keys()}); c != http.StatusBadRequest {
		t.Fatalf("keys signed for another user = %d", c)
	}
	// Any field beyond the public keys is refused, so a private key cannot ride along.
	if c := upload(map[string]any{"device_id": dev.id, "device_keys": dev.keys(), "private_key": "secret"}); c != http.StatusBadRequest {
		t.Fatalf("upload with a private key field = %d", c)
	}
	rec := doBearerJSON(t, srv, http.MethodPost, "/api/v1/keys/upload", tok, map[string]any{
		"device_id": dev.id, "device_keys": dev.keys(),
		"one_time_keys": []map[string]string{dev.otk("AAAAAQ"), dev.otk("AAAAAg")},
		"fallback_key":  dev.otk("AAAAFB"),
	}, nil)
	if rec.Code != http.StatusOK || rec.Body.String() != `{"has_fallback_key":true,"one_time_key_count":2}`+"\n" {
		t.Fatalf("upload = %d %s", rec.Code, rec.Body.String())
	}
	if c := upload(map[string]any{"device_id": dev.id, "device_keys": dev.keys()}); c != http.StatusOK {
		t.Fatalf("identical re-upload = %d", c)
	}
	swapped := newTestDevice(t, alice.ID, dev.id)
	if c := upload(map[string]any{"device_id": dev.id, "device_keys": swapped.keys()}); c != http.StatusConflict {
		t.Fatalf("new identity keys on an existing device = %d", c)
	}
	// One-time keys must be signed by this device.
	if c := upload(map[string]any{"device_id": dev.id, "one_time_keys": []map[string]string{swapped.otk("AAAAAw")}}); c != http.StatusBadRequest {
		t.Fatalf("one-time key signed by another device = %d", c)
	}
	many := make([]map[string]string, 101)
	for i := range many {
		many[i] = dev.otk(fmt.Sprintf("K%05d", i))
	}
	if c := upload(map[string]any{"device_id": dev.id, "one_time_keys": many}); c != http.StatusBadRequest {
		t.Fatalf("101 one-time keys = %d", c)
	}
	if c := upload(map[string]any{"device_id": "short"}); c != http.StatusBadRequest {
		t.Fatalf("invalid device ID = %d", c)
	}
	if c := upload(map[string]any{"device_id": "DEVICE_NOT_REGISTERED"}); c != http.StatusNotFound {
		t.Fatalf("keys for an unregistered device = %d", c)
	}
	if c := doBearerJSON(t, srv, http.MethodPost, "/api/v1/keys/upload", "", map[string]any{"device_id": dev.id}, nil).Code; c != http.StatusUnauthorized {
		t.Fatalf("anonymous upload = %d", c)
	}

	// A retried upload whose response was lost is accepted: stored key IDs do not count twice.
	capped := newTestDevice(t, alice.ID, "DEVICE_ALICE_CAP")
	sixty := make([]map[string]string, 60)
	for i := range sixty {
		sixty[i] = capped.otk(fmt.Sprintf("C%05d", i))
	}
	for i := range 2 {
		rec := doBearerJSON(t, srv, http.MethodPost, "/api/v1/keys/upload", tok, map[string]any{"device_id": capped.id, "device_keys": capped.keys(), "one_time_keys": sixty}, nil)
		if rec.Code != http.StatusOK || rec.Body.String() != `{"has_fallback_key":false,"one_time_key_count":60}`+"\n" {
			t.Fatalf("upload %d of the same 60 keys = %d %s", i+1, rec.Code, rec.Body.String())
		}
	}
	// 41 new keys would make 101: refused, and none of them is stored.
	more := make([]map[string]string, 41)
	for i := range more {
		more[i] = capped.otk(fmt.Sprintf("N%05d", i))
	}
	if c := upload(map[string]any{"device_id": capped.id, "one_time_keys": more}); c != http.StatusBadRequest {
		t.Fatalf("upload past the cap = %d", c)
	}
	rec = doBearerJSON(t, srv, http.MethodPost, "/api/v1/keys/upload", tok, map[string]any{"device_id": capped.id, "one_time_keys": more[:40]}, nil)
	if rec.Code != http.StatusOK || rec.Body.String() != `{"has_fallback_key":false,"one_time_key_count":100}`+"\n" {
		t.Fatalf("upload up to the cap = %d %s (a refused upload must store nothing)", rec.Code, rec.Body.String())
	}
}

func TestE2EEQueryClaimAndMailStayInTheOrg(t *testing.T) {
	t.Parallel()
	srv, st, _ := newMultiTenantTestServer(t)
	alice, aliceTok := createOrgUser(t, st, "usr_e2q_alice", "e2qalice", "user", "00000000-0000-4000-8000-00000000000a")
	bob, bobTok := createOrgUser(t, st, "usr_e2q_bob", "e2qbob", "user", "00000000-0000-4000-8000-00000000000a")
	carol, carolTok := createOrgUser(t, st, "usr_e2q_carol", "e2qcarol", "user", "00000000-0000-4000-8000-00000000000b")
	devs := map[string]*testDevice{}
	for _, u := range []struct{ id, tok string }{{alice.ID, aliceTok}, {bob.ID, bobTok}, {carol.ID, carolTok}} {
		d := newTestDevice(t, u.id, "DEV_"+u.id)
		devs[u.id] = d
		rec := doBearerJSON(t, srv, http.MethodPost, "/api/v1/keys/upload", u.tok, map[string]any{
			"device_id": d.id, "device_keys": d.keys(), "one_time_keys": []map[string]string{d.otk("AAAAAQ")}, "fallback_key": d.otk("AAAAFB"),
		}, nil)
		if rec.Code != http.StatusOK {
			t.Fatalf("upload %s = %d %s", u.id, rec.Code, rec.Body.String())
		}
	}

	// Query: Bob's device is listed; Carol (another org) has none, like a user without keys.
	rec := doBearerJSON(t, srv, http.MethodPost, "/api/v1/keys/query", aliceTok, map[string]any{"user_ids": []string{bob.ID, carol.ID, "usr_nobody"}}, nil)
	var q struct {
		Devices map[string][]struct {
			DeviceID, Curve25519, Ed25519, Signature string
		}
	}
	if rec.Code != http.StatusOK || json.Unmarshal(rec.Body.Bytes(), &q) != nil {
		t.Fatalf("query = %d %s", rec.Code, rec.Body.String())
	}
	if len(q.Devices[bob.ID]) != 1 || q.Devices[bob.ID][0].Ed25519 != devs[bob.ID].ed() || len(q.Devices[carol.ID]) != 0 || len(q.Devices["usr_nobody"]) != 0 {
		t.Fatalf("query devices = %+v", q.Devices)
	}

	// Claim: Bob's one-time key, then his fallback key; Carol's device is not claimable.
	claim := func() []map[string]any {
		rec := doBearerJSON(t, srv, http.MethodPost, "/api/v1/keys/claim", aliceTok, map[string]any{"devices": []map[string]string{
			{"user_id": bob.ID, "device_id": devs[bob.ID].id}, {"user_id": carol.ID, "device_id": devs[carol.ID].id},
		}}, nil)
		var out struct{ Keys []map[string]any }
		if rec.Code != http.StatusOK || json.Unmarshal(rec.Body.Bytes(), &out) != nil {
			t.Fatalf("claim = %d %s", rec.Code, rec.Body.String())
		}
		return out.Keys
	}
	// Daybreak DB-H3: until Alice and Bob share a room, Bob's device reads as no device.
	if none := claim(); len(none) != 0 {
		t.Fatalf("claim without a shared room = %v", none)
	}
	shareRoom(t, st, "00000000-0000-4000-8000-00000000000a", alice.ID, bob.ID)
	first, second := claim(), claim()
	if len(first) != 1 || first[0]["key_id"] != "AAAAAQ" || first[0]["fallback"] != false {
		t.Fatalf("first claim = %v", first)
	}
	if len(second) != 1 || second[0]["key_id"] != "AAAAFB" || second[0]["fallback"] != true {
		t.Fatalf("second claim = %v (want the fallback key)", second)
	}

	// Mail: Alice reaches Bob's device; Carol's device (another org) is refused. Only a device on
	// its user's signed list sends mail.
	aliceID := newIdentity(t, orgA, alice.ID)
	if rec := doBearerJSON(t, srv, http.MethodPut, "/api/v1/keys/master", aliceTok, aliceID.put(t, 0), nil); rec.Code != http.StatusOK {
		t.Fatalf("identity = %d %s", rec.Code, rec.Body.String())
	}
	aliceID.listDevices(t, srv, aliceTok, 1, devs[alice.ID].id)
	send := func(toUser, toDevice string) int {
		return doBearerJSON(t, srv, http.MethodPut, "/api/v1/to-device", aliceTok, map[string]any{"device_id": devs[alice.ID].id, "messages": []map[string]string{
			{"user_id": toUser, "device_id": toDevice, "type": "olm.v1", "content": "ciphertext-for-" + toUser},
		}}, nil).Code
	}
	if c := send(bob.ID, devs[bob.ID].id); c != http.StatusOK {
		t.Fatalf("send to bob = %d", c)
	}
	if c := send(carol.ID, devs[carol.ID].id); c != http.StatusNotFound {
		t.Fatalf("send across orgs = %d", c)
	}
	// A sender must use their own device.
	if c := doBearerJSON(t, srv, http.MethodPut, "/api/v1/to-device", aliceTok, map[string]any{"device_id": devs[bob.ID].id, "messages": []map[string]string{
		{"user_id": bob.ID, "device_id": devs[bob.ID].id, "type": "olm.v1", "content": "x"},
	}}, nil).Code; c != http.StatusNotFound {
		t.Fatalf("send as another user's device = %d", c)
	}
	// Only the owner reads a device's mail.
	if c := doBearerJSON(t, srv, http.MethodGet, "/api/v1/to-device?device_id="+devs[bob.ID].id, aliceTok, nil, nil).Code; c != http.StatusNotFound {
		t.Fatalf("alice reading bob's mail = %d", c)
	}
	rec = doBearerJSON(t, srv, http.MethodGet, "/api/v1/to-device?device_id="+devs[bob.ID].id, bobTok, nil, nil)
	var mail struct {
		Messages []struct {
			ID                           int64
			SenderUserID, SenderDeviceID string `json:"-"`
			Content                      string
		}
	}
	if rec.Code != http.StatusOK || json.Unmarshal(rec.Body.Bytes(), &mail) != nil || len(mail.Messages) != 1 || mail.Messages[0].Content != "ciphertext-for-"+bob.ID {
		t.Fatalf("bob's mail = %d %s", rec.Code, rec.Body.String())
	}
	// after pages past mail the client keeps unacknowledged; a bad after is refused.
	path := "/api/v1/to-device?device_id=" + devs[bob.ID].id + "&after="
	if rec := doBearerJSON(t, srv, http.MethodGet, path+strconv.FormatInt(mail.Messages[0].ID, 10), bobTok, nil, nil); rec.Body.String() != `{"messages":[]}`+"\n" {
		t.Fatalf("after its ID = %s", rec.Body.String())
	}
	for _, bad := range []string{"-1", "x"} {
		if c := doBearerJSON(t, srv, http.MethodGet, path+bad, bobTok, nil, nil).Code; c != http.StatusBadRequest {
			t.Fatalf("after=%s = %d", bad, c)
		}
	}
	if c := doBearerJSON(t, srv, http.MethodPost, "/api/v1/to-device/ack", bobTok, map[string]any{"device_id": devs[bob.ID].id, "ids": []int64{mail.Messages[0].ID}}, nil).Code; c != http.StatusNoContent {
		t.Fatalf("ack = %d", c)
	}
	rec = doBearerJSON(t, srv, http.MethodGet, "/api/v1/to-device?device_id="+devs[bob.ID].id, bobTok, nil, nil)
	if rec.Body.String() != `{"messages":[]}`+"\n" {
		t.Fatalf("after ack = %s", rec.Body.String())
	}

	// Mail carries the sender device's keys, so it stays verifiable after that device signs out.
	if c := send(bob.ID, devs[bob.ID].id); c != http.StatusOK {
		t.Fatalf("second send to bob = %d", c)
	}
	if c := doBearerJSON(t, srv, http.MethodDelete, "/api/v1/keys/devices/"+devs[alice.ID].id, aliceTok, nil, nil).Code; c != http.StatusNoContent {
		t.Fatalf("alice signing her device out = %d", c)
	}
	rec = doBearerJSON(t, srv, http.MethodGet, "/api/v1/to-device?device_id="+devs[bob.ID].id, bobTok, nil, nil)
	var queued struct {
		Messages []struct {
			SenderKeys map[string]string `json:"sender_keys"`
		}
	}
	want := devs[alice.ID].keys()
	want["device_id"] = devs[alice.ID].id
	if json.Unmarshal(rec.Body.Bytes(), &queued) != nil || len(queued.Messages) != 1 || !maps.Equal(queued.Messages[0].SenderKeys, want) {
		t.Fatalf("mail from a signed-out device = %s, want sender_keys %v", rec.Body.String(), want)
	}

	// Removing a device removes it from queries.
	if c := doBearerJSON(t, srv, http.MethodDelete, "/api/v1/keys/devices/"+devs[bob.ID].id, aliceTok, nil, nil).Code; c != http.StatusNotFound {
		t.Fatalf("alice removing bob's device = %d", c)
	}
	if c := doBearerJSON(t, srv, http.MethodDelete, "/api/v1/keys/devices/"+devs[bob.ID].id, bobTok, nil, nil).Code; c != http.StatusNoContent {
		t.Fatalf("bob removing his device = %d", c)
	}
	rec = doBearerJSON(t, srv, http.MethodPost, "/api/v1/keys/query", aliceTok, map[string]any{"user_ids": []string{bob.ID}}, nil)
	if rec.Body.String() != `{"devices":{"`+bob.ID+`":[]},"master_keys":{},"tenant_id":"00000000-0000-4000-8000-00000000000a"}`+"\n" {
		t.Fatalf("query after removal = %s", rec.Body.String())
	}
}

// Key and mailbox traffic has its own budget: it must not spend the chat-write budget (240 a
// minute) that message sends use.
func TestE2EEUsesItsOwnRateLimit(t *testing.T) {
	t.Parallel()
	srv, st, _ := newMultiTenantTestServer(t)
	alice, tok := createOrgUser(t, st, "usr_e2rl_alice", "e2rlalice", "user", "00000000-0000-4000-8000-00000000000a")
	for i := range 241 {
		if c := doBearerJSON(t, srv, http.MethodPost, "/api/v1/keys/query", tok, map[string]any{"user_ids": []string{alice.ID}}, nil).Code; c != http.StatusOK {
			t.Fatalf("query %d = %d", i+1, c)
		}
	}
}

// shareRoom puts users in one new channel, so they may claim keys of and mail each other.
func shareRoom(t *testing.T, st store.Store, tenantID, owner string, members ...string) string {
	t.Helper()
	room := &store.Room{TenantID: tenantID, Kind: store.RoomKindChannel, CreatedBy: owner, Name: "shared " + owner}
	if err := st.Chat().CreateRoom(context.Background(), room, members); err != nil {
		t.Fatal(err)
	}
	return room.ID
}

// Daybreak DB-M1 and DB-H3: mail needs a shared room, and one sender's unread mail for one
// device is capped.
func TestE2EEMailNeedsASharedRoomAndIsCapped(t *testing.T) {
	t.Parallel()
	srv, st, _ := newMultiTenantTestServer(t)
	alice, aliceTok := createOrgUser(t, st, "usr_e2m_alice", "e2malice", "user", orgA)
	bob, bobTok := createOrgUser(t, st, "usr_e2m_bob", "e2mbob", "user", orgA)
	ad, bd := newTestDevice(t, alice.ID, "DEV_M_ALICE"), newTestDevice(t, bob.ID, "DEV_M_BOB")
	for _, u := range []struct {
		tok string
		d   *testDevice
	}{{aliceTok, ad}, {bobTok, bd}} {
		if rec := doBearerJSON(t, srv, http.MethodPost, "/api/v1/keys/upload", u.tok, map[string]any{"device_id": u.d.id, "device_keys": u.d.keys()}, nil); rec.Code != http.StatusOK {
			t.Fatalf("upload = %d %s", rec.Code, rec.Body.String())
		}
	}
	id := newIdentity(t, orgA, alice.ID)
	if rec := doBearerJSON(t, srv, http.MethodPut, "/api/v1/keys/master", aliceTok, id.put(t, 0), nil); rec.Code != http.StatusOK {
		t.Fatalf("identity = %d %s", rec.Code, rec.Body.String())
	}
	id.listDevices(t, srv, aliceTok, 1, ad.id)
	send := func(n int, content string) int {
		msgs := make([]map[string]string, n)
		for i := range msgs {
			msgs[i] = map[string]string{"user_id": bob.ID, "device_id": bd.id, "type": "olm.v1", "content": content}
		}
		return doBearerJSON(t, srv, http.MethodPut, "/api/v1/to-device", aliceTok, map[string]any{"device_id": ad.id, "messages": msgs}, nil).Code
	}
	if c := send(1, "x"); c != http.StatusForbidden {
		t.Fatalf("mail without a shared room = %d", c)
	}
	shareRoom(t, st, orgA, alice.ID, bob.ID)
	for i := range 5 {
		if c := send(100, "x"); c != http.StatusOK {
			t.Fatalf("batch %d within the cap = %d", i, c)
		}
	}
	if c := send(1, "x"); c != http.StatusTooManyRequests {
		t.Fatalf("mail past the per-sender count cap = %d", c)
	}
	// Bob reading and acknowledging frees the box.
	rec := doBearerJSON(t, srv, http.MethodGet, "/api/v1/to-device?device_id="+bd.id, bobTok, nil, nil)
	var mail struct{ Messages []struct{ ID int64 } }
	if json.Unmarshal(rec.Body.Bytes(), &mail) != nil || len(mail.Messages) == 0 {
		t.Fatalf("bob's mail = %s", rec.Body.String())
	}
	ids := []int64{}
	for _, m := range mail.Messages {
		ids = append(ids, m.ID)
	}
	if c := doBearerJSON(t, srv, http.MethodPost, "/api/v1/to-device/ack", bobTok, map[string]any{"device_id": bd.id, "ids": ids}, nil).Code; c != http.StatusNoContent {
		t.Fatalf("ack = %d", c)
	}
	if c := send(1, "x"); c != http.StatusOK {
		t.Fatalf("mail after bob read his box = %d", c)
	}
}

// Audit U8-1: naming one device many times in a claim takes one key, not every one-time key.
func TestE2EEClaimTakesOneKeyPerDevice(t *testing.T) {
	t.Parallel()
	srv, st, _ := newMultiTenantTestServer(t)
	alice, aliceTok := createOrgUser(t, st, "usr_e2c_alice", "e2calice", "user", orgA)
	bob, bobTok := createOrgUser(t, st, "usr_e2c_bob", "e2cbob", "user", orgA)
	bd := newTestDevice(t, bob.ID, "DEV_C_BOB")
	if rec := doBearerJSON(t, srv, http.MethodPost, "/api/v1/keys/upload", bobTok, map[string]any{
		"device_id": bd.id, "device_keys": bd.keys(), "one_time_keys": []map[string]string{bd.otk("AAAAAQ"), bd.otk("AAAAAg")}, "fallback_key": bd.otk("AAAAFB"),
	}, nil); rec.Code != http.StatusOK {
		t.Fatalf("upload = %d %s", rec.Code, rec.Body.String())
	}
	shareRoom(t, st, orgA, alice.ID, bob.ID)
	claim := func(n int) []map[string]any {
		devs := make([]map[string]string, n)
		for i := range devs {
			devs[i] = map[string]string{"user_id": bob.ID, "device_id": bd.id}
		}
		rec := doBearerJSON(t, srv, http.MethodPost, "/api/v1/keys/claim", aliceTok, map[string]any{"devices": devs}, nil)
		var out struct{ Keys []map[string]any }
		if rec.Code != http.StatusOK || json.Unmarshal(rec.Body.Bytes(), &out) != nil {
			t.Fatalf("claim = %d %s", rec.Code, rec.Body.String())
		}
		return out.Keys
	}
	if got := claim(100); len(got) != 1 || got[0]["fallback"] != false {
		t.Fatalf("claim naming the device 100 times = %d keys, want one one-time key", len(got))
	}
	if got := claim(1); len(got) != 1 || got[0]["fallback"] != false {
		t.Fatalf("next claim = %d keys, want the second one-time key", len(got))
	}
}

// One caller cannot use up a device's one-time keys: past the limit it gets the fallback key,
// on every replica, while another caller and another device still get one-time keys.
func TestE2EEClaimLimitPerCallerAndDevice(t *testing.T) {
	const limit = 10
	t.Parallel()
	for _, mode := range []string{"single", "multi"} {
		t.Run(mode, func(t *testing.T) {
			t.Parallel()
			// Two servers on one database: two replicas, or in single mode one before and after a restart.
			org := orgA
			srv, other, st, _ := newReplicas(t, func(cfg *config.Config) {
				if mode == "single" {
					cfg.Tenancy, org = config.TenancyConfig{Mode: config.TenancySingle}, "default"
				}
			})
			alice, aliceTok := createOrgUser(t, st, "usr_e2l_alice", "e2lalice", "user", org)
			bob, bobTok := createOrgUser(t, st, "usr_e2l_bob", "e2lbob", "user", org)
			dave, daveTok := createOrgUser(t, st, "usr_e2l_dave", "e2ldave", "user", org)
			ids := []string{"DEV_L_ONE", "DEV_L_TWO", "DEV_L_BARE"}
			var bare *testDevice
			for _, id := range ids {
				d := newTestDevice(t, bob.ID, id)
				otks := make([]map[string]string, limit+5)
				for i := range otks {
					otks[i] = d.otk(fmt.Sprintf("K%05d", i))
				}
				body := map[string]any{"device_id": d.id, "device_keys": d.keys(), "one_time_keys": otks}
				if id == ids[2] {
					bare = d
				} else {
					body["fallback_key"] = d.otk("AAAAFB")
				}
				if rec := doBearerJSON(t, srv, http.MethodPost, "/api/v1/keys/upload", bobTok, body, nil); rec.Code != http.StatusOK {
					t.Fatalf("upload = %d %s", rec.Code, rec.Body.String())
				}
			}
			shareRoom(t, st, org, alice.ID, bob.ID, dave.ID)
			fallback := func(srv *api.Server, tok, device string) bool {
				t.Helper()
				rec := doBearerJSON(t, srv, http.MethodPost, "/api/v1/keys/claim", tok, map[string]any{
					"devices": []map[string]string{{"user_id": bob.ID, "device_id": device}},
				}, nil)
				var out struct {
					Keys []struct {
						Fallback bool `json:"fallback"`
					} `json:"keys"`
				}
				if rec.Code != http.StatusOK || json.Unmarshal(rec.Body.Bytes(), &out) != nil || len(out.Keys) != 1 {
					t.Fatalf("claim = %d %s, want one key", rec.Code, rec.Body.String())
				}
				return out.Keys[0].Fallback
			}
			for i := range limit {
				if fallback([]*api.Server{srv, other}[i%2], aliceTok, ids[0]) {
					t.Fatalf("claim %d = the fallback key, want a one-time key", i+1)
				}
			}
			for _, on := range []*api.Server{srv, other, srv} {
				if !fallback(on, aliceTok, ids[0]) {
					t.Fatal("claim past the limit took a one-time key")
				}
			}
			if n, err := st.E2EE().CountOneTimeKeys(t.Context(), bob.ID, ids[0]); err != nil || n != 5 {
				t.Fatalf("one-time keys left = %d %v, want 5", n, err)
			}
			if fallback(srv, aliceTok, ids[1]) {
				t.Fatal("the limit of one device reached another")
			}
			if fallback(srv, daveTok, ids[0]) {
				t.Fatal("one caller's limit reached another caller")
			}
			// A device without a fallback key: past the limit this caller gets no key until the
			// device uploads one, as the answer to its upload asks; the one-time keys stay.
			for range limit {
				if fallback(srv, aliceTok, ids[2]) {
					t.Fatal("a device without a fallback key answered with one")
				}
			}
			claim := map[string]any{"devices": []map[string]string{{"user_id": bob.ID, "device_id": ids[2]}}}
			if rec := doBearerJSON(t, other, http.MethodPost, "/api/v1/keys/claim", aliceTok, claim, nil); rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), `"keys":[]`) {
				t.Fatalf("claim past the limit without a fallback key = %d %s, want no key", rec.Code, rec.Body.String())
			}
			if fallback(srv, daveTok, ids[2]) {
				t.Fatal("another caller got no one-time key")
			}
			if rec := doBearerJSON(t, srv, http.MethodPost, "/api/v1/keys/upload", bobTok, map[string]any{"device_id": ids[2], "fallback_key": bare.otk("AAAAFB")}, nil); rec.Code != http.StatusOK {
				t.Fatalf("fallback upload = %d %s", rec.Code, rec.Body.String())
			}
			if !fallback(srv, aliceTok, ids[2]) {
				t.Fatal("claim past the limit took a one-time key")
			}
		})
	}
}

// altSpellings are other texts the lenient decoder reads as the same bytes as key, a canonical
// unpadded 32-byte key: the last of its 43 characters carries four data bits and two unused
// bits, so setting an unused bit is one spelling, and a line break is another.
func altSpellings(key string) map[string]string {
	const alphabet = "ABCDEFGHIJKLMNOPQRSTUVWXYZabcdefghijklmnopqrstuvwxyz0123456789+/"
	last := strings.IndexByte(alphabet, key[len(key)-1]) // canonical: both unused bits are zero
	return map[string]string{
		"trailing bits": key[:len(key)-1] + string(alphabet[last+1]),
		"line break":    key[:20] + "\n" + key[20:],
	}
}

func TestE2EEKeyUploadAcceptsOnlyCanonicalKeys(t *testing.T) {
	t.Parallel()
	srv, st, _ := newMultiTenantTestServer(t)
	alice, aliceTok := createOrgUser(t, st, "usr_e2c_alice", "e2calice", "user", "00000000-0000-4000-8000-00000000000a")
	bob, bobTok := createOrgUser(t, st, "usr_e2c_bob", "e2cbob", "user", "00000000-0000-4000-8000-00000000000a")
	upload := func(tok string, body map[string]any) int {
		return doBearerJSON(t, srv, http.MethodPost, "/api/v1/keys/upload", tok, body, nil).Code
	}
	aliceDev := newTestDevice(t, alice.ID, "DEVICE_ALICE_C")
	if c := upload(aliceTok, map[string]any{"device_id": aliceDev.id, "device_keys": aliceDev.keys()}); c != http.StatusOK {
		t.Fatalf("alice's upload = %d", c)
	}

	for i, name := range []string{"trailing bits", "line break"} {
		alt := altSpellings(aliceDev.curve)[name]
		if b, err := b64.DecodeString(alt); err != nil || b64.EncodeToString(b) != aliceDev.curve {
			t.Fatalf("%s: %q is not another spelling of the same key", name, alt)
		}
		// Validly self-signed over the alternate text, so only its encoding is wrong.
		d := newTestDevice(t, bob.ID, "DEVICE_BOB_ALT"+strconv.Itoa(i))
		d.curve = alt
		if c := upload(bobTok, map[string]any{"device_id": d.id, "device_keys": d.keys()}); c != http.StatusBadRequest {
			t.Errorf("%s spelling of a registered curve25519 key = %d, want 400", name, c)
		}
		// The same goes for a device's own Curve25519 key that nobody else holds.
		fresh := newTestDevice(t, bob.ID, "DEVICE_BOB_OWN"+strconv.Itoa(i))
		fresh.curve = altSpellings(fresh.curve)[name]
		if c := upload(bobTok, map[string]any{"device_id": fresh.id, "device_keys": fresh.keys()}); c != http.StatusBadRequest {
			t.Errorf("%s: non-canonical curve25519 key = %d, want 400", name, c)
		}
		// And for one-time and fallback keys.
		k := aliceDev.otk("AAAAAQ")
		k["key"] = altSpellings(k["key"])[name]
		k["signature"] = aliceDev.sign(api.E2EEOneTimeKeySigned(alice.ID, aliceDev.id, k["key_id"], k["key"]))
		if c := upload(aliceTok, map[string]any{"device_id": aliceDev.id, "one_time_keys": []map[string]string{k}}); c != http.StatusBadRequest {
			t.Errorf("%s spelling of a one-time key = %d, want 400", name, c)
		}
		if c := upload(aliceTok, map[string]any{"device_id": aliceDev.id, "fallback_key": k}); c != http.StatusBadRequest {
			t.Errorf("%s spelling of a fallback key = %d, want 400", name, c)
		}
	}

	// The canonical text of a key another device holds is a conflict.
	dup := newTestDevice(t, bob.ID, "DEVICE_BOB_DUP")
	dup.curve = aliceDev.curve
	if c := upload(bobTok, map[string]any{"device_id": dup.id, "device_keys": dup.keys()}); c != http.StatusConflict {
		t.Fatalf("canonical duplicate curve25519 key = %d, want 409", c)
	}
}
