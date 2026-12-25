package store

import (
	"context"
	"errors"
	"fmt"
	"testing"
	"time"

	"github.com/Busnes-app/ky-primitives/applysetup"
	"github.com/google/uuid"
)

// Every way in which the directory, SCIM or the operator takes a person's access ends their bots' tokens in the
// same transaction. A token still being issued from a session that ended is refused, also when its
// sign-in time is unknown or a logout ended the session just before; one from a new sign-in is not, even
// in the same second and although this server's clock runs an hour fast.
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
			_, err := s.Users().ResetDirectoryMFA(ctx, u, "https://id.example", event())
			return err
		}},
		"another role": {"kyidentity", true, func(s *SQLStore, u *User) error {
			u.Role = "admin"
			_, _, err := s.Users().ApplyDirectoryProfile(ctx, u, event())
			return err
		}},
		"deletion": {"kyidentity", false, func(s *SQLStore, u *User) error {
			_, err := s.Users().DeleteDirectoryUser(ctx, u, "https://id.example", event())
			return err
		}},
		"SCIM, another role": {"scim", false, func(s *SQLStore, u *User) error {
			u.Role = "admin"
			_, err := s.Users().UpdateProfileRevokingGrants(ctx, u)
			return err
		}},
		"SCIM, deletion": {"scim", false, func(s *SQLStore, u *User) error { return s.Users().DeleteUser(ctx, u.ID) }},
		"password recovery": {"local", true, func(s *SQLStore, u *User) error {
			return s.Users().ResetAdminPassword(ctx, u.ID, "new-hash")
		}},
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
			signOutSession(t, s, "owner", "sess-owner", at)
			if err := signOutAgent(s, "new", "owner", "owner", at); err != nil {
				t.Fatalf("a token from a new sign-in in the same second: %v", err)
			}
		})
	}
}

// takeAccess is each way in which a person's access is taken, by the person's sign-in provider.
var takeAccess = map[string]struct {
	provider string
	managed  bool // the account is the installer's
	take     func(s *SQLStore, u *User) error
}{
	"MFA reset": {"kyidentity", false, func(s *SQLStore, u *User) error {
		_, err := s.Users().ResetDirectoryMFA(context.Background(), u, "https://id.example", DirectoryEvent{ID: "event", Revision: 2})
		return err
	}},
	"another role": {"kyidentity", false, func(s *SQLStore, u *User) error {
		u.Role = "admin"
		_, _, err := s.Users().ApplyDirectoryProfile(context.Background(), u, DirectoryEvent{ID: "event", Revision: 2})
		return err
	}},
	"deletion": {"kyidentity", false, func(s *SQLStore, u *User) error {
		_, err := s.Users().DeleteDirectoryUser(context.Background(), u, "https://id.example", DirectoryEvent{ID: "event", Revision: 2})
		return err
	}},
	"installer, MFA reset": {"kyidentity", true, func(s *SQLStore, u *User) error {
		_, _, err := s.ApplyInstallerDirectory(context.Background(), managedIssuer, u.SSOSubject, "user.mfa_reset", "2", "digest", true, false, false, "", 0)
		return err
	}},
	"SCIM, another role":  {"scim", false, anotherRole},
	"SCIM, deletion":      {"scim", false, func(s *SQLStore, u *User) error { return s.Users().DeleteUser(context.Background(), u.ID) }},
	"local, another role": {"local", false, anotherRole},
	"password recovery": {"local", false, func(s *SQLStore, u *User) error {
		return s.Users().ResetAdminPassword(context.Background(), u.ID, "new-hash")
	}},
}

const managedIssuer = "https://identity.example.test"

func anotherRole(s *SQLStore, u *User) error {
	u.Role = "admin"
	_, err := s.Users().UpdateProfileRevokingGrants(context.Background(), u)
	return err
}

// accessOwner is the person whose access is taken, with the session "sess-<their ID>".
func accessOwner(t *testing.T, s *SQLStore, provider string, managed bool) *User {
	t.Helper()
	ctx := context.Background()
	if !managed {
		signOutOwner(t, s, "owner", provider, "sub")
		u, err := s.Users().GetUserByID(ctx, "owner")
		if err != nil {
			t.Fatal(err)
		}
		return u
	}
	if _, err := s.ApplyInstaller(ctx, applysetup.Common{Schema: applysetup.Schema, Service: "kymessage", SetupID: "271333e2-c221-4601-b249-563b3d828530",
		SSO:      &applysetup.SSO{IssuerURL: managedIssuer, ClientID: "message", ClientSecretFile: "/run/secrets/a", DirectorySecretFile: "/run/secrets/b", RedirectURI: "https://message.example.test/api/sso/kyidentity/callback"},
		Admins:   []applysetup.Identity{{Issuer: managedIssuer, Subject: "admin-sub", Username: "admin"}},
		Everyday: []applysetup.Identity{{Issuer: managedIssuer, Subject: "sub", Username: "owner"}}}, false); err != nil {
		t.Fatal(err)
	}
	u, err := s.Users().GetUserBySSO(ctx, "kyidentity", "sub")
	if err != nil {
		t.Fatal(err)
	}
	signOutSession(t, s, u.ID, "sess-"+u.ID, 1)
	return u
}

// waits fails if done has an answer already.
func waits(t *testing.T, what string, done <-chan error) {
	t.Helper()
	select {
	case err := <-done:
		t.Fatalf("%s did not wait: %v", what, err)
	case <-time.After(300 * time.Millisecond):
	}
}

// A bot token issued at the same moment, which commits first, ends with the access: the change waits
// for the row the token holds and then finds the token. This and the next two tests prove something
// on PostgreSQL only: SQLite has one writer.
func TestTakingAccessWaitsForATokenBeingIssued(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	for name, c := range takeAccess {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			s := openRevokeTestStore(t)
			u := accessOwner(t, s, c.provider, c.managed)
			agents := s.Agents().(*agentStore)
			owner, err := agents.agentOwner(ctx, u.ID)
			if err != nil {
				t.Fatal(err)
			}
			// The token's own transaction, held open before its commit.
			tx, err := s.db.BeginTx(ctx, nil)
			if err != nil {
				t.Fatal(err)
			}
			defer tx.Rollback()
			if _, err := agents.tokenSignIn(ctx, tx, u.ID, owner, AgentIssuer{UserID: u.ID, SessionHash: "sess-" + u.ID, SignedInAt: 1}); err != nil {
				t.Fatal(err)
			}
			if _, err := tx.ExecContext(ctx, s.rebind(`INSERT INTO agents (`+agentColumns+`,token_signed_in_at) VALUES ('new','bot_new','agent-new','',?,'hash-new','active',0,NULL,NULL,?,?,1)`), u.ID, u.ID, time.Now().UTC()); err != nil {
				t.Fatal(err)
			}
			done := make(chan error, 1)
			go func() { done <- c.take(s, u) }()
			waits(t, "the change", done)
			if err := tx.Commit(); err != nil {
				t.Fatal(err)
			}
			if err := <-done; c.managed && ErrorCode(err) == "40001" {
				// This route's transaction is serializable: refused with nothing written (503), and sent again.
				if err := c.take(s, u); err != nil {
					t.Fatal(err)
				}
			} else if err != nil {
				t.Fatal(err)
			}
			wantAgents(t, s)
		})
	}
}

// The other order: a change that is still under way holds the token back, which then finds its
// session gone. The rows held here are those the change holds before it commits.
func TestATokenBeingIssuedWaitsForTheAccessTaken(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	for _, provider := range []string{"kyidentity", "scim", "local"} {
		t.Run(provider, func(t *testing.T) {
			t.Parallel()
			s := openRevokeTestStore(t)
			u := accessOwner(t, s, provider, false)
			if err := signOutAgent(s, "old", u.ID, "admin", 1); err != nil {
				t.Fatal(err)
			}
			for name, issue := range map[string]func() error{
				"create": func() error { return signOutAgent(s, "new", u.ID, u.ID, 1) },
				"renew":  func() error { return renewAgent(s, "old", 0, u.ID, 1) },
			} {
				tx, err := s.db.BeginTx(ctx, nil)
				if err != nil {
					t.Fatal(err)
				}
				defer tx.Rollback()
				if _, err := tx.ExecContext(ctx, s.rebind(`UPDATE users SET id = id WHERE id = ?`), u.ID); err != nil {
					t.Fatal(err)
				}
				done := make(chan error, 1)
				go func() { done <- issue() }()
				waits(t, name, done)
				if err := deleteGrants(ctx, s, tx, u.ID); err != nil {
					t.Fatal(err)
				}
				if err := tx.Commit(); err != nil {
					t.Fatal(err)
				}
				if err := <-done; !errors.Is(err, ErrAgentTokenEnded) {
					t.Fatalf("%s = %v, want ErrAgentTokenEnded", name, err)
				}
				signOutSession(t, s, u.ID, "sess-"+u.ID, 1)
			}
		})
	}
}

// A change to a KyIdentity account waits for the sign-in's row before it locks the person's, as the
// logout does that KyIdentity sends along with a reset, so neither waits for the other in a circle.
func TestTakingAccessLocksTheSignInFirst(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	for name, c := range takeAccess {
		if c.provider != "kyidentity" {
			continue
		}
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			s := openRevokeTestStore(t)
			u := accessOwner(t, s, c.provider, c.managed)
			tx, err := s.db.BeginTx(ctx, nil)
			if err != nil {
				t.Fatal(err)
			}
			defer tx.Rollback()
			if err := lockSSOIdentity(ctx, s, tx, u.SSOSubject, u.OrgID); err != nil {
				t.Fatal(err)
			}
			done := make(chan error, 1)
			go func() { done <- c.take(s, u) }()
			waits(t, "the change", done)
			if _, err := tx.ExecContext(ctx, s.rebind(`UPDATE users SET id = id WHERE id = ?`), u.ID); err != nil {
				t.Fatalf("the logout's next lock: %v", err)
			}
			if err := tx.Commit(); err != nil {
				t.Fatal(err)
			}
			if err := <-done; c.managed && ErrorCode(err) == "40001" {
				// This route's transaction is serializable: refused with nothing written (503), and sent again.
				if err := c.take(s, u); err != nil {
					t.Fatal(err)
				}
			} else if err != nil {
				t.Fatal(err)
			}
		})
	}
}

// A logout and every such change lock the fences (sso_generation) before a call of the person, so two people of
// one call never wait for each other in a circle.
func TestTakingAccessLocksTheFencesBeforeACall(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	for _, name := range []string{"MFA reset", "deletion", "installer, MFA reset"} {
		c := takeAccess[name]
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			s := openRevokeTestStore(t)
			if s.driver != "postgres" {
				t.Skip("row locks need PostgreSQL")
			}
			u := accessOwner(t, s, c.provider, c.managed)
			for _, q := range []string{
				`INSERT INTO rooms(id,tenant_id,kind,name,created_by,created_at) VALUES ('room','default','channel','room','` + u.ID + `',1)`,
				`INSERT INTO call_sessions(id,tenant_id,room_id,mode,epoch,livekit_room,started_by,started_at) VALUES ('call','default','room','sfu_livekit',1,'ky_call_e1','` + u.ID + `',1)`,
				`INSERT INTO call_seats(room_id,tenant_id,user_id,peer_id,call_id,livekit_room) VALUES ('room','default','` + u.ID + `','peer','call','ky_call_e1')`,
			} {
				if _, err := s.db.ExecContext(ctx, q); err != nil {
					t.Fatal(err)
				}
			}
			tx, err := s.db.BeginTx(ctx, nil)
			if err != nil {
				t.Fatal(err)
			}
			defer tx.Rollback()
			if _, err := nextSSOGeneration(ctx, tx); err != nil {
				t.Fatal(err)
			}
			done := make(chan error, 1)
			go func() { done <- c.take(s, u) }()
			waits(t, "the change", done)
			if _, err := tx.ExecContext(ctx, `UPDATE call_sessions SET epoch = epoch WHERE id = 'call'`); err != nil {
				t.Fatalf("the other person's logout, on their call: %v", err)
			}
			if err := tx.Commit(); err != nil {
				t.Fatal(err)
			}
			if err := <-done; c.managed && ErrorCode(err) == "40001" {
				err = c.take(s, u) // serializable: refused with nothing written (503), and sent again
				if err != nil {
					t.Fatal(err)
				}
			} else if err != nil {
				t.Fatal(err)
			}
			var epoch int
			if err := s.db.QueryRowContext(ctx, `SELECT epoch FROM call_sessions WHERE id = 'call'`).Scan(&epoch); err != nil || epoch != 2 {
				t.Fatalf("the call's epoch = %d, %v, want 2: the person was in it", epoch, err)
			}
		})
	}
}

// A creation waits for the deletion of its org and then creates nobody: the purge would never come back
// for them. The event is spent. A suspended org's people are still created.
func TestCreationInADeletedOrgCreatesNobody(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	for _, status := range []string{TenantStatusDeleted, TenantStatusSuspended} {
		t.Run(status, func(t *testing.T) {
			t.Parallel()
			s := openRevokeTestStore(t)
			org := uuid.NewString()
			if _, err := s.Chat().EnsureTenant(ctx, org); err != nil {
				t.Fatal(err)
			}
			tx, err := s.db.BeginTx(ctx, nil)
			if err != nil {
				t.Fatal(err)
			}
			defer tx.Rollback()
			if _, err := tx.ExecContext(ctx, s.rebind(`UPDATE tenants SET status = ? WHERE id = ?`), status, org); err != nil {
				t.Fatal(err)
			}
			u := &User{ID: "usr_late", Username: "late", Role: "user", Status: "active", SSOProvider: "kyidentity", SSOSubject: "late-sub", OrgID: org}
			done := make(chan error, 1)
			go func() {
				created, err := s.Users().CreateDirectoryUser(ctx, u, DirectoryEvent{ID: "event", Revision: 1})
				if err == nil && created != (status != TenantStatusDeleted) {
					err = fmt.Errorf("created: %v", created)
				}
				done <- err
			}()
			waits(t, "the creation", done)
			if err := tx.Commit(); err != nil {
				t.Fatal(err)
			}
			if err := <-done; err != nil {
				t.Fatal(err)
			}
			var accounts int
			if err := s.db.QueryRowContext(ctx, `SELECT COUNT(*) FROM users WHERE sso_subject = 'late-sub'`).Scan(&accounts); err != nil || (accounts == 0) != (status == TenantStatusDeleted) {
				t.Fatalf("%d accounts in an org that is %s, %v", accounts, status, err)
			}
		})
	}
}
