package cluster

import (
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

func node(name string) (*Node, *httptest.Server) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/readyz" {
			w.WriteHeader(http.StatusNoContent)
			return
		}
		_, _ = io.WriteString(w, name+" "+r.Host)
	}))
	return &Node{Name: name, URL: srv.URL}, srv
}

// A node that's gone before the health check notices costs no request that can
// be retried, and the app sees the origin the browser used.
func TestProxyMovesOnFromAGoneNode(t *testing.T) {
	a, sa := node("a")
	defer sa.Close()
	b, sb := node("b")
	sb.Close() // gone, but still marked up

	front := httptest.NewServer(Proxy(t.Context(), []*Node{a, b}))
	defer front.Close()
	for range 4 {
		resp, err := http.Get(front.URL + "/")
		if err != nil {
			t.Fatal(err)
		}
		body, _ := io.ReadAll(resp.Body)
		_ = resp.Body.Close()
		if resp.StatusCode != http.StatusOK || !strings.HasPrefix(string(body), "a "+strings.TrimPrefix(front.URL, "http://")) {
			t.Fatalf("got %d %q", resp.StatusCode, body)
		}
	}

	// A request with a body isn't replayed (the body is spent): with only the
	// gone node left, it fails rather than going anywhere twice.
	sa.Close()
	resp, err := http.Post(front.URL+"/a/x", "text/plain", strings.NewReader("once"))
	if err != nil {
		t.Fatal(err)
	}
	_ = resp.Body.Close()
	if resp.StatusCode != http.StatusBadGateway {
		t.Fatalf("POST to no node: %d", resp.StatusCode)
	}
}
