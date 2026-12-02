// Package ui serves the embedded web dashboard at /ui.
//
// The page itself is static and served without auth; it reads the bearer
// token from the URL fragment (#token=..., never sent to the server) or asks
// for it, keeps it in localStorage, and calls the authenticated /v1 API.
package ui

import (
	_ "embed"
	"net/http"
)

//go:embed index.html
var page []byte

// Register mounts GET /ui and redirects / to it.
func Register(mux *http.ServeMux) {
	mux.HandleFunc("GET /ui", serve)
	mux.HandleFunc("GET /{$}", func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, "/ui", http.StatusFound)
	})
}

func serve(w http.ResponseWriter, _ *http.Request) {
	h := w.Header()
	h.Set("Content-Type", "text/html; charset=utf-8")
	h.Set("Cache-Control", "no-cache")
	h.Set("X-Content-Type-Options", "nosniff")
	h.Set("Referrer-Policy", "no-referrer")
	h.Set("X-Frame-Options", "DENY")
	h.Set("Content-Security-Policy", "default-src 'self'; script-src 'unsafe-inline'; style-src 'unsafe-inline'; connect-src 'self'; img-src 'self' data:; frame-ancestors 'none'; base-uri 'none'; form-action 'none'")
	_, _ = w.Write(page)
}
