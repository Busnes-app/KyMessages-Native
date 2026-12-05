//go:build kyhosted

package web

import "embed"

// The private hosted build embeds the Krotri web app (`KY_BRAND=krotri`, web/hosted/dist) and
// profile.
//
//go:embed hosted/dist/*
var distFS embed.FS

//go:embed src/ky-ui/brand-krotri.json
var brandJSON []byte

const distDir = "hosted/dist"
