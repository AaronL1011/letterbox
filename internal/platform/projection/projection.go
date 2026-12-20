// Package projection turns the event log into SQLite read models on every node.
//
// One projector per node consumes the whole log in order. It applies events in
// batches, each in a single transaction that also advances the checkpoint, so every
// event takes effect exactly once even across crashes. Modules register typed
// handlers:
//
//	projection.On(k.Projector, func(ctx context.Context, tx *sql.Tx, e catalog.Event[NoteCreated]) error {
//	    _, err := tx.ExecContext(ctx, `INSERT INTO notes …`, …)
//	    return err
//	})
//
// A handler must be deterministic and must touch only its own tables, because
// rebuilding a projection means replaying the log into empty tables.
//
// Rebuilds: handlers belong to the module that registered them (the kernel tags
// them). When a module's first migration runs, as when it's added to an app that
// already has events, or a migration marked "-- rebuild" runs (package db), Start
// replays the log so far into that module's handlers alone, before going live. Live
// streams and AfterCommit hooks don't see the replay: it's history.
package projection

import (
	"context"
	"database/sql"
	"embed"
	"errors"
	"fmt"
	"io/fs"
	"log/slog"
	"reflect"
	"sync"
	"time"

	"github.com/nats-io/nats.go/jetstream"
	"go.opentelemetry.io/otel/trace"

	"github.com/aaronl1011/letterbox/internal/platform/bus"
	"github.com/aaronl1011/letterbox/internal/platform/catalog"
	"github.com/aaronl1011/letterbox/internal/platform/db"
	"github.com/aaronl1011/letterbox/internal/platform/eventlog"
	"github.com/aaronl1011/letterbox/internal/platform/tracing"
)

//go:embed migrations/*.sql
var migrations embed.FS

// Migrations are the projector's own tables (checkpoint, idempotency records).
func Migrations() fs.FS {
	sub, _ := fs.Sub(migrations, "migrations")
	return sub
}

// HandlerFunc applies one event inside the projector's transaction.
type HandlerFunc func(ctx context.Context, tx *sql.Tx, env catalog.Envelope) error

type registration struct {
	typ    reflect.Type
	fn     HandlerFunc
	module string // whose read model it writes ("" if registered outside a module)
}

// Projector maintains the node's read models.
type Projector struct {
	cat *catalog.Catalog
	db  *db.DB
	log *slog.Logger

	regs     []registration
	handlers map[string][]HandlerFunc
	afters   []afterReg
	after    map[string][]func(context.Context, catalog.Envelope)
	subs     []func([]catalog.Envelope)

	mu      sync.Mutex
	seq     uint64
	changed chan struct{} // closed and replaced whenever seq advances
	target  uint64        // log head at start; caught up once seq >= target
	ready   bool
}

// New creates a projector. Nothing runs until Start.
func New(c *catalog.Catalog, d *db.DB, log *slog.Logger) *Projector {
	return &Projector{cat: c, db: d, log: log.With("component", "projector"), changed: make(chan struct{})}
}

// On registers a typed handler for event type E.
func On[E any](p *Projector, fn func(ctx context.Context, tx *sql.Tx, e catalog.Event[E]) error) {
	p.regs = append(p.regs, registration{
		typ: reflect.TypeFor[E](),
		fn: func(ctx context.Context, tx *sql.Tx, env catalog.Envelope) error {
			e, err := catalog.Decode[E](env)
			if err != nil {
				return err
			}
			return fn(ctx, tx, e)
		},
	})
}

type afterReg struct {
	typ reflect.Type
	fn  func(context.Context, catalog.Envelope)
}

// AfterCommit runs fn for each event of type E once its batch has committed on this
// node. It runs on every node, and during catch-up after a restart too, so use it for
// node-local effects only: cache invalidation, resetting live streams. External side
// effects (email, webhooks) belong in a reactor, which runs once per cluster. fn runs
// on the projector's goroutine and must not block.
func AfterCommit[E any](p *Projector, fn func(ctx context.Context, e catalog.Event[E])) {
	p.afters = append(p.afters, afterReg{
		typ: reflect.TypeFor[E](),
		fn: func(ctx context.Context, env catalog.Envelope) {
			if e, err := catalog.Decode[E](env); err == nil {
				fn(ctx, e)
			}
		},
	})
}

// Len is the number of handlers registered so far.
func (p *Projector) Len() int { return len(p.regs) }

// Tag says the handlers registered since the first from belong to module's read
// model, for rebuilds. The kernel calls it around each module's registration.
func (p *Projector) Tag(from int, module string) {
	for i := from; i < len(p.regs); i++ {
		if p.regs[i].module == "" {
			p.regs[i].module = module
		}
	}
}

// Subscribe registers fn to receive every batch after it commits, in order. fn runs
// on the projector's goroutine, so it must not block. The stream hub queues and returns.
func (p *Projector) Subscribe(fn func([]catalog.Envelope)) { p.subs = append(p.subs, fn) }

// Seq returns the last applied log sequence.
func (p *Projector) Seq() uint64 {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.seq
}

// Ready reports whether the projector has caught up with the log as it was at start.
func (p *Projector) Ready() bool {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.ready
}

// WaitFor blocks until sequence seq has been applied locally (read-your-writes).
func (p *Projector) WaitFor(ctx context.Context, seq uint64) error {
	for {
		p.mu.Lock()
		if p.seq >= seq {
			p.mu.Unlock()
			return nil
		}
		ch := p.changed
		p.mu.Unlock()
		select {
		case <-ch:
		case <-ctx.Done():
			return ctx.Err()
		}
	}
}

// Start resolves handlers, reads the checkpoint and begins consuming. It returns once
// consumption is set up. Run stops when ctx is cancelled.
func (p *Projector) Start(ctx context.Context, l *eventlog.Log) error {
	p.handlers = map[string][]HandlerFunc{}
	for _, r := range p.regs {
		def, ok := p.cat.EventFor(r.typ)
		if !ok {
			return fmt.Errorf("projection: handler for unregistered event type %s", r.typ)
		}
		p.handlers[def.Name] = append(p.handlers[def.Name], r.fn)
	}
	p.after = map[string][]func(context.Context, catalog.Envelope){}
	for _, r := range p.afters {
		def, ok := p.cat.EventFor(r.typ)
		if !ok {
			return fmt.Errorf("projection: after-commit hook for unregistered event type %s", r.typ)
		}
		p.after[def.Name] = append(p.after[def.Name], r.fn)
	}

	var seq uint64
	if err := p.db.W.QueryRowContext(ctx, `SELECT seq FROM _projector WHERE id = 1`).Scan(&seq); err != nil {
		return fmt.Errorf("projection: checkpoint: %w", err)
	}
	head, err := l.LastSeq(ctx)
	if err != nil {
		return fmt.Errorf("projection: log head: %w", err)
	}
	if err := p.rebuild(ctx, l, seq); err != nil {
		return fmt.Errorf("projection: rebuild: %w", err)
	}
	p.mu.Lock()
	p.seq, p.target, p.ready = seq, head, seq >= head
	p.mu.Unlock()

	cons, err := l.JetStream().OrderedConsumer(ctx, eventlog.StreamName, jetstream.OrderedConsumerConfig{
		FilterSubjects: []string{eventlog.Prefix + ".>"},
		DeliverPolicy:  jetstream.DeliverByStartSequencePolicy,
		OptStartSeq:    seq + 1,
	})
	if err != nil {
		return fmt.Errorf("projection: consumer: %w", err)
	}
	it, err := cons.Messages(jetstream.PullMaxMessages(512), bus.PullExpiry, bus.PullHeartbeat)
	if err != nil {
		return fmt.Errorf("projection: messages: %w", err)
	}
	p.log.Debug("started", "checkpoint", seq, "head", head)
	go func() {
		<-ctx.Done()
		it.Stop()
	}()
	go p.run(ctx, it)
	return nil
}

const maxBatch = 512

func (p *Projector) run(ctx context.Context, it jetstream.MessagesContext) {
	for {
		m, err := it.Next()
		if err != nil {
			if ctx.Err() == nil && !errors.Is(err, jetstream.ErrMsgIteratorClosed) {
				p.log.Error("consume", "err", err)
			}
			return
		}
		batch := make([]catalog.Envelope, 0, 16)
		for {
			env, err := eventlog.FromMsg(m)
			if err != nil {
				p.log.Error("skip malformed message", "subject", m.Subject(), "err", err)
			} else if env.Seq > p.Seq() {
				batch = append(batch, env)
			}
			md, _ := m.Metadata()
			if md == nil || md.NumPending == 0 || len(batch) >= maxBatch {
				break
			}
			if m, err = it.Next(); err != nil {
				break // apply what we have; the outer Next reports the error
			}
		}
		if len(batch) > 0 {
			p.applyWithRetry(ctx, batch)
		}
	}
}

// applyWithRetry never skips events. A failing handler is a bug: it's logged loudly
// and retried with backoff until a fixed binary is deployed.
func (p *Projector) applyWithRetry(ctx context.Context, batch []catalog.Envelope) {
	backoff := 100 * time.Millisecond
	for {
		err := p.apply(ctx, batch)
		if err == nil {
			return
		}
		if ctx.Err() != nil {
			return
		}
		p.log.Error("apply failed, retrying", "from", batch[0].Seq, "to", batch[len(batch)-1].Seq, "err", err)
		select {
		case <-time.After(backoff):
		case <-ctx.Done():
			return
		}
		backoff = min(backoff*2, 30*time.Second)
	}
}

func (p *Projector) apply(ctx context.Context, batch []catalog.Envelope) error {
	last := batch[len(batch)-1].Seq
	var spans []trace.Span
	if tracing.Enabled() {
		defer func() {
			for _, s := range spans {
				s.End()
			}
		}()
	}
	err := p.db.Write(ctx, func(tx *sql.Tx) error {
		for _, env := range batch {
			if tracing.Enabled() && env.Trace != "" {
				_, s := tracing.Start(tracing.Parent(ctx, env.Trace), "project "+env.Name, trace.WithSpanKind(trace.SpanKindConsumer),
					trace.WithAttributes(tracing.Int64("event.seq", int64(env.Seq)), tracing.Int("batch", len(batch))))
				spans = append(spans, s)
			}
			for _, h := range p.handlers[env.Name] {
				if err := h(ctx, tx, env); err != nil {
					return fmt.Errorf("%s (seq %d): %w", env.Name, env.Seq, err)
				}
			}
			if !env.Action.IsZero() {
				if _, err := tx.ExecContext(ctx,
					`INSERT INTO _actions (tenant, action_id, seq) VALUES (?, ?, ?)
					 ON CONFLICT (tenant, action_id) DO UPDATE SET seq = max(seq, excluded.seq)`,
					env.Tenant, env.Action, env.Seq); err != nil {
					return err
				}
			}
		}
		_, err := tx.ExecContext(ctx, `UPDATE _projector SET seq = ? WHERE id = 1`, last)
		return err
	})
	if err != nil {
		return err
	}
	p.mu.Lock()
	p.seq = last
	if !p.ready && last >= p.target {
		p.ready = true
	}
	close(p.changed)
	p.changed = make(chan struct{})
	p.mu.Unlock()
	for _, env := range batch {
		for _, fn := range p.after[env.Name] {
			fn(ctx, env)
		}
	}
	for _, fn := range p.subs {
		fn(batch)
	}
	return nil
}

// rebuild replays the log up to the checkpoint into the handlers of each module
// waiting for it (_rebuilds), in chunks, each committed with how far it got. Events
// after the checkpoint reach every handler the usual way, once live.
func (p *Projector) rebuild(ctx context.Context, l *eventlog.Log, checkpoint uint64) error {
	from := map[string]uint64{} // module → last sequence replayed into it
	rows, err := p.db.W.QueryContext(ctx, `SELECT module, seq FROM _rebuilds`)
	if err != nil {
		return err
	}
	for rows.Next() {
		var m string
		var s uint64
		if err := rows.Scan(&m, &s); err != nil {
			return errors.Join(err, rows.Close())
		}
		from[m] = s
	}
	if err := errors.Join(rows.Err(), rows.Close()); err != nil {
		return err
	}
	if len(from) == 0 {
		return nil
	}
	type handler struct {
		module string
		fn     HandlerFunc
	}
	handlers := map[string][]handler{}
	start := checkpoint
	for _, r := range p.regs {
		s, ok := from[r.module]
		if !ok || s >= checkpoint {
			continue
		}
		def, _ := p.cat.EventFor(r.typ) // checked by Start
		handlers[def.Name] = append(handlers[def.Name], handler{r.module, r.fn})
		start = min(start, s)
	}
	if len(handlers) > 0 {
		p.log.Info("rebuilding read models", "modules", len(from), "events", checkpoint-start)
	}
	const chunk = 1024
	for lo := start + 1; lo <= checkpoint && len(handlers) > 0; lo += chunk {
		hi := min(lo+chunk-1, checkpoint)
		envs, err := l.Read(ctx, eventlog.Prefix+".>", lo, hi)
		if err != nil {
			return err
		}
		err = p.db.Write(ctx, func(tx *sql.Tx) error {
			for _, env := range envs {
				for _, h := range handlers[env.Name] {
					if env.Seq <= from[h.module] {
						continue
					}
					if err := h.fn(ctx, tx, env); err != nil {
						return fmt.Errorf("%s: %s (seq %d): %w", h.module, env.Name, env.Seq, err)
					}
				}
			}
			_, err := tx.ExecContext(ctx, `UPDATE _rebuilds SET seq = max(seq, ?)`, hi)
			return err
		})
		if err != nil {
			return err
		}
	}
	// Done (or nothing to do: a new app, or modules without handlers).
	_, err = p.db.W.ExecContext(ctx, `DELETE FROM _rebuilds`)
	return err
}

// ActionSeq returns the last sequence committed by an action, or 0 if the action is unknown.
func ActionSeq(ctx context.Context, q interface {
	QueryRowContext(context.Context, string, ...any) *sql.Row
}, tenant, actionID string) (uint64, error) {
	var seq uint64
	err := q.QueryRowContext(ctx, `SELECT seq FROM _actions WHERE tenant = ? AND action_id = ?`, tenant, actionID).Scan(&seq)
	if errors.Is(err, sql.ErrNoRows) {
		return 0, nil
	}
	return seq, err
}

// Cursor returns the checkpoint as seen by tx. Read it in the same transaction as the
// data a page renders, and the page knows exactly which log position it shows, so
// the stream can resume right after it.
func Cursor(ctx context.Context, tx *sql.Tx) (uint64, error) {
	var seq uint64
	err := tx.QueryRowContext(ctx, `SELECT seq FROM _projector WHERE id = 1`).Scan(&seq)
	return seq, err
}
