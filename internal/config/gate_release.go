//go:build !kye2e && !kyhosted

package config

// multiTenantBuild is false in every shipped binary: LoadFromEnv refuses multi mode. Only the
// cross-app e2e run (gate_kye2e.go) and the private hosted build (gate_hosted.go) differ.
const multiTenantBuild = false

// HostedBuild is false outside the private hosted build.
const HostedBuild = false
