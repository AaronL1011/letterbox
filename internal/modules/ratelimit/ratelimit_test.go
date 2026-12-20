package ratelimit_test

import (
	"context"
	"log/slog"
	"net/http"
	"net/url"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/aaronl1011/letterbox/internal/modules/ratelimit"
	"github.com/aaronl1011/letterbox/internal/platform/bus"
	"github.com/aaronl1011/letterbox/internal/platform/kerneltest"
	"github.com/aaronl1011/letterbox/internal/platform/limit"
)

func TestLocalBurst(t *testing.T) {
	l := ratelimit.NewLocal()
	r := limit.Per(2, time.Hour)
	for i, want := range []bool{true, true, false} {
		if ok, _, _ := l.Allow(context.Background(), "k", r); ok != want {
			t.Fatalf("call %d: ok=%v", i, ok)
		}
	}
	if ok, _, _ := l.Allow(context.Background(), "other", r); !ok {
		t.Fatal("keys are independent")
	}
}

func TestKVSharedAndExactUnderContention(t *testing.T) {
	b, err := bus.Start(bus.Options{StoreDir: t.TempDir(), Name: "t", Log: slog.New(slog.DiscardHandler)})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = b.Close(context.Background()) })
	nodeA, nodeB := &ratelimit.KV{}, &ratelimit.KV{} // two "nodes" sharing one bucket
	for _, l := range []*ratelimit.KV{nodeA, nodeB} {
		if err := l.Open(t.Context(), b.JS); err != nil {
			t.Fatal(err)
		}
	}
	r := limit.Per(10, time.Hour)
	var allowed atomic.Int32
	var wg sync.WaitGroup
	for i := range 40 {
		wg.Go(func() {
			l := nodeA
			if i%2 == 1 {
				l = nodeB
			}
			ok, _, err := l.Allow(t.Context(), "shared", r)
			if err != nil {
				t.Error(err)
			}
			if ok {
				allowed.Add(1)
			}
		})
	}
	wg.Wait()
	// CAS makes the limit exact; heavy contention may only ever deny extra.
	if n := allowed.Load(); n > 10 || n < 5 {
		t.Fatalf("allowed %d of 40, want ≤ 10 (and most of them)", n)
	}
}

func TestPostsLimitedPerIP(t *testing.T) {
	h := kerneltest.StartWith(t, kerneltest.Options{Env: map[string]string{"APP_RATELIMIT_POST": "3/1m"}}, ratelimit.Module())
	c := h.NewClient()
	for i := range 3 {
		if r := c.Post(t, "/a/nothing.here.v1", url.Values{}); r.StatusCode == http.StatusTooManyRequests {
			t.Fatalf("post %d limited too early", i)
		}
	}
	r := c.Post(t, "/a/nothing.here.v1", url.Values{})
	if r.StatusCode != http.StatusTooManyRequests || r.Header.Get("Retry-After") == "" {
		t.Fatalf("4th post: %d, Retry-After %q", r.StatusCode, r.Header.Get("Retry-After"))
	}
	if s, _ := c.Page(t, "/healthz"); s != http.StatusNoContent {
		t.Fatalf("GETs are not limited: %d", s)
	}
}

func TestParseRate(t *testing.T) {
	if r, err := ratelimit.ParseRate("120/1m"); err != nil || r.N != 120 || r.Per != time.Minute {
		t.Fatal(r, err)
	}
	for _, bad := range []string{"", "x/1m", "5", "5/0s", "0/1m"} {
		if _, err := ratelimit.ParseRate(bad); err == nil {
			t.Fatalf("%q should fail", bad)
		}
	}
}
