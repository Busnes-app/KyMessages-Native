package config

import (
	"os"
	"path/filepath"
	"testing"
)

func TestLoadAndroidAssetLinks(t *testing.T) {
	good := `[{"relation":["delegate_permission/common.handle_all_urls"]}]`
	file := filepath.Join(t.TempDir(), "assetlinks.json")
	if err := os.WriteFile(file, []byte(good+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	for _, strict := range []bool{false, true} {
		if got, err := loadAndroidAssetLinks(good, strict); err != nil || got != good {
			t.Fatalf("inline strict=%v: %q %v", strict, got, err)
		}
		if got, err := loadAndroidAssetLinks(file, strict); err != nil || got != good {
			t.Fatalf("file strict=%v: %q %v", strict, got, err)
		}
		if got, err := loadAndroidAssetLinks("", strict); err != nil || got != "" {
			t.Fatalf("unset strict=%v: %q %v", strict, got, err)
		}
	}
	bad := map[string]string{"missing file": filepath.Join(t.TempDir(), "none.json"), "not an array": `{"a":1}`, "truncated": `[{"a"`, "empty array": `[]`}
	for name, raw := range bad {
		if got, err := loadAndroidAssetLinks(raw, true); err == nil || got != "" {
			t.Errorf("%s: hosted/multi must refuse, got %q %v", name, got, err)
		}
		if got, err := loadAndroidAssetLinks(raw, false); err != nil || got != "" {
			t.Errorf("%s: single-tenant must ignore, got %q %v", name, got, err)
		}
	}
}
