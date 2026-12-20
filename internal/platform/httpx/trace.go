package httpx

import (
	"context"
	"net/http"
	"strconv"
	"time"

	"go.opentelemetry.io/otel/codes"
	"go.opentelemetry.io/otel/metric"
	"go.opentelemetry.io/otel/trace"

	"github.com/aaronl1011/letterbox/internal/platform/tracing"
)

type routeKey struct{}

type route struct{ pattern string }

// WithTracing starts a server span for each request (continuing an incoming W3C
// traceparent) and records http.server.request.duration. Requests skip says so
// (long-lived streams, static files) are left out. Wrap the router in Routed so
// spans and metrics are named by route ("GET /notes/{id}"), not by path.
func WithTracing(skip func(*http.Request) bool) Middleware {
	dur, _ := tracing.Meter().Float64Histogram("http.server.request.duration", metric.WithUnit("s"),
		metric.WithDescription("Duration of HTTP server requests"),
		metric.WithExplicitBucketBoundaries(0.0005, 0.001, 0.0025, 0.005, 0.01, 0.025, 0.05, 0.1, 0.25, 0.5, 1, 2.5, 5, 10))
	return func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if skip != nil && skip(r) {
				next.ServeHTTP(w, r)
				return
			}
			start := time.Now()
			rt := &route{}
			ctx := context.WithValue(r.Context(), routeKey{}, rt)
			ctx, span := tracing.Start(tracing.ExtractHTTP(ctx, r.Header), r.Method, trace.WithSpanKind(trace.SpanKindServer),
				trace.WithAttributes(tracing.String("http.request.method", r.Method), tracing.String("url.path", r.URL.Path)))
			rw := &recorder{ResponseWriter: w, status: http.StatusOK}
			defer func() {
				name := r.Method
				if rt.pattern != "" {
					name = rt.pattern
					if _, path, ok := cutMethod(rt.pattern); ok {
						span.SetAttributes(tracing.String("http.route", path))
					}
				}
				span.SetName(name)
				span.SetAttributes(tracing.Int("http.response.status_code", rw.status))
				if rw.status >= 500 {
					span.SetStatus(codes.Error, http.StatusText(rw.status))
				}
				span.End()
				dur.Record(ctx, time.Since(start).Seconds(), metric.WithAttributes(
					tracing.String("http.request.method", r.Method), tracing.String("http.route", routeOf(rt.pattern)),
					tracing.String("http.response.status_code", strconv.Itoa(rw.status))))
			}()
			next.ServeHTTP(rw, r.WithContext(ctx))
		})
	}
}

// Routed wraps a ServeMux so WithTracing learns which pattern served a request.
func Routed(mux *http.ServeMux) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mux.ServeHTTP(w, r) // sets r.Pattern
		if rt, ok := r.Context().Value(routeKey{}).(*route); ok {
			rt.pattern = r.Pattern
		}
	})
}

func cutMethod(pattern string) (method, path string, ok bool) {
	for i := range len(pattern) {
		if pattern[i] == ' ' {
			return pattern[:i], pattern[i+1:], true
		}
	}
	return "", pattern, false
}

func routeOf(pattern string) string {
	if pattern == "" {
		return "unmatched"
	}
	_, path, _ := cutMethod(pattern)
	return path
}
