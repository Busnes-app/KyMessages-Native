package store

import (
	"context"
	"errors"
	"slices"
	"testing"
	"time"
)

// signOutOwner creates an account with the session "sess-<id>".
func signOutOwner(t *testing.T, s *SQLStore, id, provider, subject string) {
	t.Helper()
	if err := s.Users().CreateUser(context.Background(), &User{ID: id, Username: id, Role: "user", Status: "active", SSOProvider: provider, SSOSubject: subject}); err != nil {
		t.Fatal(err)
	}
	signOutSession(t, s, id, "sess-"+id, 1)
}

func signOutSession(t *testing.T, s *SQLStore, owner, hash string, signedIn int64) {
	t.Helper()
	if _, err := s.db.Exec(s.rebind(`INSERT INTO sessions (token_hash, user_id, user_agent, ip_address, created_at, expires_at, sso_sid, sso_issued_at) VALUES (?, ?, '', '', ?, ?, ?, ?)`), hash, owner, time.Now().UTC(), time.Date(2100, 1, 1, 0, 0, 0, 0, time.UTC), "sid-"+hash, signedIn); err != nil {
		t.Fatal(err)
	}
}

// signOutAgent creates an agent for owner from by's session. by signed in at signedIn, by KyIdentity's
// clock. This server's own runs an hour fast throughout.
func signOutAgent(s *SQLStore, id, owner, by string, signedIn int64) error {
	return s.Agents().CreateAgent(context.Background(), &Agent{ID: id, UserID: "bot_" + id, Username: "agent-" + id, OwnerUserID: owner,
		TokenHash: "hash-" + id, TokenState: AgentTokenActive, CreatedBy: by, CreatedAt: time.Unix(signedIn+3600, 0), SessionHash: "sess-" + by, SignedInAt: signedIn})
}

func renewAgent(s *SQLStore, id string, revision int64, by string, signedIn int64) error {
	s.SetClock(func() time.Time { return time.Unix(signedIn+3600, 0) })
	return s.Agents().SetAgentToken(context.Background(), id, AgentTokenExpect{TokenHash: "hash-" + id, State: AgentTokenActive, Revision: revision}, "hash-"+id, AgentTokenActive, nil, false, AgentIssuer{UserID: by, SessionHash: "sess-" + by, SignedInAt: signedIn})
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

// Only KyIdentity's clock counts: the time of the sign-in that issued the token against the time of the
// sign-out. Compared by this server's fast clock, every one of these tokens would survive.
func TestEndOwnerAgentTokensGoesByTheSignIn(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	s := openRevokeTestStore(t)
	const at = int64(1_800_000_000)
	signOutOwner(t, s, "owner", "kyidentity", "sub")
	signOutOwner(t, s, "other", "kyidentity", "sub2")
	signOutOwner(t, s, "local", "local", "")
	for id, a := range map[string]struct {
		owner, by string
		at        int64
	}{
		"a-before": {"owner", "owner", at - 5}, "b-same": {"owner", "owner", at}, "c-after": {"owner", "owner", at + 1}, "d-renewed": {"owner", "owner", at - 5},
		"e-unknown": {"owner", "admin", 0}, "f-other": {"other", "other", at - 5}, "g-local": {"local", "local", 0},
	} {
		if err := signOutAgent(s, id, a.owner, a.by, a.at); err != nil {
			t.Fatal(err)
		}
	}
	if err := renewAgent(s, "d-renewed", 0, "owner", at+1); err != nil {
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
	// The owner's sign-in that the sign-out covers issues nothing more; a newer one does.
	for _, signedIn := range []int64{0, at - 5, at} {
		if err := signOutAgent(s, "h-late", "owner", "owner", signedIn); !errors.Is(err, ErrAgentTokenEnded) {
			t.Fatalf("a token of the owner's sign-in at %d = %v, want ErrAgentTokenEnded", signedIn, err)
		}
		if err := renewAgent(s, "d-renewed", 1, "owner", signedIn); !errors.Is(err, ErrAgentTokenEnded) {
			t.Fatalf("a renewal by the owner's sign-in at %d = %v, want ErrAgentTokenEnded", signedIn, err)
		}
	}
	if err := signOutAgent(s, "i-new", "owner", "owner", at+1); err != nil {
		t.Fatalf("a token of a sign-in after the sign-out: %v", err)
	}
	// Another admin did not sign out, whenever they signed in, and may issue tokens. An older sign-out
	// that comes late leaves those. One more in the same second, which may be another, ends them.
	if err := signOutAgent(s, "k-admin", "owner", "admin", at-900); err != nil {
		t.Fatalf("a token issued by another admin after the sign-out: %v", err)
	}
	if err := s.Agents().SetAgentToken(ctx, "a-before", AgentTokenExpect{State: AgentTokenRevoked, Revision: 1}, "hash-again", AgentTokenActive, nil, false, AgentIssuer{UserID: "admin"}); err != nil {
		t.Fatalf("a renewal by another admin after the sign-out: %v", err)
	}
	if _, ended, err := s.Agents().EndOwnerAgentTokens(ctx, "sub", "", at-1, false); err != nil || len(ended) != 0 {
		t.Fatalf("an older sign-out = %d agents %v, want none", len(ended), err)
	}
	wantAgents(t, s, "a-before", "c-after", "d-renewed", "f-other", "g-local", "i-new", "k-admin")
	if _, ended, err := s.Agents().EndOwnerAgentTokens(ctx, "sub", "", at, false); err != nil || len(ended) != 2 {
		t.Fatalf("another sign-out in the same second = %d agents %v, want 2", len(ended), err)
	}
	wantAgents(t, s, "c-after", "d-renewed", "f-other", "g-local", "i-new")
	if _, ended, err := s.Agents().EndOwnerAgentTokens(ctx, "sub", "", at+1, false); err != nil || len(ended) != 3 {
		t.Fatalf("the next sign-out = %d agents %v, want 3", len(ended), err)
	}
	wantAgents(t, s, "f-other", "g-local")

	// The subject of another org, and one without an account, whose record waits for it.
	if _, _, err := s.Agents().EndOwnerAgentTokens(ctx, "sub", "org", at+9, false); !errors.Is(err, ErrNotFound) {
		t.Fatalf("subject of another org = %v, want ErrNotFound", err)
	}
	if owner, ended, err := s.Agents().EndOwnerAgentTokens(ctx, "nobody", "", at, false); err != nil || owner != "" || ended != nil {
		t.Fatalf("no account = %q %v %v", owner, ended, err)
	}
	signOutOwner(t, s, "late", "kyidentity", "nobody")
	if err := signOutAgent(s, "j-late", "late", "late", at); !errors.Is(err, ErrAgentTokenEnded) {
		t.Fatalf("a token of an account made after its sign-out = %v, want ErrAgentTokenEnded", err)
	}
}

// A token created or renewed while the sign-out is processed does not survive, whichever commits
// first: each waits for the other's identity row.
func TestAgentTokenIssuedDuringASignOutDoesNotSurvive(t *testing.T) {
	t.Parallel()
	const at = int64(1_800_000_000)
	issue := map[string]func(s *SQLStore) error{
		"create": func(s *SQLStore) error { return signOutAgent(s, "new", "owner", "owner", at) },
		"renew": func(s *SQLStore) error {
			return renewAgent(s, "old", 0, "owner", at)
		},
	}
	setup := func(t *testing.T) *SQLStore {
		s := openRevokeTestStore(t)
		signOutOwner(t, s, "owner", "kyidentity", "sub")
		if err := signOutAgent(s, "old", "owner", "owner", at-5); err != nil {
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
			if _, err := agents.tokenSignIn(ctx, tx, "owner", ssoIdentity{subject: "sub"}, AgentIssuer{UserID: "owner", SessionHash: "sess-owner", SignedInAt: at}); err != nil {
				t.Fatal(err)
			}
			if name == "create" {
				_, err = tx.ExecContext(ctx, s.rebind(`INSERT INTO agents (`+agentColumns+`,token_signed_in_at) VALUES ('new','bot_new','agent-new','','owner','hash-new','active',0,NULL,NULL,'owner',?,?)`), time.Unix(at+3600, 0).UTC(), at)
			} else {
				err = agents.setTokenTx(ctx, tx, "old", AgentTokenExpect{TokenHash: "hash-old", State: AgentTokenActive}, "hash-new", AgentTokenActive, nil, time.Unix(at+3600, 0), at, false)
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

// An owner's session that a "sign in again" logout ended, or that has run out, issues no more tokens.
func TestAgentTokenNeedsALiveSession(t *testing.T) {
	t.Parallel()
	const at = int64(1_800_000_000)
	ctx := context.Background()
	past := time.Unix(at, 0).UTC()
	for name, end := range map[string]func(s *SQLStore) error{
		"sign in again": func(s *SQLStore) error {
			_, _, err := s.Sessions().ApplySSOSignInAgain(ctx, "issuer", "sub", "", "sid-sess-owner", "jti", at)
			return err
		},
		"idle": func(s *SQLStore) error {
			_, err := s.db.ExecContext(ctx, s.rebind(`UPDATE sessions SET expires_at = ? WHERE token_hash = 'sess-owner'`), past)
			return err
		},
		"absolute limit": func(s *SQLStore) error {
			_, err := s.db.ExecContext(ctx, s.rebind(`UPDATE sessions SET hard_expires_at = ? WHERE token_hash = 'sess-owner'`), past)
			return err
		},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			s := openRevokeTestStore(t)
			s.SetClock(func() time.Time { return time.Unix(at+3600, 0) })
			signOutOwner(t, s, "owner", "kyidentity", "sub")
			if err := signOutAgent(s, "before", "owner", "owner", at); err != nil {
				t.Fatal(err)
			}
			if err := end(s); err != nil {
				t.Fatal(err)
			}
			if err := signOutAgent(s, "after", "owner", "owner", at); !errors.Is(err, ErrAgentTokenEnded) {
				t.Fatalf("create = %v, want ErrAgentTokenEnded", err)
			}
			if err := renewAgent(s, "before", 0, "owner", at); !errors.Is(err, ErrAgentTokenEnded) {
				t.Fatalf("renew = %v, want ErrAgentTokenEnded", err)
			}
		})
	}
}
