package api_test

import (
	"context"
	"encoding/json"
	"fmt"
	"maps"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/Busnes-app/ky-primitives/syncauth"
	"github.com/Busnes-app/ky_server_base/internal/auth"
	"github.com/Busnes-app/ky_server_base/internal/crypto"
	"github.com/Busnes-app/ky_server_base/internal/store"
	"github.com/google/uuid"
)

func auditCount(t *testing.T, st store.Store, action string) int {
	t.Helper()
	_, n, err := st.Audit().ListAuditRecords(context.Background(), 0, 10, action)
	if err != nil {
		t.Fatal(err)
	}
	return n
}

// On a hosted server the ID token's app roles decide at every sign-in, in the browser and in an app,
// for a new account and an old one: kymessage.admin, wherever it stands, and only in the staff
// organization. A self-hosted server does not read them.
func TestSignInDecidesTheHostedRole(t *testing.T) {
	t.Parallel()
	admin := []any{"accounts", "kymessage.admin"}
	for name, c := range map[string]struct {
		single, customer bool
		claims           map[string]any
		want             string
		ignored          int // records of a customer's administrator role
	}{
		"staff administrator":          {claims: map[string]any{"roles": admin}, want: "admin"},
		"no roles":                     {claims: map[string]any{}, want: "user"},
		"other roles":                  {claims: map[string]any{"roles": []any{"admin", "kycalendar.admin", "kymessage.admin2", "Kymessage.admin"}}, want: "user"},
		"the account's role":           {claims: map[string]any{"role": "kymessage.admin"}, want: "user"},
		"not a list":                   {claims: map[string]any{"roles": "kymessage.admin"}, want: "user"},
		"a list of something else":     {claims: map[string]any{"roles": []any{map[string]any{"value": "kymessage.admin"}, 1}}, want: "user"},
		"customer":                     {customer: true, claims: map[string]any{"roles": admin}, want: "user", ignored: 1},
		"customer without the role":    {customer: true, claims: map[string]any{"roles": []any{"accounts"}}, want: "user"},
		"self-hosted, stays as it was": {single: true, claims: map[string]any{"roles": admin, "role": "admin"}, want: "user"},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			ctx := context.Background()
			p := newUnknownPerson(t, !c.single)
			if c.customer {
				org := uuid.NewString()
				admitOrg(t, p.st, org)
				p.claims["org_id"] = org
			}
			maps.Copy(p.claims, c.claims)
			for i, before := range []string{"", "user", "admin"} { // a new account, then whatever is stored
				if c.single && before == "admin" {
					continue
				}
				if before != "" {
					u := p.onlyAccount(t)
					u.Role = before
					if err := p.st.Users().UpdateUser(ctx, u); err != nil {
						t.Fatal(err)
					}
				}
				w := p.idp.signIn(p.first, p.claims)
				if !p.signedIn(t, w) {
					t.Fatalf("stored as %q: the sign-in = %d %s", before, w.Code, w.Body)
				}
				if u := p.onlyAccount(t); u.Role != c.want {
					t.Fatalf("stored as %q: now %q, want %q", before, u.Role, c.want)
				}
				if n := auditCount(t, p.st, "sso.customer_admin_ignored"); n != c.ignored*(i+1) {
					t.Fatalf("stored as %q: %d records of an ignored role, want %d", before, n, c.ignored*(i+1))
				}
				req := httptest.NewRequest(http.MethodGet, "/api/admin/audit", nil)
				req.AddCookie(sessionCookie(w))
				rec := httptest.NewRecorder()
				p.first.ServeHTTP(rec, req)
				if want := map[string]int{"admin": http.StatusOK, "user": http.StatusForbidden}[c.want]; rec.Code != want {
					t.Fatalf("stored as %q: the audit log = %d, want %d", before, rec.Code, want)
				}
			}
		})
	}
}

// Sign-ins are ordered by the token's time, so one that cannot be right is refused.
func TestSignInNeedsAPlausibleIssueTime(t *testing.T) {
	t.Parallel()
	now := time.Now().Unix()
	for iat, in := range map[int64]bool{now: true, now - 60: true, now + 60: true, now + 3600: false, 0: false, -5: false} {
		t.Run(fmt.Sprintf("%+d", iat-now), func(t *testing.T) {
			t.Parallel()
			p := newUnknownPerson(t, true)
			p.claims["iat"] = iat
			if w := p.idp.signIn(p.first, p.claims); (sessionCookie(w) != nil) != in {
				t.Fatalf("the sign-in = %d %s, want in %v", w.Code, w.Body, in)
			}
		})
	}
}

// The same for the apps' sign-in.
func TestAppSignInDecidesTheHostedRole(t *testing.T) {
	t.Parallel()
	e := newKeyringEnv(t)
	e.cfg.Tenancy.StaffOrgID = keyringOrg
	role := func(sid string, roles ...any) string {
		t.Helper()
		claims := keyringClaims("app-sub", true)
		claims["roles"] = roles
		if w, token := e.nativeToken(t, "203.0.113.9:1", "app-sub", sid, claims); token == "" {
			t.Fatalf("the sign-in = %d %s", w.Code, w.Body)
		}
		u, err := e.st.Users().GetUserBySSO(context.Background(), "kyidentity", "app-sub")
		if err != nil {
			t.Fatal(err)
		}
		return u.Role
	}
	if got := role("first", "accounts", "kymessage.admin"); got != "admin" {
		t.Fatalf("with the role: %q", got)
	}
	if got := role("second", "accounts"); got != "user" {
		t.Fatalf("without it: %q", got)
	}
}

// Another role ends what the person was signed in with before, their bots' tokens and live
// connections included, as "sign in again". The same role ends nothing, and a sign-in older than one
// they have decides nothing.
func TestAnotherHostedRoleEndsEarlierSignIns(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	s := newSuspendEnv(t)
	e := &botsEnv{srv: s.srv, st: s.st, user: s.user, bot: "agt_s6", botTok: s.botTok, org: suspendOrg}
	s.cfg.Tenancy.StaffOrgID = suspendOrg
	e.tok = e.signIn(t)
	ts := httptest.NewServer(e.srv)
	defer ts.Close()
	person, bot := dialChat(t, ts, "", e.tok), dialChat(t, ts, "", e.botTok)
	signIn := func(iat int64, export bool, roles ...any) *http.Cookie {
		t.Helper()
		return sessionCookie(s.idp.signIn(e.srv, map[string]any{"sub": e.user.SSOSubject, "preferred_username": e.user.Username, "org_id": suspendOrg, "iat": iat, "roles": roles, "export_only": export}))
	}
	role := func() string {
		t.Helper()
		u, err := e.st.Users().GetUserByID(ctx, e.user.ID)
		if err != nil {
			t.Fatal(err)
		}
		return u.Role
	}
	answer := func(tok string) string {
		return requestAnswer(doBearerJSON(t, e.srv, http.MethodGet, "/api/v1/rooms", tok, nil, nil))
	}
	now := time.Now().Unix()

	if c := signIn(now+5, false); c == nil || role() != "user" || answer(e.tok) != "200 " || answer(e.botTok) != "200 " {
		t.Fatalf("the same role: %v, role %s, app %s, bot %s", c, role(), answer(e.tok), answer(e.botTok))
	}
	admin := signIn(now+10, false, "kymessage.admin")
	if admin == nil || role() != "admin" {
		t.Fatalf("the administrator's sign-in: %v, role %s", admin, role())
	}
	if app, bot := answer(e.tok), answer(e.botTok); app != "401 session_expired" || !strings.HasPrefix(bot, "401") {
		t.Fatalf("after another role: app %s, bot %s", app, bot)
	}
	expectExpiredClose(t, person)
	expectRevokedClose(t, "bot", bot)
	records, n, err := e.st.Audit().ListAuditRecords(ctx, 0, 10, "sso.role_changed")
	if err != nil || n != 1 || records[0].UserID != e.user.ID || records[0].Details != `from="user" to="admin"` {
		t.Fatalf("audit: %+v %v", records, err)
	}

	if c := signIn(now+7, false); c != nil || role() != "admin" || answer(admin.Value) != "200 " {
		t.Fatalf("an older sign-in: %v, role %s, the newer one %s", c, role(), answer(admin.Value))
	}
	if c := signIn(now+15, false); c == nil || role() != "user" || answer(admin.Value) != "401 session_expired" {
		t.Fatalf("without the role: %v, role %s, the administrator's session %s", c, role(), answer(admin.Value))
	}
	if n := auditCount(t, e.st, "sso.role_changed"); n != 2 {
		t.Fatalf("%d records, want 2", n)
	}
}

// An export-only sign-in changes nothing about the person.
func TestExportOnlySignInKeepsTheRole(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	s := newSuspendEnv(t)
	s.cfg.Tenancy.StaffOrgID = suspendOrg
	u, err := s.st.Users().GetUserByID(ctx, s.user.ID)
	if err != nil {
		t.Fatal(err)
	}
	u.Role = "admin"
	if err := s.st.Users().UpdateUser(ctx, u); err != nil {
		t.Fatal(err)
	}
	s.list(t, closing)
	if w := s.idp.signIn(s.srv, map[string]any{"sub": s.user.SSOSubject, "preferred_username": s.user.Username, "org_id": suspendOrg, "export_only": true}); sessionCookie(w) == nil {
		t.Fatalf("the sign-in = %d %s", w.Code, w.Body)
	}
	if u, err = s.st.Users().GetUserByID(ctx, s.user.ID); err != nil || u.Role != "admin" {
		t.Fatalf("role %v %v", u, err)
	}
}

// A directory message on a hosted server leaves the role alone, whatever roles it names, and so the
// sessions, but for a new account: that one starts as an ordinary user.
func TestHostedDirectoryLeavesTheRoleAlone(t *testing.T) {
	t.Parallel()
	named := func(names ...string) (roles []any) {
		for _, n := range names {
			roles = append(roles, map[string]any{"value": n})
		}
		return roles
	}
	for _, stored := range []string{"admin", "user"} {
		for name, roles := range map[string][]any{"none": {}, "administrator": named("accounts", "kymessage.admin", "admin"), "other": named("accounts")} {
			t.Run(stored+", "+name, func(t *testing.T) {
				t.Parallel()
				p := newUnknownPerson(t, true)
				p.body["roles"] = roles
				if code := p.deliver(t, "user.created", uuid.NewString(), 1); code != http.StatusOK {
					t.Fatalf("creation = %d", code)
				}
				if u := p.onlyAccount(t); u.Role != "user" {
					t.Fatalf("a new account is %q", u.Role)
				}
				if stored == "admin" {
					p.claims["roles"] = []any{"kymessage.admin"}
				}
				w := p.idp.signIn(p.first, p.claims)
				p.body["displayName"] = "Another Name"
				if code := p.deliver(t, "user.updated", uuid.NewString(), 2); code != http.StatusOK || !p.signedIn(t, w) {
					t.Fatalf("update = %d, or it ended the session", code)
				}
				if u := p.onlyAccount(t); u.Role != stored || u.DisplayName != "Another Name" {
					t.Fatalf("after the update: %+v, want role %q", u, stored)
				}
				p.body["active"] = false
				if code := p.deliver(t, "user.updated", uuid.NewString(), 3); code != http.StatusOK || p.signedIn(t, w) {
					t.Fatalf("deactivation = %d, or it left the session", code)
				}
			})
		}
	}
}

// A sign-in that decides the role while an event about the person is under way keeps its word: the
// event read the account before. That holds for an app turned off for a while too.
func TestSignInDuringADirectoryEventDecidesTheRole(t *testing.T) {
	t.Parallel()
	admin := []any{"kymessage.admin"}
	for _, c := range []struct {
		name          string
		before, roles []any
		want          string
		paused        bool
	}{
		{"taken, app off", admin, []any{}, "user", true},
		{"given, app off", []any{}, admin, "admin", true},
		{"taken, update", admin, []any{}, "user", false},
		{"given, update", []any{}, admin, "admin", false},
	} {
		t.Run(c.name, func(t *testing.T) {
			t.Parallel()
			p := newUnknownPerson(t, true)
			if code := p.deliver(t, "user.created", uuid.NewString(), 1); code != http.StatusOK {
				t.Fatalf("creation = %d", code)
			}
			p.claims["roles"] = c.before
			p.idp.signIn(p.first, p.claims)
			var w *httptest.ResponseRecorder
			p.eventLooks.afterFind(func() {
				p.claims["roles"] = c.roles
				w = p.idp.signIn(p.first, p.claims)
			})
			if c.paused {
				p.body["active"], p.body["ky_reason"] = false, "org_not_active"
			}
			if code := p.deliver(t, "user.updated", uuid.NewString(), 2); code != http.StatusOK || w == nil {
				t.Fatalf("the event = %d, sign-in %v", code, w)
			}
			if u := p.onlyAccount(t); u.Role != c.want {
				t.Fatalf("after the event: %q, want %q", u.Role, c.want)
			}
			if c.paused {
				p.body["active"] = true
				delete(p.body, "ky_reason")
				if code := p.deliver(t, "user.updated", uuid.NewString(), 3); code != http.StatusOK {
					t.Fatalf("on again = %d", code)
				}
			}
			if u := p.onlyAccount(t); u.Role != c.want || !p.signedIn(t, w) {
				t.Fatalf("at the end: %+v, want %q and the sign-in kept", u, c.want)
			}
		})
	}
}

// sessionAt is an app session signed in with an ID token issued at iat; err is CreateSession's.
func (e *botsEnv) sessionAt(t *testing.T, sid string, iat int64) (tok string, err error) {
	t.Helper()
	ctx := context.Background()
	u, err := e.st.Users().GetUserByID(ctx, e.user.ID)
	if err != nil {
		t.Fatal(err)
	}
	generation, err := e.st.Sessions().SSOGeneration(ctx)
	if err != nil {
		t.Fatal(err)
	}
	now := time.Now().UTC()
	tok = auth.NativeTokenPrefix + uuid.NewString()
	return tok, e.st.Sessions().CreateSession(ctx, &store.Session{
		TokenHash: crypto.SHA256Hex([]byte(tok)), UserID: u.ID, SessionKind: store.SessionKindNative,
		CreatedAt: now, ExpiresAt: now.Add(time.Hour), HardExpiresAt: now.Add(time.Hour),
		SSOSession: store.SSOSession{SID: sid, IssuedAt: iat, Generation: generation, Issuer: "https://id.example"},
	}, u.PasswordHash)
}

// deliverAt sends a signed event that says when it happened (nil: it does not).
func (e *botsEnv) deliverAt(t *testing.T, kind string, active bool, revision int, at any) int {
	t.Helper()
	fields := map[string]any{"id": e.user.SSOSubject, "userName": e.user.Username, "active": active, "roles": []any{}, "meta": map[string]any{"version": fmt.Sprintf(`W/"%d"`, revision)}}
	if e.org != "" {
		fields["org_id"] = e.org
	}
	if at != nil {
		fields["ky_event_at"] = at
	}
	body, _ := json.Marshal(fields)
	h, err := syncauth.Sign([]byte(e.secret), time.Now(), kind, uuid.NewString(), body)
	if err != nil {
		t.Fatal(err)
	}
	req := httptest.NewRequest(http.MethodPost, e.route, strings.NewReader(string(body)))
	h.Apply(req)
	rec := httptest.NewRecorder()
	e.srv.ServeHTTP(rec, req)
	return rec.Code
}

var directoryEnvs = map[string]func(*testing.T) *botsEnv{"webhook": webhookBotsEnv, "hosted webhook": hostedBotsEnv, "installer": installerBotsEnv}

// A two-step reset that arrives late ends what was signed in with until 10 seconds after it happened,
// as far as KyIdentity's clocks may differ, and leaves a newer sign-in with its bots, its live
// connection and its push address alone. Without a usable time it ends everything. What takes a
// person's access ends everything always.
func TestLateResetLeavesNewerSignIns(t *testing.T) {
	t.Parallel()
	now := time.Now().Unix()
	const expired, revoked, kept = "401 session_expired", "401 session_revoked", "200 "
	at := now - 100
	for envName, env := range directoryEnvs {
		removal := "user.updated"
		if envName == "installer" {
			removal = "user.deactivated"
		}
		for name, c := range map[string]struct {
			kind                string
			at                  any
			older, near, newer_ string
		}{
			"with its time":            {"user.mfa_reset", at, expired, expired, kept},
			"without a time":           {"user.mfa_reset", nil, expired, expired, expired},
			"as text":                  {"user.mfa_reset", fmt.Sprint(at), expired, expired, expired},
			"no whole second":          {"user.mfa_reset", float64(at) + 0.5, expired, expired, expired},
			"zero":                     {"user.mfa_reset", 0, expired, expired, expired},
			"far in the future":        {"user.mfa_reset", now + 86400, expired, expired, expired},
			"disabled, with its time":  {removal, at, revoked, revoked, revoked},
			"deleted, with its time":   {"user.deleted", at, revoked, revoked, revoked},
			"deleted, without a time ": {"user.deleted", nil, revoked, revoked, revoked},
		} {
			t.Run(envName+", "+name, func(t *testing.T) {
				t.Parallel()
				ctx := context.Background()
				e := env(t)
				session := func(sid string, iat int64) string {
					t.Helper()
					tok, err := e.sessionAt(t, sid, iat)
					if err != nil {
						t.Fatal(err)
					}
					return tok
				}
				older, near, newer := session("older", at-1), session("near", at+9), session("newer", at+11)
				noTime := session("", 0)
				_, authKey := newTestPushKeys(t)
				tenant := e.org
				if tenant == "" {
					tenant = "default"
				}
				for sid, tok := range map[string]string{"older": older, "newer": newer} {
					p256dh, _ := newTestPushKeys(t)
					if _, err := e.st.Chat().UpsertPushSubscription(ctx, crypto.SHA256Hex([]byte(tok)), &store.PushSubscription{TenantID: tenant, UserID: e.user.ID, Endpoint: "https://push.example/" + sid, P256DH: p256dh, AuthSecret: authKey}, 10); err != nil {
						t.Fatal(err)
					}
				}
				ts := httptest.NewServer(e.srv)
				defer ts.Close()
				live := dialChat(t, ts, "", newer)

				if code := e.deliverAt(t, c.kind, c.kind == "user.mfa_reset", 2, c.at); code/100 != 2 {
					t.Fatalf("delivery = %d", code)
				}
				for who, w := range map[string][2]string{"older": {older, c.older}, "9 seconds after": {near, c.near}, "newer": {newer, c.newer_}, "without an issue time": {noTime, c.older}} {
					if got := requestAnswer(doBearerJSON(t, e.srv, http.MethodGet, "/api/v1/rooms", w[0], nil, nil)); got != w[1] {
						t.Errorf("%s: %s, want %s", who, got, w[1])
					}
				}
				subs, err := e.st.Chat().ListPushSubscriptions(ctx, tenant, e.user.ID)
				if err != nil {
					t.Fatal(err)
				}
				left := []string{}
				for _, s := range subs {
					left = append(left, s.Endpoint)
				}
				if c.newer_ == kept {
					if fmt.Sprint(left) != "[https://push.example/newer]" {
						t.Errorf("push addresses left: %v, want the newer one", left)
					}
					if err := live.Ping(live.CloseRead(ctx)); err != nil {
						t.Errorf("the newer sign-in's connection: %v", err)
					}
				} else if len(left) != 0 {
					t.Errorf("push addresses left: %v", left)
				}
			})
		}
	}
}

// A bot's token follows the sign-in it was issued with.
func TestLateResetLeavesNewerBotTokens(t *testing.T) {
	t.Parallel()
	at := time.Now().Unix() - 100
	for envName, env := range directoryEnvs {
		for name, c := range map[string]struct {
			offset int64
			at     any
			want   int
		}{
			"older": {-1, at, http.StatusUnauthorized}, "9 seconds after": {9, at, http.StatusUnauthorized},
			"newer": {11, at, http.StatusOK}, "newer, without a time": {11, nil, http.StatusUnauthorized},
		} {
			t.Run(envName+", "+name, func(t *testing.T) {
				t.Parallel()
				e := env(t)
				tok, err := e.sessionAt(t, "sid", at+c.offset)
				if err != nil {
					t.Fatal(err)
				}
				bot := e.botTokenAt(t, tok, at+c.offset)
				if code := e.deliverAt(t, "user.mfa_reset", true, 2, c.at); code/100 != 2 {
					t.Fatalf("delivery = %d", code)
				}
				if got := botDo(t, e.srv, bot, http.MethodGet, "/api/v1/rooms", nil).Code; got != c.want {
					t.Fatalf("the bot's token = %d, want %d", got, c.want)
				}
			})
		}
	}
}

// A sign-in under way while the reset arrives counts by its own time too, whether the person has an
// account yet or not. A reset never weakens the one recorded before it. Whoever is refused only signs in
// again, and hears nothing that makes an app erase its data.
func TestLateResetJudgesASignInUnderWayByItsTime(t *testing.T) {
	t.Parallel()
	for _, multi := range []bool{false, true} {
		for _, account := range []bool{false, true} {
			for name, c := range map[string]struct {
				offset int64 // of the reset to the token
				first  any   // the ky_event_at of a reset before it, as an offset; false: one without
				ok     bool
			}{
				"older token":                   {offset: 1},
				"9 seconds after the reset":     {offset: -9},
				"newer token":                   {offset: -11, ok: true},
				"newer, after one without time": {offset: -11, first: false},
				"newer, after a later one":      {offset: -11, first: int64(1)},
			} {
				t.Run(fmt.Sprintf("multi=%t, account=%t, %s", multi, account, name), func(t *testing.T) {
					t.Parallel()
					p := newUnknownPerson(t, multi)
					if account && !p.signedIn(t, p.idp.signIn(p.first, p.claims)) {
						t.Fatal("no first sign-in")
					}
					w := p.duringSignIn(t, func() {
						if c.first != nil {
							if first, ok := c.first.(int64); ok {
								p.body["ky_event_at"] = p.claims["iat"].(int64) + first
							}
							if code := p.deliver(t, "user.mfa_reset", uuid.NewString(), 2); code != http.StatusOK {
								t.Errorf("the reset before = %d", code)
							}
						}
						p.body["ky_event_at"] = p.claims["iat"].(int64) + c.offset
						if code := p.deliver(t, "user.mfa_reset", uuid.NewString(), 3); code != http.StatusOK {
							t.Errorf("reset = %d", code)
						}
					})
					if p.signedIn(t, w) != c.ok {
						t.Fatalf("the sign-in = %d %s, want it to work: %t", w.Code, w.Body, c.ok)
					}
					if c.ok {
						return
					}
					if w.Code != http.StatusUnauthorized || strings.Contains(w.Body.String(), "session_revoked") {
						t.Errorf("the refused sign-in = %d %s", w.Code, w.Body)
					}
					p.claims["iat"] = p.claims["iat"].(int64) + 12
					if again := p.idp.signIn(p.first, p.claims); !p.signedIn(t, again) {
						t.Errorf("the next sign-in = %d %s", again.Code, again.Body)
					}
				})
			}
		}
	}
}
