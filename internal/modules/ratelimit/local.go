package ratelimit

import (
	"context"
	"hash/maphash"
	"sync"
	"time"

	"github.com/aaronl1011/letterbox/internal/platform/limit"
)

const shards = 32

// Local keeps limiter state in memory, on this node.
type Local struct {
	seed   maphash.Seed
	shards [shards]struct {
		mu  sync.Mutex
		tat map[string]time.Time
	}
	now func() time.Time
}

// NewLocal returns an empty in-memory limiter.
func NewLocal() *Local {
	l := &Local{seed: maphash.MakeSeed(), now: time.Now}
	for i := range l.shards {
		l.shards[i].tat = map[string]time.Time{}
	}
	return l
}

// Allow implements limit.Limiter.
func (l *Local) Allow(_ context.Context, key string, r limit.Rate) (bool, time.Duration, error) {
	sh := &l.shards[maphash.String(l.seed, key)%shards]
	sh.mu.Lock()
	defer sh.mu.Unlock()
	next, ok, retry := limit.GCRA(sh.tat[key], l.now(), r)
	if ok {
		sh.tat[key] = next
	}
	return ok, retry, nil
}

// Sweep drops keys that are back to a full burst, every minute until ctx ends.
func (l *Local) Sweep(ctx context.Context) {
	t := time.NewTicker(time.Minute)
	defer t.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-t.C:
			l.sweep()
		}
	}
}

func (l *Local) sweep() {
	now := l.now()
	for i := range l.shards {
		sh := &l.shards[i]
		sh.mu.Lock()
		for k, tat := range sh.tat {
			if tat.Before(now) {
				delete(sh.tat, k)
			}
		}
		sh.mu.Unlock()
	}
}
