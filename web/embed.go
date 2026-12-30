package web

import (
	"encoding/json"
	"io/fs"
	"net/http"
	"strings"
)

// ProductName is the display name the build's ky-ui profile gives this product (KyMessages, or
// Krotri Chat in the hosted build). It is the default workspace name; KY_APP_NAME stays the
// capsule identity and is never shown.
var ProductName = func() string {
	var brand struct {
		Products map[string]struct{ Name string } `json:"products"`
	}
	if err := json.Unmarshal(brandJSON, &brand); err != nil || brand.Products["kymessage"].Name == "" {
		panic("web: brand.json names no kymessage product")
	}
	return brand.Products["kymessage"].Name
}()

// Handler returns an http.Handler that serves the embedded React PWA frontend with SPA fallback.
func Handler() http.Handler {
	sub, err := fs.Sub(distFS, distDir)
	if err != nil {
		panic(err)
	}
	fileServer := http.FileServer(http.FS(sub))

	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if integrityPolicy != "" {
			w.Header().Set("Integrity-Policy", integrityPolicy)
		}
		path := strings.TrimPrefix(r.URL.Path, "/")
		if path == "" {
			fileServer.ServeHTTP(w, r)
			return
		}

		// Check if file exists in dist
		f, err := sub.Open(path)
		if err == nil {
			_ = f.Close()
			if path == "sw.js" {
				// No cache on the way may hold back a new service worker.
				w.Header().Set("Cache-Control", "no-cache")
			}
			fileServer.ServeHTTP(w, r)
			return
		}

		// Fallback to index.html for SPA routing
		r.URL.Path = "/"
		fileServer.ServeHTTP(w, r)
	})
}
