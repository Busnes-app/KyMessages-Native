package config_test

import (
	"crypto/rand"
	"crypto/rsa"
	"crypto/x509"
	"encoding/base64"
	"encoding/json"
	"encoding/pem"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"

	"github.com/Busnes-app/ky_server_base/internal/config"
)

var (
	saKeyOnce sync.Once
	saKey     *rsa.PrivateKey
)

func testSAKey(t *testing.T, bits int) *rsa.PrivateKey {
	t.Helper()
	if bits == 2048 {
		saKeyOnce.Do(func() { saKey, _ = rsa.GenerateKey(rand.Reader, 2048) })
		return saKey
	}
	k, err := rsa.GenerateKey(rand.Reader, bits)
	if err != nil {
		t.Fatal(err)
	}
	return k
}

// serviceAccountJSON is a service-account key file around a key generated in-test.
func serviceAccountJSON(t *testing.T, key *rsa.PrivateKey, edit func(map[string]string)) []byte {
	t.Helper()
	der, err := x509.MarshalPKCS8PrivateKey(key)
	if err != nil {
		t.Fatal(err)
	}
	sa := map[string]string{
		"type":         "service_account",
		"project_id":   "device-streaming-test",
		"private_key":  string(pem.EncodeToMemory(&pem.Block{Type: "PRIVATE KEY", Bytes: der})),
		"client_email": "push@device-streaming-test.iam.gserviceaccount.com",
		"token_uri":    "https://oauth2.googleapis.com/token",
	}
	if edit != nil {
		edit(sa)
	}
	raw, _ := json.Marshal(sa)
	return raw
}

func writeSAFile(t *testing.T, raw []byte, mode os.FileMode) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), "service-account.json")
	if err := os.WriteFile(path, raw, 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(path, mode); err != nil {
		t.Fatal(err)
	}
	return path
}

func fcmEnv(t *testing.T, file, relay string) {
	if config.HostedBuild { // the hosted build starts only as a complete multi-tenant cell
		completeMultiEnv(t)
		t.Setenv("KY_KYIDENTITY_ISSUER", "https://id.krotri.app")
	}
	t.Setenv("KY_DATA_DIR", t.TempDir())
	t.Setenv(config.FCMServiceAccountFileEnv, file)
	t.Setenv("PUSH_RELAY_URL", relay)
}

func TestFCMServiceAccountLoads(t *testing.T) {
	key := testSAKey(t, 2048)
	for _, mode := range []os.FileMode{0o400, 0o440} {
		fcmEnv(t, writeSAFile(t, serviceAccountJSON(t, key, nil), mode), "")
		cfg, err := config.LoadFromEnv()
		if err != nil {
			t.Fatalf("mode %o: %v", mode, err)
		}
		sa := cfg.Push.FCMServiceAccount
		if sa == nil || sa.ProjectID != "device-streaming-test" || sa.ClientEmail != "push@device-streaming-test.iam.gserviceaccount.com" ||
			sa.TokenURI != "https://oauth2.googleapis.com/token" || !sa.PrivateKey.Equal(key) {
			t.Fatalf("mode %o: loaded %+v", mode, sa)
		}
	}
	fcmEnv(t, "", "")
	if cfg, err := config.LoadFromEnv(); err != nil || cfg.Push.FCMServiceAccount != nil {
		t.Fatalf("unset: %v, %v", cfg.Push.FCMServiceAccount, err)
	}
}

// Anything but 0400 or 0440 is refused: writable, other-readable, or owner-writable.
func TestFCMServiceAccountModes(t *testing.T) {
	raw := serviceAccountJSON(t, testSAKey(t, 2048), nil)
	for _, mode := range []os.FileMode{0o600, 0o640, 0o444, 0o404, 0o460, 0o420, 0o644, 0o000} {
		fcmEnv(t, writeSAFile(t, raw, mode), "")
		if _, err := config.LoadFromEnv(); err == nil || !strings.Contains(err.Error(), config.FCMServiceAccountFileEnv+": expected a regular file with mode 0400 or 0440") &&
			!(mode == 0 && strings.Contains(err.Error(), "cannot open")) {
			t.Errorf("mode %04o: %v", mode, err)
		}
	}
	fcmEnv(t, t.TempDir(), "")
	if _, err := config.LoadFromEnv(); err == nil || !strings.Contains(err.Error(), config.FCMServiceAccountFileEnv) {
		t.Errorf("directory: %v", err)
	}
	fcmEnv(t, filepath.Join(t.TempDir(), "none.json"), "")
	if _, err := config.LoadFromEnv(); err == nil || !strings.Contains(err.Error(), "cannot open") {
		t.Errorf("missing file: %v", err)
	}
}

func TestFCMServiceAccountSize(t *testing.T) {
	raw := serviceAccountJSON(t, testSAKey(t, 2048), nil)
	pad := func(n int) []byte { return append(append([]byte{}, raw...), strings.Repeat(" ", n-len(raw))...) }
	fcmEnv(t, writeSAFile(t, pad(16<<10), 0o400), "")
	if _, err := config.LoadFromEnv(); err != nil {
		t.Fatalf("16 KiB: %v", err)
	}
	for name, content := range map[string][]byte{"oversize": pad(16<<10 + 1), "empty": nil, "blank": []byte(" \n")} {
		fcmEnv(t, writeSAFile(t, content, 0o400), "")
		if _, err := config.LoadFromEnv(); err == nil || !strings.Contains(err.Error(), "expected a nonempty file of at most 16 KiB") {
			t.Errorf("%s: %v", name, err)
		}
	}
}

// A file that does not parse stops startup naming the variable, never quoting the content.
func TestFCMServiceAccountMalformed(t *testing.T) {
	key := testSAKey(t, 2048)
	der, _ := x509.MarshalPKCS8PrivateKey(key)
	keyB64 := base64.StdEncoding.EncodeToString(der)[100:140]
	good := serviceAccountJSON(t, key, nil)
	for name, c := range map[string]struct {
		raw  []byte
		want string
	}{
		"truncated":      {good[:len(good)/2], "not JSON"},
		"not sa":         {[]byte(`{"type":"user","private_key":"` + keyB64 + `"}`), "expected type service_account"},
		"bad project":    {serviceAccountJSON(t, key, func(m map[string]string) { m["project_id"] = "X" }), "expected type service_account"},
		"no email":       {serviceAccountJSON(t, key, func(m map[string]string) { delete(m, "client_email") }), "expected type service_account"},
		"no token_uri":   {serviceAccountJSON(t, key, func(m map[string]string) { delete(m, "token_uri") }), "token_uri must be an https URL"},
		"http token_uri": {serviceAccountJSON(t, key, func(m map[string]string) { m["token_uri"] = "http://oauth2.googleapis.com/token" }), "token_uri must be an https URL"},
		"no private_key": {serviceAccountJSON(t, key, func(m map[string]string) { delete(m, "private_key") }), "not a PEM PRIVATE KEY"},
		"not pkcs8": {serviceAccountJSON(t, key, func(m map[string]string) {
			m["private_key"] = "-----BEGIN PRIVATE KEY-----\n" + keyB64 + "\n-----END PRIVATE KEY-----\n"
		}), "not PKCS #8"},
		"1024-bit key":    {serviceAccountJSON(t, testSAKey(t, 1024), nil), "at least 2048 bits"},
		"json with a key": {append([]byte(keyB64), good...), "not JSON"},
	} {
		fcmEnv(t, writeSAFile(t, c.raw, 0o400), "")
		_, err := config.LoadFromEnv()
		if err == nil || !strings.HasPrefix(err.Error(), config.FCMServiceAccountFileEnv+": ") || !strings.Contains(err.Error(), c.want) {
			t.Errorf("%s: %v, want %q", name, err, c.want)
			continue
		}
		if strings.Contains(err.Error(), keyB64) || strings.Contains(err.Error(), "BEGIN") {
			t.Errorf("%s: error quotes the key: %v", name, err)
		}
	}
}

// There is no relay client: FCM direct and a relay URL together are refused in every build.
// A relay URL alone is ignored here and refused by the hosted build (TestHostedBuildRefusesPushRelay).
func TestFCMServiceAccountWithRelayRefused(t *testing.T) {
	if config.HostedBuild {
		t.Skip("release-build rules; gate_hosted_test.go covers the hosted build, which refuses any relay")
	}
	fcmEnv(t, writeSAFile(t, serviceAccountJSON(t, testSAKey(t, 2048), nil), 0o400), "https://fcm.relay.example")
	if _, err := config.LoadFromEnv(); err == nil || err.Error() != config.FCMServiceAccountFileEnv+" and PUSH_RELAY_URL are both set; keep one" {
		t.Fatalf("FCM and relay: %v", err)
	}
	fcmEnv(t, "", "https://fcm.relay.example")
	if _, err := config.LoadFromEnv(); err != nil {
		t.Fatalf("relay alone in a release build: %v", err)
	}
}
