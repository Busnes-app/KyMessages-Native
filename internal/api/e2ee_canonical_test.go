package api_test

import (
	"bytes"
	"encoding/json"
	"net/http"
	"strings"
	"testing"

	"github.com/Busnes-app/ky-primitives/xwing"
	"github.com/Busnes-app/ky_server_base/internal/e2eeid"
	"github.com/Busnes-app/ky_server_base/internal/store"
)

// respell is another text for the same bytes as the canonical s: its unused trailing bits set
// when the last character has any, else a line break, which Go's decoder skips.
func respell(s string) string {
	const alphabet = "ABCDEFGHIJKLMNOPQRSTUVWXYZabcdefghijklmnopqrstuvwxyz0123456789+/"
	if len(s)%4 != 0 {
		return s[:len(s)-1] + string(alphabet[strings.IndexByte(alphabet, s[len(s)-1])+1])
	}
	return s[:8] + "\n" + s[8:]
}

// Every E2EE route family refuses a base64 value that is not in its canonical spelling, even
// when the bytes it spells are valid and validly signed.
func TestE2EERoutesRefuseNonCanonicalBase64(t *testing.T) {
	t.Parallel()
	srv, st, _ := newMultiTenantTestServer(t)
	alice, tok := createOrgUser(t, st, "usr_e2nc_alice", "e2ncalice", "user", orgA)
	id := newIdentity(t, orgA, alice.ID)
	do := func(method, path string, body any) int {
		return doBearerJSON(t, srv, method, path, tok, body, nil).Code
	}

	// Master key: each field respelled in turn.
	for _, field := range []string{"master_key", "self_signature"} {
		body := id.put(t, 0)
		body[field] = respell(body[field].(string))
		if c := do(http.MethodPut, "/api/v1/keys/master", body); c != http.StatusBadRequest {
			t.Errorf("master %s respelled = %d, want 400", field, c)
		}
	}
	body := id.put(t, 0)
	body["recovery"].(map[string]string)["wrapped_master_key"] = respell(body["recovery"].(map[string]string)["wrapped_master_key"])
	if c := do(http.MethodPut, "/api/v1/keys/master", body); c != http.StatusBadRequest {
		t.Errorf("master recovery wrap respelled = %d, want 400", c)
	}
	if c := do(http.MethodPut, "/api/v1/keys/master", id.put(t, 0)); c != http.StatusOK {
		t.Fatalf("canonical master = %d", c)
	}

	// Pins.
	sealedPins, _ := e2eeid.SealPins(e2eeid.MasterSeed(id.master), orgA, alice.ID, 1, []byte(`{}`))
	pins := map[string]any{"version": 1, "expected_counter": 0, "sealed": respell(b64.EncodeToString(sealedPins)),
		"signature": id.sign(t, e2eeid.DomainPinsWrite, e2eeid.PinsWriteMessage(orgA, alice.ID, 1, 1, sealedPins))}
	if c := do(http.MethodPut, "/api/v1/keys/pins", pins); c != http.StatusBadRequest {
		t.Errorf("pins sealed respelled = %d, want 400", c)
	}

	// Device cross-signature with an X-Wing key.
	dev := newTestDevice(t, alice.ID, "DEVICE_E2NC_1")
	registerDevice(t, srv, tok, dev)
	xk, err := xwing.Generate()
	if err != nil {
		t.Fatal(err)
	}
	sig := id.deviceSigV3(t, dev, 1, xk.Public().Bytes())
	sig["xwing_key"] = respell(sig["xwing_key"].(string))
	if c := do(http.MethodPost, "/api/v1/keys/devices/"+dev.id+"/signature", sig); c != http.StatusBadRequest {
		t.Errorf("device X-Wing key respelled = %d, want 400", c)
	}

	// Key backup: a session's sender key and seal, respelled after signing (the client-side
	// helper refuses to sign them).
	sender := b64.EncodeToString(bytes.Repeat([]byte{0xA}, 32))
	sealedSession, err := e2eeid.SealBackup(id.backup.Public(), e2eeid.MasterSeed(id.master),
		e2eeid.BackupEntry{RoomID: "rm_1", SenderKey: sender, SessionID: "sessA"}, []byte(`{}`))
	if err != nil {
		t.Fatal(err)
	}
	for _, field := range []string{"sender_key", "sealed"} {
		e := map[string]any{"room_id": "rm_1", "sender_key": sender, "session_id": "sessA", "first_index": 0, "sealed": b64.EncodeToString(sealedSession)}
		write := id.backupWrite(t, 1, e)
		e[field] = respell(e[field].(string))
		if c := do(http.MethodPut, "/api/v1/keys/backup", write); c != http.StatusBadRequest {
			t.Errorf("backup %s respelled = %d, want 400", field, c)
		}
	}

	// Pairing: the joining device's ephemeral key.
	if c := do(http.MethodPost, "/api/v1/keys/devices/"+dev.id+"/signature", id.deviceSig(t, dev, 1)); c != http.StatusNoContent {
		t.Fatalf("cross-sign = %d", c)
	}
	joiner := newTestDevice(t, alice.ID, "DEVICE_E2NC_2")
	registerDevice(t, srv, tok, joiner)
	rec := doBearerJSON(t, srv, http.MethodPost, "/api/v1/keys/pairings", tok, map[string]string{"device_id": dev.id}, nil)
	var p struct {
		PairingID string `json:"pairing_id"`
	}
	if rec.Code != http.StatusCreated || json.Unmarshal(rec.Body.Bytes(), &p) != nil {
		t.Fatalf("pairing = %d %s", rec.Code, rec.Body.String())
	}
	eph, _ := xwing.Generate()
	join := map[string]string{"device_id": joiner.id, "ephemeral_key": respell(b64.EncodeToString(eph.Public().Bytes()))}
	if c := do(http.MethodPost, "/api/v1/keys/pairings/"+p.PairingID+"/join", join); c != http.StatusBadRequest {
		t.Errorf("pairing ephemeral key respelled = %d, want 400", c)
	}
}

func TestE2EEBotListAndEnvelopeRefuseNonCanonicalBase64(t *testing.T) {
	t.Parallel()
	// Bot device list: the owner's signature respelled.
	srv, st, _ := setupTestServer(t)
	alice, _ := createChatTestUser(t, st, "u_e2nc_alice", "e2ncalice", "user")
	aliceTok := freshSession(t, st, alice)
	admin := loginAs(t, srv, st, "root", "admin")
	created := decode[agentTokenBody](t, adminDo(t, srv, admin, "POST", "/api/admin/agents", map[string]string{"name": "agent-e2nc", "owner": alice.ID}))
	aliceID := newIdentity(t, store.DefaultTenantID, alice.ID)
	if rec := doBearerJSON(t, srv, http.MethodPut, "/api/v1/keys/master", aliceTok, aliceID.put(t, 0), nil); rec.Code != http.StatusOK {
		t.Fatalf("identity = %d %s", rec.Code, rec.Body.String())
	}
	d := newTestDevice(t, created.Agent.UserID, "BOTDEVICE1")
	registerDevice(t, srv, created.Token, d)
	list := botList(t, aliceID, alice.ID, created.Agent.UserID, 0, 1, d)
	list["signature"] = respell(list["signature"].(string))
	if rec := doBearerJSON(t, srv, http.MethodPut, "/api/v1/keys/bots/"+created.Agent.UserID+"/devices", aliceTok, list, nil); rec.Code != http.StatusBadRequest {
		t.Errorf("bot list signature respelled = %d %s, want 400", rec.Code, rec.Body.String())
	}

	// Room message envelope: its sender key and ciphertext.
	srv2, member, _, msgs := encryptedRoomFixture(t)
	key := b64.EncodeToString(bytes.Repeat([]byte{7}, 32))
	envelope := func(senderKey, ciphertext string) string {
		b, _ := json.Marshal(map[string]any{"alg": "megolm.v1", "sender_key": senderKey, "device_id": "DEVICE0001", "session_id": key, "ciphertext": ciphertext})
		return string(b)
	}
	ct := b64.EncodeToString([]byte("megolm ciphertext"))
	for name, body := range map[string]string{"sender key": envelope(respell(key), ct), "ciphertext": envelope(key, respell(ct))} {
		if rec := adminDo(t, srv2, member, "POST", msgs, map[string]any{"body": body, "encoding": "e2ee_room_v1"}); rec.Code != http.StatusBadRequest {
			t.Errorf("envelope %s respelled = %d %s, want 400", name, rec.Code, rec.Body.String())
		}
	}
	if rec := adminDo(t, srv2, member, "POST", msgs, map[string]any{"body": envelope(key, ct), "encoding": "e2ee_room_v1"}); rec.Code != http.StatusCreated {
		t.Fatalf("canonical envelope = %d %s", rec.Code, rec.Body.String())
	}
}
