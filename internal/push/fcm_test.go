package push

import (
	"context"
	"crypto"
	"crypto/rand"
	"crypto/rsa"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/Busnes-app/ky_server_base/internal/config"
)

const (
	fakeAccessToken = "ya29.FAKE-ACCESS-TOKEN-must-never-be-logged"
	fakeDeviceToken = "fcm-device-token-must-never-be-logged"
	fakeWake        = "AAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAA"
	fakeEmail       = "push@device-streaming-test.iam.gserviceaccount.com"
)

var (
	fcmKeyOnce sync.Once
	fcmKey     *rsa.PrivateKey
)

func testFCMKey(t *testing.T) *rsa.PrivateKey {
	t.Helper()
	fcmKeyOnce.Do(func() { fcmKey, _ = rsa.GenerateKey(rand.Reader, 2048) })
	if fcmKey == nil {
		t.Fatal("generating the test RSA key failed")
	}
	return fcmKey
}

// fakeGoogle is the token endpoint (/token) and FCM v1 (/send) in one server.
type fakeGoogle struct {
	t        *testing.T
	key      *rsa.PublicKey
	tokenURL string

	mu         sync.Mutex
	mints      int
	sends      int
	sendBodies []string
	// sendStatus answers send n (from 1): status, body, Retry-After. nil is 200.
	sendStatus func(n int) (int, string, string)
}

func (f *fakeGoogle) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	f.mu.Lock()
	defer f.mu.Unlock()
	raw, _ := io.ReadAll(r.Body)
	switch r.URL.Path {
	case "/token":
		f.mints++
		form, _ := url.ParseQuery(string(raw))
		if form.Get("grant_type") != "urn:ietf:params:oauth:grant-type:jwt-bearer" {
			f.t.Errorf("grant_type = %q", form.Get("grant_type"))
		}
		f.checkAssertion(form.Get("assertion"))
		_ = json.NewEncoder(w).Encode(map[string]any{"access_token": fakeAccessToken, "expires_in": 3600})
	case "/send":
		f.sends++
		if got := r.Header.Get("Authorization"); got != "Bearer "+fakeAccessToken {
			f.t.Errorf("send Authorization = %q", got)
		}
		f.sendBodies = append(f.sendBodies, string(raw))
		if f.sendStatus != nil {
			code, body, ra := f.sendStatus(f.sends)
			if ra != "" {
				w.Header().Set("Retry-After", ra)
			}
			w.WriteHeader(code)
			_, _ = w.Write([]byte(body))
		}
	default:
		http.NotFound(w, r)
	}
}

// checkAssertion verifies the JWT is RS256-signed by the test key and asks for the messaging
// scope only, issued by the service account to the token URI.
func (f *fakeGoogle) checkAssertion(jwt string) {
	parts := strings.Split(jwt, ".")
	if len(parts) != 3 {
		f.t.Errorf("assertion has %d parts", len(parts))
		return
	}
	var header map[string]any
	headerRaw, _ := base64.RawURLEncoding.DecodeString(parts[0])
	if json.Unmarshal(headerRaw, &header) != nil || header["alg"] != "RS256" || header["typ"] != "JWT" {
		f.t.Errorf("assertion header = %s", headerRaw)
	}
	sig, _ := base64.RawURLEncoding.DecodeString(parts[2])
	sum := sha256.Sum256([]byte(parts[0] + "." + parts[1]))
	if err := rsa.VerifyPKCS1v15(f.key, crypto.SHA256, sum[:], sig); err != nil {
		f.t.Errorf("assertion signature: %v", err)
	}
	claimsRaw, _ := base64.RawURLEncoding.DecodeString(parts[1])
	var claims map[string]any
	_ = json.Unmarshal(claimsRaw, &claims)
	iat, _ := claims["iat"].(float64)
	exp, _ := claims["exp"].(float64)
	if claims["scope"] != fcmScope || claims["aud"] != f.tokenURL || claims["iss"] != fakeEmail || exp-iat != 3600 || len(claims) != 5 {
		f.t.Errorf("assertion claims = %v", claims)
	}
}

// newFakeFCM returns a sender against a fake Google whose sleeps are recorded, not slept.
func newFakeFCM(t *testing.T) (*FCMSender, *fakeGoogle, *[]time.Duration) {
	t.Helper()
	key := testFCMKey(t)
	f := &fakeGoogle{t: t, key: &key.PublicKey}
	srv := httptest.NewServer(f)
	t.Cleanup(srv.Close)
	f.tokenURL = srv.URL + "/token"
	s := NewFCMSender(&config.FCMServiceAccount{ProjectID: "device-streaming-test", ClientEmail: fakeEmail, TokenURI: f.tokenURL, PrivateKey: key})
	s.sendURL = srv.URL + "/send"
	var waits []time.Duration
	clock := time.Now()
	s.now = func() time.Time { return clock }
	s.sleep = func(ctx context.Context, d time.Duration) error {
		waits = append(waits, d)
		clock = clock.Add(d)
		return ctx.Err()
	}
	return s, f, &waits
}

// Each retry carries only the time the wake has left, and an expired wake is not sent.
func TestFCMSenderTTLShrinksAcrossRetries(t *testing.T) {
	s, f, _ := newFakeFCM(t)
	f.sendStatus = func(n int) (int, string, string) {
		if n < 3 {
			return 429, `{}`, "10"
		}
		return 200, `{}`, ""
	}
	if err := s.Send(context.Background(), fakeDeviceToken, fakeWake, 45*time.Second, true); err != nil {
		t.Fatal(err)
	}
	for i, want := range []string{`"ttl":"45s"`, `"ttl":"35s"`, `"ttl":"25s"`} {
		if !strings.Contains(f.sendBodies[i], want) {
			t.Fatalf("send %d body %s, want %s", i, f.sendBodies[i], want)
		}
	}
	s, f, _ = newFakeFCM(t)
	f.sendStatus = func(int) (int, string, string) { return 429, `{}`, "10" }
	if err := s.Send(context.Background(), fakeDeviceToken, fakeWake, 8*time.Second, true); err == nil || f.sends != 1 {
		t.Fatalf("a wake past its TTL was retried: err %v, sends %d", err, f.sends)
	}
}

// The body is exactly the data-only shape of §4.4: no collapse_key, no notification, no other
// data key. Byte equality fails on any added field.
func TestFCMSenderBodyGolden(t *testing.T) {
	s, f, _ := newFakeFCM(t)
	if err := s.Send(context.Background(), fakeDeviceToken, fakeWake, 45*time.Second, true); err != nil {
		t.Fatal(err)
	}
	if err := s.Send(context.Background(), fakeDeviceToken, fakeWake, 60*time.Second, false); err != nil {
		t.Fatal(err)
	}
	want := []string{
		`{"message":{"token":"` + fakeDeviceToken + `","data":{"w":"` + fakeWake + `"},"android":{"ttl":"45s","priority":"HIGH"}}}`,
		`{"message":{"token":"` + fakeDeviceToken + `","data":{"w":"` + fakeWake + `"},"android":{"ttl":"60s","priority":"NORMAL"}}}`,
	}
	for i, got := range f.sendBodies {
		if got != want[i] {
			t.Errorf("body %d\n got %s\nwant %s", i, got, want[i])
		}
	}
	if len(f.sendBodies) != 2 {
		t.Fatalf("%d sends, want 2", len(f.sendBodies))
	}
}

func TestFCMSenderDefaultURLs(t *testing.T) {
	s := NewFCMSender(&config.FCMServiceAccount{ProjectID: "device-streaming-test", ClientEmail: fakeEmail, TokenURI: "https://oauth2.googleapis.com/token", PrivateKey: testFCMKey(t)})
	if s.sendURL != "https://fcm.googleapis.com/v1/projects/device-streaming-test/messages:send" || s.tokenURL != "https://oauth2.googleapis.com/token" {
		t.Fatalf("send %q token %q", s.sendURL, s.tokenURL)
	}
}

// One token serves every send until five minutes before it expires (the fake checks the JWT).
func TestFCMSenderCachesTheAccessToken(t *testing.T) {
	s, f, _ := newFakeFCM(t)
	now := time.Unix(1_800_000_000, 0)
	s.now = func() time.Time { return now }
	for range 2 {
		if err := s.Send(context.Background(), fakeDeviceToken, fakeWake, time.Minute, true); err != nil {
			t.Fatal(err)
		}
	}
	if f.mints != 1 || f.sends != 2 {
		t.Fatalf("mints %d sends %d, want 1 and 2", f.mints, f.sends)
	}
	now = now.Add(54 * time.Minute)
	if err := s.Send(context.Background(), fakeDeviceToken, fakeWake, time.Minute, true); err != nil || f.mints != 1 {
		t.Fatalf("at 54 min: err %v, mints %d, want 1", err, f.mints)
	}
	now = now.Add(2 * time.Minute)
	if err := s.Send(context.Background(), fakeDeviceToken, fakeWake, time.Minute, true); err != nil || f.mints != 2 {
		t.Fatalf("inside the 5 min margin: err %v, mints %d, want 2", err, f.mints)
	}
}

// A 401 mints one fresh token and retries; a second 401 fails without minting again.
func TestFCMSenderRemintsOnceOn401(t *testing.T) {
	s, f, waits := newFakeFCM(t)
	f.sendStatus = func(n int) (int, string, string) {
		if n == 1 {
			return http.StatusUnauthorized, `{"error":{"status":"UNAUTHENTICATED"}}`, ""
		}
		return http.StatusOK, `{}`, ""
	}
	if err := s.Send(context.Background(), fakeDeviceToken, fakeWake, time.Minute, true); err != nil {
		t.Fatal(err)
	}
	if f.mints != 2 || f.sends != 2 || len(*waits) != 0 {
		t.Fatalf("401 then 200: mints %d sends %d waits %v, want 2, 2, none", f.mints, f.sends, *waits)
	}

	f.mints, f.sends = 0, 0
	f.sendStatus = func(int) (int, string, string) {
		return http.StatusUnauthorized, `{"error":{"status":"UNAUTHENTICATED"}}`, ""
	}
	err := s.Send(context.Background(), fakeDeviceToken, fakeWake, time.Minute, true)
	if err == nil || !strings.Contains(err.Error(), "status 401 UNAUTHENTICATED") {
		t.Fatalf("401 twice: %v", err)
	}
	if f.mints != 1 || f.sends != 2 {
		t.Fatalf("401 twice: mints %d sends %d, want 1 re-mint and 2 sends", f.mints, f.sends)
	}
}

// 404 with the structured UNREGISTERED detail is ErrFCMUnregistered; nothing else is.
func TestFCMSenderUnregistered(t *testing.T) {
	s, f, _ := newFakeFCM(t)
	unregistered := `{"error":{"code":404,"status":"NOT_FOUND","details":[{"@type":"type.googleapis.com/google.firebase.fcm.v1.FcmError","errorCode":"UNREGISTERED"}]}}`
	for _, c := range []struct {
		code  int
		body  string
		stale bool
	}{
		{404, unregistered, true},
		{404, `<html>UNREGISTERED</html>`, false},
		{404, `{"error":{"status":"NOT_FOUND"}}`, false},
		{400, `{"error":{"status":"INVALID_ARGUMENT","details":[{"errorCode":"UNREGISTERED"}]}}`, false},
	} {
		f.sendStatus = func(int) (int, string, string) { return c.code, c.body, "" }
		err := s.Send(context.Background(), fakeDeviceToken, fakeWake, time.Minute, true)
		if errors.Is(err, ErrFCMUnregistered) != c.stale || err == nil {
			t.Errorf("%d %s: %v, want stale=%v", c.code, c.body, err, c.stale)
		}
	}
}

// 429 and 5xx get 3 attempts, honouring a capped Retry-After; other failures get one.
func TestFCMSenderRetries(t *testing.T) {
	cases := []struct {
		name      string
		status    func(n int) (int, string, string)
		ok        bool
		sends     int
		waits     []time.Duration
		errSubstr string
	}{
		{"429 then ok", func(n int) (int, string, string) {
			if n == 1 {
				return 429, `{"error":{"status":"RESOURCE_EXHAUSTED"}}`, "2"
			}
			return 200, `{}`, ""
		}, true, 2, []time.Duration{2 * time.Second}, ""},
		{"5xx three times", func(int) (int, string, string) {
			return 503, `{"error":{"status":"UNAVAILABLE"}}`, ""
		}, false, 3, []time.Duration{fcmBackoff, 2 * fcmBackoff}, "status 503 UNAVAILABLE"},
		{"429 Retry-After capped", func(int) (int, string, string) {
			return 429, `{}`, "3600"
		}, false, 3, []time.Duration{fcmMaxWait, fcmMaxWait}, "status 429"},
		{"400 not retried", func(int) (int, string, string) {
			return 400, `{"error":{"status":"INVALID_ARGUMENT"}}`, ""
		}, false, 1, nil, "status 400 INVALID_ARGUMENT"},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			s, f, waits := newFakeFCM(t)
			f.sendStatus = c.status
			err := s.Send(context.Background(), fakeDeviceToken, fakeWake, time.Minute, true)
			if (err == nil) != c.ok || err != nil && !strings.Contains(err.Error(), c.errSubstr) {
				t.Fatalf("err %v, want ok=%v containing %q", err, c.ok, c.errSubstr)
			}
			if f.sends != c.sends || len(*waits) != len(c.waits) {
				t.Fatalf("sends %d waits %v, want %d and %v", f.sends, *waits, c.sends, c.waits)
			}
			for i := range c.waits {
				if (*waits)[i] != c.waits[i] {
					t.Fatalf("waits %v, want %v", *waits, c.waits)
				}
			}
		})
	}

	// A cancelled context ends the wait and the send.
	s, f, _ := newFakeFCM(t)
	s.sleep = sleepCtx
	f.sendStatus = func(int) (int, string, string) { return 503, `{}`, "5" }
	ctx, cancel := context.WithTimeout(context.Background(), 50*time.Millisecond)
	defer cancel()
	start := time.Now()
	err := s.Send(ctx, fakeDeviceToken, fakeWake, time.Minute, true)
	if !errors.Is(err, context.DeadlineExceeded) || time.Since(start) > 3*time.Second || f.sends != 1 {
		t.Fatalf("cancelled wait: err %v after %v, sends %d", err, time.Since(start), f.sends)
	}
}

// No error carries the device token, the access token, a request URL or a response body.
func TestFCMSenderErrorsAreRedacted(t *testing.T) {
	s, f, _ := newFakeFCM(t)
	secrets := []string{fakeDeviceToken, fakeAccessToken, "echo-of-request", s.sendURL, s.tokenURL}
	check := func(what string, err error) {
		t.Helper()
		if err == nil {
			t.Fatalf("%s: no error", what)
		}
		for _, secret := range secrets {
			if strings.Contains(err.Error(), secret) {
				t.Errorf("%s: error quotes %q: %v", what, secret, err)
			}
		}
	}

	f.sendStatus = func(int) (int, string, string) {
		return 400, `{"error":{"status":"INVALID_ARGUMENT","message":"echo-of-request ` + fakeDeviceToken + " " + fakeAccessToken + `"}}`, ""
	}
	check("send 400", s.Send(context.Background(), fakeDeviceToken, fakeWake, time.Minute, true))

	// The token endpoint refusing, or answering 200 with a token in a body that is not JSON.
	tokenSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Query().Get("bad") == "json" {
			_, _ = w.Write([]byte(fakeAccessToken + " not json"))
			return
		}
		w.WriteHeader(http.StatusBadRequest)
		_, _ = w.Write([]byte(`{"error":"invalid_grant","error_description":"echo-of-request ` + fakeAccessToken + `"}`))
	}))
	defer tokenSrv.Close()
	s.token = ""
	s.tokenURL = tokenSrv.URL + "/token/" + fakeDeviceToken
	secrets = append(secrets, s.tokenURL)
	err := s.Send(context.Background(), fakeDeviceToken, fakeWake, time.Minute, true)
	check("oauth 400", err)
	if !strings.Contains(err.Error(), "invalid_grant") {
		t.Errorf("oauth 400 lost its enum: %v", err)
	}
	s.tokenURL = tokenSrv.URL + "/token/" + fakeDeviceToken + "?bad=json"
	secrets = append(secrets, s.tokenURL)
	check("oauth 200 not json", s.Send(context.Background(), fakeDeviceToken, fakeWake, time.Minute, true))

	// Transport failures to either endpoint drop the URL but stay a *url.Error.
	closed := httptest.NewServer(http.NotFoundHandler())
	closedURL := closed.URL
	closed.Close()
	s.tokenURL = closedURL + "/token/" + fakeDeviceToken
	secrets = append(secrets, s.tokenURL)
	err = s.Send(context.Background(), fakeDeviceToken, fakeWake, time.Minute, true)
	check("oauth transport", err)
	s.token, s.expires = fakeAccessToken, time.Now().Add(time.Hour)
	s.sendURL = closedURL + "/v1/projects/echo-of-request/messages:send"
	secrets = append(secrets, s.sendURL)
	err = s.Send(context.Background(), fakeDeviceToken, fakeWake, time.Minute, true)
	check("send transport", err)
	var ue *url.Error
	if !errors.As(err, &ue) || ue.URL != "" {
		t.Errorf("send transport: %#v, want a *url.Error without its URL", err)
	}
}
