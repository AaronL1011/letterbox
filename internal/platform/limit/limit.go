// Package limit defines rate limiting as a seam. The kernel starts with Unlimited;
// the ratelimit battery installs a real limiter (in memory, or shared through NATS
// KV in a cluster).
//
// Limits use GCRA (the generic cell rate algorithm): N events per Per, with bursts
// of up to N. State is a single timestamp per key, so it's cheap to keep anywhere.
package limit

import (
	"context"
	"net"
	"net/http"
	"strings"
	"time"
)

// Rate allows N events per Per, with bursts up to N.
type Rate struct {
	N   int
	Per time.Duration
}

// Per returns a Rate.
func Per(n int, per time.Duration) Rate { return Rate{N: n, Per: per} }

// Interval is the steady-state spacing between events.
func (r Rate) Interval() time.Duration { return r.Per / time.Duration(max(r.N, 1)) }

// Limiter decides whether an event under key may happen now. When it may not,
// retry says how long until it may.
type Limiter interface {
	Allow(ctx context.Context, key string, r Rate) (ok bool, retry time.Duration, err error)
}

// Unlimited allows everything.
type Unlimited struct{}

func (Unlimited) Allow(context.Context, string, Rate) (bool, time.Duration, error) {
	return true, 0, nil
}

// GCRA advances a theoretical arrival time (tat) by one event at now. It returns the
// new tat, whether the event conforms, and the wait until it would.
func GCRA(tat, now time.Time, r Rate) (next time.Time, ok bool, retry time.Duration) {
	interval := r.Interval()
	burst := interval * time.Duration(max(r.N, 1))
	if tat.Before(now) {
		tat = now
	}
	next = tat.Add(interval)
	if allowAt := next.Add(-burst); allowAt.After(now) {
		return tat, false, allowAt.Sub(now)
	}
	return next, true, 0
}

// ClientIP returns the request's client address. header names a trusted proxy header
// (e.g. "Fly-Client-IP", or "X-Forwarded-For", whose first entry is used); empty means
// the TCP peer.
func ClientIP(r *http.Request, header string) string {
	if header != "" {
		if v := r.Header.Get(header); v != "" {
			first, _, _ := strings.Cut(v, ",")
			return strings.TrimSpace(first)
		}
	}
	host, _, err := net.SplitHostPort(r.RemoteAddr)
	if err != nil {
		return r.RemoteAddr
	}
	return host
}
