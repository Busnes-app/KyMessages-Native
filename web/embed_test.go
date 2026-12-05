package web

import (
	"net/http/httptest"
	"strings"
	"testing"
)

// servedBrand checks that the served page and the default workspace name are the build's
// brand and never the other one (embed_public.go: Ky; embed_hosted.go: Krotri).
func servedBrand(t *testing.T, want, foreign string) {
	t.Helper()
	if ProductName != want {
		t.Errorf("ProductName = %q, want %q", ProductName, want)
	}
	for path, mark := range map[string]string{"/": "<title>" + want + "</title>", "/manifest.json": `"name": "` + want + `"`} {
		rec := httptest.NewRecorder()
		Handler().ServeHTTP(rec, httptest.NewRequest("GET", path, nil))
		body := rec.Body.String()
		if !strings.Contains(body, mark) || strings.Contains(body, foreign) {
			t.Errorf("%s: want %q and no %q, got:\n%s", path, mark, foreign, body)
		}
	}
}
