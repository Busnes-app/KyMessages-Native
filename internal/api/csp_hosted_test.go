//go:build kyhosted

package api

import (
	"strings"
	"testing"
)

// The hosted build's inlined call workers start from blob: URLs, and nothing else gets a worker.
func TestHostedCSPAllowsBlobWorkersOnly(t *testing.T) {
	csp := buildCSP(nil)
	if !strings.HasSuffix(csp, "; worker-src blob:") || strings.Count(csp, "worker-src") != 1 {
		t.Fatalf("CSP = %s", csp)
	}
}
