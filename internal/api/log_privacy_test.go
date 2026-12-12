package api_test

import (
	"bytes"
	"context"
	"encoding/json"
	"go/ast"
	"go/parser"
	"go/printer"
	"go/token"
	"io/fs"
	"log"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"regexp"
	"strings"
	"testing"
	"time"

	"github.com/Busnes-app/ky-primitives/password"
	"github.com/Busnes-app/ky_server_base/internal/api"
	"github.com/Busnes-app/ky_server_base/internal/auth"
	"github.com/Busnes-app/ky_server_base/internal/config"
	"github.com/Busnes-app/ky_server_base/internal/crypto"
	"github.com/Busnes-app/ky_server_base/internal/store"
)

var ipHashPattern = regexp.MustCompile(`^iph_[0-9a-f]{16}$`)

// TestLogPrivacySessionsAndPushSubscriptionsStoreEmptyIPAndUserAgent proves Decision #2:
// web sessions, native sessions, and Web Push subscriptions persist empty ip_address and
// user_agent even when requests carry peer IPs, proxy headers, and User-Agent strings.
func TestLogPrivacySessionsAndPushSubscriptionsStoreEmptyIPAndUserAgent(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	srv, st := newPushTestServer(t, true)
	cfg := config.SecurityConfig{SessionTTL: 24 * time.Hour}

	hash := cachedTestPasswordHash(t, "CanaryPassword123!")
	user := &store.User{
		ID:           "usr_priv_sess",
		Username:     "canary_sess_user",
		PasswordHash: hash,
		Role:         "user",
		Status:       "active",
		SSOProvider:  "local",
	}
	if err := st.Users().CreateUser(ctx, user); err != nil {
		t.Fatal(err)
	}

	// 1. Web session via SessionManager.IssueSession.
	sm := auth.NewSessionManager(st, cfg)
	webReq := httptest.NewRequest(http.MethodPost, "/api/auth/login", nil)
	webReq.RemoteAddr = "203.0.113.42:50001"
	webReq.Header.Set("X-Forwarded-For", "198.51.100.7")
	webReq.Header.Set("User-Agent", "CanaryUA/9.9")
	webSess, webToken, err := sm.IssueSession(ctx, httptest.NewRecorder(), webReq, user)
	if err != nil {
		t.Fatalf("IssueSession: %v", err)
	}
	gotWeb, err := st.Sessions().GetSession(ctx, webSess.TokenHash)
	if err != nil {
		t.Fatalf("GetSession(web): %v", err)
	}
	if gotWeb.IPAddress != "" || gotWeb.UserAgent != "" {
		t.Fatalf("web session stored IP=%q UA=%q, want empty", gotWeb.IPAddress, gotWeb.UserAgent)
	}

	// 2. Native session via SessionManager.IssueNativeSession.
	natReq := httptest.NewRequest(http.MethodPost, "/api/sso/kyidentity/native/exchange", nil)
	natReq.RemoteAddr = "203.0.113.43:50002"
	natReq.Header.Set("User-Agent", "CanaryAndroid/1.0")
	natSess, _, err := sm.IssueNativeSession(ctx, natReq, user, time.Now().UTC())
	if err != nil {
		t.Fatalf("IssueNativeSession: %v", err)
	}
	gotNat, err := st.Sessions().GetSession(ctx, natSess.TokenHash)
	if err != nil {
		t.Fatalf("GetSession(native): %v", err)
	}
	if gotNat.IPAddress != "" || gotNat.UserAgent != "" {
		t.Fatalf("native session stored IP=%q UA=%q, want empty", gotNat.IPAddress, gotNat.UserAgent)
	}

	// 3. Push subscription via POST /api/v1/push/subscriptions.
	p256dh, pushAuth := newTestPushKeys(t)
	body, _ := json.Marshal(map[string]any{
		"endpoint": "https://127.0.0.1:443/push/canary",
		"keys":     map[string]string{"p256dh": p256dh, "auth": pushAuth},
	})
	pushReq := httptest.NewRequest(http.MethodPost, "/api/v1/push/subscriptions", bytes.NewReader(body))
	pushReq.Header.Set("Content-Type", "application/json")
	pushReq.Header.Set("Authorization", "Bearer "+webToken)
	pushReq.Header.Set("User-Agent", "CanaryUA/9.9")
	pushReq.RemoteAddr = "203.0.113.42:50003"
	pw := httptest.NewRecorder()
	srv.ServeHTTP(pw, pushReq)
	if pw.Code != http.StatusCreated {
		t.Fatalf("register push subscription: %d %s", pw.Code, pw.Body.String())
	}
	subs, err := st.Chat().ListPushSubscriptions(ctx, store.DefaultTenantID, user.ID)
	if err != nil || len(subs) != 1 {
		t.Fatalf("ListPushSubscriptions: %v %+v", err, subs)
	}
	if subs[0].UserAgent != "" {
		t.Fatalf("push subscription stored UserAgent=%q, want empty", subs[0].UserAgent)
	}
}

// TestLogPrivacyAuditRecordsIPAndNoUsernames verifies:
//   - success audit rows store "" for ip_address (never raw IP);
//   - failure/denial audit rows store an ephemeral keyed IP hash ("iph_<16 hex>"), never raw IP;
//   - SCIM, SSO conflict, and agent audit rows store opaque IDs rather than usernames;
//   - SSO conflict logs omit usernames.
func TestLogPrivacyAuditRecordsIPAndNoUsernames(t *testing.T) {
	ctx := context.Background()
	srv, st, cfg := setupTestServer(t)
	cfg.SCIM.Enabled = true
	cfg.SCIM.BearerToken = "scim-privacy-token"
	srv = api.NewServer(cfg, st)
	t.Cleanup(srv.Close)

	const canaryIP = "203.0.113.77"

	// Create admin + owner + restricted password user via real HTTP login (no synthetic audit fixtures).
	adminPass := "CanaryAdminPass123!"
	adminHash := cachedTestPasswordHash(t, adminPass)
	if err := st.Users().CreateUser(ctx, &store.User{
		ID: "usr_canary_admin", Username: "canary_admin", PasswordHash: adminHash,
		Role: "admin", Status: "active", SSOProvider: "local",
	}); err != nil {
		t.Fatal(err)
	}
	ownerUser := &store.User{
		ID: "usr_canary_owner", Username: "canary_owner", PasswordHash: adminHash,
		Role: "user", Status: "active", SSOProvider: "local",
	}
	if err := st.Users().CreateUser(ctx, ownerUser); err != nil {
		t.Fatal(err)
	}
	loginBody, _ := json.Marshal(map[string]string{"username": "canary_admin", "password": adminPass})
	loginReq := httptest.NewRequest(http.MethodPost, "/api/auth/login", bytes.NewReader(loginBody))
	loginReq.RemoteAddr = canaryIP + ":40000"
	loginReq.Header.Set("Content-Type", "application/json")
	lw := httptest.NewRecorder()
	srv.ServeHTTP(lw, loginReq)
	if lw.Code != http.StatusOK {
		t.Fatalf("admin login: %d %s", lw.Code, lw.Body.String())
	}
	admin := sessionCookie(lw)
	if admin == nil {
		t.Fatal("admin login returned no session cookie")
	}

	// 1. Success: password change audits auth.password_changed with empty IP.
	oldPass, newPass := "CanaryOldPass123!", "CanaryNewPass456!"
	pwHash, _ := password.Hash(oldPass)
	pwUser := &store.User{
		ID: "usr_pw_priv", Username: "canary_pw_user", PasswordHash: pwHash,
		Role: "admin", Status: "active", SSOProvider: "local", MustChangePassword: true,
	}
	if err := st.Users().CreateUser(ctx, pwUser); err != nil {
		t.Fatal(err)
	}
	sm := auth.NewSessionManager(st, cfg.Security)
	_, pwTok, err := sm.IssueSession(ctx, httptest.NewRecorder(), httptest.NewRequest(http.MethodPost, "/api/auth/login", nil), pwUser)
	if err != nil {
		t.Fatal(err)
	}
	pwBody, _ := json.Marshal(map[string]string{"current_password": oldPass, "new_password": newPass})
	pwReq := httptest.NewRequest(http.MethodPost, "/api/auth/change-password", bytes.NewReader(pwBody))
	pwReq.RemoteAddr = canaryIP + ":40001"
	pwReq.Header.Set("Content-Type", "application/json")
	pwReq.Header.Set("Authorization", "Bearer "+pwTok)
	w := httptest.NewRecorder()
	srv.ServeHTTP(w, pwReq)
	if w.Code != http.StatusOK {
		t.Fatalf("change-password: %d %s", w.Code, w.Body.String())
	}

	// 2. Success: device.paired audits with empty IP.
	initReq := httptest.NewRequest(http.MethodPost, "/api/devices/pair/init", nil)
	initReq.RemoteAddr = canaryIP + ":40002"
	initReq.AddCookie(admin)
	initReq.AddCookie(&http.Cookie{Name: auth.CSRFCookieName, Value: "csrf-priv"})
	initReq.Header.Set(auth.HeaderCSRF, "csrf-priv")
	iw := httptest.NewRecorder()
	srv.ServeHTTP(iw, initReq)
	if iw.Code != http.StatusOK {
		t.Fatalf("pair/init: %d %s", iw.Code, iw.Body.String())
	}
	var pairInit struct {
		Secret string `json:"secret"`
	}
	_ = json.Unmarshal(iw.Body.Bytes(), &pairInit)
	verBody, _ := json.Marshal(map[string]string{"secret": pairInit.Secret, "device_name": "Phone", "platform": "ios"})
	verReq := httptest.NewRequest(http.MethodPost, "/api/devices/pair/verify", bytes.NewReader(verBody))
	verReq.RemoteAddr = canaryIP + ":40003"
	verReq.Header.Set("Content-Type", "application/json")
	vw := httptest.NewRecorder()
	srv.ServeHTTP(vw, verReq)
	if vw.Code != http.StatusOK {
		t.Fatalf("pair/verify: %d %s", vw.Code, vw.Body.String())
	}

	// 3. Agent lifecycle: refusal (failure -> iphash, no username), create/rotate/revoke/delete (success -> empty IP, opaque agent.ID).
	doAdminFromIP := func(method, path string, payload any) *httptest.ResponseRecorder {
		var r *bytes.Reader
		if payload != nil {
			b, _ := json.Marshal(payload)
			r = bytes.NewReader(b)
		} else {
			r = bytes.NewReader(nil)
		}
		req := httptest.NewRequest(method, path, r)
		req.RemoteAddr = canaryIP + ":40004"
		if payload != nil {
			req.Header.Set("Content-Type", "application/json")
		}
		req.AddCookie(admin)
		req.AddCookie(&http.Cookie{Name: auth.CSRFCookieName, Value: "csrf-priv"})
		req.Header.Set(auth.HeaderCSRF, "csrf-priv")
		rec := httptest.NewRecorder()
		srv.ServeHTTP(rec, req)
		return rec
	}

	const canaryBotName = "agent-canary-bot"
	if rec := doAdminFromIP(http.MethodPost, "/api/admin/agents", map[string]string{"name": "bad_canary_name", "owner": ownerUser.ID}); rec.Code != http.StatusBadRequest {
		t.Fatalf("invalid agent create: %d %s", rec.Code, rec.Body.String())
	}
	cw := doAdminFromIP(http.MethodPost, "/api/admin/agents", map[string]string{"name": canaryBotName, "owner": ownerUser.ID})
	if cw.Code != http.StatusOK {
		t.Fatalf("agent create: %d %s", cw.Code, cw.Body.String())
	}
	var created agentTokenBody
	_ = json.Unmarshal(cw.Body.Bytes(), &created)
	if rw := doAdminFromIP(http.MethodPost, "/api/admin/agents/"+created.Agent.ID+"/rotate", nil); rw.Code != http.StatusOK {
		t.Fatalf("agent rotate: %d %s", rw.Code, rw.Body.String())
	}
	if rw := doAdminFromIP(http.MethodPost, "/api/admin/agents/"+created.Agent.ID+"/revoke", nil); rw.Code != http.StatusOK {
		t.Fatalf("agent revoke: %d %s", rw.Code, rw.Body.String())
	}
	if dw := doAdminFromIP(http.MethodDelete, "/api/admin/agents/"+created.Agent.ID, nil); dw.Code != http.StatusOK {
		t.Fatalf("agent delete: %d %s", dw.Code, dw.Body.String())
	}

	// 4. SCIM user create: opaque user.ID in audit Resource, never username.
	const canarySCIMUser = "canary_scim_user"
	scimBody, _ := json.Marshal(map[string]any{
		"schemas":  []string{"urn:ietf:params:scim:schemas:core:2.0:User"},
		"userName": canarySCIMUser,
		"active":   true,
	})
	scimReq := httptest.NewRequest(http.MethodPost, "/scim/v2/Users", bytes.NewReader(scimBody))
	scimReq.RemoteAddr = canaryIP + ":40005"
	scimReq.Header.Set("Authorization", "Bearer "+cfg.SCIM.BearerToken)
	scimReq.Header.Set("Content-Type", "application/scim+json")
	sw := httptest.NewRecorder()
	srv.ServeHTTP(sw, scimReq)
	if sw.Code != http.StatusCreated {
		t.Fatalf("scim create: %d %s", sw.Code, sw.Body.String())
	}
	var scimResp struct {
		ID string `json:"id"`
	}
	_ = json.Unmarshal(sw.Body.Bytes(), &scimResp)

	// 5. SSO login conflict: failure -> iphash, opaque subject in Resource, username omitted from logs & audit.
	idp := newFakeIdP(t, cfg)
	ssoSrv := api.NewServer(cfg, st)
	t.Cleanup(ssoSrv.Close)

	var logBuf bytes.Buffer
	origOut := log.Writer()
	log.SetOutput(&logBuf)
	t.Cleanup(func() { log.SetOutput(origOut) })

	conflictW := idp.signIn(ssoSrv, map[string]any{"sub": "sub_canary_conflict", "preferred_username": "canary_admin"})
	if conflictW.Code != http.StatusConflict {
		t.Fatalf("sso conflict: %d %s", conflictW.Code, conflictW.Body.String())
	}
	if strings.Contains(logBuf.String(), "canary_admin") {
		t.Fatalf("SSO conflict log leaked username: %q", logBuf.String())
	}

	okW := idp.signIn(ssoSrv, map[string]any{"sub": "sub_canary_ok", "preferred_username": "canary_sso_ok"})
	if okW.Code != http.StatusFound {
		t.Fatalf("sso success: %d %s", okW.Code, okW.Body.String())
	}

	// Verify all audit rows written during this test.
	allRecs, _, err := st.Audit().ListAuditRecords(ctx, 0, 100)
	if err != nil {
		t.Fatal(err)
	}
	seenActions := map[string]bool{}
	for _, rec := range allRecs {
		seenActions[rec.Action] = true

		// Never persist raw client IPs anywhere in audit_records (canaryIP or httptest's 192.0.2.1).
		for _, rawIP := range []string{canaryIP, "192.0.2.1"} {
			if strings.Contains(rec.IPAddress, rawIP) || strings.Contains(rec.Details, rawIP) || strings.Contains(rec.Resource, rawIP) {
				t.Errorf("audit row %s leaked raw IP %s: %+v", rec.Action, rawIP, rec)
			}
		}
		// Never persist any canary username in audit_records.
		for _, u := range []string{"canary_admin", "canary_owner", "canary_pw_user", canaryBotName, "bad_canary_name", canarySCIMUser, "canary_sso_ok"} {
			if strings.Contains(rec.Resource, u) || strings.Contains(rec.Details, u) {
				t.Errorf("audit row %s leaked username %q: %+v", rec.Action, u, rec)
			}
		}

		switch rec.Action {
		case "auth.login", "auth.password_changed", "device.paired", "sso.login", "agent.rotate", "agent.revoke", "agent.delete":
			if rec.IPAddress != "" {
				t.Errorf("success audit %s stored IPAddress=%q, want empty", rec.Action, rec.IPAddress)
			}
		case "scim.user.create":
			if rec.IPAddress != "" {
				t.Errorf("scim.user.create stored IPAddress=%q, want empty", rec.IPAddress)
			}
			if rec.Resource != scimResp.ID {
				t.Errorf("scim.user.create Resource=%q, want opaque user ID %q", rec.Resource, scimResp.ID)
			}
		case "agent.create":
			if strings.Contains(rec.Details, `outcome="created"`) {
				if rec.IPAddress != "" {
					t.Errorf("agent.create success stored IPAddress=%q, want empty", rec.IPAddress)
				}
				if rec.Resource != created.Agent.ID {
					t.Errorf("agent.create Resource=%q, want opaque agent ID %q", rec.Resource, created.Agent.ID)
				}
			} else {
				if !ipHashPattern.MatchString(rec.IPAddress) {
					t.Errorf("agent.create refusal stored IPAddress=%q, want iph_<16 hex>", rec.IPAddress)
				}
				if rec.Resource != "" {
					t.Errorf("agent.create pre-creation refusal Resource=%q, want empty", rec.Resource)
				}
			}
		case "sso.login_conflict":
			if !ipHashPattern.MatchString(rec.IPAddress) {
				t.Errorf("sso.login_conflict stored IPAddress=%q, want iph_<16 hex>", rec.IPAddress)
			}
			if rec.Resource != "sub_canary_conflict" {
				t.Errorf("sso.login_conflict Resource=%q, want opaque subject %q", rec.Resource, "sub_canary_conflict")
			}
		}
	}
	for _, want := range []string{"auth.login", "auth.password_changed", "device.paired", "agent.create", "agent.rotate", "agent.revoke", "agent.delete", "scim.user.create", "sso.login_conflict", "sso.login"} {
		if !seenActions[want] {
			t.Errorf("expected audit action %q was not recorded", want)
		}
	}
}

// TestLogPrivacyStaticASTGuard walks every non-test Go file in the repository and fails if:
//   - any log.*/slog.* call logs forbidden credential/PII expressions (passwords, usernames,
//     emails, User-Agents, or raw client IPs);
//   - any store.Session or store.PushSubscription composite literal populates IPAddress or
//     UserAgent with a non-empty value;
//   - any store.AuditRecord composite literal populates IPAddress with a raw client IP helper.
func TestLogPrivacyStaticASTGuard(t *testing.T) {
	t.Parallel()
	repoRoot, err := filepath.Abs("../..")
	if err != nil {
		t.Fatal(err)
	}
	fset := token.NewFileSet()
	exprString := func(n ast.Node) string {
		var b bytes.Buffer
		_ = printer.Fprint(&b, fset, n)
		return b.String()
	}

	forbiddenLogExprs := []string{
		"adminPass",
		"adminPassword",
		"Password",
		"UserAgent",
		"PreferredUsername",
		".Username",
		".UserName",
		".Email",
		".DisplayName",
		"RemoteAddr",
		"ClientIP",
		"requestIP",
	}

	err = filepath.WalkDir(repoRoot, func(path string, d fs.DirEntry, walkErr error) error {
		if walkErr != nil {
			return walkErr
		}
		if d.IsDir() {
			name := d.Name()
			if name == ".git" || name == "node_modules" || name == "vendor" || name == "web" || name == ".claude" {
				return filepath.SkipDir
			}
			return nil
		}
		if !strings.HasSuffix(path, ".go") || strings.HasSuffix(path, "_test.go") {
			return nil
		}
		file, err := parser.ParseFile(fset, path, nil, 0)
		if err != nil {
			return err
		}
		rel, _ := filepath.Rel(repoRoot, path)
		ast.Inspect(file, func(n ast.Node) bool {
			switch node := n.(type) {
			case *ast.CallExpr:
				sel, ok := node.Fun.(*ast.SelectorExpr)
				if !ok {
					return true
				}
				pkg, ok := sel.X.(*ast.Ident)
				if !ok || (pkg.Name != "log" && pkg.Name != "slog") {
					return true
				}
				for _, arg := range node.Args {
					s := exprString(arg)
					for _, bad := range forbiddenLogExprs {
						// Skip string literals for generic words like "Password" in error messages
						// such as "Password hashing error"; only flag identifiers/selectors,
						// except explicit "Password:" format templates.
						if lit, isLit := arg.(*ast.BasicLit); isLit {
							if strings.Contains(lit.Value, "Password:") || strings.Contains(lit.Value, "Username:") {
								pos := fset.Position(node.Pos())
								t.Errorf("%s:%d: forbidden credential/PII format in %s.%s: %s", rel, pos.Line, pkg.Name, sel.Sel.Name, lit.Value)
							}
							continue
						}
						if strings.Contains(s, bad) {
							pos := fset.Position(node.Pos())
							t.Errorf("%s:%d: forbidden PII/secret expression %q in %s.%s", rel, pos.Line, s, pkg.Name, sel.Sel.Name)
						}
					}
				}
			case *ast.CompositeLit:
				typeName := exprString(node.Type)
				isSession := typeName == "store.Session" || typeName == "Session"
				isPushSub := typeName == "store.PushSubscription" || typeName == "PushSubscription"
				isAudit := typeName == "store.AuditRecord" || typeName == "AuditRecord"
				if !isSession && !isPushSub && !isAudit {
					return true
				}
				for _, elt := range node.Elts {
					kv, ok := elt.(*ast.KeyValueExpr)
					if !ok {
						continue
					}
					key := exprString(kv.Key)
					val := exprString(kv.Value)
					if (isSession || isPushSub) && (key == "IPAddress" || key == "UserAgent") && val != `""` {
						// Allow internal/store/chat_push.go's own copy-through from input struct.
						if isPushSub && rel == filepath.Join("internal", "store", "chat_push.go") {
							continue
						}
						pos := fset.Position(kv.Pos())
						t.Errorf("%s:%d: %s.%s must be empty string, got %s", rel, pos.Line, typeName, key, val)
					}
					if isAudit && key == "IPAddress" && (strings.Contains(val, "requestIP") || strings.Contains(val, "ClientIP") || strings.Contains(val, "RemoteAddr")) {
						pos := fset.Position(kv.Pos())
						t.Errorf("%s:%d: %s.IPAddress must not store raw IP (%s); use empty string on success or iphash on failure", rel, pos.Line, typeName, val)
					}
				}
			}
			return true
		})
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
}

// Keep unused-import guard clean if crypto helper is needed in future assertions.
var _ = crypto.SHA256Hex
