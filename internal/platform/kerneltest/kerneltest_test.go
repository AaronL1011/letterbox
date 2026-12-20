package kerneltest_test

import (
	"context"
	"net"
	"net/http"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/aaronl1011/letterbox/internal/platform/kerneltest"
)

// A connection a client dialled and never used (it lost a race to a connection
// that came free first) doesn't hold up the harness's stop: the server waits 5 s
// before it counts a new connection as idle.
func TestStopIsntHeldUpByAnUnusedConnection(t *testing.T) {
	h := kerneltest.Start(t)
	tr := h.Client().HTTP.Transport.(*http.Transport)
	dial, dials := tr.DialContext, atomic.Int32{}
	tr.DialContext = func(ctx context.Context, network, addr string) (net.Conn, error) {
		if dials.Add(1) == 2 {
			time.Sleep(200 * time.Millisecond) // the first request is done by then
		}
		return dial(context.WithoutCancel(ctx), network, addr)
	}
	var wg sync.WaitGroup
	for range 2 {
		wg.Go(func() {
			resp, err := h.Client().HTTP.Get(h.URL + "/healthz")
			if err != nil {
				t.Error(err)
				return
			}
			_ = resp.Body.Close()
		})
	}
	wg.Wait()
	time.Sleep(300 * time.Millisecond) // the second dial lands, unused
	if dials.Load() != 2 {
		t.Fatalf("%d dials, want 2", dials.Load())
	}
	start := time.Now()
	h.Stop(t)
	if d := time.Since(start); d > 2*time.Second {
		t.Fatalf("stop took %s", d)
	}
}
