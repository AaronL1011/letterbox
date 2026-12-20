// Package ratelimit is the rate-limiting battery. It installs the kernel's Limiter,
// which per-action limits (catalog.RateLimit) and other batteries (sign-in) use, and
// limits POSTs per client IP.
//
//	APP_RATELIMIT          local | kv | off. Default: kv when there are other nodes
//	                       (APP_NATS_URL or APP_NATS_CLUSTER), so every node shares
//	                       one limit; local otherwise.
//	APP_RATELIMIT_POST     per-IP POST limit, "N/duration" (default 120/1m).
//	APP_CLIENT_IP_HEADER   trusted proxy header carrying the client IP
//	                       (e.g. Fly-Client-IP, X-Forwarded-For). Default: TCP peer.
//
// Remove it by deleting this folder and its line in internal/app/app.go.
package ratelimit

import (
	"context"
	"fmt"
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/aaronl1011/letterbox/internal/platform/catalog"
	"github.com/aaronl1011/letterbox/internal/platform/config"
	"github.com/aaronl1011/letterbox/internal/platform/httpx"
	"github.com/aaronl1011/letterbox/internal/platform/kernel"
	"github.com/aaronl1011/letterbox/internal/platform/limit"
	"github.com/aaronl1011/letterbox/internal/ui"
)

// Module installs the limiter and the per-IP POST limit.
func Module() kernel.Module {
	return kernel.ModuleFunc{ID: "ratelimit", Fn: func(k *kernel.Kernel) error {
		mode := k.Config.Get("APP_RATELIMIT", defaultMode(k.Config))
		post, err := ParseRate(k.Config.Get("APP_RATELIMIT_POST", "120/1m"))
		if err != nil {
			return fmt.Errorf("APP_RATELIMIT_POST: %w", err)
		}
		switch mode {
		case "off":
			return nil
		case "local":
			l := NewLocal()
			k.Limiter = l
			k.Go(l.Sweep)
		case "kv":
			kv := &KV{}
			k.Limiter = kv
			k.OnStart(func(ctx context.Context) error { return kv.Open(ctx, k.Bus.JS) })
		default:
			return fmt.Errorf("APP_RATELIMIT: want local|kv|off, got %q", mode)
		}
		header := k.Config.Get("APP_CLIENT_IP_HEADER", "")
		k.Use(func(next http.Handler) http.Handler {
			return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.Method == http.MethodPost {
					ok, retry, err := k.Limiter.Allow(r.Context(), "ip:"+limit.ClientIP(r, header), post)
					if err != nil {
						k.Log.WarnContext(r.Context(), "rate limiter unavailable", "err", err) // fail open
					} else if !ok {
						tooMany(w, r, retry)
						return
					}
				}
				next.ServeHTTP(w, r)
			})
		})
		return nil
	}}
}

// defaultMode shares limits through NATS KV whenever this node may have peers:
// counted on each node, a limit would allow as much again per node.
func defaultMode(c config.Config) string {
	if c.NATSURL != "" || c.Cluster.On() {
		return "kv"
	}
	return "local"
}

func tooMany(w http.ResponseWriter, r *http.Request, retry time.Duration) {
	e := catalog.TooMany(retry)
	w.Header().Set("Retry-After", strconv.Itoa(e.RetryAfter))
	if httpx.IsHTMX(r) {
		httpx.Render(w, r, e.Status(), ui.ActionError(e))
		return
	}
	http.Error(w, e.Message, e.Status())
}

// ParseRate parses "N/duration", e.g. "120/1m".
func ParseRate(s string) (limit.Rate, error) {
	n, per, ok := strings.Cut(s, "/")
	count, err := strconv.Atoi(n)
	if !ok || err != nil || count < 1 {
		return limit.Rate{}, fmt.Errorf("want N/duration, got %q", s)
	}
	d, err := time.ParseDuration(per)
	if err != nil || d <= 0 {
		return limit.Rate{}, fmt.Errorf("want N/duration, got %q", s)
	}
	return limit.Per(count, d), nil
}
