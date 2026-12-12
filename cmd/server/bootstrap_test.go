package main

import (
	"bytes"
	"context"
	"errors"
	"log"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/Busnes-app/ky-primitives/password"
	"github.com/Busnes-app/ky_server_base/internal/store"
	"github.com/Busnes-app/ky_server_base/internal/testdb"
)

// The bootstrap admin takes KY_ADMIN_USERNAME, so KyIdentity's unrenamable admin can sync.
func TestBootstrapAdminUsesConfiguredUsername(t *testing.T) {
	ctx := context.Background()
	st, err := store.Open(ctx, testdb.Config(t))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = st.Close() })
	dataDir := t.TempDir()

	if err := bootstrapAdmin(ctx, st, dataDir, "kymessages-admin", "a-long-bootstrap-password"); err != nil {
		t.Fatal(err)
	}
	u, err := st.Users().GetLocalUserByUsername(ctx, "kymessages-admin")
	if err != nil || u.Role != "admin" || !u.MustChangePassword || u.SSOProvider != "local" {
		t.Fatalf("bootstrap admin: %v %+v", err, u)
	}
	if _, err := st.Users().GetLocalUserByUsername(ctx, "admin"); err == nil {
		t.Fatal("an account named admin was created as well")
	}
	if _, err := os.Stat(filepath.Join(dataDir, initialAdminBootstrapFile)); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("explicit KY_ADMIN_PASSWORD must not write %s: %v", initialAdminBootstrapFile, err)
	}
	// Only an empty database is bootstrapped.
	if err := bootstrapAdmin(ctx, st, dataDir, "second", "a-long-bootstrap-password"); err != nil {
		t.Fatal(err)
	}
	if n, _ := st.Users().CountUsers(ctx); n != 1 {
		t.Fatalf("users after a second start: %d", n)
	}
}

// A generated bootstrap password is written atomically to a 0600 file and never logged,
// and the bootstrap username is also kept out of logs.
func TestBootstrapAdminWrites0600FileAndNeverLogsSecretOrUsername(t *testing.T) {
	ctx := context.Background()
	st, err := store.Open(ctx, testdb.Config(t))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = st.Close() })

	dataDir := t.TempDir()
	username := "canary_admin_user"

	var buf bytes.Buffer
	origOut := log.Writer()
	log.SetOutput(&buf)
	t.Cleanup(func() { log.SetOutput(origOut) })

	if err := bootstrapAdmin(ctx, st, dataDir, username, ""); err != nil {
		t.Fatal(err)
	}

	pwPath := filepath.Join(dataDir, initialAdminBootstrapFile)
	info, err := os.Lstat(pwPath)
	if err != nil {
		t.Fatalf("expected password file at %s: %v", pwPath, err)
	}
	if !info.Mode().IsRegular() {
		t.Fatalf("password file is not a regular file: %v", info.Mode())
	}
	if perm := info.Mode().Perm(); perm != 0o600 {
		t.Fatalf("password file mode = %#o, want 0600", perm)
	}
	raw, err := os.ReadFile(pwPath)
	if err != nil {
		t.Fatal(err)
	}
	pw := strings.TrimSpace(string(raw))
	if len(pw) < 12 {
		t.Fatalf("generated password too short (%d bytes)", len(pw))
	}

	u, err := st.Users().GetLocalUserByUsername(ctx, username)
	if err != nil {
		t.Fatalf("bootstrap admin missing: %v", err)
	}
	ok, err := password.Verify(pw, u.PasswordHash)
	if err != nil || !ok {
		t.Fatalf("password in file did not verify against stored hash: ok=%v err=%v", ok, err)
	}

	logged := buf.String()
	if !strings.Contains(logged, pwPath) {
		t.Errorf("log output should mention file path %q; got %q", pwPath, logged)
	}
	if strings.Contains(logged, pw) {
		t.Errorf("log output leaked plaintext bootstrap password!")
	}
	if strings.Contains(logged, username) {
		t.Errorf("log output leaked bootstrap username %q: %q", username, logged)
	}
}

// If an earlier startup wrote the password file and crashed before CreateUser, the next start
// reuses that password instead of overwriting or stranding it.
func TestBootstrapAdminReusesExistingPasswordFile(t *testing.T) {
	ctx := context.Background()
	st, err := store.Open(ctx, testdb.Config(t))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = st.Close() })

	dataDir := t.TempDir()
	pwPath := filepath.Join(dataDir, initialAdminBootstrapFile)
	const priorPass = "prior-crash-password-123"
	if err := os.WriteFile(pwPath, []byte(priorPass+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}

	var buf bytes.Buffer
	origOut := log.Writer()
	log.SetOutput(&buf)
	t.Cleanup(func() { log.SetOutput(origOut) })

	if err := bootstrapAdmin(ctx, st, dataDir, "admin", ""); err != nil {
		t.Fatal(err)
	}
	u, err := st.Users().GetLocalUserByUsername(ctx, "admin")
	if err != nil {
		t.Fatal(err)
	}
	if ok, err := password.Verify(priorPass, u.PasswordHash); err != nil || !ok {
		t.Fatalf("existing password file was not reused: ok=%v err=%v", ok, err)
	}
	if strings.Contains(buf.String(), priorPass) {
		t.Fatalf("log output leaked reused password")
	}
}

type failingCount struct{ store.UserStore }

func (failingCount) CountUsers(context.Context) (int, error) {
	return 0, errors.New("database is locked")
}

type countFailStore struct{ store.Store }

func (s countFailStore) Users() store.UserStore { return failingCount{s.Store.Users()} }

// A transient count failure is not an empty database: it must not mint a second admin.
func TestBootstrapAdminRefusesOnCountError(t *testing.T) {
	ctx := context.Background()
	st, err := store.Open(ctx, testdb.Config(t))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = st.Close() })
	dataDir := t.TempDir()

	if err := bootstrapAdmin(ctx, countFailStore{st}, dataDir, "admin", ""); err == nil {
		t.Fatal("bootstrap went ahead after a failed count")
	}
	if n, _ := st.Users().CountUsers(ctx); n != 0 {
		t.Fatalf("users after a failed count: %d", n)
	}
	if _, err := os.Stat(filepath.Join(dataDir, initialAdminBootstrapFile)); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("failed count wrote password file: %v", err)
	}
}

// init-admin takes the password from stdin; a piped line loses only its line ending.
func TestReadPasswordLine(t *testing.T) {
	for in, want := range map[string]string{"pass word 123\n": "pass word 123", "crlf-password\r\n": "crlf-password", "no-newline": "no-newline", "": ""} {
		got, err := readPasswordLine(strings.NewReader(in))
		if err != nil || got != want {
			t.Errorf("%q: got %q, %v; want %q", in, got, err, want)
		}
	}
}
