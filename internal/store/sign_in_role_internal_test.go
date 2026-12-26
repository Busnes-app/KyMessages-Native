package store

import (
	"errors"
	"testing"
	"time"
)

// The session a browser already has counts like any other for the role of its next sign-in: an older
// sign-in that ends late decides nothing, and another role ends that session for the browser too.
func TestSignInRoleCountsTheBrowsersOwnSession(t *testing.T) {
	t.Parallel()
	const issued = 1_800_000_000
	for _, c := range []struct {
		name       string
		export     bool    // the first is export-only
		first      Session // what the browser has
		second     Session // its next sign-in
		in         bool
		role       string
		priorEnded bool
	}{
		{"older, another role", false, Session{SSOSession: SSOSession{IssuedAt: issued + 1, Role: "user"}}, Session{SSOSession: SSOSession{IssuedAt: issued, Role: "admin"}}, false, "user", false},
		{"older, same role", false, Session{SSOSession: SSOSession{IssuedAt: issued + 1, Role: "user"}}, Session{SSOSession: SSOSession{IssuedAt: issued, Role: "user"}}, true, "user", false},
		{"newer, another role", false, Session{SSOSession: SSOSession{IssuedAt: issued, Role: "user"}}, Session{SSOSession: SSOSession{IssuedAt: issued + 1, Role: "admin"}}, true, "admin", true},
		{"newer, same role", false, Session{SSOSession: SSOSession{IssuedAt: issued, Role: "user"}}, Session{SSOSession: SSOSession{IssuedAt: issued + 1, Role: "user"}}, true, "user", false},
		{"older than an export", true, Session{SSOSession: SSOSession{IssuedAt: issued + 1}}, Session{SSOSession: SSOSession{IssuedAt: issued, Role: "admin"}}, true, "admin", true},
	} {
		t.Run(c.name, func(t *testing.T) {
			t.Parallel()
			f, _ := newMultiRingFix(t, "usr_a", "usr_b")
			f.exec(`UPDATE users SET role = 'user' WHERE id = 'usr_a'`)
			signIn := func(s *Session, hash, before string) error {
				now := time.Now().UTC()
				s.TokenHash, s.UserID, s.Before, s.SignIn = hash, "usr_a", before, "sign-in of "+hash
				s.CreatedAt, s.ExpiresAt = now, now.Add(time.Hour)
				s.Issuer, s.SID = "https://id.example", "sid of "+hash
				return f.s.Sessions().CreateSession(f.ctx, s, "")
			}
			f.must(signIn(&c.first, "first", ""))
			if c.export { // while their organization was open for that only
				f.exec(`UPDATE sessions SET token_hash = '` + ExportSessionPrefix + `first'`)
				c.first.TokenHash = ExportSessionPrefix + "first"
			}
			err := signIn(&c.second, "second", c.first.TokenHash)
			if (err == nil) != c.in || (err != nil && !errors.Is(err, ErrNotFound)) {
				t.Fatalf("the next sign-in: %v, want in %v", err, c.in)
			}
			u, err := f.s.Users().GetUserByID(f.ctx, "usr_a")
			f.must(err)
			if u.Role != c.role {
				t.Errorf("role %q, want %q", u.Role, c.role)
			}
			left, want := f.count(`SELECT COUNT(*) FROM sessions WHERE token_hash = '`+c.first.TokenHash+`'`), 0
			if !c.in {
				want = 1
			}
			if left != want || f.count(`SELECT COUNT(*) FROM sessions`) != 1 {
				t.Errorf("the browser's first session: %d left, want %d", left, want)
			}
			if n := f.count(`SELECT COUNT(*) FROM sessions WHERE prior_ended = 1`); (n == 1) != c.priorEnded {
				t.Errorf("prior ended: %d, want %v", n, c.priorEnded)
			}
		})
	}
}
