// Package action executes actions. It's the one way state changes, whoever calls:
// a browser form, htmx, a web component, the offline outbox, an agent or a job.
//
// Each dispatch runs: authorize → rate limit → decode → validate → idempotency check →
// handler → atomic append with optimistic concurrency. On conflict it waits for local
// projections to catch up and re-runs the handler against fresh state.
//
// Trusted code dispatches typed values directly:
//
//	d.Do(ctx, identity.SystemIn(tenant), RegisterUser{…})
package action

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"math/rand/v2"
	"net/http"
	"reflect"
	"time"

	"github.com/aaronl1011/letterbox/internal/platform/blob"
	"github.com/aaronl1011/letterbox/internal/platform/catalog"
	"github.com/aaronl1011/letterbox/internal/platform/db"
	"github.com/aaronl1011/letterbox/internal/platform/eventlog"
	"github.com/aaronl1011/letterbox/internal/platform/hlc"
	"github.com/aaronl1011/letterbox/internal/platform/id"
	"github.com/aaronl1011/letterbox/internal/platform/identity"
	"github.com/aaronl1011/letterbox/internal/platform/limit"
	"github.com/aaronl1011/letterbox/internal/platform/projection"
	"github.com/aaronl1011/letterbox/internal/platform/tracing"
	"go.opentelemetry.io/otel/metric"
	"go.opentelemetry.io/otel/trace"
)

// Request is one action invocation.
type Request struct {
	Name    string
	ID      id.ID  // idempotency key; zero = generate
	Payload []byte // JSON (from the wire)
	Value   any    // or an already-typed action (in-process); Name may then be empty
	Who     identity.Principal
	// At is when the change was made, if earlier than now: an offline change
	// synced later. It sets the action's clock (catalog.Cmd.Clock).
	At time.Time
}

// Result describes what an action committed.
type Result struct {
	ActionID  id.ID
	Seq       uint64 // last committed sequence (0 if the action emitted nothing)
	Events    []catalog.Envelope
	Duplicate bool // the action had already been committed; nothing new happened
}

// Dispatcher runs actions.
type Dispatcher struct {
	cat  *catalog.Catalog
	db   *db.DB
	proj *projection.Projector
	log  *slog.Logger
	el   *eventlog.Log

	// MaxAttempts bounds conflict retries.
	MaxAttempts int
	// Limiter enforces per-action rate limits (catalog.RateLimit).
	Limiter limit.Limiter
	// Clock stamps actions for last-writer-wins merges (the kernel names it after the node).
	Clock *hlc.Clock
	// Files stores uploads for actions that take files (blob.File fields); nil
	// refuses them.
	Files *blob.Files
	// Committed, if set, runs before an HTTP action's response is written, with
	// the sequence it committed at (the kernel uses it for read-your-writes
	// across nodes).
	Committed func(w http.ResponseWriter, seq uint64)

	metrics struct{ duration metric.Float64Histogram }
}

// New creates a dispatcher. It can't dispatch until Attach provides the event log.
func New(c *catalog.Catalog, d *db.DB, p *projection.Projector, log *slog.Logger) *Dispatcher {
	disp := &Dispatcher{cat: c, db: d, proj: p, log: log, MaxAttempts: 10, Limiter: limit.Unlimited{}, Clock: hlc.New("", nil)}
	disp.metrics.duration, _ = tracing.Meter().Float64Histogram("app.action.duration", metric.WithUnit("s"),
		metric.WithDescription("Action dispatch time, by action and outcome"))
	return disp
}

// Attach wires the event log once the bus is up.
func (d *Dispatcher) Attach(l *eventlog.Log) { d.el = l }

// Projector exposes the projector (for WaitFor in transports).
func (d *Dispatcher) Projector() *projection.Projector { return d.proj }

// Do dispatches a typed action as who and waits until this node's projections
// include it, so the caller can read its effects straight away.
func (d *Dispatcher) Do(ctx context.Context, who identity.Principal, v any) (Result, error) {
	res, err := d.Dispatch(ctx, Request{Value: v, Who: who})
	if err != nil || res.Seq == 0 {
		return res, err
	}
	wctx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	return res, d.proj.WaitFor(wctx, res.Seq)
}

// Dispatch runs one action to completion.
func (d *Dispatcher) Dispatch(ctx context.Context, req Request) (res Result, err error) {
	start := time.Now()
	name := req.Name
	if req.Value != nil {
		if def, ok := d.cat.ActionFor(reflect.TypeOf(req.Value)); ok {
			name = def.Name
		}
	}
	ctx, span := tracing.Start(ctx, "action "+name, trace.WithAttributes(
		tracing.String("action.name", name), tracing.String("tenant", req.Who.Tenant), tracing.String("actor", req.Who.Actor)))
	defer func() {
		outcome := "ok"
		var ce *catalog.Error
		switch {
		case res.Duplicate:
			outcome = "duplicate"
		case errors.As(err, &ce):
			outcome = string(ce.Code)
		case err != nil:
			outcome = "error"
		}
		span.SetAttributes(tracing.String("action.outcome", outcome), tracing.Int64("action.seq", int64(res.Seq)), tracing.Int("action.events", len(res.Events)))
		if req.Who.Agent != "" {
			span.SetAttributes(tracing.String("agent", req.Who.Agent))
		}
		if ce == nil {
			tracing.End(span, err)
		} else {
			span.End() // a refused action is an answer, not a failure
		}
		d.metrics.duration.Record(ctx, time.Since(start).Seconds(), metric.WithAttributes(tracing.String("action", name), tracing.String("outcome", outcome)))
	}()
	return d.dispatch(ctx, req)
}

func (d *Dispatcher) dispatch(ctx context.Context, req Request) (Result, error) {
	def, err := d.lookup(req)
	if err != nil {
		return Result{}, err
	}
	if err := def.Authorize(req.Who); err != nil {
		return Result{}, err
	}
	if err := identity.ValidTenant(req.Who.Tenant); err != nil {
		return Result{}, catalog.Forbidden("no tenant")
	}
	if def.Limit != nil && req.Who.Role != identity.System {
		ok, retry, err := d.Limiter.Allow(ctx, "action:"+def.Name+":"+req.Who.Actor, *def.Limit)
		if err != nil {
			return Result{}, err
		}
		if !ok {
			return Result{}, catalog.TooMany(retry)
		}
	}
	var v any
	if req.Value != nil {
		v, err = def.Check(req.Value)
	} else {
		v, err = def.Decode(req.Payload)
	}
	if err != nil {
		return Result{}, err
	}
	if v, err = d.checkFiles(ctx, def, req.Who.Tenant, v); err != nil {
		return Result{}, err
	}
	if req.ID.IsZero() {
		req.ID = id.New()
	}
	res := Result{ActionID: req.ID}
	clock := d.Clock.Now()
	if !req.At.IsZero() {
		clock = d.Clock.At(req.At)
	}

	if seq, err := projection.ActionSeq(ctx, d.db.R, req.Who.Tenant, req.ID.String()); err != nil {
		return res, err
	} else if seq > 0 {
		res.Seq, res.Duplicate = seq, true
		return res, nil
	}

	for attempt := 1; ; attempt++ {
		cmd := catalog.NewCmd(d.cat, req.ID, def.Name, req.Who, time.Now().UTC())
		cmd.Clock = clock
		hctx, hs := tracing.Start(ctx, "handle", trace.WithAttributes(tracing.Int("attempt", attempt)))
		err := def.Handle(hctx, cmd, v)
		if err == nil {
			err = cmd.Err()
		}
		hs.End()
		if err != nil {
			return res, err
		}
		actx, as := tracing.Start(ctx, "append", trace.WithAttributes(tracing.Int("events", len(cmd.Events()))))
		envs, err := d.el.Append(actx, cmd)
		if errors.Is(err, eventlog.ErrConflict) {
			as.SetAttributes(tracing.Bool("conflict", true))
		}
		as.End()
		switch {
		case err == nil:
			res.Events = envs
			if len(envs) > 0 {
				res.Seq = envs[len(envs)-1].Seq
			}
			return res, nil
		case errors.Is(err, eventlog.ErrDuplicate):
			return d.duplicate(ctx, res, req)
		case errors.Is(err, eventlog.ErrConflict) && attempt < d.MaxAttempts:
			d.log.DebugContext(ctx, "action conflict, retrying", "action", def.Name, "attempt", attempt)
			if err := d.catchUp(ctx); err != nil {
				return res, err
			}
			// Jittered backoff breaks lockstep between writers racing on one aggregate.
			if err := sleep(ctx, time.Duration(rand.Int64N(int64(attempt)*int64(2*time.Millisecond)))); err != nil {
				return res, err
			}
		case errors.Is(err, eventlog.ErrConflict):
			return res, catalog.Conflict("too much contention, try again")
		default:
			return res, fmt.Errorf("action %s: %w", def.Name, err)
		}
	}
}

func (d *Dispatcher) lookup(req Request) (*catalog.ActionDef, error) {
	if req.Value != nil {
		def, ok := d.cat.ActionFor(reflect.TypeOf(req.Value))
		if !ok {
			return nil, fmt.Errorf("action: %T is not a registered action", req.Value)
		}
		return def, nil
	}
	def, ok := d.cat.LookupAction(req.Name)
	if !ok {
		return nil, catalog.NotFound("unknown action " + req.Name)
	}
	return def, nil
}

// catchUp waits for local projections to reach the current log head, so a re-run
// handler reads the state that caused the conflict.
func (d *Dispatcher) catchUp(ctx context.Context) error {
	head, err := d.el.LastSeq(ctx)
	if err != nil {
		return err
	}
	ctx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	return d.proj.WaitFor(ctx, head)
}

// duplicate resolves a concurrent retry of an already-committed action into its result.
func (d *Dispatcher) duplicate(ctx context.Context, res Result, req Request) (Result, error) {
	for range 50 {
		if err := d.catchUp(ctx); err != nil {
			return res, err
		}
		seq, err := projection.ActionSeq(ctx, d.db.R, req.Who.Tenant, req.ID.String())
		if err != nil {
			return res, err
		}
		if seq > 0 {
			res.Seq, res.Duplicate = seq, true
			return res, nil
		}
		if err := sleep(ctx, 20*time.Millisecond); err != nil { // the original is still in flight
			return res, err
		}
	}
	return res, catalog.Conflict("action is already in progress")
}

func sleep(ctx context.Context, d time.Duration) error {
	t := time.NewTimer(d)
	defer t.Stop()
	select {
	case <-t.C:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}

// Query answers a catalog query (catalog.DefineQuery) as who, from a JSON payload.
// Queries change nothing, so there's no idempotency, log or waiting involved.
func (d *Dispatcher) Query(ctx context.Context, who identity.Principal, name string, payload []byte) (any, error) {
	def, ok := d.cat.LookupQuery(name)
	if !ok {
		return nil, catalog.NotFound("unknown query " + name)
	}
	ctx, span := tracing.Start(ctx, "query "+name, trace.WithAttributes(tracing.String("query.name", name), tracing.String("tenant", who.Tenant)))
	defer span.End()
	if err := def.Authorize(who); err != nil {
		return nil, err
	}
	if err := identity.ValidTenant(who.Tenant); err != nil {
		return nil, catalog.Forbidden("no tenant")
	}
	v, err := def.Decode(payload)
	if err != nil {
		return nil, err
	}
	return def.Run(ctx, who, v)
}
