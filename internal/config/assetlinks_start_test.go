package config_test

import (
	"path/filepath"
	"strings"
	"testing"

	"github.com/Busnes-app/ky_server_base/internal/config"
)

// A multi-tenant start refuses a bad, missing or empty assetlinks value; the hosted build's
// equivalent is TestHostedBuildRefusesBadAssetLinks.
func TestMultiTenantStartRefusesBadAssetLinks(t *testing.T) {
	for name, raw := range map[string]string{
		"bad":     `{"not":"an array"}`,
		"missing": filepath.Join(t.TempDir(), "none.json"),
		"empty":   `[]`,
	} {
		t.Run(name, func(t *testing.T) {
			completeMultiEnv(t)
			t.Setenv("KY_ANDROID_ASSETLINKS_JSON", raw)
			if _, err := config.LoadFromEnv(); err == nil || !strings.Contains(err.Error(), "KY_ANDROID_ASSETLINKS_JSON") {
				t.Fatalf("multi start accepted %s assetlinks: %v", name, err)
			}
		})
	}
}
