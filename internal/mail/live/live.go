// Package live implements Letterbox's post-commit cache→SSE invalidation bridge.
//
// Sync workers commit metadata and FTS5 changes directly into mailcache.db (Plane B),
// advancing the owner's monotonic cache_revision inside the same SQLite transaction.
// Only after commit does the worker call Broker.Publish with a tiny invalidation
// signal (never raw email payloads). Connected owner-scoped SSE streams wake up
// immediately, and reconnecting browsers pass Last-Event-ID (the last seen revision)
// so missed updates are detected and recovered immediately on subscribe.
package live

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/nats-io/nats.go"
)

// Signal is the lightweight invalidation payload carried over NATS and SSE.
type Signal struct {
	OwnerID   string   `json:"owner_id"`
	AccountID string   `json:"account_id,omitempty"`
	Revision  uint64   `json:"revision"`
	Views     []string `json:"views,omitempty"`
}

// Broker fans post-commit cache invalidations out over NATS core pub/sub.
type Broker struct {
	nc *nats.Conn
}

// New creates a cache-invalidation broker backed by NATS connection nc.
func New(nc *nats.Conn) *Broker { return &Broker{nc: nc} }

func subject(ownerID string) string {
	// Sanitize ownerID to a single valid NATS token.
	safe := strings.NewReplacer(".", "_", "*", "_", ">", "_", " ", "_").Replace(ownerID)
	return "letterbox.cache." + safe
}

// Publish emits an invalidation signal for sig.OwnerID. Must be called ONLY after
// the corresponding mailcache.db transaction has committed.
func (b *Broker) Publish(sig Signal) error {
	if b == nil || b.nc == nil || sig.OwnerID == "" {
		return nil
	}
	raw, err := json.Marshal(sig)
	if err != nil {
		return fmt.Errorf("live: marshal signal: %w", err)
	}
	return b.nc.Publish(subject(sig.OwnerID), raw)
}

// Subscribe streams invalidation signals strictly for ownerID.
// If currentRev(ctx, ownerID) is already greater than sinceRev (for example after a
// reconnect where updates happened while disconnected), an immediate catch-up Signal
// is emitted first so no view stays stale.
func (b *Broker) Subscribe(
	ctx context.Context,
	ownerID string,
	sinceRev uint64,
	currentRev func(context.Context, string) (uint64, error),
) (<-chan Signal, error) {
	if ownerID == "" {
		return nil, fmt.Errorf("live: owner_id is required")
	}
	// A signal invalidates a snapshot; only the highest revision matters.
	// Unsubscribe does not wait for an already running NATS callback.
	out := make(chan Signal, 1)
	var mu sync.Mutex
	latest, closed := sinceRev, false
	offer := func(sig Signal) {
		mu.Lock()
		defer mu.Unlock()
		if closed || sig.OwnerID != ownerID || sig.Revision <= latest {
			return
		}
		latest = sig.Revision
		select {
		case <-out:
			// Superseded hints may cover other accounts or views.
			sig.AccountID, sig.Views = "", nil
		default:
		}
		out <- sig
	}
	var sub *nats.Subscription
	if b != nil && b.nc != nil {
		var err error
		sub, err = b.nc.Subscribe(subject(ownerID), func(m *nats.Msg) {
			var sig Signal
			if err := json.Unmarshal(m.Data, &sig); err != nil {
				return
			}
			offer(sig)
		})
		if err != nil {
			return nil, fmt.Errorf("live: subscribe: %w", err)
		}
		if err := b.nc.FlushTimeout(2 * time.Second); err != nil {
			_ = sub.Unsubscribe()
			return nil, fmt.Errorf("live: flush subscribe: %w", err)
		}
	}

	// Missed-notification recovery: compare committed revision after subscription is live
	// so there is zero race window between subscribe and revision check.
	if currentRev != nil {
		if rev, err := currentRev(ctx, ownerID); err == nil && rev > sinceRev {
			offer(Signal{OwnerID: ownerID, Revision: rev})
		}
	}

	go func() {
		<-ctx.Done()
		if sub != nil {
			_ = sub.Unsubscribe()
		}
		mu.Lock()
		closed = true
		close(out)
		mu.Unlock()
	}()
	return out, nil
}

// ServeSSE serves an owner-scoped Server-Sent Events stream of cache invalidations.
func (b *Broker) ServeSSE(
	w http.ResponseWriter,
	r *http.Request,
	ownerID string,
	draining <-chan struct{},
	currentRev func(context.Context, string) (uint64, error),
) {
	rc := http.NewResponseController(w)
	_ = rc.SetWriteDeadline(time.Time{})

	var sinceRev uint64
	if raw := strings.TrimSpace(r.Header.Get("Last-Event-ID")); raw != "" {
		sinceRev, _ = strconv.ParseUint(raw, 10, 64)
	} else if raw := strings.TrimSpace(r.URL.Query().Get("since")); raw != "" {
		sinceRev, _ = strconv.ParseUint(raw, 10, 64)
	}

	ctx, cancel := context.WithCancel(r.Context())
	defer cancel()
	go func() {
		select {
		case <-draining:
			cancel()
		case <-ctx.Done():
		}
	}()

	ch, err := b.Subscribe(ctx, ownerID, sinceRev, currentRev)
	if err != nil {
		http.Error(w, "stream unavailable", http.StatusServiceUnavailable)
		return
	}

	h := w.Header()
	h.Set("Content-Type", "text/event-stream")
	h.Set("Cache-Control", "no-store")
	h.Set("X-Accel-Buffering", "no")
	w.WriteHeader(http.StatusOK)
	_, _ = fmt.Fprint(w, ": connected\n\n")
	if err := rc.Flush(); err != nil {
		return
	}

	keepalive := time.NewTicker(25 * time.Second)
	defer keepalive.Stop()

	for {
		var sig Signal
		select {
		case next, open := <-ch:
			if !open {
				return
			}
			sig = next
		case <-keepalive.C:
			// Core NATS is best-effort. Repair a missed publication even if
			// the SSE connection itself never disconnected.
			if currentRev != nil {
				if rev, err := currentRev(ctx, ownerID); err == nil {
					sig = Signal{OwnerID: ownerID, Revision: rev}
				}
			}
		case <-ctx.Done():
			return
		}
		if sig.Revision > sinceRev {
			payload, _ := json.Marshal(sig)
			_, _ = fmt.Fprintf(w, "id: %d\nevent: mail-changed\ndata: %s\n\n", sig.Revision, payload)
			sinceRev = sig.Revision
		} else {
			_, _ = fmt.Fprint(w, ": ping\n\n")
		}
		if err := rc.Flush(); err != nil {
			return
		}
	}
}
