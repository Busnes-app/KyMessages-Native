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

// integrityPolicy makes the browser refuse any script without SRI; the hosted build's entry
// script carries it (vite.config.ts, ky-sri) and nothing else loads as a script.
const integrityPolicy = "blocked-destinations=(script)"

// WorkerSrc is added to the CSP: the inlined call workers (src/rtc/workers.inline.ts) start from blob: URLs.
const WorkerSrc = "; worker-src 'self' blob:"
