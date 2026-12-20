// Package tracing is how platform code takes part in OpenTelemetry traces. Spans
// go to the global provider, which does nothing until the telemetry battery
// installs one, so tracing costs almost nothing when it's off.
//
// A trace follows a change across goroutines, nodes and time: the request that
// dispatched an action, the events it committed (their log headers carry the
// trace context), each node's projection of them, the stream fan-out to tabs,
// the reactors and jobs they started. Context travels as W3C traceparent
// headers on HTTP and NATS messages alike.
package tracing

import (
	"context"
	"log/slog"
	"net/http"
	"sync/atomic"

	"github.com/nats-io/nats.go"
	"go.opentelemetry.io/otel"
	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/codes"
	"go.opentelemetry.io/otel/metric"
	"go.opentelemetry.io/otel/propagation"
	"go.opentelemetry.io/otel/trace"
)

var enabled atomic.Bool

// Enable says spans are being recorded (the telemetry battery calls it), so hot
// paths that would otherwise skip the work of starting spans do it.
func Enable() { enabled.Store(true) }

// Enabled reports whether spans are being recorded.
func Enabled() bool { return enabled.Load() }

// Scope names the instrumentation in exported spans and metrics.
const Scope = "github.com/aaronl1011/letterbox"

// propagator is W3C trace context, set here rather than globally so propagation
// works whatever else is installed.
var propagator = propagation.TraceContext{}

// Tracer is the platform's tracer (late-bound: it follows the global provider).
func Tracer() trace.Tracer { return otel.Tracer(Scope) }

// Meter is the platform's meter (late-bound like Tracer).
func Meter() metric.Meter { return otel.Meter(Scope) }

// Start begins a span. Kind and attributes are options, as in the OTel API.
func Start(ctx context.Context, name string, opts ...trace.SpanStartOption) (context.Context, trace.Span) {
	return Tracer().Start(ctx, name, opts...)
}

// End finishes a span, recording err (if any) as its status.
func End(s trace.Span, err error) {
	if err != nil {
		s.RecordError(err)
		s.SetStatus(codes.Error, err.Error())
	}
	s.End()
}

// Inject writes ctx's trace context into NATS message headers.
func Inject(ctx context.Context, h nats.Header) {
	propagator.Inject(ctx, propagation.HeaderCarrier(h))
}

// Extract reads a trace context from NATS message headers into ctx.
func Extract(ctx context.Context, h nats.Header) context.Context {
	if h == nil {
		return ctx
	}
	return propagator.Extract(ctx, propagation.HeaderCarrier(h))
}

// ExtractHTTP reads a trace context from HTTP request headers.
func ExtractHTTP(ctx context.Context, h http.Header) context.Context {
	return propagator.Extract(ctx, propagation.HeaderCarrier(h))
}

// Parent turns a stored traceparent into a context to start child spans from.
func Parent(ctx context.Context, traceparent string) context.Context {
	if traceparent == "" {
		return ctx
	}
	return propagator.Extract(ctx, propagation.MapCarrier{"traceparent": traceparent})
}

// Traceparent formats ctx's span as a W3C traceparent ("" when there's none).
func Traceparent(ctx context.Context) string {
	c := propagation.MapCarrier{}
	propagator.Inject(ctx, c)
	return c["traceparent"]
}

// Link points a new span at the span a stored traceparent names, for work that
// was caused by it but isn't part of it (a scheduled job's firing, say).
func Link(traceparent string) trace.SpanStartOption {
	sc := trace.SpanContextFromContext(Parent(context.Background(), traceparent))
	if !sc.IsValid() {
		return trace.WithLinks()
	}
	return trace.WithLinks(trace.Link{SpanContext: sc})
}

// Attr shortcuts.
var (
	String = attribute.String
	Int    = attribute.Int
	Int64  = attribute.Int64
	Bool   = attribute.Bool
)

// LogHandler adds trace_id and span_id to records logged within a span, so logs
// and traces join up.
func LogHandler(h slog.Handler) slog.Handler { return logHandler{h} }

type logHandler struct{ slog.Handler }

func (l logHandler) Handle(ctx context.Context, r slog.Record) error {
	if sc := trace.SpanContextFromContext(ctx); sc.IsValid() {
		r.AddAttrs(slog.String("trace_id", sc.TraceID().String()), slog.String("span_id", sc.SpanID().String()))
	}
	return l.Handler.Handle(ctx, r)
}

func (l logHandler) WithAttrs(as []slog.Attr) slog.Handler {
	return logHandler{l.Handler.WithAttrs(as)}
}
func (l logHandler) WithGroup(n string) slog.Handler { return logHandler{l.Handler.WithGroup(n)} }
