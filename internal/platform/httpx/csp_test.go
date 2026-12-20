package httpx_test

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/aaronl1011/letterbox/internal/platform/httpx"
)

func TestRouteLevelCSPOverride(t *testing.T) {
	mux := http.NewServeMux()
	mux.HandleFunc("GET /shell", func(w http.ResponseWriter, _ *http.Request) {
		_, _ = w.Write([]byte("shell"))
	})
	mux.Handle("GET /body", httpx.WithCSP(httpx.SandboxedBodyCSP)(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_, _ = w.Write([]byte("body"))
	})))

	h := httpx.Chain(mux, httpx.WithSecurityHeaders(httpx.SecurityOptions{}))

	recShell := httptest.NewRecorder()
	h.ServeHTTP(recShell, httptest.NewRequest(http.MethodGet, "/shell", nil))
	if got := recShell.Header().Get("Content-Security-Policy"); got != httpx.CSP {
		t.Fatalf("shell CSP = %q, want strict CSP", got)
	}

	recBody := httptest.NewRecorder()
	h.ServeHTTP(recBody, httptest.NewRequest(http.MethodGet, "/body", nil))
	got := recBody.Header().Get("Content-Security-Policy")
	if got != httpx.SandboxedBodyCSP {
		t.Fatalf("body CSP = %q, want SandboxedBodyCSP", got)
	}
	if !strings.Contains(got, "script-src 'none'") || !strings.Contains(got, "frame-ancestors 'self'") {
		t.Fatalf("SandboxedBodyCSP missing critical directives: %q", got)
	}
}
