package client

import (
	"bytes"
	"embed"
	"io/fs"
	"net/http"
)

// webFS is the custom UI, compiled into the binary: no build step, no
// node_modules, one artefact to ship.
//
//go:embed web
var webFS embed.FS

// uiHandler serves the embedded UI at / and leaves /api to the bridge. It hands
// the per-process API token to the page by substituting a placeholder in
// index.html; static assets are served unchanged.
func uiHandler(token string) http.Handler {
	sub, err := fs.Sub(webFS, "web")
	if err != nil {
		panic(err) // embed path is fixed at compile time
	}
	files := http.FileServer(http.FS(sub))
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Cache-Control", "no-cache")
		w.Header().Set("X-Content-Type-Options", "nosniff")
		w.Header().Set("X-Frame-Options", "DENY")
		w.Header().Set("Referrer-Policy", "no-referrer")
		if r.URL.Path == "/" || r.URL.Path == "/index.html" {
			page, err := fs.ReadFile(sub, "index.html")
			if err != nil {
				http.Error(w, "ui unavailable", http.StatusInternalServerError)
				return
			}
			w.Header().Set("Content-Type", "text/html; charset=utf-8")
			w.Write(bytes.ReplaceAll(page, []byte("__TSOPEN_TOKEN__"), []byte(token)))
			return
		}
		files.ServeHTTP(w, r)
	})
}
