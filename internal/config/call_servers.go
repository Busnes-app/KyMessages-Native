package config

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"net/url"
	"os"
	"regexp"
	"strings"
	"unicode"
)

// CallServer is one LiveKit server of a hosted cell: people connect to URL, KyMessages asks
// AdminURL, with a key of its own.
type CallServer struct {
	ID, URL, AdminURL string // origins, https
	Key, Secret       string
}

var callServerID = regexp.MustCompile(`^[a-z0-9]([a-z0-9-]{0,30}[a-z0-9])?$`)

// callServersFromEnv reads KY_CALL_SERVERS_FILE:
//
//	{"servers": [{"id": "a", "url": "wss://…", "admin_url": "https://…", "key_file": "…"}],
//	 "test_secret_file": "…"}
//
// A key file holds "key: secret", as LiveKit's own key_file does. test_secret_file is the bearer
// secret of whoever makes the test calls. Errors never quote a secret.
func callServersFromEnv(multi bool) (servers []CallServer, testSecret string, err error) {
	path := getEnv("KY_CALL_SERVERS_FILE", "")
	if path == "" {
		return nil, "", nil
	}
	fail := func(format string, args ...any) ([]CallServer, string, error) {
		return nil, "", fmt.Errorf("KY_CALL_SERVERS_FILE: "+format, args...)
	}
	if !multi {
		return fail("several call servers need KY_TENANCY_MODE=multi; use KY_LIVEKIT_URL")
	}
	raw, err := os.ReadFile(path)
	if err != nil {
		return fail("%w", err)
	}
	var file struct {
		Servers []struct {
			ID       string `json:"id"`
			URL      string `json:"url"`
			AdminURL string `json:"admin_url"`
			KeyFile  string `json:"key_file"`
		} `json:"servers"`
		TestSecretFile string `json:"test_secret_file"`
	}
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&file); err != nil {
		return fail("%w", err)
	}
	if len(file.Servers) == 0 {
		return fail("names no server")
	}
	seen := map[string]bool{}
	for _, f := range file.Servers {
		s := CallServer{ID: f.ID}
		if !callServerID.MatchString(s.ID) {
			return fail("server id %q: use up to 32 lower-case letters, digits and hyphens", s.ID)
		}
		if s.URL, err = callServerOrigin(f.URL); err != nil {
			return fail("server %s: url: %w", s.ID, err)
		}
		if s.AdminURL, err = callServerOrigin(f.AdminURL); err != nil {
			return fail("server %s: admin_url: %w", s.ID, err)
		}
		if s.Key, s.Secret, err = callServerKey(f.KeyFile); err != nil {
			return fail("server %s: key_file: %w", s.ID, err)
		}
		// Two entries for one server, or one key for two, would let a ticket for one pass at the other.
		for _, one := range []string{"id " + s.ID, "url " + s.URL, "admin_url " + s.AdminURL, "key " + s.Key, "secret " + s.Secret} {
			if seen[one] {
				kind, _, _ := strings.Cut(one, " ")
				return fail("server %s: another server has the same %s", s.ID, kind)
			}
			seen[one] = true
		}
		servers = append(servers, s)
	}
	secret, err := os.ReadFile(file.TestSecretFile)
	if err != nil {
		return fail("test_secret_file: %w", err)
	}
	testSecret = strings.TrimSpace(string(secret))
	if len(testSecret) < minSigningSecretBytes {
		return fail("test_secret_file must hold at least %d bytes", minSigningSecretBytes)
	}
	return servers, testSecret, nil
}

func callServerOrigin(raw string) (string, error) {
	u, err := url.Parse(strings.TrimSpace(raw))
	if err != nil || u.Hostname() == "" || u.User != nil || u.RawQuery != "" || u.Fragment != "" || strings.Trim(u.Path, "/") != "" {
		return "", errors.New("must be an https or wss origin")
	}
	if u.Scheme != "https" && u.Scheme != "wss" {
		return "", errors.New("must be an https or wss origin")
	}
	return "https://" + strings.ToLower(u.Host), nil
}

func callServerKey(path string) (key, secret string, err error) {
	raw, err := os.ReadFile(path)
	if err != nil {
		return "", "", err
	}
	key, secret, _ = strings.Cut(strings.TrimSpace(string(raw)), ":")
	key, secret = strings.TrimSpace(key), strings.TrimSpace(secret)
	if key == "" || len(secret) < minSigningSecretBytes || strings.ContainsFunc(key+secret, unicode.IsControl) {
		return "", "", fmt.Errorf(`must hold one line "key: secret" with a secret of at least %d bytes`, minSigningSecretBytes)
	}
	return key, secret, nil
}
