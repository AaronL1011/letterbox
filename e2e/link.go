//go:build e2e

package e2e

import (
	"context"
	"net"
	"net/http"
	"net/http/httputil"
	"net/url"
	"sync"
	"testing"
)

// link is one browser profile's network connection to the app: an HTTP proxy the
// profile sends everything through (pages, its service worker, background sync),
// so a test can cut it (Offline) while other users stay connected. Browser
// offline emulation alone doesn't cover requests a service worker passes through.
type link struct {
	url string

	mu    sync.Mutex
	down  bool
	conns map[net.Conn]struct{}
}

// newLink proxies to target; given more (other nodes of a cluster), it fails
// over to the first that answers when target doesn't, as a load balancer would.
func newLink(t *testing.T, target string, more ...string) *link {
	t.Helper()
	var lc net.ListenConfig
	ln, err := lc.Listen(t.Context(), "tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	l := &link{url: "http://" + ln.Addr().String(), conns: map[net.Conn]struct{}{}}
	to, _ := url.Parse(target)
	proxy := &httputil.ReverseProxy{
		Rewrite: func(r *httputil.ProxyRequest) {
			r.SetURL(to)
			r.Out.Host = r.In.Host // the app sees the address the browser used
		},
		Transport:     failover(append([]string{to.Host}, hosts(more)...)),
		FlushInterval: -1, // streams pass straight through
		ErrorLog:      nil,
		ErrorHandler:  func(w http.ResponseWriter, _ *http.Request, _ error) { w.WriteHeader(http.StatusBadGateway) },
	}
	srv := &http.Server{
		Handler: proxy,
		ConnState: func(c net.Conn, s http.ConnState) {
			l.mu.Lock()
			defer l.mu.Unlock()
			switch s {
			case http.StateNew:
				if l.down {
					_ = c.Close()
					return
				}
				l.conns[c] = struct{}{}
			case http.StateClosed, http.StateHijacked:
				delete(l.conns, c)
			}
		},
	}
	go func() { _ = srv.Serve(ln) }()
	t.Cleanup(func() { _ = srv.Close() })
	return l
}

// set cuts the link (dropping every open connection, streams included) or
// restores it.
func (l *link) set(up bool) {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.down = !up
	if up {
		return
	}
	for c := range l.conns {
		_ = c.Close()
		delete(l.conns, c)
	}
}

func hosts(urls []string) []string {
	var out []string
	for _, u := range urls {
		if p, err := url.Parse(u); err == nil {
			out = append(out, p.Host)
		}
	}
	return out
}

// failover dials the first of addrs that accepts.
func failover(addrs []string) http.RoundTripper {
	tr := http.DefaultTransport.(*http.Transport).Clone()
	var d net.Dialer
	tr.DialContext = func(ctx context.Context, network, _ string) (net.Conn, error) {
		var err error
		for _, a := range addrs {
			var c net.Conn
			if c, err = d.DialContext(ctx, network, a); err == nil {
				return c, nil
			}
		}
		return nil, err
	}
	return tr
}
