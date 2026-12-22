package scim

import (
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

// Only a 500 that scimStoreError marked becomes a retryable 503; any other 500, even one quoting
// the same text, stays a 500.
func TestUnavailableAs503AnswersOnlyMarkedStoreErrors(t *testing.T) {
	cases := []struct {
		name    string
		marked  bool
		want    int
		wantRA  string
		handler func(w http.ResponseWriter, r *http.Request)
	}{
		{"marked store error", true, http.StatusServiceUnavailable, "5", func(w http.ResponseWriter, r *http.Request) {
			_ = scimStoreError(r, errors.New("database is locked"), "u1")
			w.WriteHeader(http.StatusInternalServerError)
			_, _ = w.Write([]byte(`{"detail":"x"}`))
		}},
		{"unrelated 500 quoting the text", false, http.StatusInternalServerError, "", func(w http.ResponseWriter, r *http.Request) {
			w.WriteHeader(http.StatusInternalServerError)
			_, _ = w.Write([]byte(`{"detail":"` + errUnavailable.Detail + `"}`))
		}},
		{"plain answer", false, http.StatusOK, "", func(w http.ResponseWriter, r *http.Request) {
			_, _ = w.Write([]byte(`{}`))
		}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			rec := httptest.NewRecorder()
			unavailableAs503(http.HandlerFunc(tc.handler)).ServeHTTP(rec, httptest.NewRequest(http.MethodPatch, "/v2/Users/u1", nil))
			if rec.Code != tc.want || rec.Header().Get("Retry-After") != tc.wantRA {
				t.Fatalf("status %d Retry-After %q, want %d %q", rec.Code, rec.Header().Get("Retry-After"), tc.want, tc.wantRA)
			}
			if !tc.marked && tc.want == http.StatusInternalServerError && !strings.Contains(rec.Body.String(), errUnavailable.Detail) {
				t.Fatalf("held body lost: %s", rec.Body.String())
			}
		})
	}
}
