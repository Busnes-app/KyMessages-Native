//go:build kyhosted

package web

import (
	"crypto/sha512"
	"encoding/base64"
	"io/fs"
	"net/http/httptest"
	"regexp"
	"strings"
	"testing"
)

// The private hosted build serves only the Krotri brand.
func TestHostedBuildServesKrotri(t *testing.T) { servedBrand(t, "Krotri Chat", "KyMessages") }

// Its service worker shows only fixed notification texts.
func TestHostedBuildServesItsWorker(t *testing.T) {
	servedWorker(t, "const HOSTED = true;", "const HOSTED = false;")
}

// The hosted page is served with an Integrity-Policy that blocks scripts without SRI, and its
// entry script has it; the public build sends neither (embed_public_test.go).
func TestHostedBuildBlocksScriptsWithoutIntegrity(t *testing.T) {
	for _, path := range []string{"/", "/chat/some-room"} {
		rec := httptest.NewRecorder()
		Handler().ServeHTTP(rec, httptest.NewRequest("GET", path, nil))
		if got := rec.Header().Get("Integrity-Policy"); got != "blocked-destinations=(script)" {
			t.Errorf("%s: Integrity-Policy = %q", path, got)
		}
		scripts := regexp.MustCompile(`<script\b[^>]*>`).FindAllString(rec.Body.String(), -1)
		if len(scripts) != 1 {
			t.Fatalf("%s: want one script, got %q", path, scripts)
		}
		src := regexp.MustCompile(` src="([^"]+)"`).FindStringSubmatch(scripts[0])
		sri := regexp.MustCompile(` integrity="sha384-([A-Za-z0-9+/=]+)"`).FindStringSubmatch(scripts[0])
		if src == nil || sri == nil {
			t.Fatalf("%s: script needs src and SHA-384 integrity: %s", path, scripts[0])
		}
		asset := httptest.NewRecorder()
		Handler().ServeHTTP(asset, httptest.NewRequest("GET", src[1], nil))
		sum := sha512.Sum384(asset.Body.Bytes())
		if got := base64.StdEncoding.EncodeToString(sum[:]); got != sri[1] {
			t.Errorf("%s: integrity %s does not match the served %s (%s)", path, sri[1], src[1], got)
		}
	}
}

// The stylesheet carries SRI, and the hosted build ships one script and no worker file: the call
// workers and the Wasm pins live inside the hashed entry script.
func TestHostedBuildHasNoUnhashedCode(t *testing.T) {
	rec := httptest.NewRecorder()
	Handler().ServeHTTP(rec, httptest.NewRequest("GET", "/", nil))
	link := regexp.MustCompile(`<link\b[^>]*rel="stylesheet"[^>]*>`).FindString(rec.Body.String())
	if !regexp.MustCompile(` integrity="sha384-[A-Za-z0-9+/=]+"`).MatchString(link) {
		t.Errorf("stylesheet needs SHA-384 integrity: %q", link)
	}
	entries, err := fs.ReadDir(distFSSub(t), "assets")
	if err != nil {
		t.Fatal(err)
	}
	for _, e := range entries {
		if strings.HasSuffix(e.Name(), ".js") && !strings.HasPrefix(e.Name(), "index-") {
			t.Errorf("unhashed script file %s", e.Name())
		}
	}
	// 'self' keeps /sw.js (the service worker) registrable; worker-src governs it too.
	if WorkerSrc != "; worker-src 'self' blob:" {
		t.Errorf("WorkerSrc = %q", WorkerSrc)
	}
}

func distFSSub(t *testing.T) fs.FS {
	t.Helper()
	sub, err := fs.Sub(distFS, distDir)
	if err != nil {
		t.Fatal(err)
	}
	return sub
}
