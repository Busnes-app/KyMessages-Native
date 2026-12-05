//go:build kyhosted

package web

import "testing"

// The private hosted build serves only the Krotri brand.
func TestHostedBuildServesKrotri(t *testing.T) { servedBrand(t, "Krotri Chat", "KyMessages") }
