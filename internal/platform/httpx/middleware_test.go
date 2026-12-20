package httpx

import (
	"bufio"
	"compress/gzip"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

// Event streams aren't compressed: a gzip writer per open stream costs the node
// far more than the bytes it saves.
func TestCompressionLeavesEventStreams(t *testing.T) {
	h := WithCompression()(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		_, _ = io.WriteString(w, strings.Repeat("data: one\n\n", 100))
	}))
	rec := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodGet, "/", nil)
	req.Header.Set("Accept-Encoding", "gzip")
	h.ServeHTTP(rec, req)
	if enc := rec.Header().Get("Content-Encoding"); enc != "" {
		t.Fatalf("event stream encoded %q", enc)
	}
}

func TestCompressionFlushes(t *testing.T) {
	step := make(chan struct{})
	h := WithCompression()(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/html")
		rc := http.NewResponseController(w)
		_, _ = io.WriteString(w, "data: one\n\n")
		if err := rc.Flush(); err != nil {
			t.Error(err)
		}
		<-step // the client must have received "one" before we continue
		_, _ = io.WriteString(w, "data: two\n\n")
	}))
	srv := httptest.NewServer(h)
	defer srv.Close()

	req, _ := http.NewRequest(http.MethodGet, srv.URL, nil)
	req.Header.Set("Accept-Encoding", "gzip") // explicit: disables transparent decompression
	res, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = res.Body.Close() }()
	if res.Header.Get("Content-Encoding") != "gzip" {
		t.Fatal("HTML should be gzipped")
	}
	zr, err := gzip.NewReader(res.Body)
	if err != nil {
		t.Fatal(err)
	}
	br := bufio.NewReader(zr)
	if line, _ := br.ReadString('\n'); line != "data: one\n" {
		t.Fatalf("first event not flushed through gzip: %q", line)
	}
	close(step)
	rest, _ := io.ReadAll(br)
	if !strings.Contains(string(rest), "data: two") {
		t.Fatalf("missing second event: %q", rest)
	}
}

func TestCompressionSkips(t *testing.T) {
	cases := map[string]http.HandlerFunc{
		"small body": func(w http.ResponseWriter, _ *http.Request) {
			w.Header().Set("Content-Type", "text/html")
			w.Header().Set("Content-Length", "5")
			_, _ = io.WriteString(w, "hello")
		},
		"pre-encoded": func(w http.ResponseWriter, _ *http.Request) {
			w.Header().Set("Content-Type", "text/css")
			w.Header().Set("Content-Encoding", "br")
			_, _ = io.WriteString(w, strings.Repeat("x", 2000))
		},
		"binary": func(w http.ResponseWriter, _ *http.Request) {
			w.Header().Set("Content-Type", "image/png")
			_, _ = w.Write(make([]byte, 2000))
		},
	}
	for name, fn := range cases {
		rec := httptest.NewRecorder()
		req := httptest.NewRequest(http.MethodGet, "/", nil)
		req.Header.Set("Accept-Encoding", "gzip")
		WithCompression()(fn).ServeHTTP(rec, req)
		if enc := rec.Header().Get("Content-Encoding"); enc == "gzip" {
			t.Errorf("%s: should not be gzipped", name)
		}
	}
}

func TestSecurityHeadersAndRequestID(t *testing.T) {
	h := Chain(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.WriteString(w, RequestID(r.Context()))
	}), WithRequestID(), WithSecurityHeaders(SecurityOptions{HSTS: true}))
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/", nil))
	if rec.Header().Get("Content-Security-Policy") != CSP || rec.Header().Get("Strict-Transport-Security") == "" {
		t.Fatal("missing security headers")
	}
	if id := rec.Header().Get("X-Request-Id"); id == "" || id != rec.Body.String() {
		t.Fatalf("request id not propagated: header=%q body=%q", id, rec.Body)
	}
}

func TestRecover(t *testing.T) {
	h := WithRecover(slog.New(slog.DiscardHandler))(http.HandlerFunc(func(http.ResponseWriter, *http.Request) {
		panic("boom")
	}))
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/", nil))
	if rec.Code != 500 {
		t.Fatalf("want 500, got %d", rec.Code)
	}
}

func TestCrossOriginProtection(t *testing.T) {
	h := WithCrossOriginProtection()(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {}))
	req := httptest.NewRequest(http.MethodPost, "/a/x", nil)
	req.Header.Set("Sec-Fetch-Site", "cross-site")
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	if rec.Code != http.StatusForbidden {
		t.Fatalf("cross-site POST should be rejected, got %d", rec.Code)
	}
	req = httptest.NewRequest(http.MethodPost, "/a/x", nil)
	req.Header.Set("Sec-Fetch-Site", "same-origin")
	rec = httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("same-origin POST should pass, got %d", rec.Code)
	}
}
