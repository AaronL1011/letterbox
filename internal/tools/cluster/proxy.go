package cluster

import (
	"context"
	"errors"
	"net"
	"net/http"
	"net/http/httputil"
	"net/url"
	"sync/atomic"
	"time"
)

// Proxy is a small load balancer: each request goes to the next node that's
// up (checked every half second at /readyz), with no stickiness at all, so a
// page, its stream and its next click usually land on different nodes. That's
// on purpose: the app needs no affinity (read-your-writes follows the seen
// cookie, and streams resume from their cursor). A request without a body
// that finds its node gone moves on to the next one. It runs until ctx ends.
func Proxy(ctx context.Context, nodes []*Node) http.Handler {
	b := &balancer{next: http.DefaultTransport}
	for _, n := range nodes {
		u, _ := url.Parse(n.URL)
		t := &target{node: n, url: u}
		t.up.Store(true)
		b.targets = append(b.targets, t)
	}
	go b.watch(ctx)
	return &httputil.ReverseProxy{
		Rewrite: func(r *httputil.ProxyRequest) {
			r.Out.URL.Scheme = "http" // the balancer picks the host
			r.Out.Host = r.In.Host    // the app sees the origin the browser used
			r.SetXForwarded()
		},
		Transport:     b,
		FlushInterval: -1, // streams pass straight through
		ErrorHandler: func(w http.ResponseWriter, _ *http.Request, _ error) {
			http.Error(w, "no node is up", http.StatusBadGateway)
		},
	}
}

type target struct {
	node *Node
	url  *url.URL
	up   atomic.Bool
}

type balancer struct {
	targets []*target
	turn    atomic.Uint64
	next    http.RoundTripper
}

func (b *balancer) watch(ctx context.Context) {
	tick := time.NewTicker(500 * time.Millisecond)
	defer tick.Stop()
	for {
		for _, t := range b.targets {
			t.up.Store(t.node.Up(ctx))
		}
		select {
		case <-ctx.Done():
			return
		case <-tick.C:
		}
	}
}

func (b *balancer) RoundTrip(r *http.Request) (*http.Response, error) {
	start := b.turn.Add(1)
	err := errors.New("no node is up")
	for i := range uint64(len(b.targets)) {
		t := b.targets[(start+i)%uint64(len(b.targets))]
		if !t.up.Load() {
			continue
		}
		r.URL.Host = t.url.Host
		var resp *http.Response
		resp, err = b.next.RoundTrip(r)
		var op *net.OpError
		if err == nil || !errors.As(err, &op) || op.Op != "dial" || (r.Body != nil && r.Body != http.NoBody) {
			return resp, err
		}
		t.up.Store(false) // refused: gone since the last check
	}
	return nil, err
}
