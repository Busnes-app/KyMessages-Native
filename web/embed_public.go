//go:build !kyhosted

package web

import "embed"

// The public build embeds the Ky web app and profile; a kyhosted build embeds Krotri
// (embed_hosted.go).
//
//go:embed dist/*
var distFS embed.FS

//go:embed src/ky-ui/brand.json
var brandJSON []byte

const distDir = "dist"

// integrityPolicy is empty in the public build: it keeps chunked, un-hashed scripts.
const integrityPolicy = ""

// WorkerSrc adds nothing to the CSP: the public build's workers are files.
const WorkerSrc = ""
