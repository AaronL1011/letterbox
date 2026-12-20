// Package presence answers "who is here right now", and where, across nodes.
//
// A principal is present in a tenant while they have a live stream open on any
// node, and at a place while that stream is a page's that names one
// (ui.StreamAt("note:"+id, …)): a list, a note, whatever the app means by it.
// Each node heartbeats its own streams into a NATS KV bucket whose entries expire,
// so a node that dies takes its users away within one TTL, with nothing to clean
// up; a stream that closes leaves at once.
//
// Every node watches the bucket and tells OnChange callbacks who arrived at a place
// and who left it, for that node's own streams to hear (stream.Hub.PushLocal).
//
// Presence is a hint, not access: a page names its own place, so anyone may say
// they're anywhere in their tenant. Show it; don't decide with it.
package presence

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/nats-io/nats.go/jetstream"

	"github.com/aaronl1011/letterbox/internal/platform/identity"
)

// Bucket is the KV bucket holding presence.
const Bucket = "presence"

// Every is the heartbeat interval; entries live for TTL, so a stream on a node
// that died goes between TTL-Every and TTL after its last heartbeat.
var (
	Every = 20 * time.Second
	TTL   = 60 * time.Second
)

// Stream is one open stream: who, at which place ("" for none), and an ID for it
// unique on its node.
type Stream struct {
	Who   identity.Principal
	Place string
	ID    string
}

// Change is someone arriving at a place (Here) or leaving it. A second tab at the
// same place isn't a change; closing one of two isn't either. Place "" is
// "somewhere in the tenant", for streams that name no place.
type Change struct {
	Tenant, Actor, Place string
	Here                 bool
}

// Tracker heartbeats local streams and answers presence queries.
type Tracker struct {
	node string
	log  *slog.Logger
	kv   jetstream.KeyValue
	on   []func(context.Context, Change)

	mu    sync.Mutex
	keys  map[string]spot // what the watch has seen
	count map[spot]int
}

type spot struct{ tenant, actor, place string }

// New returns a tracker for node. Register OnChange callbacks, then Start it.
func New(node string, log *slog.Logger) *Tracker {
	return &Tracker{node: sanitize(node), log: log, keys: map[string]spot{}, count: map[spot]int{}}
}

// OnChange registers fn for every arrival and departure in the cluster, from Start
// on. It runs on every node, in order, one change at a time: keep it quick.
func (t *Tracker) OnChange(fn func(context.Context, Change)) {
	t.on = append(t.on, fn)
}

// Start opens the bucket, heartbeats who() and watches for changes until ctx ends.
// who lists the streams open on this node.
func (t *Tracker) Start(ctx context.Context, js jetstream.JetStream, who func() []Stream) error {
	kv, err := js.CreateOrUpdateKeyValue(ctx, jetstream.KeyValueConfig{
		Bucket: Bucket, Description: "who has a live stream open, and where", History: 1, TTL: TTL,
		// An entry that expires leaves a marker, so watchers see a dead node's streams go.
		LimitMarkerTTL: TTL,
		Storage:        jetstream.MemoryStorage,
	})
	if err != nil {
		return fmt.Errorf("presence: %w", err)
	}
	t.kv = kv
	ready := make(chan struct{})
	go t.watch(ctx, ready)
	select {
	case <-ready:
	case <-ctx.Done():
		return ctx.Err()
	}
	go func() {
		tick := time.NewTicker(Every)
		defer tick.Stop()
		for {
			for _, s := range who() {
				t.Touch(ctx, s)
			}
			select {
			case <-ctx.Done():
				return
			case <-tick.C:
			}
		}
	}()
	return nil
}

// Touch marks s present now, without waiting for the next heartbeat. Call it when a
// stream opens.
func (t *Tracker) Touch(ctx context.Context, s Stream) {
	if k, ok := t.key(s); ok {
		if _, err := t.kv.Put(ctx, k, nil); err != nil && ctx.Err() == nil {
			t.log.Warn("presence heartbeat", "err", err)
		}
	}
}

// Leave marks s gone at once. Call it when a stream closes.
func (t *Tracker) Leave(ctx context.Context, s Stream) {
	if k, ok := t.key(s); ok {
		if err := t.kv.Delete(ctx, k); err != nil && ctx.Err() == nil {
			t.log.Warn("presence leave", "err", err)
		}
	}
}

// Online returns the actors present anywhere in tenant.
func (t *Tracker) Online(ctx context.Context, tenant string) (map[string]bool, error) {
	return t.actors(ctx, sanitize(tenant)+".>")
}

// Here returns the actors present at place in tenant.
func (t *Tracker) Here(ctx context.Context, tenant, place string) (map[string]bool, error) {
	return t.actors(ctx, sanitize(tenant)+"."+placeToken(place)+".>")
}

func (t *Tracker) actors(ctx context.Context, filter string) (map[string]bool, error) {
	out := map[string]bool{}
	if t == nil || t.kv == nil {
		return out, nil
	}
	lister, err := t.kv.ListKeysFiltered(ctx, filter)
	if errors.Is(err, jetstream.ErrNoKeysFound) {
		return out, nil
	}
	if err != nil {
		return nil, err
	}
	for k := range lister.Keys() {
		if s, ok := parse(k); ok {
			out[s.actor] = true
		}
	}
	return out, nil
}

// watch follows the bucket, and reports changes once it has caught up; a watch
// that ends early (the server went away) starts again and reports what changed.
func (t *Tracker) watch(ctx context.Context, ready chan struct{}) {
	first := true
	for ctx.Err() == nil {
		w, err := t.kv.WatchAll(ctx)
		if err != nil {
			t.log.Warn("presence watch", "err", err)
			time.Sleep(time.Second)
			continue
		}
		seen := map[string]spot{} // the keys there are as this watch starts
		caught := false
		for e := range w.Updates() {
			if e == nil { // caught up: reconcile with what the last watch saw
				caught = true
				for k := range t.keys {
					if _, ok := seen[k]; !ok {
						t.apply(ctx, k, false, !first)
					}
				}
				if first {
					first = false
					close(ready)
				}
				continue
			}
			put := e.Operation() == jetstream.KeyValuePut
			if !caught {
				if put {
					seen[e.Key()] = spot{}
				} else {
					delete(seen, e.Key())
				}
				t.apply(ctx, e.Key(), put, !first)
				continue
			}
			t.apply(ctx, e.Key(), put, true)
		}
		_ = w.Stop()
	}
}

// apply records key's being there or not, and tells OnChange when that makes
// someone arrive at a place or leave it.
func (t *Tracker) apply(ctx context.Context, key string, there, report bool) {
	s, ok := parse(key)
	if !ok {
		return
	}
	t.mu.Lock()
	_, had := t.keys[key]
	changed := false
	switch {
	case there && !had:
		t.keys[key] = s
		t.count[s]++
		changed = t.count[s] == 1
	case !there && had:
		delete(t.keys, key)
		if t.count[s]--; t.count[s] <= 0 {
			delete(t.count, s)
			changed = true
		}
	}
	t.mu.Unlock()
	if changed && report {
		c := Change{Tenant: s.tenant, Actor: s.actor, Place: s.place, Here: there}
		for _, fn := range t.on {
			fn(ctx, c)
		}
	}
}

// key is tenant.place.actor.node.stream: one per stream, so two tabs or two nodes
// serving one person don't fight over it.
func (t *Tracker) key(s Stream) (string, bool) {
	if t == nil || t.kv == nil || !s.Who.InTenant() || s.Who.Role == identity.System {
		return "", false
	}
	return sanitize(s.Who.Tenant) + "." + placeToken(s.Place) + "." + sanitize(s.Who.Actor) + "." + t.node + "." + sanitize(s.ID), true
}

func parse(key string) (spot, bool) {
	p := strings.Split(key, ".")
	if len(p) != 5 {
		return spot{}, false
	}
	place := ""
	if p[1] != noPlace {
		place = unsanitize(p[1])
	}
	return spot{unsanitize(p[0]), unsanitize(p[2]), place}, true
}

// noPlace is the token for a stream that names no place: never what sanitize makes.
const noPlace = "="

func placeToken(place string) string {
	if place == "" {
		return noPlace
	}
	return sanitize(place)
}

// sanitize makes s one KV key token: actors may hold any characters.
func sanitize(s string) string {
	var b strings.Builder
	for i := 0; i < len(s); i++ {
		c := s[i]
		switch {
		case c >= 'a' && c <= 'z', c >= 'A' && c <= 'Z', c >= '0' && c <= '9', c == '-', c == '_':
			b.WriteByte(c)
		default:
			fmt.Fprintf(&b, "=%02x", c)
		}
	}
	return b.String()
}

func unsanitize(s string) string {
	var b strings.Builder
	for i := 0; i < len(s); i++ {
		if s[i] == '=' && i+3 <= len(s) {
			if v, err := strconv.ParseUint(s[i+1:i+3], 16, 8); err == nil {
				b.WriteByte(byte(v))
				i += 2
				continue
			}
		}
		b.WriteByte(s[i])
	}
	return b.String()
}
