package api_test

import (
	"bytes"
	"context"
	stdcrypto "crypto"
	"crypto/rand"
	"crypto/rsa"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"github.com/Busnes-app/ky_server_base/internal/auth"
	"maps"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"regexp"
	"strings"
	"testing"
	"time"

	"github.com/Busnes-app/ky-primitives/keyringhandoff"
	"github.com/Busnes-app/ky_server_base/internal/api"
	"github.com/Busnes-app/ky_server_base/internal/config"
	"github.com/Busnes-app/ky_server_base/internal/crypto"
	"github.com/Busnes-app/ky_server_base/internal/store"
)

func testPKCEPair() (verifier, challenge string) {
	raw := make([]byte, 32)
	_, _ = rand.Read(raw)
	verifier = base64.RawURLEncoding.EncodeToString(raw)
	sum := sha256.Sum256([]byte(verifier))
	challenge = base64.RawURLEncoding.EncodeToString(sum[:])
	return verifier, challenge
}

func (e *keyringEnv) postFromIP(path, ip string, body any) *httptest.ResponseRecorder {
	raw, _ := json.Marshal(body)
	r := httptest.NewRequest(http.MethodPost, path, bytes.NewReader(raw))
	r.Header.Set("Content-Type", "application/json")
	if ip != "" {
		r.RemoteAddr = ip
	}
	w := httptest.NewRecorder()
	e.srv.ServeHTTP(w, r)
	return w
}

func (f *fakeIdP) issueNativeCode(nonce string, claims map[string]any) string {
	full := map[string]any{
		"sid":   crypto.RandomHex(16),
		"iss":   f.issuer,
		"aud":   "client",
		"exp":   time.Now().Add(time.Hour).Unix(),
		"iat":   time.Now().Unix(),
		"nonce": nonce,
	}
	maps.Copy(full, claims)
	body, _ := json.Marshal(full)
	input := base64.RawURLEncoding.EncodeToString([]byte(`{"alg":"RS256","kid":"k"}`)) + "." + base64.RawURLEncoding.EncodeToString(body)
	digest := sha256.Sum256([]byte(input))
	sig, _ := rsa.SignPKCS1v15(rand.Reader, f.key, stdcrypto.SHA256, digest[:])
	code := crypto.RandomHex(16)
	f.mu.Lock()
	f.tokens[code] = input + "." + base64.RawURLEncoding.EncodeToString(sig)
	f.mu.Unlock()
	return code
}

func TestNativeKeyringFullFlowAndFresh(t *testing.T) {
	t.Parallel()
	e := newKeyringEnv(t)
	pk := xwingPK(t)
	verifier, challenge := testPKCEPair()

	w := e.postFromIP("/api/sso/kyidentity/native/start", "203.0.113.10:1234", map[string]any{
		"keyring_pk":            pk,
		"code_challenge":        challenge,
		"code_challenge_method": "S256",
		"fresh":                 true,
	})
	if w.Code != http.StatusOK {
		t.Fatalf("native/start: %d %s", w.Code, w.Body.String())
	}
	if w.Header().Get("Cache-Control") != "no-store" || w.Header().Get("Referrer-Policy") != "no-referrer" {
		t.Fatalf("start headers missing no-store/no-referrer: %v", w.Header())
	}
	if len(w.Result().Cookies()) != 0 {
		t.Fatalf("native/start must not set cookies, got %v", w.Result().Cookies())
	}

	var startOut struct {
		AuthorizeURL string `json:"authorize_url"`
		State        string `json:"state"`
	}
	if err := json.Unmarshal(w.Body.Bytes(), &startOut); err != nil || startOut.AuthorizeURL == "" || startOut.State == "" {
		t.Fatalf("start body: %s", w.Body.String())
	}
	u, err := url.Parse(startOut.AuthorizeURL)
	if err != nil {
		t.Fatalf("parse authorize_url: %v", err)
	}
	q := u.Query()
	if q.Get("keyring_pk") != pk || q.Get("code_challenge") != challenge || q.Get("code_challenge_method") != "S256" {
		t.Fatalf("authorize_url missing PKCE/keyring_pk: %s", startOut.AuthorizeURL)
	}
	if q.Get("state") != startOut.State || q.Get("redirect_uri") != e.cfg.Server.AppURL+"/auth/android/callback" {
		t.Fatalf("authorize_url state/redirect mismatch: %s", startOut.AuthorizeURL)
	}
	if q.Get("prompt") != "login" || q.Get("max_age") != "0" {
		t.Fatalf("fresh=true must set prompt=login&max_age=0, got %s", startOut.AuthorizeURL)
	}

	// Non-fresh start omits prompt and max_age.
	_, ch2 := testPKCEPair()
	wPlain := e.postFromIP("/api/sso/kyidentity/native/start", "203.0.113.11:1234", map[string]any{
		"keyring_pk":            pk,
		"code_challenge":        ch2,
		"code_challenge_method": "S256",
	})
	if wPlain.Code != http.StatusOK {
		t.Fatalf("plain native/start: %d %s", wPlain.Code, wPlain.Body.String())
	}
	var plainOut struct {
		AuthorizeURL string `json:"authorize_url"`
	}
	_ = json.Unmarshal(wPlain.Body.Bytes(), &plainOut)
	uPlain, _ := url.Parse(plainOut.AuthorizeURL)
	if uPlain.Query().Get("prompt") != "" || uPlain.Query().Get("max_age") != "" {
		t.Fatalf("fresh=false must not set prompt/max_age: %s", plainOut.AuthorizeURL)
	}

	code := e.idp.issueNativeCode(q.Get("nonce"), keyringClaims("kr-native", true))
	ex := e.postFromIP("/api/sso/kyidentity/native/exchange", "203.0.113.10:1234", map[string]any{
		"code":          code,
		"state":         startOut.State,
		"code_verifier": verifier,
		"keyring_pk":    pk,
	})
	if ex.Code != http.StatusOK {
		t.Fatalf("native/exchange: %d %s", ex.Code, ex.Body.String())
	}
	if len(ex.Result().Cookies()) != 0 {
		t.Fatalf("native/exchange must be Bearer-only (no cookies), got %v", ex.Result().Cookies())
	}
	var exOut struct {
		Token           string `json:"token"`
		UserID          string `json:"user_id"`
		OrgID           string `json:"org_id"`
		HandoffExpected bool   `json:"handoff_expected"`
	}
	if err := json.Unmarshal(ex.Body.Bytes(), &exOut); err != nil || exOut.Token == "" || !exOut.HandoffExpected || exOut.OrgID != keyringOrg {
		t.Fatalf("exchange body: %s", ex.Body.String())
	}

	// State replay fails with 404.
	replay := e.postFromIP("/api/sso/kyidentity/native/exchange", "203.0.113.10:1234", map[string]any{
		"code":          code,
		"state":         startOut.State,
		"code_verifier": verifier,
		"keyring_pk":    pk,
	})
	if replay.Code != http.StatusNotFound {
		t.Fatalf("replayed state must return 404, got %d %s", replay.Code, replay.Body.String())
	}

	// Claim keyring binding with Bearer token and no CSRF cookie/header.
	claimReq := httptest.NewRequest(http.MethodPost, "/api/auth/sso/keyring-binding", nil)
	claimReq.Header.Set("Authorization", "Bearer "+exOut.Token)
	claimW := httptest.NewRecorder()
	e.srv.ServeHTTP(claimW, claimReq)
	if claimW.Code != http.StatusOK {
		t.Fatalf("keyring-binding with Bearer: %d %s", claimW.Code, claimW.Body.String())
	}
	var binding keyringhandoff.Binding
	if err := json.Unmarshal(claimW.Body.Bytes(), &binding); err != nil {
		t.Fatalf("decode binding: %v", err)
	}
	if !binding.HandoffExpected || binding.Code != code || binding.Nonce != q.Get("nonce") || binding.KeyringPK != pk || binding.RedirectURI != e.cfg.Server.AppURL+"/auth/android/callback" {
		t.Fatalf("binding mismatch: %+v", binding)
	}

	// Second claim fails with 404 (single-use).
	claimW2 := httptest.NewRecorder()
	e.srv.ServeHTTP(claimW2, claimReq)
	if claimW2.Code != http.StatusNotFound {
		t.Fatalf("second keyring-binding claim must 404, got %d", claimW2.Code)
	}
}

func TestNativeExchangeRejectsMismatchedPKCEOrKeyringPK(t *testing.T) {
	t.Parallel()
	e := newKeyringEnv(t)

	for _, tc := range []struct {
		name     string
		swapPK   bool
		swapPKCE bool
	}{
		{name: "swapped keyring_pk", swapPK: true},
		{name: "wrong code_verifier", swapPKCE: true},
	} {
		pk := xwingPK(t)
		verifier, challenge := testPKCEPair()
		w := e.postFromIP("/api/sso/kyidentity/native/start", "203.0.113.20:1234", map[string]any{
			"keyring_pk":            pk,
			"code_challenge":        challenge,
			"code_challenge_method": "S256",
		})
		if w.Code != http.StatusOK {
			t.Fatalf("%s start: %d %s", tc.name, w.Code, w.Body.String())
		}
		var out struct {
			AuthorizeURL string `json:"authorize_url"`
			State        string `json:"state"`
		}
		_ = json.Unmarshal(w.Body.Bytes(), &out)
		u, _ := url.Parse(out.AuthorizeURL)
		code := e.idp.issueNativeCode(u.Query().Get("nonce"), keyringClaims("kr-mismatch", true))

		sendPK := pk
		if tc.swapPK {
			sendPK = xwingPK(t)
		}
		sendVerifier := verifier
		if tc.swapPKCE {
			sendVerifier, _ = testPKCEPair()
		}
		ex := e.postFromIP("/api/sso/kyidentity/native/exchange", "203.0.113.20:1234", map[string]any{
			"code":          code,
			"state":         out.State,
			"code_verifier": sendVerifier,
			"keyring_pk":    sendPK,
		})
		if ex.Code != http.StatusBadRequest {
			t.Fatalf("%s: expected 400, got %d %s", tc.name, ex.Code, ex.Body.String())
		}
	}
}

func TestNativeExchangeReturnsCodeExpiredOnInvalidGrant(t *testing.T) {
	t.Parallel()
	_, st, cfg := setupTestServer(t)
	cfg.Tenancy = config.TenancyConfig{Mode: config.TenancyMulti}
	cfg.SSO.AutoProvision = true
	admitOrg(t, st, keyringOrg)

	var issuer string
	idp := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch r.URL.Path {
		case "/.well-known/openid-configuration":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"issuer":                                issuer,
				"authorization_endpoint":                issuer + "/authorize",
				"token_endpoint":                        issuer + "/token",
				"jwks_uri":                              issuer + "/keys",
				"id_token_signing_alg_values_supported": []string{"RS256"},
			})
		case "/token":
			w.WriteHeader(http.StatusBadRequest)
			_, _ = w.Write([]byte(`{"error":"invalid_grant","error_description":"authorization code expired"}`))
		default:
			http.NotFound(w, r)
		}
	}))
	t.Cleanup(idp.Close)
	issuer = idp.URL
	cfg.SSO.KyIdentityIssuer = issuer
	cfg.SSO.KyIdentityClientID = "client"

	srv := api.NewServer(cfg, st)
	pk := xwingPK(t)
	verifier, challenge := testPKCEPair()

	startRaw, _ := json.Marshal(map[string]any{
		"keyring_pk":            pk,
		"code_challenge":        challenge,
		"code_challenge_method": "S256",
	})
	startReq := httptest.NewRequest(http.MethodPost, "/api/sso/kyidentity/native/start", bytes.NewReader(startRaw))
	startReq.Header.Set("Content-Type", "application/json")
	startReq.RemoteAddr = "203.0.113.30:1234"
	startW := httptest.NewRecorder()
	srv.ServeHTTP(startW, startReq)
	if startW.Code != http.StatusOK {
		t.Fatalf("start: %d %s", startW.Code, startW.Body.String())
	}
	var startOut struct {
		State string `json:"state"`
	}
	_ = json.Unmarshal(startW.Body.Bytes(), &startOut)

	exRaw, _ := json.Marshal(map[string]any{
		"code":          "expired-code",
		"state":         startOut.State,
		"code_verifier": verifier,
		"keyring_pk":    pk,
	})
	exReq := httptest.NewRequest(http.MethodPost, "/api/sso/kyidentity/native/exchange", bytes.NewReader(exRaw))
	exReq.Header.Set("Content-Type", "application/json")
	exReq.RemoteAddr = "203.0.113.30:1234"
	exW := httptest.NewRecorder()
	srv.ServeHTTP(exW, exReq)
	if exW.Code != http.StatusBadRequest {
		t.Fatalf("expected 400 code_expired, got %d %s", exW.Code, exW.Body.String())
	}
	var errOut map[string]string
	if err := json.Unmarshal(exW.Body.Bytes(), &errOut); err != nil || errOut["code"] != "code_expired" {
		t.Fatalf("expected code=code_expired, got %s", exW.Body.String())
	}
}

func TestNativeStartRateLimit(t *testing.T) {
	t.Parallel()
	e := newKeyringEnv(t)
	pk := xwingPK(t)
	_, ch := testPKCEPair()

	// IPv4 /32: 20 allowed, 21st returns 429 + Retry-After.
	for i := 0; i < 20; i++ {
		w := e.postFromIP("/api/sso/kyidentity/native/start", "198.51.100.7:4000", map[string]any{
			"keyring_pk":            pk,
			"code_challenge":        ch,
			"code_challenge_method": "S256",
		})
		if w.Code != http.StatusOK {
			t.Fatalf("ipv4 attempt %d: expected 200, got %d %s", i+1, w.Code, w.Body.String())
		}
	}
	w21 := e.postFromIP("/api/sso/kyidentity/native/start", "198.51.100.7:4001", map[string]any{
		"keyring_pk":            pk,
		"code_challenge":        ch,
		"code_challenge_method": "S256",
	})
	if w21.Code != http.StatusTooManyRequests || w21.Header().Get("Retry-After") == "" {
		t.Fatalf("ipv4 21st attempt: expected 429+Retry-After, got %d headers=%v", w21.Code, w21.Header())
	}

	// IPv6 /64: rotating /128 host bits within the same /64 shares the 20/min bucket.
	for i := 0; i < 20; i++ {
		ip := fmt.Sprintf("[2001:db8:abcd:1::%x]:5000", i+1)
		w := e.postFromIP("/api/sso/kyidentity/native/start", ip, map[string]any{
			"keyring_pk":            pk,
			"code_challenge":        ch,
			"code_challenge_method": "S256",
		})
		if w.Code != http.StatusOK {
			t.Fatalf("ipv6 attempt %d: expected 200, got %d %s", i+1, w.Code, w.Body.String())
		}
	}
	w6 := e.postFromIP("/api/sso/kyidentity/native/start", "[2001:db8:abcd:1::ffff]:5000", map[string]any{
		"keyring_pk":            pk,
		"code_challenge":        ch,
		"code_challenge_method": "S256",
	})
	if w6.Code != http.StatusTooManyRequests || w6.Header().Get("Retry-After") == "" {
		t.Fatalf("ipv6 21st in same /64: expected 429+Retry-After, got %d headers=%v", w6.Code, w6.Header())
	}
}

// Not parallel: overrides store.SetNativeFlowMaxRowsForTest.
func TestNativeStartCapNoGlobalLockout(t *testing.T) {
	store.SetNativeFlowMaxRowsForTest(30)
	t.Cleanup(func() { store.SetNativeFlowMaxRowsForTest(0) })

	e := newKeyringEnv(t)
	pk := xwingPK(t)
	verifier, challenge := testPKCEPair()

	// 1. Legitimate caller on unrelated IPv4 starts a pending flow.
	legitStart := e.postFromIP("/api/sso/kyidentity/native/start", "203.0.113.5:1234", map[string]any{
		"keyring_pk":            pk,
		"code_challenge":        challenge,
		"code_challenge_method": "S256",
	})
	if legitStart.Code != http.StatusOK {
		t.Fatalf("legit start: %d %s", legitStart.Code, legitStart.Body.String())
	}
	var legitOut struct {
		AuthorizeURL string `json:"authorize_url"`
		State        string `json:"state"`
	}
	_ = json.Unmarshal(legitStart.Body.Bytes(), &legitOut)
	legitURL, _ := url.Parse(legitOut.AuthorizeURL)

	// 2. Drive the table past the global cap across multiple distinct IPv6 /48s (each well below its
	// 1,000-row /48 ceiling), mixing old (>60 s) and fresh (<60 s) rows across two over-share /48s.
	ctx := context.Background()
	now := time.Now().UTC()
	oldTime := now.Add(-2 * time.Minute)
	for i := 0; i < 45; i++ {
		block := 0xca00 + (i % 2) // two distinct /48s, each over fair share (>20) and below /48 cap (1000)
		subnet := i % 256
		leaf, mid, agg := store.NativePrefixHierarchy(fmt.Sprintf("2001:db8:%x:%x::1", block, subnet))
		created := oldTime
		if i >= 22 {
			created = now
		}
		err := e.st.Sessions().CreateNativeFlow(ctx, &store.NativeFlow{
			State:         fmt.Sprintf("flood-%04d", i),
			Nonce:         "n",
			CodeChallenge: challenge,
			KeyringPKHash: crypto.SHA256Hex([]byte(pk)),
			RedirectURI:   e.cfg.Server.AppURL + "/auth/android/callback",
			PrefixLeaf:    leaf,
			PrefixMid:     mid,
			PrefixAgg:     agg,
			CreatedAt:     created.Unix(),
			ExpiresAt:     now.Add(18 * time.Minute).Unix(),
		}, now)
		if err != nil && err != store.ErrNativeFlowQuota {
			t.Fatalf("flood row %d unexpected err: %v", i, err)
		}
	}

	// 3. The earlier unrelated IPv4 flow MUST NOT have been evicted and still completes exchange.
	code := e.idp.issueNativeCode(legitURL.Query().Get("nonce"), keyringClaims("kr-legit", true))
	ex := e.postFromIP("/api/sso/kyidentity/native/exchange", "203.0.113.5:1234", map[string]any{
		"code":          code,
		"state":         legitOut.State,
		"code_verifier": verifier,
		"keyring_pk":    pk,
	})
	if ex.Code != http.StatusOK {
		t.Fatalf("legit unrelated IPv4 flow evicted under IPv6 /48 flood: %d %s", ex.Code, ex.Body.String())
	}

	// 4. A brand-new unrelated IPv4 caller STILL gets 200 (never globally locked out).
	_, chNew := testPKCEPair()
	fresh := e.postFromIP("/api/sso/kyidentity/native/start", "198.51.100.99:1234", map[string]any{
		"keyring_pk":            pk,
		"code_challenge":        chNew,
		"code_challenge_method": "S256",
	})
	if fresh.Code != http.StatusOK {
		t.Fatalf("new unrelated IPv4 caller must get 200 under flood, got %d %s", fresh.Code, fresh.Body.String())
	}

	// 5. Verify /56 and /48 hard ceilings directly in the store (even with cap raised above 1000).
	store.SetNativeFlowMaxRowsForTest(5000)
	// Same /56 (2001:db8:feed:00xx::1) hits the 400-row /56 cap across distinct /64s.
	for i := 0; i < 400; i++ {
		leaf, mid, agg := store.NativePrefixHierarchy(fmt.Sprintf("2001:db8:feed:%x::1", i%256))
		if err := e.st.Sessions().CreateNativeFlow(ctx, &store.NativeFlow{
			State:         fmt.Sprintf("v6mid-%04d", i),
			Nonce:         "n",
			CodeChallenge: challenge,
			KeyringPKHash: crypto.SHA256Hex([]byte(pk)),
			RedirectURI:   e.cfg.Server.AppURL + "/auth/android/callback",
			PrefixLeaf:    leaf,
			PrefixMid:     mid,
			PrefixAgg:     agg,
			CreatedAt:     now.Unix(),
			ExpiresAt:     now.Add(15 * time.Minute).Unix(),
		}, now); err != nil {
			t.Fatalf("/56 row %d failed early: %v", i, err)
		}
	}
	leaf56, mid56, agg56 := store.NativePrefixHierarchy("2001:db8:feed:ff::2")
	if err := e.st.Sessions().CreateNativeFlow(ctx, &store.NativeFlow{
		State:         "v6mid-overflow",
		Nonce:         "n",
		CodeChallenge: challenge,
		KeyringPKHash: crypto.SHA256Hex([]byte(pk)),
		RedirectURI:   e.cfg.Server.AppURL + "/auth/android/callback",
		PrefixLeaf:    leaf56,
		PrefixMid:     mid56,
		PrefixAgg:     agg56,
		CreatedAt:     now.Unix(),
		ExpiresAt:     now.Add(15 * time.Minute).Unix(),
	}, now); err != store.ErrNativeFlowQuota {
		t.Fatalf("expected ErrNativeFlowQuota at /56 ceiling (400), got %v", err)
	}

	// Spread across three /56s in the same /48 (2001:db8:feed:01xx, 02xx, 03xx) to hit the 1000-row /48 ceiling.
	for i := 0; i < 600; i++ {
		block := 1 + (i / 300) // 0x01xx and 0x02xx
		sub := (block << 8) | (i % 256)
		leaf, mid, agg := store.NativePrefixHierarchy(fmt.Sprintf("2001:db8:feed:%x::1", sub))
		if err := e.st.Sessions().CreateNativeFlow(ctx, &store.NativeFlow{
			State:         fmt.Sprintf("v6agg-%04d", i),
			Nonce:         "n",
			CodeChallenge: challenge,
			KeyringPKHash: crypto.SHA256Hex([]byte(pk)),
			RedirectURI:   e.cfg.Server.AppURL + "/auth/android/callback",
			PrefixLeaf:    leaf,
			PrefixMid:     mid,
			PrefixAgg:     agg,
			CreatedAt:     now.Unix(),
			ExpiresAt:     now.Add(15 * time.Minute).Unix(),
		}, now); err != nil {
			t.Fatalf("/48 row %d failed early: %v", i, err)
		}
	}
	leaf48, mid48, agg48 := store.NativePrefixHierarchy("2001:db8:feed:0300::1")
	if err := e.st.Sessions().CreateNativeFlow(ctx, &store.NativeFlow{
		State:         "v6agg-overflow",
		Nonce:         "n",
		CodeChallenge: challenge,
		KeyringPKHash: crypto.SHA256Hex([]byte(pk)),
		RedirectURI:   e.cfg.Server.AppURL + "/auth/android/callback",
		PrefixLeaf:    leaf48,
		PrefixMid:     mid48,
		PrefixAgg:     agg48,
		CreatedAt:     now.Unix(),
		ExpiresAt:     now.Add(15 * time.Minute).Unix(),
	}, now); err != store.ErrNativeFlowQuota {
		t.Fatalf("expected ErrNativeFlowQuota at /48 ceiling (1000), got %v", err)
	}
}

func TestSessionRevokedVsExpiredVsUnknown(t *testing.T) {
	t.Parallel()
	e := newKeyringEnv(t)
	ctx := context.Background()

	// Issue a native session via full start + exchange.
	issue := func(sub, sid string) string {
		pk := xwingPK(t)
		verifier, challenge := testPKCEPair()
		w := e.postFromIP("/api/sso/kyidentity/native/start", "203.0.113.40:1234", map[string]any{
			"keyring_pk":            pk,
			"code_challenge":        challenge,
			"code_challenge_method": "S256",
		})
		var startOut struct {
			AuthorizeURL string `json:"authorize_url"`
			State        string `json:"state"`
		}
		_ = json.Unmarshal(w.Body.Bytes(), &startOut)
		u, _ := url.Parse(startOut.AuthorizeURL)
		claims := keyringClaims(sub, true)
		claims["sid"] = sid
		code := e.idp.issueNativeCode(u.Query().Get("nonce"), claims)
		ex := e.postFromIP("/api/sso/kyidentity/native/exchange", "203.0.113.40:1234", map[string]any{
			"code":          code,
			"state":         startOut.State,
			"code_verifier": verifier,
			"keyring_pk":    pk,
		})
		if ex.Code != http.StatusOK {
			t.Fatalf("issue %s: %d %s", sub, ex.Code, ex.Body.String())
		}
		var out struct {
			Token string `json:"token"`
		}
		_ = json.Unmarshal(ex.Body.Bytes(), &out)
		return out.Token
	}

	// 1. Back-channel SSO logout -> 401 code=session_revoked.
	tokBCL := issue("rev-bcl", "sid-bcl-1")
	if _, _, err := e.st.Sessions().ApplySSOLogout(ctx, e.idp.issuer, "rev-bcl", keyringOrg, "sid-bcl-1", "jti-bcl-1", time.Now().UTC().Unix()); err != nil {
		t.Fatalf("ApplySSOLogout: %v", err)
	}
	checkAuth := func(token string) (int, map[string]any) {
		req := httptest.NewRequest(http.MethodGet, "/api/v1/rooms", nil)
		req.Header.Set("Authorization", "Bearer "+token)
		w := httptest.NewRecorder()
		e.srv.ServeHTTP(w, req)
		var out map[string]any
		_ = json.Unmarshal(w.Body.Bytes(), &out)
		return w.Code, out
	}
	if code, body := checkAuth(tokBCL); code != http.StatusUnauthorized || body["code"] != "session_revoked" {
		t.Fatalf("back-channel logout: expected 401 session_revoked, got %d %v", code, body)
	}

	// 2. Explicit logout (/api/auth/logout) -> 401 code=session_revoked.
	tokOut := issue("rev-logout", "sid-out-1")
	logoutReq := httptest.NewRequest(http.MethodPost, "/api/auth/logout", nil)
	logoutReq.Header.Set("Authorization", "Bearer "+tokOut)
	logoutW := httptest.NewRecorder()
	e.srv.ServeHTTP(logoutW, logoutReq)
	if logoutW.Code != http.StatusOK {
		t.Fatalf("logout: %d %s", logoutW.Code, logoutW.Body.String())
	}
	if code, body := checkAuth(tokOut); code != http.StatusUnauthorized || body["code"] != "session_revoked" {
		t.Fatalf("explicit logout: expected 401 session_revoked, got %d %v", code, body)
	}

	// 3. Expired session -> 401 code=session_expired.
	u := &store.User{ID: "usr_exp_1", Username: "exp-user", Role: "user", Status: "active", SSOProvider: "kyidentity", SSOSubject: "exp-sub", OrgID: keyringOrg}
	if err := e.st.Users().CreateUser(ctx, u); err != nil {
		t.Fatalf("CreateUser: %v", err)
	}
	rawExp := "expired-bearer-token-value-123456"
	if err := e.st.Sessions().CreateSession(ctx, &store.Session{
		TokenHash: crypto.SHA256Hex([]byte(rawExp)),
		UserID:    u.ID,
		CreatedAt: time.Now().Add(-2 * time.Hour),
		ExpiresAt: time.Now().Add(-1 * time.Minute),
	}, ""); err != nil {
		t.Fatalf("CreateSession expired: %v", err)
	}
	if code, body := checkAuth(rawExp); code != http.StatusUnauthorized || body["code"] != "session_expired" {
		t.Fatalf("expired session: expected 401 session_expired, got %d %v", code, body)
	}

	// 4. Never-issued unknown token -> generic 401 without code (no tombstone oracle).
	if code, body := checkAuth("never-issued-token-000000"); code != http.StatusUnauthorized || body["code"] != nil {
		t.Fatalf("unknown token: expected generic 401 with no code, got %d %v", code, body)
	}
}

func TestAndroidCallbackFallbackAndAssetLinks(t *testing.T) {
	t.Parallel()
	e := newKeyringEnv(t)

	// Unconfigured assetlinks -> 404.
	alReq := httptest.NewRequest(http.MethodGet, "/.well-known/assetlinks.json", nil)
	alW := httptest.NewRecorder()
	e.srv.ServeHTTP(alW, alReq)
	if alW.Code != http.StatusNotFound {
		t.Fatalf("unset assetlinks must 404, got %d", alW.Code)
	}

	// Configured assetlinks -> 200 application/json with zero redirects.
	const sampleLinks = `[{"relation":["delegate_permission/common.handle_all_urls"],"target":{"namespace":"android_app","package_name":"org.kysecurity.messages","sha256_cert_fingerprints":["AA:BB"]}}]`
	e.cfg.Server.AndroidAssetLinksJSON = sampleLinks
	alW2 := httptest.NewRecorder()
	e.srv.ServeHTTP(alW2, alReq)
	if alW2.Code != http.StatusOK || !strings.HasPrefix(alW2.Header().Get("Content-Type"), "application/json") || strings.TrimSpace(alW2.Body.String()) != sampleLinks {
		t.Fatalf("assetlinks: %d ct=%q body=%q", alW2.Code, alW2.Header().Get("Content-Type"), alW2.Body.String())
	}

	// /auth/android/callback in multi-mode -> 200 HTML with strict SHA-256 CSP, no-store, no-referrer, no cookies, clears fragment.
	cbReq := httptest.NewRequest(http.MethodGet, "/auth/android/callback?code=leaked&state=s", nil)
	cbW := httptest.NewRecorder()
	e.srv.ServeHTTP(cbW, cbReq)
	if cbW.Code != http.StatusOK {
		t.Fatalf("android callback fallback: %d %s", cbW.Code, cbW.Body.String())
	}
	if len(cbW.Result().Cookies()) != 0 {
		t.Fatalf("fallback must never mint cookies: %v", cbW.Result().Cookies())
	}
	csp := cbW.Header().Get("Content-Security-Policy")
	if !strings.Contains(csp, "default-src 'none'") || !strings.Contains(csp, "script-src 'sha256-") || !strings.Contains(csp, "frame-ancestors 'none'") {
		t.Fatalf("fallback CSP too weak: %q", csp)
	}
	if cbW.Header().Get("Cache-Control") != "no-store" || cbW.Header().Get("Referrer-Policy") != "no-referrer" {
		t.Fatalf("fallback headers missing no-store/no-referrer: %v", cbW.Header())
	}
	if !strings.Contains(cbW.Body.String(), "history.replaceState") || strings.Contains(cbW.Body.String(), "leaked") {
		t.Fatalf("fallback body unexpected: %s", cbW.Body.String())
	}

	// Single-tenant mode: all native routes and callback fallback answer 404.
	_, singleSt, singleCfg := setupTestServer(t)
	singleCfg.Tenancy = config.TenancyConfig{Mode: config.TenancySingle}
	singleSrv := api.NewServer(singleCfg, singleSt)
	for _, tc := range []struct{ method, path string }{
		{http.MethodPost, "/api/sso/kyidentity/native/start"},
		{http.MethodPost, "/api/sso/kyidentity/native/exchange"},
		{http.MethodGet, "/auth/android/callback"},
	} {
		req := httptest.NewRequest(tc.method, tc.path, nil)
		if tc.method == http.MethodPost {
			req.Header.Set("Content-Type", "application/json")
		}
		w := httptest.NewRecorder()
		singleSrv.ServeHTTP(w, req)
		if w.Code != http.StatusNotFound {
			t.Fatalf("single-mode %s %s: expected 404, got %d", tc.method, tc.path, w.Code)
		}
	}
}

// seedFlow inserts one pending native flow for ip, created at the given time.
func (e *keyringEnv) seedFlow(state, ip string, created time.Time) error {
	leaf, mid, agg := store.NativePrefixHierarchy(ip)
	now := time.Now().UTC()
	return e.st.Sessions().CreateNativeFlow(context.Background(), &store.NativeFlow{
		State: state, Nonce: "n", CodeChallenge: "c", KeyringPKHash: "h",
		RedirectURI: e.cfg.Server.AppURL + "/auth/android/callback",
		PrefixLeaf:  leaf, PrefixMid: mid, PrefixAgg: agg,
		CreatedAt: created.Unix(), ExpiresAt: now.Add(15 * time.Minute).Unix(),
	}, now)
}

func (e *keyringEnv) countFlows(t *testing.T, prefix string) int {
	t.Helper()
	// ConsumeNativeFlow is the only read path; probe by state and put nothing back.
	n := 0
	for i := 0; i < 12; i++ {
		if f, err := e.st.Sessions().ConsumeNativeFlow(context.Background(), fmt.Sprintf("%s%02d", prefix, i), time.Now()); err == nil && f != nil {
			n++
		}
	}
	return n
}

// Not parallel: overrides store.SetNativeFlowMaxRowsForTest. Spec §10.2 row 10: every branch
// of the at-cap path, so each council change (floor, fair-share eviction, no-victim refusal,
// hard global 429) turns a case red.
func TestNativeFlowAtCapBranches(t *testing.T) {
	store.SetNativeFlowMaxRowsForTest(10)
	t.Cleanup(func() { store.SetNativeFlowMaxRowsForTest(0) })
	old, fresh := time.Now().Add(-2*time.Minute), time.Now()

	t.Run("row under 60s survives", func(t *testing.T) {
		e := newKeyringEnv(t)
		for i := 0; i < 10; i++ {
			if err := e.seedFlow(fmt.Sprintf("hog-%02d", i), "198.51.100.1", fresh); err != nil {
				t.Fatalf("seed %d: %v", i, err)
			}
		}
		if err := e.seedFlow("newcomer", "203.0.113.9", fresh); err != nil {
			t.Fatalf("newcomer refused: %v", err)
		}
		if n := e.countFlows(t, "hog-"); n != 10 {
			t.Fatalf("a flow under 60 s old was evicted: %d of 10 left", n)
		}
	})
	t.Run("old over-share row is evicted", func(t *testing.T) {
		e := newKeyringEnv(t)
		for i := 0; i < 10; i++ {
			if err := e.seedFlow(fmt.Sprintf("hog-%02d", i), "198.51.100.1", old); err != nil {
				t.Fatalf("seed %d: %v", i, err)
			}
		}
		if err := e.seedFlow("newcomer", "203.0.113.9", fresh); err != nil {
			t.Fatalf("newcomer refused: %v", err)
		}
		if n := e.countFlows(t, "hog-"); n != 9 {
			t.Fatalf("expected one over-share row evicted, %d of 10 left", n)
		}
	})
	t.Run("single-row caller is admitted with no victim", func(t *testing.T) {
		e := newKeyringEnv(t)
		for i := 0; i < 10; i++ {
			if err := e.seedFlow(fmt.Sprintf("one-%02d", i), fmt.Sprintf("10.0.%d.1", i), old); err != nil {
				t.Fatalf("seed %d: %v", i, err)
			}
		}
		if err := e.seedFlow("second", "10.0.0.1", fresh); err != nil {
			t.Fatalf("caller holding one row refused at the cap: %v", err)
		}
		if n := e.countFlows(t, "one-"); n != 10 {
			t.Fatalf("nobody should be evicted, %d of 10 left", n)
		}
	})
	t.Run("over-share caller is refused", func(t *testing.T) {
		e := newKeyringEnv(t)
		for i := 0; i < 8; i++ {
			if err := e.seedFlow(fmt.Sprintf("one-%02d", i), fmt.Sprintf("10.0.%d.1", i), old); err != nil {
				t.Fatalf("seed %d: %v", i, err)
			}
		}
		for i := 0; i < 2; i++ {
			if err := e.seedFlow(fmt.Sprintf("two-%02d", i), "10.1.0.1", old); err != nil {
				t.Fatalf("seed two %d: %v", i, err)
			}
		}
		if err := e.seedFlow("third", "10.1.0.1", fresh); err != store.ErrNativeFlowQuota {
			t.Fatalf("caller at fair share with no victim: expected ErrNativeFlowQuota, got %v", err)
		}
	})
}

// nativeToken signs a user in through start and exchange and returns the Bearer token.
func (e *keyringEnv) nativeToken(t *testing.T, ip, sub, sid string, claims map[string]any) (*httptest.ResponseRecorder, string) {
	t.Helper()
	pk := xwingPK(t)
	verifier, challenge := testPKCEPair()
	w := e.postFromIP("/api/sso/kyidentity/native/start", ip, map[string]any{
		"keyring_pk": pk, "code_challenge": challenge, "code_challenge_method": "S256",
	})
	var start struct {
		AuthorizeURL string `json:"authorize_url"`
		State        string `json:"state"`
	}
	_ = json.Unmarshal(w.Body.Bytes(), &start)
	u, _ := url.Parse(start.AuthorizeURL)
	if claims == nil {
		claims = keyringClaims(sub, true)
	}
	claims["sid"] = sid
	code := e.idp.issueNativeCode(u.Query().Get("nonce"), claims)
	ex := e.postFromIP("/api/sso/kyidentity/native/exchange", ip, map[string]any{
		"code": code, "state": start.State, "code_verifier": verifier, "keyring_pk": pk,
	})
	var out struct {
		Token string `json:"token"`
	}
	_ = json.Unmarshal(ex.Body.Bytes(), &out)
	return ex, out.Token
}

func (e *keyringEnv) bearer(method, path, token string) (int, map[string]any) {
	req := httptest.NewRequest(method, path, strings.NewReader("{}"))
	req.Header.Set("Authorization", "Bearer "+token)
	req.Header.Set("Content-Type", "application/json")
	w := httptest.NewRecorder()
	e.srv.ServeHTTP(w, req)
	var out map[string]any
	_ = json.Unmarshal(w.Body.Bytes(), &out)
	return w.Code, out
}

// Every native-reachable route (all /api/v1) answers a revoked session with session_revoked,
// so a revoked phone drops its subkey whichever call it makes first.
func TestSessionRevokedReachesEveryNativeRoute(t *testing.T) {
	t.Parallel()
	e := newKeyringEnv(t)
	_, tok := e.nativeToken(t, "203.0.113.50:1", "rev-all", "sid-all", nil)
	if tok == "" {
		t.Fatal("no token")
	}
	if _, _, err := e.st.Sessions().ApplySSOLogout(context.Background(), e.idp.issuer, "rev-all", keyringOrg, "sid-all", "jti-all", time.Now().UTC().Unix()); err != nil {
		t.Fatalf("ApplySSOLogout: %v", err)
	}
	src, err := os.ReadFile("server.go")
	if err != nil {
		t.Fatal(err)
	}
	routes := regexp.MustCompile(`HandleFunc\("([A-Z]+) (/api/v1/[^"]+)"`).FindAllStringSubmatch(string(src), -1)
	if len(routes) < 60 {
		t.Fatalf("route scan found only %d routes", len(routes))
	}
	checked := 0
	for _, m := range routes {
		path := regexp.MustCompile(`\{[^}]*\}`).ReplaceAllString(m[2], "x")
		if strings.Contains(path, "/guest/") || strings.HasPrefix(path, "/api/v1/webhooks/in/") {
			continue // token-authenticated, no session
		}
		checked++
		if code, body := e.bearer(m[1], path, tok); code != http.StatusUnauthorized || body["code"] != "session_revoked" {
			t.Errorf("%s %s: expected 401 session_revoked, got %d %v", m[1], path, code, body)
		}
	}
	if checked < 55 {
		t.Fatalf("only %d routes walked", checked)
	}
}

func TestNativeExpiredAnswerIsStable(t *testing.T) {
	t.Parallel()
	e := newKeyringEnv(t)
	ctx := context.Background()
	u := &store.User{ID: "usr_exp_2", Username: "exp-user2", Role: "user", Status: "active", SSOProvider: "kyidentity", SSOSubject: "exp-sub2", OrgID: keyringOrg}
	if err := e.st.Users().CreateUser(ctx, u); err != nil {
		t.Fatal(err)
	}
	raw := "expired-stable-token-value-1234567"
	if err := e.st.Sessions().CreateSession(ctx, &store.Session{
		TokenHash: crypto.SHA256Hex([]byte(raw)), UserID: u.ID,
		CreatedAt: time.Now().Add(-2 * time.Hour), ExpiresAt: time.Now().Add(-time.Minute),
	}, ""); err != nil {
		t.Fatal(err)
	}
	for i := 1; i <= 3; i++ {
		if code, body := e.bearer(http.MethodGet, "/api/v1/rooms", raw); code != http.StatusUnauthorized || body["code"] != "session_expired" {
			t.Fatalf("request %d: expected 401 session_expired, got %d %v", i, code, body)
		}
	}
}

func TestNativeKeyringOrgMismatchRefused(t *testing.T) {
	t.Parallel()
	e := newKeyringEnv(t)
	claims := keyringClaims("kr-mismatch", true)
	claims["keyring_handoff"].(map[string]any)["org_id"] = "00000000-0000-4000-8000-0000000000f2"
	ex, tok := e.nativeToken(t, "203.0.113.51:1", "kr-mismatch", "sid-mm", claims)
	if ex.Code != http.StatusForbidden || tok != "" {
		t.Fatalf("keyring org mismatch: expected 403 and no token, got %d %s", ex.Code, ex.Body.String())
	}
}

func TestNativeTokenRefusedAsCookie(t *testing.T) {
	t.Parallel()
	e := newKeyringEnv(t)
	_, tok := e.nativeToken(t, "203.0.113.52:1", "cookie-sub", "sid-ck", nil)
	if code, _ := e.bearer(http.MethodGet, "/api/v1/rooms", tok); code != http.StatusOK {
		t.Fatalf("bearer must work, got %d", code)
	}
	req := httptest.NewRequest(http.MethodGet, "/api/v1/rooms", nil)
	req.AddCookie(&http.Cookie{Name: auth.CookieName(auth.SessionCookieName, e.cfg.Security), Value: tok})
	w := httptest.NewRecorder()
	e.srv.ServeHTTP(w, req)
	if w.Code != http.StatusUnauthorized {
		t.Fatalf("native token as cookie: expected 401, got %d %s", w.Code, w.Body.String())
	}
}

// The Android client also calls /api/auth/me: a revoked or expired native token must get the
// same codes as /api/v1, while an unknown token and a cookie keep the old answer.
func TestAuthMeAnswersNativeRevokedAndExpired(t *testing.T) {
	t.Parallel()
	e := newKeyringEnv(t)
	ctx := context.Background()
	_, tok := e.nativeToken(t, "203.0.113.53:1", "me-sub", "sid-me", nil)
	if code, body := e.bearer(http.MethodGet, "/api/auth/me", tok); code != http.StatusOK || body["authenticated"] != true {
		t.Fatalf("live token: %d %v", code, body)
	}
	if _, _, err := e.st.Sessions().ApplySSOLogout(ctx, e.idp.issuer, "me-sub", keyringOrg, "sid-me", "jti-me", time.Now().UTC().Unix()); err != nil {
		t.Fatal(err)
	}
	if code, body := e.bearer(http.MethodGet, "/api/auth/me", tok); code != http.StatusUnauthorized || body["code"] != "session_revoked" {
		t.Fatalf("revoked: %d %v", code, body)
	}
	if code, _ := e.bearer(http.MethodGet, "/api/settings", tok); code != http.StatusOK {
		t.Fatalf("/api/settings is public, got %d", code)
	}

	u := &store.User{ID: "usr_me_exp", Username: "me-exp", Role: "user", Status: "active", SSOProvider: "kyidentity", SSOSubject: "me-exp", OrgID: keyringOrg}
	if err := e.st.Users().CreateUser(ctx, u); err != nil {
		t.Fatal(err)
	}
	raw := auth.NativeTokenPrefix + "expired-me-token-0123456789"
	if err := e.st.Sessions().CreateSession(ctx, &store.Session{
		TokenHash: crypto.SHA256Hex([]byte(raw)), UserID: u.ID,
		CreatedAt: time.Now().Add(-2 * time.Hour), ExpiresAt: time.Now().Add(-time.Minute),
	}, ""); err != nil {
		t.Fatal(err)
	}
	for i := 0; i < 2; i++ {
		if code, body := e.bearer(http.MethodGet, "/api/auth/me", raw); code != http.StatusUnauthorized || body["code"] != "session_expired" {
			t.Fatalf("expired %d: %d %v", i, code, body)
		}
	}
	if code, body := e.bearer(http.MethodGet, "/api/auth/me", auth.NativeTokenPrefix+"never-issued-000000"); code != http.StatusOK || body["authenticated"] != false {
		t.Fatalf("unknown token: %d %v", code, body)
	}
}
