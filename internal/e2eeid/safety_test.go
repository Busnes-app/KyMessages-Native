//go:build !js

package e2eeid_test

import (
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/Busnes-app/ky_server_base/internal/e2eeid"
)

type safetyCase struct{ Note, App, A, B, Digits string }

// TestSafetyNumberSharedVectors runs the pinned ky-primitives module's frozen vectors through
// the call the browser uses (web/src/crypto/safetyNumber.test.ts runs them through the WASM).
func TestSafetyNumberSharedVectors(t *testing.T) {
	dir, err := exec.Command("go", "list", "-m", "-f", "{{.Dir}}", "github.com/Busnes-app/ky-primitives").Output()
	if err != nil {
		t.Fatal(err)
	}
	raw, err := os.ReadFile(filepath.Join(strings.TrimSpace(string(dir)), "kt", "testdata", "safety-number.json"))
	if err != nil {
		t.Fatal(err)
	}
	var v struct{ Numbers, Invalid []safetyCase }
	if err := json.Unmarshal(raw, &v); err != nil {
		t.Fatal(err)
	}
	if len(v.Numbers) < 6 || len(v.Invalid) < 8 {
		t.Fatalf("only %d numbers and %d invalid vectors", len(v.Numbers), len(v.Invalid))
	}
	for _, c := range v.Numbers {
		for _, ab := range [][2]string{{c.A, c.B}, {c.B, c.A}} {
			got, err := e2eeid.Call("safetyNumber", []string{c.App, ab[0], ab[1]})
			if err != nil || got != c.Digits {
				t.Errorf("%s: got %v, %v; want %s", c.Note, got, err, c.Digits)
			}
		}
	}
	bad := append(v.Invalid, safetyCase{Note: "not hex", App: "kymessages", A: strings.Repeat("zz", 32), B: v.Numbers[0].B})
	for _, c := range bad {
		if got, err := e2eeid.Call("safetyNumber", []string{c.App, c.A, c.B}); err == nil {
			t.Errorf("%s: want an error, got %v", c.Note, got)
		}
	}
}
