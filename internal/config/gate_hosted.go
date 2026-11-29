//go:build kyhosted && !kye2e

package config

// The private hosted build (ky-kubernetes docs/HOSTED-BUILD.md). It runs only
// KY_TENANCY_MODE=multi, and only with one of hostedIssuerHosts. No public image carries it:
// scripts/check-release-build.sh refuses one that does. With kye2e as well, nothing compiles.
const multiTenantBuild = true

const HostedBuild = true
