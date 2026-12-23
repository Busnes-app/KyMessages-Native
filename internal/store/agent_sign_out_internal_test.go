package store

import (
	"context"
	"errors"
	"slices"
	"testing"
	"time"
)

func signOutOwner(t *testing.T, s *SQLStore, id, provider, subject string) {
	t.Helper()
	if err := s.Users().CreateUser(context.Background(), &User{ID: id, Username: id, Role: "user", Status: "active", SSOProvider: provider, SSOSubject: subject}); err != nil {
		t.Fatal(err)
	}
}

func signOutAgent(s *SQLStore, id, owner string, at int64) error {
	return s.Agents().CreateAgent(context.Background(), &Agent{ID: id, UserID: "bot_" + id, Username: "agent-" + id, OwnerUserID: owner,
		TokenHash: "hash-" + id, TokenState: AgentTokenActive, CreatedBy: "admin", CreatedAt: time.Unix(at, 999_000_000)})
}

func wantAgents(t *testing.T, s *SQLStore, active ...string) {
	t.Helper()
	agents, err := s.Agents().ListAgents(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	var got []string
	for _, a := range agents {
		if a.TokenState == AgentTokenActive {
			got = append(got, a.ID)
		}
	}
	slices.Sort(got)
	if !slices.Equal(got, active) {
		t.Fatalf("active agents = %v, want %v", got, active)
	}
}

func TestEndOwnerAgentTokensGoesByTheTimeOfIssue(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	s := openRevokeTestStore(t)
	const at = int64(1_800_000_000)
	signOutOwner(t, s, "owner", "kyidentity", "sub")
	signOutOwner(t, s, "other", "kyidentity", "sub2")
	signOutOwner(t, s, "local", "local", "")
	for id, a := range map[string]struct {
		owner string
		at    int64
	}{
		"a-before": {"owner", at - 5}, "b-same": {"owner", at}, "c-after": {"owner", at + 1}, "d-renewed": {"owner", at - 5}, "e-unknown": {"owner", at - 5},
		"f-other": {"other", at - 5}, "g-local": {"local", at - 5},
	} {
		if err := signOutAgent(s, id, a.owner, a.at); err != nil {
			t.Fatal(err)
		}
	}
	renew := func(id string, revision, at int64) error {
		s.SetClock(func() time.Time { return time.Unix(at, 0) })
		defer s.SetClock(nil)
		return s.Agents().SetAgentToken(ctx, id, AgentTokenExpect{TokenHash: "hash-" + id, State: AgentTokenActive, Revision: revision}, "hash-"+id, AgentTokenActive, nil, false)
	}
	for _, id := range []string{"d-renewed", "e-unknown"} {
		if err := renew(id, 0, at+1); err != nil {
			t.Fatal(err)
		}
	}
	// As an older version writes it: it renewed the token and did not say when.
	if _, err := s.db.ExecContext(ctx, `UPDATE agents SET token_issued_at = NULL WHERE id = 'e-unknown'`); err != nil {
		t.Fatal(err)
	}
	signOutOwner(t, s, "bot_b-same", "bot", "")
	if _, err := s.db.ExecContext(ctx, s.rebind(`INSERT INTO e2ee_devices (user_id, tenant_id, device_id, curve25519, ed25519, signature, created_at) VALUES ('bot_b-same', ?, 'D', 'c', 'e', 's', 1)`), DefaultTenantID); err != nil {
		t.Fatal(err)
	}

	owner, ended, err := s.Agents().EndOwnerAgentTokens(ctx, "sub", "", at, false)
	if err != nil || owner != "owner" || len(ended) != 3 {
		t.Fatalf("EndOwnerAgentTokens = %q %d agents %v, want the owner and 3", owner, len(ended), err)
	}
	wantAgents(t, s, "c-after", "d-renewed", "f-other", "g-local")
	var devices int
	if err := s.db.QueryRowContext(ctx, `SELECT COUNT(*) FROM e2ee_devices`).Scan(&devices); err != nil || devices != 0 {
		t.Fatalf("devices of ended bots = %d %v, want 0", devices, err)
	}
	// Again, and an older one that comes late: nothing newer ends, and the record does not go back.
	for _, before := range []int64{at, at - 100} {
		if _, ended, err := s.Agents().EndOwnerAgentTokens(ctx, "sub", "", before, false); err != nil || len(ended) != 0 {
			t.Fatalf("repeated for %d = %d agents %v, want none", before, len(ended), err)
		}
	}
	if err := signOutAgent(s, "h-late", "owner", at); !errors.Is(err, ErrAgentTokenEnded) {
		t.Fatalf("a token issued in the second of the sign-out = %v, want ErrAgentTokenEnded", err)
	}
	if err := renew("d-renewed", 1, at); !errors.Is(err, ErrAgentTokenEnded) {
		t.Fatalf("a renewal in the second of the sign-out = %v, want ErrAgentTokenEnded", err)
	}
	if err := signOutAgent(s, "i-new", "owner", at+1); err != nil {
		t.Fatalf("a token issued after the sign-out: %v", err)
	}
	wantAgents(t, s, "c-after", "d-renewed", "f-other", "g-local", "i-new")

	// The subject of another org, and one without an account, whose record waits for it.
	if _, _, err := s.Agents().EndOwnerAgentTokens(ctx, "sub", "org", at+9, false); !errors.Is(err, ErrNotFound) {
		t.Fatalf("subject of another org = %v, want ErrNotFound", err)
	}
	if owner, ended, err := s.Agents().EndOwnerAgentTokens(ctx, "nobody", "", at, false); err != nil || owner != "" || ended != nil {
		t.Fatalf("no account = %q %v %v", owner, ended, err)
	}
	signOutOwner(t, s, "late", "kyidentity", "nobody")
	if err := signOutAgent(s, "j-late", "late", at); !errors.Is(err, ErrAgentTokenEnded) {
		t.Fatalf("a token of an account made after its sign-out = %v, want ErrAgentTokenEnded", err)
	}
}

// A token created or renewed while the sign-out is processed does not survive, whichever commits
// first: each waits for the other's identity row.
func TestAgentTokenIssuedDuringASignOutDoesNotSurvive(t *testing.T) {
	t.Parallel()
	const at = int64(1_800_000_000)
	issue := map[string]func(s *SQLStore) error{
		"create": func(s *SQLStore) error { return signOutAgent(s, "new", "owner", at) },
		"renew": func(s *SQLStore) error {
			return s.Agents().SetAgentToken(context.Background(), "old", AgentTokenExpect{TokenHash: "hash-old", State: AgentTokenActive}, "hash-new", AgentTokenActive, nil, false)
		},
	}
	setup := func(t *testing.T) *SQLStore {
		s := openRevokeTestStore(t)
		s.SetClock(func() time.Time { return time.Unix(at, 0) })
		signOutOwner(t, s, "owner", "kyidentity", "sub")
		if err := signOutAgent(s, "old", "owner", at-5); err != nil {
			t.Fatal(err)
		}
		return s
	}
	for name, run := range issue {
		t.Run(name+" after the sign-out", func(t *testing.T) {
			t.Parallel()
			ctx := context.Background()
			s := setup(t)
			tx, err := s.db.BeginTx(ctx, nil)
			if err != nil {
				t.Fatal(err)
			}
			defer tx.Rollback()
			if err := lockSSOIdentity(ctx, s, tx, "sub", ""); err != nil {
				t.Fatal(err)
			}
			done := make(chan error, 1)
			go func() { done <- run(s) }()
			select {
			case err := <-done:
				t.Fatalf("the token did not wait for the sign-out: %v", err)
			case <-time.After(300 * time.Millisecond):
			}
			if _, err := tx.ExecContext(ctx, s.rebind(`UPDATE sso_identities SET agents_ended_before = ? WHERE subject = 'sub'`), at); err != nil {
				t.Fatal(err)
			}
			if err := tx.Commit(); err != nil {
				t.Fatal(err)
			}
			if err := <-done; !errors.Is(err, ErrAgentTokenEnded) {
				t.Fatalf("the token = %v, want ErrAgentTokenEnded", err)
			}
		})
		t.Run(name+" before the sign-out", func(t *testing.T) {
			t.Parallel()
			ctx := context.Background()
			s := setup(t)
			// The token's own transaction, held open before its commit.
			tx, err := s.db.BeginTx(ctx, nil)
			if err != nil {
				t.Fatal(err)
			}
			defer tx.Rollback()
			agents := s.Agents().(*agentStore)
			if err := agents.refuseEndedToken(ctx, tx, ssoIdentity{subject: "sub"}, at); err != nil {
				t.Fatal(err)
			}
			if name == "create" {
				_, err = tx.ExecContext(ctx, s.rebind(`INSERT INTO agents (`+agentColumns+`, token_issued_at) VALUES ('new','bot_new','agent-new','','owner','hash-new','active',0,NULL,NULL,'admin',?,?)`), time.Unix(at, 0).UTC(), at)
			} else {
				err = agents.setTokenTx(ctx, tx, "old", AgentTokenExpect{TokenHash: "hash-old", State: AgentTokenActive}, "hash-new", AgentTokenActive, nil, time.Unix(at, 0), false)
			}
			if err != nil {
				t.Fatal(err)
			}
			done := make(chan error, 1)
			go func() {
				_, _, err := s.Agents().EndOwnerAgentTokens(ctx, "sub", "", at, false)
				done <- err
			}()
			select {
			case err := <-done:
				t.Fatalf("the sign-out did not wait for the token: %v", err)
			case <-time.After(300 * time.Millisecond):
			}
			if err := tx.Commit(); err != nil {
				t.Fatal(err)
			}
			if err := <-done; err != nil {
				t.Fatal(err)
			}
			wantAgents(t, s)
		})
	}
}
