package sso

import (
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/Busnes-app/ky_server_base/internal/config"
)

// A loopback issuer may be plain http, by name or by address, as ky-primitives/suitedir allows.
func TestSuiteIssuerLoopback(t *testing.T) {
	t.Parallel()
	for host, want := range map[string]bool{"localhost": true, "LOCALHOST": true, "127.0.0.1": true, "::1": true, "id.example": false, "10.0.0.1": false} {
		if got := isLoopback(host); got != want {
			t.Errorf("isLoopback(%q) = %v", host, got)
		}
	}
}

// Only KyIdentity's own refusal counts as one: whatever else comes back is no answer from it.
func TestSuiteRefused(t *testing.T) {
	t.Parallel()
	for name, tc := range map[string]struct {
		status int
		body   string
		want   bool
	}{
		"wrong client secret":       {http.StatusUnauthorized, `{"error":"invalid_client"}`, true},
		"bad request":               {http.StatusBadRequest, `{"error":"invalid_request"}`, true},
		"proxy page":                {http.StatusForbidden, "<html>forbidden</html>", false},
		"no such route":             {http.StatusNotFound, "404 page not found\n", false},
		"other JSON":                {http.StatusForbidden, `{"message":"blocked"}`, false},
		"redirect without Location": {http.StatusFound, `{"error":"moved"}`, false},
		"timeout":                   {http.StatusRequestTimeout, `{"error":"timeout"}`, false},
		"rate limit":                {http.StatusTooManyRequests, `{"error":"rate_limited"}`, false},
		"server error":              {http.StatusInternalServerError, `{"error":"server_error"}`, false},
		"not JSON":                  {http.StatusOK, "<html>maintenance</html>", false},
	} {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			w.WriteHeader(tc.status)
			_, _ = w.Write([]byte(tc.body))
		}))
		k := NewKyIdentityClient(config.SSOConfig{Enabled: true, KyIdentityIssuer: srv.URL, KyIdentityClientID: "message", KyIdentitySecret: "secret"}, nil)
		var out struct{}
		err := k.SuiteRequest(t.Context(), http.MethodPost, "storage", nil, map[string]any{}, &out, 1<<10)
		srv.Close()
		if err == nil || SuiteRefused(err) != tc.want {
			t.Errorf("%s: %v counts as a refusal: %v", name, err, !tc.want)
		}
	}
}
