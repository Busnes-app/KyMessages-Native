//go:build kyhosted

package config_test

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/Busnes-app/ky_server_base/internal/config"
)

// wantMultiTenantBuild is set by build tag, not read from the gate, so editing a gate file fails.
// Under kyhosted only TestHostedBuild* run (scripts/check-build-tags.sh).
const wantMultiTenantBuild = true

// The hosted build has no single-tenant mode: unset, empty, single or anything else stops it.
func TestHostedBuildMode(t *testing.T) {
	const want = "this is a hosted build: KY_TENANCY_MODE=multi is required"
	for _, mode := range []string{"unset", "", "single", "Multi", "multi ", "bogus"} {
		t.Run(mode, func(t *testing.T) {
			completeMultiEnv(t)
			t.Setenv("KY_KYIDENTITY_ISSUER", "https://id.krotri.app")
			t.Setenv("KY_TENANCY_MODE", mode)
			if mode == "unset" {
				os.Unsetenv("KY_TENANCY_MODE")
			}
			if _, err := config.LoadFromEnv(); err == nil || err.Error() != want {
				t.Errorf("LoadFromEnv: got %v, want %q", err, want)
			}
			if _, err := config.LoadForMaintenance(); err == nil || err.Error() != want {
				t.Errorf("LoadForMaintenance: got %v, want %q", err, want)
			}
		})
	}
}

// The hosted build serves exactly the compiled-in issuer hosts, nothing near them.
func TestHostedBuildIssuer(t *testing.T) {
	for issuer, ok := range map[string]bool{
		"https://id.krotri.app":             true,
		"https://id.krotri.app/":            true,
		"https://ID.Krotri.APP":             true,
		"https://id.staging.krotri.app":     true,
		"":                                  false,
		"https://id.e2e.test":               false,
		"https://id.example.com":            false,
		"https://krotri.app":                false,
		"https://evil.id.krotri.app":        false,
		"https://id.krotri.app.example.com": false,
		"https://id.krotri.app:8443":        false,
		"https://id.krotri.app:443":         false,
		"http://id.krotri.app":              false,
		"https://user@id.krotri.app":        false,
		"https://id.krotri.app/realm":       false,
		"https://id.krotri.app?x=1":         false,
		"https://id.krotri.app#x":           false,
		"://bad":                            false,
	} {
		t.Run(issuer, func(t *testing.T) {
			completeMultiEnv(t)
			t.Setenv("KY_KYIDENTITY_ISSUER", issuer)
			cfg, err := config.LoadFromEnv()
			if ok && (err != nil || !cfg.Tenancy.IsMultiTenant()) {
				t.Fatalf("err = %v, want a multi-tenant config", err)
			}
			if !ok && (err == nil || !strings.Contains(err.Error(), "this is a hosted build: the issuer must be https://id.krotri.app or https://id.staging.krotri.app")) {
				t.Fatalf("err = %v, want the hosted issuer refusal", err)
			}
		})
	}
}

// The suite moved from Zentri to Krotri (2 Dec 2026): the old issuer hosts are refused.
func TestHostedBuildRefusesZentri(t *testing.T) {
	for _, issuer := range []string{"https://id.zentri.me", "https://id.zentri.me/", "https://id.staging.zentri.me"} {
		t.Run(issuer, func(t *testing.T) {
			completeMultiEnv(t)
			t.Setenv("KY_KYIDENTITY_ISSUER", issuer)
			if _, err := config.LoadFromEnv(); err == nil || !strings.Contains(err.Error(), "this is a hosted build: the issuer must be") {
				t.Fatalf("err = %v, want the hosted issuer refusal", err)
			}
		})
	}
}

// kyhosted lifts only the release refusal: every other multi requirement still holds.
func TestHostedBuildKeepsMultiChecks(t *testing.T) {
	completeMultiEnv(t)
	t.Setenv("KY_KYIDENTITY_ISSUER", "https://id.krotri.app")
	t.Setenv("KY_CELLS", "")
	if _, err := config.LoadFromEnv(); err == nil {
		t.Fatal("hosted build started without KY_CELLS")
	}
	t.Setenv("KY_CELLS", "e2e-1")
	for _, k := range []string{"ENDPOINT", "REGION", "BUCKET", "ACCESS_KEY", "SECRET", "SEAL_KEY_FILE"} {
		t.Setenv("KY_ATTACHMENTS_S3_"+k, "")
	}
	if _, err := config.LoadFromEnv(); err == nil || err.Error() != "KY_TENANCY_MODE=multi requires object storage (KY_ATTACHMENTS_S3_*)" {
		t.Fatalf("err = %v, want the object storage requirement", err)
	}
}

// A hosted start refuses a bad, missing or empty (`[]`) assetlinks value.
func TestHostedBuildRefusesBadAssetLinks(t *testing.T) {
	for name, raw := range map[string]string{
		"bad":     `{"not":"an array"}`,
		"missing": filepath.Join(t.TempDir(), "none.json"),
		"empty":   `[]`,
	} {
		t.Run(name, func(t *testing.T) {
			completeMultiEnv(t)
			t.Setenv("KY_KYIDENTITY_ISSUER", "https://id.krotri.app")
			t.Setenv("KY_ANDROID_ASSETLINKS_JSON", raw)
			if _, err := config.LoadFromEnv(); err == nil || !strings.Contains(err.Error(), "KY_ANDROID_ASSETLINKS_JSON") {
				t.Fatalf("hosted start accepted %s assetlinks: %v", name, err)
			}
		})
	}
}

// The hosted build has no push relay (spec §4.7): a set PUSH_RELAY_URL stops it, with or
// without the direct sender; the direct sender alone loads.
func TestHostedBuildRefusesPushRelay(t *testing.T) {
	file := writeSAFile(t, serviceAccountJSON(t, testSAKey(t, 2048), nil), 0o440)
	for _, fcm := range []string{"", file} {
		completeMultiEnv(t)
		t.Setenv("KY_KYIDENTITY_ISSUER", "https://id.krotri.app")
		t.Setenv(config.FCMServiceAccountFileEnv, fcm)
		t.Setenv("PUSH_RELAY_URL", "https://fcm.relay.example")
		if _, err := config.LoadFromEnv(); err == nil || !strings.HasPrefix(err.Error(), "PUSH_RELAY_URL: this is a hosted build: push never goes through a relay") {
			t.Fatalf("fcm %q: %v, want the hosted relay refusal", fcm, err)
		}
		t.Setenv("PUSH_RELAY_URL", "")
		cfg, err := config.LoadFromEnv()
		if err != nil || (cfg.Push.FCMServiceAccount != nil) != (fcm != "") {
			t.Fatalf("fcm %q without relay: %v", fcm, err)
		}
	}
}

// The hosted build expires retained versions with the bucket (35 days) unless set otherwise.
func TestHostedBuildRetainedVersionTTL(t *testing.T) {
	completeMultiEnv(t)
	t.Setenv("KY_KYIDENTITY_ISSUER", "https://id.krotri.app")
	t.Setenv("KY_ATTACHMENTS_RETAINED_VERSION_TTL", "")
	cfg, err := config.LoadFromEnv()
	if err != nil || cfg.Attachments.RetainedVersionTTL != config.HostedRetainedVersionTTL || config.HostedRetainedVersionTTL != 35*24*time.Hour {
		t.Fatalf("hosted default: %v %v", cfg, err)
	}
	t.Setenv("KY_ATTACHMENTS_RETAINED_VERSION_TTL", "720h")
	if cfg, err := config.LoadFromEnv(); err != nil || cfg.Attachments.RetainedVersionTTL != 720*time.Hour {
		t.Fatalf("hosted override: %v", err)
	}
}

// The hosted app key may not delete a version, so the hosted build erases by lifecycle unless
// told otherwise.
func TestHostedBuildLifecycleErasure(t *testing.T) {
	completeMultiEnv(t)
	t.Setenv("KY_KYIDENTITY_ISSUER", "https://id.krotri.app")
	t.Setenv("KY_ATTACHMENTS_S3_ERASURE", "")
	cfg, err := config.LoadFromEnv()
	if err != nil || !cfg.Attachments.ObjectStore.LifecycleErasure {
		t.Fatalf("hosted default: %v", err)
	}
	t.Setenv("KY_ATTACHMENTS_S3_ERASURE", "delete")
	if _, err := config.LoadFromEnv(); err == nil || !strings.Contains(err.Error(), "KY_ATTACHMENTS_S3_ERASURE=delete") {
		t.Fatalf("hosted build accepted delete-mode erasure: %v", err)
	}
	t.Setenv("KY_ATTACHMENTS_S3_ERASURE", "lifecycle")
	if cfg, err := config.LoadFromEnv(); err != nil || !cfg.Attachments.ObjectStore.LifecycleErasure {
		t.Fatalf("hosted explicit lifecycle: %v", err)
	}
}
