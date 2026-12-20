// Package reactor runs side effects in response to events: sending an email when
// someone is invited, calling a webhook, starting a job. Projections run on every
// node; a reactor runs once per event across the whole cluster.
//
// Each reactor is a durable JetStream consumer, shared by all nodes, so an event is
// handled by one of them. Delivery is at least once: a failing handler is retried
// with backoff, so handlers must be idempotent (key external calls by the event ID).
// A reactor only sees events committed after it was first deployed, unless it asks
// for FromStart. Before it runs,
// the node's projections are caught up to the event, so it reads current state.
//
//	reactor.On(k.Reactors, "invite-mailer", func(ctx context.Context, e catalog.Event[Invited]) error {
//	    return k.Mailer.Send(ctx, …)
//	})
package reactor

import (
	"context"
	"fmt"
	"log/slog"
	"reflect"
	"regexp"
	"time"

	"github.com/nats-io/nats.go/jetstream"
	"go.opentelemetry.io/otel/trace"

	"github.com/aaronl1011/letterbox/internal/platform/bus"
	"github.com/aaronl1011/letterbox/internal/platform/catalog"
	"github.com/aaronl1011/letterbox/internal/platform/eventlog"
	"github.com/aaronl1011/letterbox/internal/platform/projection"
	"github.com/aaronl1011/letterbox/internal/platform/tracing"
	"github.com/aaronl1011/letterbox/internal/platform/worker"
)

// MaxDeliver bounds attempts. After the last one the event is logged and dropped.
const MaxDeliver = 8

type reg struct {
	name      string
	typ       reflect.Type
	fn        func(context.Context, catalog.Envelope) error
	timeout   time.Duration
	workers   int
	fromStart bool
}

// Option tunes a reactor.
type Option func(*reg)

// Timeout bounds one handler run (default 50 s). Longer runs are fine: while a
// handler works, its event is kept from redelivery, until the node running it
// stops (then another node takes it).
func Timeout(d time.Duration) Option { return func(r *reg) { r.timeout = d } }

// Concurrency lets a node run up to n of the reactor's events at once (default 1:
// one at a time, in order). Use it for slow, independent work such as calling a
// model; ordering between events is then up to the handler.
func Concurrency(n int) Option { return func(r *reg) { r.workers = max(n, 1) } }

// FromStart makes the reactor see every event in the log, not just those after it
// was first started. Use it for reactors that keep something true of every tenant
// or member (seed this, assign that), so they also cover those from before the
// reactor existed: a module added to a running app, say. Adding FromStart to a
// reactor that already runs replays its events once. The handler must be
// idempotent, which an action dispatched with a derived ID is.
func FromStart() Option { return func(r *reg) { r.fromStart = true } }

// Set holds every reactor.
type Set struct {
	cat  *catalog.Catalog
	proj *projection.Projector
	log  *slog.Logger
	regs []reg
	seen map[string]bool
}

// New creates an empty set.
func New(c *catalog.Catalog, p *projection.Projector, log *slog.Logger) *Set {
	return &Set{cat: c, proj: p, log: log.With("component", "reactor"), seen: map[string]bool{}}
}

var nameRe = regexp.MustCompile(`^[a-z0-9][a-z0-9_-]{0,62}$`)

// On registers a reactor for events of type E. name identifies its durable consumer:
// keep it stable, because renaming it starts a fresh reactor that sees only new events.
func On[E any](s *Set, name string, fn func(ctx context.Context, e catalog.Event[E]) error, opts ...Option) {
	if !nameRe.MatchString(name) {
		panic(fmt.Sprintf("reactor: invalid name %q (lower-case letters, digits, - and _)", name))
	}
	if s.seen[name] {
		panic(fmt.Sprintf("reactor: %q registered twice", name))
	}
	s.seen[name] = true
	r := reg{
		name: name,
		typ:  reflect.TypeFor[E](),
		fn: func(ctx context.Context, env catalog.Envelope) error {
			e, err := catalog.Decode[E](env)
			if err != nil {
				return err
			}
			return fn(ctx, e)
		},
		timeout: 50 * time.Second,
		workers: 1,
	}
	for _, o := range opts {
		o(&r)
	}
	s.regs = append(s.regs, r)
}

// Start creates (or resumes) each reactor's consumer and begins handling.
func (s *Set) Start(ctx context.Context, el *eventlog.Log) error {
	js := el.JetStream()
	for _, r := range s.regs {
		def, ok := s.cat.EventFor(r.typ)
		if !ok {
			return fmt.Errorf("reactor %s: unregistered event type %s", r.name, r.typ)
		}
		policy := jetstream.DeliverNewPolicy
		if r.fromStart {
			policy = jetstream.DeliverAllPolicy
			// A consumer's start can't change, so one made before FromStart is
			// replaced: it sees the whole log once.
			if c, err := js.Consumer(ctx, eventlog.StreamName, "react_"+r.name); err == nil &&
				c.CachedInfo().Config.DeliverPolicy != policy {
				if err := js.DeleteConsumer(ctx, eventlog.StreamName, "react_"+r.name); err != nil {
					return fmt.Errorf("reactor %s: replace consumer: %w", r.name, err)
				}
			}
		}
		cons, err := js.CreateOrUpdateConsumer(ctx, eventlog.StreamName, jetstream.ConsumerConfig{
			Durable:       "react_" + r.name,
			Description:   "reactor " + r.name + " on " + def.Name,
			FilterSubject: eventlog.EventFilter(def.Name),
			DeliverPolicy: policy,
			AckPolicy:     jetstream.AckExplicitPolicy,
			AckWait:       worker.AckWait,
			MaxDeliver:    MaxDeliver,
			MaxAckPending: max(64, 2*r.workers),
		})
		if err != nil {
			return fmt.Errorf("reactor %s: consumer: %w", r.name, err)
		}
		slots := make(chan struct{}, r.workers)
		cc, err := cons.Consume(func(m jetstream.Msg) {
			if r.workers == 1 {
				s.handle(ctx, r, m)
				return
			}
			slots <- struct{}{} // backpressure: the next message waits for a free slot
			go func() {
				defer func() { <-slots }()
				s.handle(ctx, r, m)
			}()
		}, bus.PullExpiry, bus.PullHeartbeat)
		if err != nil {
			return fmt.Errorf("reactor %s: consume: %w", r.name, err)
		}
		go func() { <-ctx.Done(); cc.Stop() }()
	}
	return nil
}

func (s *Set) handle(ctx context.Context, r reg, m jetstream.Msg) {
	env, err := eventlog.FromMsg(m)
	if err != nil {
		s.log.Error("malformed event", "reactor", r.name, "subject", m.Subject(), "err", err)
		_ = m.Term()
		return
	}
	attempt := 1
	if md, err := m.Metadata(); err == nil {
		attempt = int(md.NumDelivered)
	}
	// Read-your-writes for reactors: local projections include the event first.
	wctx, cancel := context.WithTimeout(ctx, 30*time.Second)
	err = s.proj.WaitFor(wctx, env.Seq)
	cancel()
	if err == nil {
		rctx, span := tracing.Start(tracing.Parent(ctx, env.Trace), "react "+r.name, trace.WithSpanKind(trace.SpanKindConsumer),
			trace.WithAttributes(tracing.String("event.name", env.Name), tracing.Int64("event.seq", int64(env.Seq)), tracing.Int("attempt", attempt)))
		err = worker.Run(rctx, m, r.timeout, func(ctx context.Context) error { return r.fn(ctx, env) })
		tracing.End(span, err)
	}
	if err == nil {
		_ = m.Ack()
		return
	}
	if ctx.Err() != nil {
		_ = m.Nak() // shutting down: another node (or our restart) takes it
		return
	}
	if attempt >= MaxDeliver {
		s.log.Error("reactor gave up", "reactor", r.name, "event", env.Name, "seq", env.Seq, "attempts", attempt, "err", err)
		_ = m.Term()
		return
	}
	delay := worker.Delay(nil, attempt)
	s.log.Warn("reactor failed, retrying", "reactor", r.name, "event", env.Name, "seq", env.Seq, "attempt", attempt, "in", delay, "err", err)
	_ = m.NakWithDelay(delay)
}
