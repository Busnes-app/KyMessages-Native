package config_test

import (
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
