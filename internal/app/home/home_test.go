package home_test

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/aaronl1011/letterbox/internal/app/home"
	"github.com/aaronl1011/letterbox/internal/platform/config"
	"github.com/aaronl1011/letterbox/internal/platform/kernel"
)

func server(t *testing.T) http.Handler {
	t.Helper()
	cfg, err := config.LoadFrom(func(k string) string {
		return map[string]string{"APP_ENV": "test", "APP_LOG_LEVEL": "error"}[k]
	})
	if err != nil {
		t.Fatal(err)
	}
	k, err := kernel.New(cfg, home.Module())
	if err != nil {
		t.Fatal(err)
	}
	return k.Handler()
}

func TestRoutes(t *testing.T) {
	h := server(t)
	cases := []struct {
		path   string
		status int
		want   string
	}{
		{"/", 200, "<h1>"},
		{"/ping", 200, "pong"},
		{"/does-not-exist", 404, "Nothing here."},
	}
	for _, c := range cases {
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, c.path, nil))
		if rec.Code != c.status || !strings.Contains(rec.Body.String(), c.want) {
			t.Errorf("%s: got %d, body missing %q", c.path, rec.Code, c.want)
		}
	}
}

func TestReadinessBeforeServe(t *testing.T) {
	rec := httptest.NewRecorder()
	server(t).ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/readyz", nil))
	if rec.Code != http.StatusServiceUnavailable {
		t.Fatalf("not serving yet: want 503, got %d", rec.Code)
	}
}
