#!/usr/bin/env bash
# The kye2e build tag opens multi-tenant startup for the cross-app e2e run
# (internal/config/gate_kye2e.go), and kyhosted for the private hosted build (gate_hosted.go,
# ky-kubernetes docs/HOSTED-BUILD.md). They may appear only in the gate files and their test
# twins, e2e/ and these checks. Release build inputs carry no build tags at all: a TAGS or
# GOFLAGS argument could pass either unnamed. The hosted build refuses every mode but multi,
# every issuer but its own and every single-tenant command, and does not compile with kye2e.
set -euo pipefail
cd "$(dirname "$0")/.."
allowed='^(internal/config/gate_(release|kye2e|hosted)(_test)?\.go|cmd/server/gate_(release|hosted)_test\.go|e2e/.*|scripts/check-(build-tags|release-build)\.sh|\.github/workflows/ci\.yml|.*\.md)$'
bad=$(git grep -l -e kye2e -e kyhosted -- . | grep -Ev "$allowed" || true)
if [ -n "$bad" ]; then
  echo "kye2e or kyhosted outside the gate files and checks:" >&2; echo "$bad" >&2; exit 1
fi
mapfile -t release < <(git ls-files 'Dockerfile*' '*/Dockerfile*' Makefile 'docker-compose*.yml' .github/workflows/release-image.yml)
[ "${#release[@]}" -gt 0 ] || { echo "no release build inputs found" >&2; exit 1; }
if hits=$(git grep -nE -e '(^|[^[:alnum:]_-])--?tags|kye2e|kyhosted|GOFLAGS' -- "${release[@]}"); then
  echo "build tags in a release build input:" >&2; echo "$hits" >&2; exit 1
fi

# The three gate files say what they must.
grep -qx '//go:build !kye2e && !kyhosted' internal/config/gate_release.go &&
  grep -qx 'const multiTenantBuild = false' internal/config/gate_release.go && grep -qx 'const HostedBuild = false' internal/config/gate_release.go ||
  { echo "internal/config/gate_release.go must be //go:build !kye2e && !kyhosted with both constants false" >&2; exit 1; }
grep -qx '//go:build kye2e && !kyhosted' internal/config/gate_kye2e.go &&
  grep -qx 'const multiTenantBuild = true' internal/config/gate_kye2e.go && grep -qx 'const HostedBuild = false' internal/config/gate_kye2e.go ||
  { echo "internal/config/gate_kye2e.go must be //go:build kye2e && !kyhosted with multiTenantBuild true, HostedBuild false" >&2; exit 1; }
grep -qx '//go:build kyhosted && !kye2e' internal/config/gate_hosted.go &&
  grep -qx 'const multiTenantBuild = true' internal/config/gate_hosted.go && grep -qx 'const HostedBuild = true' internal/config/gate_hosted.go ||
  { echo "internal/config/gate_hosted.go must be //go:build kyhosted && !kye2e with both constants true" >&2; exit 1; }

go vet -tags kyhosted ./...
go test -count=1 -run '^TestHostedCommands$' ./cmd/server/
go test -count=1 -tags kyhosted -run '^TestHostedBuild|^TestHostedCommands$' ./internal/config/ ./cmd/server/
if out=$(go build -tags kye2e,kyhosted ./internal/config/ 2>&1); then
  echo "kye2e and kyhosted together compiled; they must not" >&2; exit 1
fi
grep -q 'undefined: multiTenantBuild' <<<"$out" || { echo "kye2e,kyhosted failed for another reason:" >&2; echo "$out" >&2; exit 1; }
echo "kye2e and kyhosted confined to the gate files and checks; the hosted gate holds"
