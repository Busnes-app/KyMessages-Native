package sso

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"strings"
	"time"

	"golang.org/x/oauth2"
)

// ErrSuiteOff is a suite call on an install without KyIdentity configured.
var ErrSuiteOff = errors.New("sso: KyIdentity suite directory not configured")

// MayOpen reports whether KyIdentity still lets sub open this app: GET /api/suite/apps?sub= is
// empty for a removed, disabled or barred user. ErrSuiteOff without KyIdentity. A client the
// caller put in ctx (oidc.ClientContext, tests) makes the call, as for the other IdP calls.
func (k *KyIdentityClient) MayOpen(ctx context.Context, sub string) (bool, error) {
	dir, err := k.SuiteDirectory()
	if err != nil {
		return false, err
	}
	if dir == nil {
		return false, ErrSuiteOff
	}
	if c, ok := ctx.Value(oauth2.HTTPClient).(*http.Client); ok {
		dir.HTTP = c
	}
	apps, err := dir.Apps(ctx, sub)
	return len(apps) > 0, err
}

// SuiteRequest calls KyIdentity's /api/suite/<path> with this app's client credentials
// (client_secret_basic), for the routes ky-primitives/suitedir does not cover (the storage pool,
// the erased list). Like suitedir it needs an https issuer (loopback http excepted), never
// follows a redirect, bounds the answer to limit bytes, and keeps the query out of errors.
func (k *KyIdentityClient) SuiteRequest(ctx context.Context, method, path string, q url.Values, body, out any, limit int64) error {
	dir, err := k.SuiteDirectory()
	if err != nil {
		return err
	}
	if dir == nil {
		return ErrSuiteOff
	}
	base, err := url.Parse(strings.TrimRight(dir.Issuer, "/"))
	if err != nil || base.Host == "" || base.User != nil || base.RawQuery != "" || base.Fragment != "" ||
		base.Scheme != "https" && !(base.Scheme == "http" && isLoopback(base.Hostname())) {
		return errors.New("sso: KyIdentity issuer must be https")
	}
	u := base.JoinPath("api", "suite", path)
	u.RawQuery = q.Encode()
	var rd io.Reader
	if body != nil {
		raw, err := json.Marshal(body)
		if err != nil {
			return err
		}
		rd = bytes.NewReader(raw)
	}
	req, err := http.NewRequestWithContext(ctx, method, u.String(), rd)
	if err != nil {
		return err
	}
	req.SetBasicAuth(dir.ClientID, dir.ClientSecret)
	req.Header.Set("Accept", "application/json")
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	client := http.Client{Timeout: 10 * time.Second,
		CheckRedirect: func(*http.Request, []*http.Request) error { return errors.New("redirects are refused") }}
	resp, err := client.Do(req)
	if err != nil {
		var uerr *url.Error
		if errors.As(err, &uerr) {
			err = uerr.Err
		}
		return fmt.Errorf("sso: suite %s: %w", path, err)
	}
	defer resp.Body.Close()
	raw, err := io.ReadAll(io.LimitReader(resp.Body, limit+1))
	if err != nil {
		return fmt.Errorf("sso: suite %s: %w", path, err)
	}
	if int64(len(raw)) > limit {
		return fmt.Errorf("sso: suite %s: answer exceeds %d bytes", path, limit)
	}
	if resp.StatusCode != http.StatusOK {
		return &suiteStatusError{path, resp.StatusCode, suiteRefusal(resp.StatusCode, raw)}
	}
	if err := json.Unmarshal(raw, out); err != nil {
		return fmt.Errorf("sso: suite %s: %w", path, err)
	}
	return nil
}

// suiteStatusError is a suite call answered with another status than 200.
type suiteStatusError struct {
	path    string
	status  int
	refused bool
}

func (e *suiteStatusError) Error() string {
	return fmt.Sprintf("sso: suite %s: status %d", e.path, e.status)
}

// SuiteRefused reports whether err is KyIdentity's own refusal of a suite call: a 4xx with its
// {"error": "<code>"} body, such as 401 invalid_client. A network error, a timeout, a redirect, 408,
// 429, 5xx, a proxy's error page and an answer that is not the expected JSON are not: KyIdentity
// could not answer.
func SuiteRefused(err error) bool {
	var e *suiteStatusError
	return errors.As(err, &e) && e.refused
}

func suiteRefusal(status int, raw []byte) bool {
	var body struct {
		Error string `json:"error"`
	}
	return status >= 400 && status < 500 && status != http.StatusRequestTimeout && status != http.StatusTooManyRequests &&
		json.Unmarshal(raw, &body) == nil && body.Error != ""
}

func isLoopback(host string) bool {
	if strings.EqualFold(host, "localhost") {
		return true
	}
	ip := net.ParseIP(host)
	return ip != nil && ip.IsLoopback()
}
