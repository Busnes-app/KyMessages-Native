//go:build !kyhosted

package web

import "testing"

// A public build serves only the Ky brand.
func TestPublicBuildServesKy(t *testing.T) { servedBrand(t, "KyMessages", "Krotri") }
