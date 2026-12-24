package store

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/google/uuid"
)

// Every way in which the directory or SCIM takes a person's access ends their bots' tokens in the
// same transaction. A token still being issued from a session that ended is refused, also when its
// sign-in time is unknown or a logout ended the session just before; one from a later sign-in is not,
// although this server's clock runs an hour fast.
func TestTakingAccessEndsBotTokensInItsTransaction(t *testing.T) {
	t.Parallel()
	const at = int64(1_800_000_000)
	ctx := context.Background()
	event := func() DirectoryEvent { return DirectoryEvent{ID: uuid.NewString(), Revision: 2} }
	for name, c := range map[string]struct {
		provider string
		stays    bool // the owner may sign in again
		take     func(s *SQLStore, u *User) error
	}{
		"MFA reset": {"kyidentity", true, func(s *SQLStore, u *User) error {
			_, err := s.Users().ResetDirectoryMFA(ctx, u, event())
			return err
		}},
		"another role": {"kyidentity", true, func(s *SQLStore, u *User) error {
			u.Role = "admin"
			_, _, err := s.Users().ApplyDirectoryProfile(ctx, u, event())
			return err
		}},
		"deletion": {"kyidentity", false, func(s *SQLStore, u *User) error {
			_, err := s.Users().DeleteDirectoryUser(ctx, u, event())
			return err
		}},
		"SCIM, another role": {"scim", false, func(s *SQLStore, u *User) error {
			u.Role = "admin"
			_, err := s.Users().UpdateProfileRevokingGrants(ctx, u)
			return err
		}},
		"SCIM, deletion": {"scim", false, func(s *SQLStore, u *User) error { return s.Users().DeleteUser(ctx, u.ID) }},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			s := openRevokeTestStore(t)
			s.SetClock(func() time.Time { return time.Unix(at+3600, 0) })
			signOutOwner(t, s, "owner", c.provider, "sub")
			signOutOwner(t, s, "other", c.provider, "sub-other")
			for id, owner := range map[string]string{"old": "owner", "untouched": "other"} {
				if err := signOutAgent(s, id, owner, owner, at-5); err != nil {
					t.Fatal(err)
				}
			}
			u, err := s.Users().GetUserByID(ctx, "owner")
			if err != nil {
				t.Fatal(err)
			}
			// The logout that KyIdentity sends along with a reset may come first.
			signOutSession(t, s, "owner", "sess-first", at)
			if _, err := s.db.ExecContext(ctx, `DELETE FROM sessions WHERE token_hash = 'sess-first'`); err != nil {
				t.Fatal(err)
			}
			if err := c.take(s, u); err != nil {
				t.Fatal(err)
			}
			wantAgents(t, s, "untouched")
			records, _, err := s.Audit().ListAuditRecords(ctx, 0, 10, "agent.owner_inactive")
			if err != nil || len(records) != 1 || records[0].Resource != "old" {
				t.Fatalf("audit = %+v %v, want one record of the ended token", records, err)
			}
			if !c.stays {
				return
			}
			for session, signedIn := range map[string]int64{"owner": 0, "first": at} {
				late := &Agent{ID: "late", UserID: "bot_late", Username: "agent-late", OwnerUserID: "owner", TokenHash: "hash-late", TokenState: AgentTokenActive, CreatedBy: "owner", SessionHash: "sess-" + session, SignedInAt: signedIn}
				if err := s.Agents().CreateAgent(ctx, late); !errors.Is(err, ErrAgentTokenEnded) {
					t.Fatalf("a token from the ended session %q = %v, want ErrAgentTokenEnded", session, err)
				}
			}
			signOutSession(t, s, "owner", "sess-owner", at+1)
			if err := signOutAgent(s, "new", "owner", "owner", at+1); err != nil {
				t.Fatalf("a token from a later sign-in: %v", err)
			}
		})
	}
}

// A bot token issued at the same moment, which commits first, ends with the access: the change waits
// for the sign-in's row and then finds the token. It waits before it locks the person's row, as the
// logout does that KyIdentity sends along with a reset, so neither waits for the other in a circle.
func TestTakingAccessWaitsForATokenBeingIssued(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	ev := DirectoryEvent{ID: "event", Revision: 2}
	for name, take := range map[string]func(s *SQLStore, u *User) error{
		"MFA reset": func(s *SQLStore, u *User) error { _, err := s.Users().ResetDirectoryMFA(ctx, u, ev); return err },
		"another role": func(s *SQLStore, u *User) error {
			u.Role = "admin"
			_, _, err := s.Users().ApplyDirectoryProfile(ctx, u, ev)
			return err
		},
		"deletion": func(s *SQLStore, u *User) error { _, err := s.Users().DeleteDirectoryUser(ctx, u, ev); return err },
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			s := openRevokeTestStore(t)
			signOutOwner(t, s, "owner", "kyidentity", "sub")
			u, err := s.Users().GetUserByID(ctx, "owner")
			if err != nil {
				t.Fatal(err)
			}
			tx, err := s.db.BeginTx(ctx, nil)
			if err != nil {
				t.Fatal(err)
			}
			defer tx.Rollback()
			// The token's own transaction, held open before its commit.
			if _, err := s.Agents().(*agentStore).tokenSignIn(ctx, tx, ssoIdentity{subject: "sub"}, true, AgentIssuer{UserID: "owner", SessionHash: "sess-owner", SignedInAt: 1}); err != nil {
				t.Fatal(err)
			}
			if _, err := tx.ExecContext(ctx, s.rebind(`INSERT INTO agents (`+agentColumns+`,token_signed_in_at) VALUES ('new','bot_new','agent-new','','owner','hash-new','active',0,NULL,NULL,'owner',?,1)`), time.Now().UTC()); err != nil {
				t.Fatal(err)
			}
			done := make(chan error, 1)
			go func() { done <- take(s, u) }()
			select {
			case err := <-done:
				t.Fatalf("it did not wait for the sign-in: %v", err)
			case <-time.After(300 * time.Millisecond):
			}
			if _, err := tx.ExecContext(ctx, s.rebind(`UPDATE users SET id = id WHERE id = ?`), "owner"); err != nil {
				t.Fatalf("the logout's next lock: %v", err)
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
