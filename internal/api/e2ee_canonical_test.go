package api_test

import (
	"bytes"
	"database/sql"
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

	// Key backup. The sender key is respelled before signing, so the signature covers the text
	// sent and only its encoding is wrong; the seal is respelled after signing, because the
	// client-side helper refuses to sign one.
	sender := b64.EncodeToString(bytes.Repeat([]byte{0xA}, 32))
	sealedSession, err := e2eeid.SealBackup(id.backup.Public(), e2eeid.MasterSeed(id.master),
		e2eeid.BackupEntry{RoomID: "rm_1", SenderKey: sender, SessionID: "sessA"}, []byte(`{}`))
	if err != nil {
		t.Fatal(err)
	}
	entry := func() map[string]any {
		return map[string]any{"room_id": "rm_1", "sender_key": sender, "session_id": "sessA", "first_index": 0, "sealed": b64.EncodeToString(sealedSession)}
	}
	e := entry()
	e["sender_key"] = respell(sender)
	if c := do(http.MethodPut, "/api/v1/keys/backup", id.backupWrite(t, 1, e)); c != http.StatusBadRequest {
		t.Errorf("backup sender_key respelled = %d, want 400", c)
	}
	e = entry()
	write := id.backupWrite(t, 1, e)
	e["sealed"] = respell(e["sealed"].(string))
	if c := do(http.MethodPut, "/api/v1/keys/backup", write); c != http.StatusBadRequest {
		t.Errorf("backup sealed respelled = %d, want 400", c)
	}
	if c := do(http.MethodPut, "/api/v1/keys/backup", id.backupWrite(t, 1, entry())); c != http.StatusOK {
		t.Fatalf("canonical backup = %d", c)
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

// Migration 81 empties a bot device list with non-canonical text and advances its epoch, the
// same state a hosted token renewal leaves. The owner then sees that epoch as a floor and
// vouches again above it, above any epoch colleagues saw, and the bot sends again.
func TestE2EEBotListClearedByMigrationIsVouchedAgainAboveTheFloor(t *testing.T) {
	t.Parallel()
	srv, st, cfg := setupTestServer(t)
	alice, _ := createChatTestUser(t, st, "u_e2nf_alice", "e2nfalice", "user")
	aliceTok := freshSession(t, st, alice)
	const botID = "bot_e2nf_helper"
	botTok := createChatTestBot(t, st, botID, "agent-e2nf", alice.ID)
	shareRoom(t, st, store.DefaultTenantID, alice.ID, botID)
	aliceID := newIdentity(t, store.DefaultTenantID, alice.ID)
	if rec := doBearerJSON(t, srv, http.MethodPut, "/api/v1/keys/master", aliceTok, aliceID.put(t, 0), nil); rec.Code != http.StatusOK {
		t.Fatalf("identity = %d", rec.Code)
	}
	a1 := newTestDevice(t, alice.ID, "DEVICE_E2NF_A1")
	registerDevice(t, srv, aliceTok, a1)
	d1 := newTestDevice(t, botID, "BOTDEVICE1")
	registerDevice(t, srv, botTok, d1)
	path := "/api/v1/keys/bots/" + botID + "/devices"
	send := func() int {
		return doBearerJSON(t, srv, http.MethodPut, "/api/v1/to-device", botTok, map[string]any{"device_id": d1.id, "messages": []map[string]string{
			{"user_id": alice.ID, "device_id": a1.id, "type": "olm.v1", "content": "x"},
		}}, nil).Code
	}
	// Colleagues have seen epoch 2.
	for epoch := int64(1); epoch <= 2; epoch++ {
		if rec := doBearerJSON(t, srv, http.MethodPut, path, aliceTok, botList(t, aliceID, alice.ID, botID, epoch-1, epoch, d1), nil); rec.Code != http.StatusOK {
			t.Fatalf("list at epoch %d = %d %s", epoch, rec.Code, rec.Body.String())
		}
	}
	if c := send(); c != http.StatusOK {
		t.Fatalf("send while vouched = %d", c)
	}

	// Exactly what migration 81 writes for such a list (TestE2EECanonicalKeysMigration81IdentityTables).
	driver := cfg.Database.Driver
	if driver == "postgres" {
		driver = "pgx"
	}
	db, err := sql.Open(driver, cfg.Database.DSN)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	if _, err := db.ExecContext(t.Context(), "UPDATE e2ee_bot_devices SET epoch = epoch + 1, devices = '[]', signature = '' WHERE bot_user_id = '"+botID+"'"); err != nil {
		t.Fatal(err)
	}
	if c := send(); c != http.StatusForbidden {
		t.Fatalf("send from a cleared list = %d, want 403", c)
	}

	// The owner reads the floor, 3, and colleagues see no list until the owner vouches again.
	var q struct {
		BotDevices map[string]json.RawMessage `json:"bot_devices"`
		BotEpochs  map[string]int64           `json:"bot_epochs"`
	}
	decodeBody(t, doBearerJSON(t, srv, http.MethodPost, "/api/v1/keys/query", aliceTok, map[string]any{"user_ids": []string{botID}}, nil).Body.Bytes(), &q)
	if len(q.BotDevices) != 0 || q.BotEpochs[botID] != 3 {
		t.Fatalf("owner's view after clearing = %+v", q)
	}
	if rec := doBearerJSON(t, srv, http.MethodPut, path, aliceTok, botList(t, aliceID, alice.ID, botID, 2, 3, d1), nil); rec.Code == http.StatusOK {
		t.Fatal("a list at the cleared epoch was accepted")
	}
	if rec := doBearerJSON(t, srv, http.MethodPut, path, aliceTok, botList(t, aliceID, alice.ID, botID, 3, 4, d1), nil); rec.Code != http.StatusOK {
		t.Fatalf("vouching above the floor = %d %s", rec.Code, rec.Body.String())
	}
	var after botQuery
	decodeBody(t, doBearerJSON(t, srv, http.MethodPost, "/api/v1/keys/query", aliceTok, map[string]any{"user_ids": []string{botID}}, nil).Body.Bytes(), &after)
	if l := after.BotDevices[botID]; l.Epoch != 4 || len(l.Devices) != 1 {
		t.Fatalf("list after vouching again = %+v", after.BotDevices)
	}
	if c := send(); c != http.StatusOK {
		t.Fatalf("send after vouching again = %d", c)
	}
}
