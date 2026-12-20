//go:build pprof

package main

// Profiling, for builds tagged pprof only (`go build -tags pprof ./cmd/app`):
// net/http/pprof on its own listener at APP_PPROF_ADDR (default localhost:6060),
// never on the app's.

import (
	"net/http"
	_ "net/http/pprof" //nolint:gosec // opt-in build, its own listener
	"os"
	"time"
)

func init() {
	addr := os.Getenv("APP_PPROF_ADDR")
	if addr == "" {
		addr = "localhost:6060"
	}
	srv := &http.Server{Addr: addr, ReadHeaderTimeout: 5 * time.Second}
	go func() { _ = srv.ListenAndServe() }()
}
