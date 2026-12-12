package push

import (
	"bytes"
	"context"
	"crypto"
	"crypto/rand"
	"crypto/rsa"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/Busnes-app/ky_server_base/internal/config"
)

// FCMSender sends data-only wakes to FCM HTTP v1 with a service account (spec §4.4, §4.7).
// A port of KyPost's processor/push_fcm.go.
type FCMSender struct {
	email    string
	key      *rsa.PrivateKey
	tokenURL string
	sendURL  string
	client   *http.Client
	now      func() time.Time
	sleep    func(context.Context, time.Duration) error

	// One access token per replica; mu keeps concurrent sends to one mint.
	mu      sync.Mutex
	token   string
	expires time.Time
}

// ErrFCMUnregistered is FCM's verdict that the device token is retired: delete the target.
var ErrFCMUnregistered = errors.New("fcm: device token is unregistered")

const (
	fcmScope       = "https://www.googleapis.com/auth/firebase.messaging"
	fcmTokenMargin = 5 * time.Minute // a cached access token is dropped this long before expiry
	fcmAttempts    = 3
	fcmBackoff     = 500 * time.Millisecond
	fcmMaxWait     = 10 * time.Second // cap on Retry-After: a ring lasts 45 s
	fcmMaxBody     = 8 << 10
)

// NewFCMSender builds a sender for a loaded service account (config.Push.FCMServiceAccount).
func NewFCMSender(sa *config.FCMServiceAccount) *FCMSender {
	transport := http.DefaultTransport.(*http.Transport).Clone()
	transport.Proxy = nil // never follow ambient proxy env, as Sender does
	return &FCMSender{
		email:    sa.ClientEmail,
		key:      sa.PrivateKey,
		tokenURL: sa.TokenURI,
		sendURL:  "https://fcm.googleapis.com/v1/projects/" + sa.ProjectID + "/messages:send",
		client: &http.Client{
			Transport:     transport,
			Timeout:       sendTimeout,
			CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
		},
		now:   time.Now,
		sleep: sleepCtx,
	}
}

// Send posts one data-only message, {"w": wake}, to token with android.ttl and HIGH or NORMAL
// priority. No collapse_key and no notification block (§4.4). It retries 429/5xx up to 3
// attempts and re-mints the access token once on a 401.
func (s *FCMSender) Send(ctx context.Context, token, wake string, ttl time.Duration, high bool) error {
	if token == "" || wake == "" {
		return errors.New("fcm: missing token or wake")
	}
	priority := "NORMAL"
	if high {
		priority = "HIGH"
	}
	deadline := s.now().Add(ttl)
	reminted, fresh := false, false
	var lastErr error
	for attempt := 0; attempt < fcmAttempts; attempt++ {
		access, err := s.accessToken(ctx, fresh)
		fresh = false
		if err != nil {
			return err
		}
		// TTL is what is left now, so a retried wake never outlives its ring.
		left := deadline.Sub(s.now())
		if left < time.Second {
			if lastErr == nil {
				lastErr = errors.New("fcm: wake expired before sending")
			}
			return lastErr
		}
		body, err := json.Marshal(fcmRequest{Message: fcmMessage{
			Token:   token,
			Data:    fcmData{W: wake},
			Android: fcmAndroid{TTL: strconv.FormatInt(int64(left/time.Second), 10) + "s", Priority: priority},
		}})
		if err != nil {
			return err
		}
		status, resp, header, err := s.post(ctx, access, body)
		if err != nil {
			return err
		}
		if status >= 200 && status < 300 {
			return nil
		}
		if fcmStale(status, resp) {
			return ErrFCMUnregistered
		}
		// The status and FCM's error enum only: the body may echo the request.
		lastErr = fmt.Errorf("fcm send failed: status %d %s", status, fcmErrorCode(resp))
		if status == http.StatusUnauthorized && !reminted {
			reminted, fresh = true, true // Google dropped the token early: mint once and retry
			continue
		}
		if status != http.StatusTooManyRequests && status < 500 || attempt == fcmAttempts-1 {
			return lastErr
		}
		wait := retryAfter(header)
		if wait == 0 {
			wait = fcmBackoff << attempt
		}
		if err := s.sleep(ctx, wait); err != nil {
			return fmt.Errorf("%w (waiting to retry: %w)", lastErr, err)
		}
	}
	return lastErr
}

type fcmRequest struct {
	Message fcmMessage `json:"message"`
}

type fcmMessage struct {
	Token   string     `json:"token"`
	Data    fcmData    `json:"data"`
	Android fcmAndroid `json:"android"`
}

type fcmData struct {
	W string `json:"w"`
}

type fcmAndroid struct {
	TTL      string `json:"ttl"`
	Priority string `json:"priority"`
}

func (s *FCMSender) post(ctx context.Context, access string, body []byte) (int, []byte, http.Header, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, s.sendURL, bytes.NewReader(body))
	if err != nil {
		return 0, nil, nil, errors.New("fcm send: building the request failed")
	}
	req.Header.Set("Authorization", "Bearer "+access)
	req.Header.Set("Content-Type", "application/json")
	resp, err := s.client.Do(req)
	if err != nil {
		return 0, nil, nil, redactURLError("fcm send", err)
	}
	defer resp.Body.Close()
	raw, _ := io.ReadAll(io.LimitReader(resp.Body, fcmMaxBody))
	return resp.StatusCode, raw, resp.Header, nil
}

// accessToken returns the cached Google token, or mints one when it is near expiry or fresh
// is set.
func (s *FCMSender) accessToken(ctx context.Context, fresh bool) (string, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if !fresh && s.token != "" && s.now().Before(s.expires) {
		return s.token, nil
	}
	s.token = ""
	now := s.now()
	assertion, err := s.assertion(now)
	if err != nil {
		return "", err
	}
	form := url.Values{"grant_type": {"urn:ietf:params:oauth:grant-type:jwt-bearer"}, "assertion": {assertion}}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, s.tokenURL, strings.NewReader(form.Encode()))
	if err != nil {
		return "", errors.New("fcm oauth: building the request failed")
	}
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	resp, err := s.client.Do(req)
	if err != nil {
		return "", redactURLError("fcm oauth", err)
	}
	defer resp.Body.Close()
	raw, _ := io.ReadAll(io.LimitReader(resp.Body, fcmMaxBody))
	if resp.StatusCode != http.StatusOK {
		var e struct {
			Error string `json:"error"`
		}
		_ = json.Unmarshal(raw, &e)
		return "", fmt.Errorf("fcm oauth failed: status %d %s", resp.StatusCode, safeCode(e.Error))
	}
	var parsed struct {
		AccessToken string `json:"access_token"`
		ExpiresIn   int64  `json:"expires_in"`
	}
	// Never wrap the decode error: it can quote the token.
	if json.Unmarshal(raw, &parsed) != nil || strings.TrimSpace(parsed.AccessToken) == "" {
		return "", errors.New("fcm oauth: response carried no access token")
	}
	life := time.Duration(parsed.ExpiresIn) * time.Second
	if life <= 0 {
		life = time.Hour
	}
	s.token, s.expires = strings.TrimSpace(parsed.AccessToken), now.Add(life-fcmTokenMargin)
	return s.token, nil
}

// assertion is the RS256 JWT a service account exchanges for an access token, scoped to
// sending FCM messages only.
func (s *FCMSender) assertion(now time.Time) (string, error) {
	enc := base64.RawURLEncoding
	header, _ := json.Marshal(map[string]string{"alg": "RS256", "typ": "JWT"})
	claims, _ := json.Marshal(map[string]any{
		"iss": s.email, "scope": fcmScope, "aud": s.tokenURL,
		"iat": now.Unix(), "exp": now.Add(time.Hour).Unix(),
	})
	input := enc.EncodeToString(header) + "." + enc.EncodeToString(claims)
	sum := sha256.Sum256([]byte(input))
	sig, err := rsa.SignPKCS1v15(rand.Reader, s.key, crypto.SHA256, sum[:])
	if err != nil {
		return "", errors.New("fcm: signing the token request failed")
	}
	return input + "." + enc.EncodeToString(sig), nil
}

// fcmStale is 404 with errorCode UNREGISTERED in a structured detail, never a substring, so an
// error page cannot delete a target.
func fcmStale(status int, body []byte) bool {
	if status != http.StatusNotFound {
		return false
	}
	var parsed struct {
		Error struct {
			Details []struct {
				ErrorCode string `json:"errorCode"`
			} `json:"details"`
		} `json:"error"`
	}
	if json.Unmarshal(body, &parsed) != nil {
		return false
	}
	for _, d := range parsed.Error.Details {
		if d.ErrorCode == "UNREGISTERED" {
			return true
		}
	}
	return false
}

// fcmErrorCode is the error.status enum of an FCM error body, or a placeholder.
func fcmErrorCode(body []byte) string {
	var parsed struct {
		Error struct {
			Status string `json:"status"`
		} `json:"error"`
	}
	_ = json.Unmarshal(body, &parsed)
	return safeCode(parsed.Error.Status)
}

var safeCodeRE = regexp.MustCompile(`^[A-Za-z_]{1,40}$`)

func safeCode(code string) string {
	if !safeCodeRE.MatchString(code) {
		return "unrecognised"
	}
	return code
}

// retryAfter reads the seconds form of Retry-After, capped at fcmMaxWait; else zero.
func retryAfter(h http.Header) time.Duration {
	n, err := strconv.Atoi(strings.TrimSpace(h.Get("Retry-After")))
	if err != nil || n <= 0 {
		return 0
	}
	return min(time.Duration(n)*time.Second, fcmMaxWait)
}

func sleepCtx(ctx context.Context, d time.Duration) error {
	t := time.NewTimer(d)
	defer t.Stop()
	select {
	case <-t.C:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}

// redactURLError keeps a transport failure a *url.Error with the request URL dropped: errors
// must never carry request data into the log.
func redactURLError(op string, err error) error {
	var u *url.Error
	if errors.As(err, &u) {
		return &url.Error{Op: op, URL: "", Err: u.Err}
	}
	return fmt.Errorf("%s: request failed", op)
}
