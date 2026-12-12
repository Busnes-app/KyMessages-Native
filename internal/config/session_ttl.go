package config

import (
	"fmt"
	"os"
	"strings"
	"time"
)

const (
	// MinSessionTTL is the shortest configurable session lifetime.
	MinSessionTTL = time.Minute
	// MaxSingleTenantSessionTTL bounds KY_SESSION_TTL in single-tenant mode against timestamp overflow.
	MaxSingleTenantSessionTTL = 365 * 24 * time.Hour
)

func parseSessionTTL(key string) (time.Duration, bool, error) {
	raw := strings.TrimSpace(os.Getenv(key))
	if raw == "" {
		return 0, false, nil
	}
	d, err := time.ParseDuration(raw)
	if err != nil || d < MinSessionTTL {
		return 0, false, fmt.Errorf("%s: must be a positive Go duration of at least %s", key, MinSessionTTL)
	}
	return d, true, nil
}

// sessionTTLsFromEnv parses optional session lifetime overrides and enforces the hosted ceilings.
// Single-tenant keeps SingleTenantSessionTTL by default and refuses multi-only idle/native vars.
func sessionTTLsFromEnv(multi bool) (webAbs, webIdle, nativeAbs, nativeIdle time.Duration, err error) {
	webAbs, webAbsSet, err := parseSessionTTL("KY_SESSION_TTL")
	if err != nil {
		return 0, 0, 0, 0, err
	}
	if !multi {
		for _, key := range []string{"KY_SESSION_IDLE_TTL", "KY_NATIVE_SESSION_TTL", "KY_NATIVE_SESSION_IDLE_TTL"} {
			if strings.TrimSpace(os.Getenv(key)) != "" {
				return 0, 0, 0, 0, fmt.Errorf("%s is for KY_TENANCY_MODE=multi only", key)
			}
		}
		if !webAbsSet {
			return SingleTenantSessionTTL, 0, 0, 0, nil
		}
		if webAbs > MaxSingleTenantSessionTTL {
			return 0, 0, 0, 0, fmt.Errorf("KY_SESSION_TTL: %s exceeds maximum of %s", webAbs, MaxSingleTenantSessionTTL)
		}
		return webAbs, 0, 0, 0, nil
	}

	if !webAbsSet {
		webAbs = HostedWebSessionMaxTTL
	} else if webAbs > HostedWebSessionMaxTTL {
		return 0, 0, 0, 0, fmt.Errorf("KY_SESSION_TTL: %s exceeds hosted maximum of %s", webAbs, HostedWebSessionMaxTTL)
	}

	webIdle, webIdleSet, err := parseSessionTTL("KY_SESSION_IDLE_TTL")
	if err != nil {
		return 0, 0, 0, 0, err
	}
	if webIdleSet {
		if webIdle > HostedWebSessionIdleTTL {
			return 0, 0, 0, 0, fmt.Errorf("KY_SESSION_IDLE_TTL: %s exceeds hosted maximum of %s", webIdle, HostedWebSessionIdleTTL)
		}
		if webIdle > webAbs {
			return 0, 0, 0, 0, fmt.Errorf("KY_SESSION_IDLE_TTL (%s) cannot exceed KY_SESSION_TTL (%s)", webIdle, webAbs)
		}
	}

	nativeAbs, nativeAbsSet, err := parseSessionTTL("KY_NATIVE_SESSION_TTL")
	if err != nil {
		return 0, 0, 0, 0, err
	}
	if !nativeAbsSet {
		nativeAbs = HostedNativeSessionDefaultTTL
	} else if nativeAbs > HostedNativeSessionMaxTTL {
		return 0, 0, 0, 0, fmt.Errorf("KY_NATIVE_SESSION_TTL: %s exceeds hosted maximum of %s", nativeAbs, HostedNativeSessionMaxTTL)
	}

	nativeIdle, nativeIdleSet, err := parseSessionTTL("KY_NATIVE_SESSION_IDLE_TTL")
	if err != nil {
		return 0, 0, 0, 0, err
	}
	if nativeIdleSet {
		if nativeIdle > HostedNativeSessionIdleTTL {
			return 0, 0, 0, 0, fmt.Errorf("KY_NATIVE_SESSION_IDLE_TTL: %s exceeds hosted maximum of %s", nativeIdle, HostedNativeSessionIdleTTL)
		}
		if nativeIdle > nativeAbs {
			return 0, 0, 0, 0, fmt.Errorf("KY_NATIVE_SESSION_IDLE_TTL (%s) cannot exceed KY_NATIVE_SESSION_TTL (%s)", nativeIdle, nativeAbs)
		}
	}

	return webAbs, webIdle, nativeAbs, nativeIdle, nil
}
