package client

import (
	"embed"
	"io/fs"
	"net/http"
)

// webFS is the custom UI, compiled into the binary: no build step, no
// node_modules, one artefact to ship.
//
//go:embed web
var webFS embed.FS

// uiHandler serves the embedded UI at / and leaves /api to the bridge.
func uiHandler() http.Handler {
	sub, err := fs.Sub(webFS, "web")
	if err != nil {
		panic(err) // embed path is fixed at compile time
	}
	files := http.FileServer(http.FS(sub))
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Cache-Control", "no-cache")
		files.ServeHTTP(w, r)
	})
}
