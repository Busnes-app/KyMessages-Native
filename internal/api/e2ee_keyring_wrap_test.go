package api_test

import (
	"crypto/hkdf"
	"crypto/sha256"
	"net/http"
	"testing"

	"github.com/Busnes-app/ky_server_base/internal/e2eeid"
)

// keyringSecret is what the browser derives from the #kh= subkey for one wrap: HKDF-SHA-256
// with 32 zero salt bytes and the spec's info (ky-ui's deriveSecret).
func keyringSecret(t *testing.T, subkey []byte, org, user, purpose string) []byte {
	t.Helper()
	info := "messages/keyring-wrap/v1\x00" + org + "\x00" + user + "\x00" + purpose + "\x001"
	k, err := hkdf.Key(sha256.New, subkey, make([]byte, 32), info, 32)
	if err != nil {
		t.Fatal(err)
	}
	return k
}

// The browser (web/src/chat/keyring.test.ts) derives these same bytes: both sides are frozen
// against an independent HKDF-SHA-256, so a drift in either label or salt fails a test.
func TestKeyringSecretMatchesTheBrowserVector(t *testing.T) {
	t.Parallel()
	subkey := make([]byte, 32)
	for i := range subkey {
		subkey[i] = byte(i)
	}
	for purpose, want := range map[string]string{
		"master": "cvUDDqZipBOsakyYl7dIq1kQ8FptKvnApYr+HeMaveo",
		"backup": "4HtzLpj6Ll+clpS0TQs+f2krKgCIsPYHa4qttslkgcQ",
	} {
		if got := b64.EncodeToString(keyringSecret(t, subkey, "org-1", "user-1", purpose)); got != want {
			t.Errorf("%s secret = %s, want %s", purpose, got, want)
		}
	}
}

// §7 item 11: the server takes a master-key PUT whose two wraps sit under keyring-derived
// 32-byte keys (same lengths as a recovery key's), a restore with the wrong derived key fails,
// and the master and backup wraps use distinct secrets.
func TestChatWrapsAcceptKeyringDerivedSecrets(t *testing.T) {
	t.Parallel()
	srv, st, _ := newMultiTenantTestServer(t)
	alice, tok := createOrgUser(t, st, "usr_kr_alice", "kralice", "user", orgA)
	id := newIdentity(t, orgA, alice.ID)
	subkey, _ := e2eeid.NewSecret()
	const kyUser = "ky-subject-1"
	master := keyringSecret(t, subkey, orgA, kyUser, "master")
	backup := keyringSecret(t, subkey, orgA, kyUser, "backup")
	if string(master) == string(backup) {
		t.Fatal("master and backup wraps share a secret")
	}

	body := id.put(t, 0)
	wm, _ := e2eeid.WrapRecovery(master, "master-key", orgA, alice.ID, e2eeid.MasterSeed(id.master))
	wb, _ := e2eeid.WrapRecovery(backup, "backup-key", orgA, alice.ID, id.backup.Seed())
	body["recovery"] = map[string]string{"wrapped_master_key": b64.EncodeToString(wm), "wrapped_backup_key": b64.EncodeToString(wb)}
	if rec := doBearerJSON(t, srv, http.MethodPut, "/api/v1/keys/master", tok, body, nil); rec.Code != http.StatusOK {
		t.Fatalf("PUT with keyring-derived wraps = %d %s", rec.Code, rec.Body.String())
	}
	// Same lengths as a recovery-key wrap.
	legacyM, _ := e2eeid.WrapRecovery(id.recovery, "master-key", orgA, alice.ID, e2eeid.MasterSeed(id.master))
	legacyB, _ := e2eeid.WrapRecovery(id.recovery, "backup-key", orgA, alice.ID, id.backup.Seed())
	if len(wm) != len(legacyM) || len(wb) != len(legacyB) {
		t.Fatalf("wrap lengths changed: %d/%d vs %d/%d", len(wm), len(wb), len(legacyM), len(legacyB))
	}

	// Restore: the right derived secrets open both; the wrong subkey, a swapped purpose and
	// the wrong org or user do not.
	if seed, err := e2eeid.UnwrapRecovery(master, "master-key", orgA, alice.ID, wm); err != nil || string(seed) != string(e2eeid.MasterSeed(id.master)) {
		t.Fatalf("master unwrap: %v", err)
	}
	if seed, err := e2eeid.UnwrapRecovery(backup, "backup-key", orgA, alice.ID, wb); err != nil || string(seed) != string(id.backup.Seed()) {
		t.Fatalf("backup unwrap: %v", err)
	}
	otherSubkey, _ := e2eeid.NewSecret()
	for name, secret := range map[string][]byte{
		"wrong subkey":  keyringSecret(t, otherSubkey, orgA, kyUser, "master"),
		"wrong org":     keyringSecret(t, subkey, orgB, kyUser, "master"),
		"wrong user":    keyringSecret(t, subkey, orgA, "ky-subject-2", "master"),
		"backup secret": backup,
	} {
		if _, err := e2eeid.UnwrapRecovery(secret, "master-key", orgA, alice.ID, wm); err == nil {
			t.Errorf("%s opened the master wrap", name)
		}
	}
	if _, err := e2eeid.UnwrapRecovery(master, "backup-key", orgA, alice.ID, wb); err == nil {
		t.Error("the master secret opened the backup wrap")
	}
}
