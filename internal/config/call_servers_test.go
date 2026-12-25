package config_test

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/Busnes-app/ky_server_base/internal/config"
)

// KY_CALL_SERVERS_FILE: each server with addresses and a key of its own, for a hosted cell only.
// What is wrong is named, without quoting a secret.
func TestCallServersFile(t *testing.T) {
	dir := t.TempDir()
	write := func(name, text string) string {
		p := filepath.Join(dir, name)
		if err := os.WriteFile(p, []byte(text), 0o600); err != nil {
			t.Fatal(err)
		}
		return p
	}
	secret := func(c string) string { return strings.Repeat(c, 32) }
	keyA, keyB := write("a.key", "key-a: "+secret("a")+"\n"), write("b.key", "key-b:"+secret("b"))
	test := write("test.secret", secret("t")+"\n")
	server := func(id, url, admin, key string) string {
		return `{"id":"` + id + `","url":"` + url + `","admin_url":"` + admin + `","key_file":"` + key + `"}`
	}
	a := server("eu1-a", "wss://Calls-A.example.test", "https://admin-a.example.test:8443/", keyA)
	b := server("eu1-b", "https://calls-b.example.test", "https://admin-b.example.test", keyB)
	file := func(servers ...string) string {
		return `{"servers":[` + strings.Join(servers, ",") + `],"test_secret_file":"` + test + `"}`
	}
	load := func(t *testing.T, mode, text string) (*config.Config, error) {
		t.Setenv("KY_PUSH_ENABLED", "false")
		t.Setenv("KY_DATA_DIR", t.TempDir())
		t.Setenv("KY_SESSION_SECRET", secret("s"))
		t.Setenv("KY_ENCRYPTION_KEY", strings.Repeat("ab", 32))
		if mode == config.TenancyMulti {
			t.Setenv("KY_DB_DRIVER", "postgres")
			t.Setenv("KY_DB_DSN", "postgres://user:pass@localhost:5432/testdb")
			t.Setenv("KY_STAFF_ORG_ID", "00000000-0000-4000-8000-000000000001")
			t.Setenv("KY_CELLS", "us-east-2")
		}
		t.Setenv("KY_CALL_SERVERS_FILE", write("servers.json", text))
		return config.LoadForTenancy(mode)
	}
	t.Run("two servers", func(t *testing.T) {
		cfg, err := load(t, config.TenancyMulti, file(a, b))
		if err != nil {
			t.Fatal(err)
		}
		want := []config.CallServer{
			{ID: "eu1-a", URL: "https://calls-a.example.test", AdminURL: "https://admin-a.example.test:8443", Key: "key-a", Secret: secret("a")},
			{ID: "eu1-b", URL: "https://calls-b.example.test", AdminURL: "https://admin-b.example.test", Key: "key-b", Secret: secret("b")},
		}
		if got := cfg.RTC.CallServers; len(got) != 2 || got[0] != want[0] || got[1] != want[1] || cfg.RTC.CallServerTestSecret != secret("t") {
			t.Errorf("%+v", cfg.RTC)
		}
	})
	t.Run("single mode", func(t *testing.T) {
		if _, err := load(t, config.TenancySingle, file(a)); err == nil || !strings.Contains(err.Error(), "KY_LIVEKIT_URL") {
			t.Errorf("%v", err)
		}
	})
	t.Run("with one LiveKit", func(t *testing.T) {
		t.Setenv("KY_LIVEKIT_URL", "wss://lk.example.test")
		t.Setenv("KY_LIVEKIT_API_KEY", "key")
		t.Setenv("KY_LIVEKIT_API_SECRET", secret("l"))
		if _, err := load(t, config.TenancyMulti, file(a)); err == nil || !strings.Contains(err.Error(), "not both") {
			t.Errorf("%v", err)
		}
	})
	for _, c := range []struct{ name, text, want string }{
		{"not JSON", `servers: []`, "KY_CALL_SERVERS_FILE"},
		{"unknown field", `{"server":[]}`, "unknown field"},
		{"no server", file(), "names no server"},
		{"bad ID", file(server("EU1 a", "wss://a.example.test", "https://a2.example.test", keyA)), "server id"},
		{"plain http", file(server("a", "http://a.example.test", "https://a2.example.test", keyA)), "url: must be"},
		{"plain http to the admin address", file(server("a", "wss://a.example.test", "http://a2.example.test", keyA)), "admin_url: must be"},
		{"a path", file(server("a", "wss://a.example.test/x", "https://a2.example.test", keyA)), "url: must be"},
		{"a password in the address", file(server("a", "wss://u:pw-in-url@a.example.test", "https://a2.example.test", keyA)), "url: must be"},
		{"no key file", file(server("a", "wss://a.example.test", "https://a2.example.test", filepath.Join(dir, "none"))), "key_file"},
		{"a short secret", file(server("a", "wss://a.example.test", "https://a2.example.test", write("short", "key-a: short-secret"))), "at least 32 bytes"},
		{"two keys in one file", file(server("a", "wss://a.example.test", "https://a2.example.test", write("two", "key-a: "+secret("a")+"\nkey-b: "+secret("b")))), "one line"},
		{"same ID", file(a, server("eu1-a", "wss://b.example.test", "https://b2.example.test", keyB)), "same id"},
		{"same address", file(a, server("b", "https://calls-a.example.test", "https://b2.example.test", keyB)), "same url"},
		{"same admin address", file(a, server("b", "wss://b.example.test", "https://admin-a.example.test:8443", keyB)), "same admin_url"},
		{"same key", file(a, server("b", "wss://b.example.test", "https://b2.example.test", write("key", "key-a: "+secret("b")))), "same key"},
		{"same secret", file(a, server("b", "wss://b.example.test", "https://b2.example.test", write("secret", "key-b: "+secret("a")))), "same secret"},
		{"no test secret", strings.Replace(file(a), "test.secret", "none", 1), "test_secret_file"},
		{"a short test secret", strings.Replace(file(a), "test.secret", "short", 1), "test_secret_file"},
	} {
		t.Run(c.name, func(t *testing.T) {
			_, err := load(t, config.TenancyMulti, c.text)
			if err == nil || !strings.Contains(err.Error(), c.want) {
				t.Fatalf("%v; want %q", err, c.want)
			}
			for _, s := range []string{secret("a"), secret("b"), "short-secret", "pw-in-url"} {
				if strings.Contains(err.Error(), s) {
					t.Errorf("the error quotes a secret: %v", err)
				}
			}
		})
	}
}
