package config_test

import (
	"strings"
	"testing"
	"time"

	"github.com/Busnes-app/ky_server_base/internal/config"
)

func TestHostedSessionCeilingsConfig(t *testing.T) {
	t.Parallel()

	single := config.TenancyConfig{Mode: config.TenancySingle}
	multi := config.TenancyConfig{Mode: config.TenancyMulti, StaffOrgID: "00000000-0000-4000-8000-000000000001"}

	// Single-tenant configuration is returned unchanged.
	base := config.SecurityConfig{SessionTTL: 7 * 24 * time.Hour}
	if got := base.EffectiveForTenancy(single); got.SessionTTL != 7*24*time.Hour || got.SessionIdleTTL != 0 || got.NativeSessionTTL != 0 {
		t.Fatalf("single-tenant config changed: %+v", got)
	}

	// Multi-tenant clamps 7d web session down to 24h absolute / 8h idle, and keeps native at 7d default (<= 14d/30d).
	got := base.EffectiveForTenancy(multi)
	if got.SessionTTL != config.HostedWebSessionMaxTTL {
		t.Errorf("multi SessionTTL = %v, want %v", got.SessionTTL, config.HostedWebSessionMaxTTL)
	}
	if got.SessionIdleTTL != config.HostedWebSessionIdleTTL {
		t.Errorf("multi SessionIdleTTL = %v, want %v", got.SessionIdleTTL, config.HostedWebSessionIdleTTL)
	}
	if got.NativeSessionTTL != config.HostedNativeSessionDefaultTTL {
		t.Errorf("multi NativeSessionTTL = %v, want %v", got.NativeSessionTTL, config.HostedNativeSessionDefaultTTL)
	}
	if got.NativeSessionIdleTTL != 0 {
		t.Errorf("multi NativeSessionIdleTTL = %v, want 0 (7d <= 14d)", got.NativeSessionIdleTTL)
	}

	// Oversized overrides are clamped to the hosted ceilings.
	oversized := config.SecurityConfig{
		SessionTTL:           30 * 24 * time.Hour,
		SessionIdleTTL:       24 * time.Hour,
		NativeSessionTTL:     90 * 24 * time.Hour,
		NativeSessionIdleTTL: 30 * 24 * time.Hour,
	}.EffectiveForTenancy(multi)
	if oversized.SessionTTL != 24*time.Hour || oversized.SessionIdleTTL != 8*time.Hour {
		t.Errorf("oversized web not clamped: abs=%v idle=%v", oversized.SessionTTL, oversized.SessionIdleTTL)
	}
	if oversized.NativeSessionTTL != 30*24*time.Hour || oversized.NativeSessionIdleTTL != 14*24*time.Hour {
		t.Errorf("oversized native not clamped: abs=%v idle=%v", oversized.NativeSessionTTL, oversized.NativeSessionIdleTTL)
	}

	// Native abs > 14d without explicit idle still enforces 14d idle ceiling.
	nativeNoIdle := config.SecurityConfig{
		NativeSessionTTL: 30 * 24 * time.Hour,
	}.EffectiveForTenancy(multi)
	if nativeNoIdle.NativeSessionIdleTTL != 14*24*time.Hour {
		t.Errorf("native 30d with 0 idle: got idle=%v, want 14d", nativeNoIdle.NativeSessionIdleTTL)
	}

	// Stricter limits stay stricter.
	strict := config.SecurityConfig{
		SessionTTL:           4 * time.Hour,
		SessionIdleTTL:       2 * time.Hour,
		NativeSessionTTL:     3 * 24 * time.Hour,
		NativeSessionIdleTTL: 24 * time.Hour,
	}.EffectiveForTenancy(multi)
	if strict.SessionTTL != 4*time.Hour || strict.SessionIdleTTL != 2*time.Hour ||
		strict.NativeSessionTTL != 3*24*time.Hour || strict.NativeSessionIdleTTL != 24*time.Hour {
		t.Errorf("stricter limits were loosened: %+v", strict)
	}
}

func TestSessionTTLEnvMultiTenant(t *testing.T) {
	t.Run("defaults when unset", func(t *testing.T) {
		completeMultiEnv(t)
		cfg, err := config.LoadForTenancy(config.TenancyMulti)
		if err != nil {
			t.Fatalf("LoadForTenancy: %v", err)
		}
		if cfg.Security.SessionTTL != 24*time.Hour || cfg.Security.SessionIdleTTL != 8*time.Hour {
			t.Errorf("web defaults = (%v, %v), want (24h, 8h)", cfg.Security.SessionTTL, cfg.Security.SessionIdleTTL)
		}
		if cfg.Security.NativeSessionTTL != 7*24*time.Hour || cfg.Security.NativeSessionIdleTTL != 0 {
			t.Errorf("native defaults = (%v, %v), want (168h, 0)", cfg.Security.NativeSessionTTL, cfg.Security.NativeSessionIdleTTL)
		}
	})

	t.Run("explicit hosted pins at ceiling and default", func(t *testing.T) {
		completeMultiEnv(t)
		t.Setenv("KY_SESSION_TTL", "24h")
		t.Setenv("KY_SESSION_IDLE_TTL", "8h")
		t.Setenv("KY_NATIVE_SESSION_TTL", "168h")
		t.Setenv("KY_NATIVE_SESSION_IDLE_TTL", "168h")
		cfg, err := config.LoadForTenancy(config.TenancyMulti)
		if err != nil {
			t.Fatalf("LoadForTenancy: %v", err)
		}
		if cfg.Security.SessionTTL != 24*time.Hour || cfg.Security.SessionIdleTTL != 8*time.Hour ||
			cfg.Security.NativeSessionTTL != 168*time.Hour || cfg.Security.NativeSessionIdleTTL != 168*time.Hour {
			t.Errorf("unexpected explicit pins: %+v", cfg.Security)
		}
	})

	t.Run("native ceiling 30d/14d accepted and 30d without idle gets 14d idle", func(t *testing.T) {
		completeMultiEnv(t)
		t.Setenv("KY_NATIVE_SESSION_TTL", "720h")
		t.Setenv("KY_NATIVE_SESSION_IDLE_TTL", "336h")
		cfg, err := config.LoadForTenancy(config.TenancyMulti)
		if err != nil {
			t.Fatalf("LoadForTenancy 30d/14d: %v", err)
		}
		if cfg.Security.NativeSessionTTL != 30*24*time.Hour || cfg.Security.NativeSessionIdleTTL != 14*24*time.Hour {
			t.Errorf("native 30d/14d = (%v, %v)", cfg.Security.NativeSessionTTL, cfg.Security.NativeSessionIdleTTL)
		}

		t.Setenv("KY_NATIVE_SESSION_IDLE_TTL", "")
		cfg, err = config.LoadForTenancy(config.TenancyMulti)
		if err != nil {
			t.Fatalf("LoadForTenancy 30d/unset: %v", err)
		}
		if cfg.Security.NativeSessionTTL != 30*24*time.Hour || cfg.Security.NativeSessionIdleTTL != 14*24*time.Hour {
			t.Errorf("native 30d/unset = (%v, %v), want (720h, 336h)", cfg.Security.NativeSessionTTL, cfg.Security.NativeSessionIdleTTL)
		}
	})

	t.Run("stricter env values respected and web idle clamped to shorter abs", func(t *testing.T) {
		completeMultiEnv(t)
		t.Setenv("KY_SESSION_TTL", "4h")
		t.Setenv("KY_SESSION_IDLE_TTL", "2h")
		t.Setenv("KY_NATIVE_SESSION_TTL", "72h")
		t.Setenv("KY_NATIVE_SESSION_IDLE_TTL", "24h")
		cfg, err := config.LoadForTenancy(config.TenancyMulti)
		if err != nil {
			t.Fatalf("LoadForTenancy strict: %v", err)
		}
		if cfg.Security.SessionTTL != 4*time.Hour || cfg.Security.SessionIdleTTL != 2*time.Hour ||
			cfg.Security.NativeSessionTTL != 72*time.Hour || cfg.Security.NativeSessionIdleTTL != 24*time.Hour {
			t.Errorf("strict env altered: %+v", cfg.Security)
		}

		t.Setenv("KY_SESSION_IDLE_TTL", "")
		cfg, err = config.LoadForTenancy(config.TenancyMulti)
		if err != nil {
			t.Fatalf("LoadForTenancy strict abs only: %v", err)
		}
		if cfg.Security.SessionTTL != 4*time.Hour || cfg.Security.SessionIdleTTL != 4*time.Hour {
			t.Errorf("strict abs with unset idle = (%v, %v), want (4h, 4h)", cfg.Security.SessionTTL, cfg.Security.SessionIdleTTL)
		}
	})

	rejectCases := []struct {
		name    string
		env     map[string]string
		wantSub string
	}{
		{"web abs over 24h", map[string]string{"KY_SESSION_TTL": "24h1s"}, "KY_SESSION_TTL"},
		{"web abs 7d", map[string]string{"KY_SESSION_TTL": "168h"}, "KY_SESSION_TTL"},
		{"web idle over 8h", map[string]string{"KY_SESSION_IDLE_TTL": "8h1s"}, "KY_SESSION_IDLE_TTL"},
		{"web idle > abs", map[string]string{"KY_SESSION_TTL": "4h", "KY_SESSION_IDLE_TTL": "5h"}, "KY_SESSION_IDLE_TTL"},
		{"native abs over 30d", map[string]string{"KY_NATIVE_SESSION_TTL": "720h1s"}, "KY_NATIVE_SESSION_TTL"},
		{"native idle over 14d", map[string]string{"KY_NATIVE_SESSION_TTL": "720h", "KY_NATIVE_SESSION_IDLE_TTL": "336h1s"}, "KY_NATIVE_SESSION_IDLE_TTL"},
		{"native idle > explicit abs", map[string]string{"KY_NATIVE_SESSION_TTL": "48h", "KY_NATIVE_SESSION_IDLE_TTL": "72h"}, "KY_NATIVE_SESSION_IDLE_TTL"},
		{"native idle > default 7d abs", map[string]string{"KY_NATIVE_SESSION_IDLE_TTL": "240h"}, "KY_NATIVE_SESSION_IDLE_TTL"},
		{"web abs zero", map[string]string{"KY_SESSION_TTL": "0s"}, "KY_SESSION_TTL"},
		{"web idle zero", map[string]string{"KY_SESSION_IDLE_TTL": "0"}, "KY_SESSION_IDLE_TTL"},
		{"web abs negative", map[string]string{"KY_SESSION_TTL": "-1h"}, "KY_SESSION_TTL"},
		{"web abs below min", map[string]string{"KY_SESSION_TTL": "30s"}, "KY_SESSION_TTL"},
		{"native non-go unit 7d", map[string]string{"KY_NATIVE_SESSION_TTL": "7d"}, "KY_NATIVE_SESSION_TTL"},
		{"native idle unparseable", map[string]string{"KY_NATIVE_SESSION_IDLE_TTL": "bogus"}, "KY_NATIVE_SESSION_IDLE_TTL"},
	}
	for _, tc := range rejectCases {
		t.Run("reject_"+tc.name, func(t *testing.T) {
			completeMultiEnv(t)
			for k, v := range tc.env {
				t.Setenv(k, v)
			}
			if _, err := config.LoadForTenancy(config.TenancyMulti); err == nil || !strings.Contains(err.Error(), tc.wantSub) {
				t.Fatalf("LoadForTenancy(%v): got err=%v, want error naming %q", tc.env, err, tc.wantSub)
			}
		})
	}
}

func TestSessionTTLEnvSingleTenant(t *testing.T) {
	t.Run("default unchanged", func(t *testing.T) {
		t.Setenv("KY_DATA_DIR", t.TempDir())
		t.Setenv("KY_TENANCY_MODE", "single")
		t.Setenv("KY_DB_DRIVER", "sqlite")
		t.Setenv("KY_KYIDENTITY_ISSUER", "")
		cfg, err := config.LoadForTenancy(config.TenancySingle)
		if err != nil {
			t.Fatalf("LoadForTenancy single: %v", err)
		}
		if cfg.Security.SessionTTL != config.SingleTenantSessionTTL || cfg.Security.SessionIdleTTL != 0 ||
			cfg.Security.NativeSessionTTL != 0 || cfg.Security.NativeSessionIdleTTL != 0 {
			t.Errorf("single-tenant defaults changed: %+v", cfg.Security)
		}
	})

	t.Run("custom KY_SESSION_TTL allowed", func(t *testing.T) {
		t.Setenv("KY_DATA_DIR", t.TempDir())
		t.Setenv("KY_TENANCY_MODE", "single")
		t.Setenv("KY_DB_DRIVER", "sqlite")
		t.Setenv("KY_SESSION_TTL", "48h")
		cfg, err := config.LoadForTenancy(config.TenancySingle)
		if err != nil {
			t.Fatalf("LoadForTenancy single 48h: %v", err)
		}
		if cfg.Security.SessionTTL != 48*time.Hour {
			t.Errorf("single SessionTTL = %v, want 48h", cfg.Security.SessionTTL)
		}
	})

	for _, envVar := range []string{"KY_SESSION_IDLE_TTL", "KY_NATIVE_SESSION_TTL", "KY_NATIVE_SESSION_IDLE_TTL"} {
		t.Run("refuses_multi_only_"+envVar, func(t *testing.T) {
			t.Setenv("KY_DATA_DIR", t.TempDir())
			t.Setenv("KY_TENANCY_MODE", "single")
			t.Setenv("KY_DB_DRIVER", "sqlite")
			t.Setenv(envVar, "8h")
			if _, err := config.LoadForTenancy(config.TenancySingle); err == nil || !strings.Contains(err.Error(), envVar) {
				t.Fatalf("single-tenant accepted %s: err=%v", envVar, err)
			}
		})
	}

	for _, bad := range []string{"0", "-1h", "30s", "notaduration", "9000h"} {
		t.Run("refuses_bad_KY_SESSION_TTL_"+bad, func(t *testing.T) {
			t.Setenv("KY_DATA_DIR", t.TempDir())
			t.Setenv("KY_TENANCY_MODE", "single")
			t.Setenv("KY_DB_DRIVER", "sqlite")
			t.Setenv("KY_SESSION_TTL", bad)
			if _, err := config.LoadForTenancy(config.TenancySingle); err == nil || !strings.Contains(err.Error(), "KY_SESSION_TTL") {
				t.Fatalf("single-tenant accepted KY_SESSION_TTL=%q: err=%v", bad, err)
			}
		})
	}
}
