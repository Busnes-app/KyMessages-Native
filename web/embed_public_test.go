//go:build !kyhosted

package web

import (
	"net/http/httptest"
	"testing"
)

// A public build serves only the Ky brand.
func TestPublicBuildServesKy(t *testing.T) { servedBrand(t, "KyMessages", "Krotri") }

func TestPublicBuildServesItsWorker(t *testing.T) {
	servedWorker(t, "const HOSTED = false;", "const HOSTED = true;")
}

// The public build keeps its chunked scripts, so it sends no Integrity-Policy.
func TestPublicBuildSendsNoIntegrityPolicy(t *testing.T) {
	rec := httptest.NewRecorder()
	Handler().ServeHTTP(rec, httptest.NewRequest("GET", "/", nil))
	if got := rec.Header().Get("Integrity-Policy"); got != "" {
		t.Errorf("Integrity-Policy = %q", got)
	}
}

// The public build adds nothing to the CSP: its workers are files.
func TestPublicBuildAddsNoWorkerSrc(t *testing.T) {
	if WorkerSrc != "" {
		t.Errorf("WorkerSrc = %q", WorkerSrc)
	}
}
