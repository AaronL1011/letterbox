// Package home serves the landing page and a tiny htmx round-trip demo.
package home

import (
	"net/http"
	"time"

	"github.com/aaronl1011/letterbox/internal/platform/httpx"
	"github.com/aaronl1011/letterbox/internal/platform/kernel"
)

// Module registers the home routes.
func Module() kernel.Module {
	return kernel.ModuleFunc{ID: "home", Fn: func(k *kernel.Kernel) error {
		k.HandleFunc("GET /{$}", index)
		k.HandleFunc("GET /ping", ping)
		k.HandleFunc("/", notFound)
		return nil
	}}
}

func index(w http.ResponseWriter, r *http.Request) {
	httpx.Render(w, r, http.StatusOK, Index())
}

func ping(w http.ResponseWriter, r *http.Request) {
	httpx.Render(w, r, http.StatusOK, Pong(time.Now()))
}

func notFound(w http.ResponseWriter, r *http.Request) {
	httpx.Render(w, r, http.StatusNotFound, NotFound(r.URL.Path))
}
