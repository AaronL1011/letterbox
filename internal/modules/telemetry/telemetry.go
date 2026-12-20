// Package telemetry is the OpenTelemetry battery: traces and metrics for the
// whole stack, exported over OTLP, and a trace viewer in development.
//
// The platform is instrumented already (see internal/platform/tracing): one trace
// follows a change from the request that made it, through dispatch, the handler
// and the log append, to each node's projection, the stream render and every
// tab it was sent to, and on to the reactors and jobs it started. This battery
// installs the SDK that records it.
//
// It's configured with the standard OpenTelemetry variables:
//
//	OTEL_EXPORTER_OTLP_ENDPOINT          a collector's base URL (http://localhost:4318); /v1/traces and /v1/metrics are added
//	OTEL_EXPORTER_OTLP_TRACES_ENDPOINT   or the full URL for each signal
//	OTEL_EXPORTER_OTLP_METRICS_ENDPOINT
//	OTEL_EXPORTER_OTLP_HEADERS           "api-key=…,other=…" (values URL-encoded)
//	OTEL_EXPORTER_OTLP_PROTOCOL          http/json (the only one this build speaks; every collector accepts it)
//	OTEL_SERVICE_NAME                    default: app
//	OTEL_RESOURCE_ATTRIBUTES             extra resource attributes
//	OTEL_TRACES_SAMPLER_ARG              the share of new traces kept, 0–1 (default 1); children follow their parent
//	OTEL_METRIC_EXPORT_INTERVAL          milliseconds (default 60000)
//	OTEL_TRACES_EXPORTER, OTEL_METRICS_EXPORTER   "none" turns one off
//	OTEL_SDK_DISABLED                    true turns it all off
//
// With no endpoint it records nothing, except in development, where the latest
// traces are kept in memory and shown at /_dev/traces.
package telemetry

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"

	"go.opentelemetry.io/otel"
	"go.opentelemetry.io/otel/attribute"
	sdkmetric "go.opentelemetry.io/otel/sdk/metric"
	"go.opentelemetry.io/otel/sdk/resource"
	sdktrace "go.opentelemetry.io/otel/sdk/trace"

	"github.com/aaronl1011/letterbox/internal/platform/kernel"
	"github.com/aaronl1011/letterbox/internal/platform/tracing"
	"github.com/aaronl1011/letterbox/internal/ui"
)

// Options configure the battery beyond the environment.
type Options struct {
	// Dev keeps recent traces for the viewer at /_dev/traces (default: in
	// development).
	Dev *bool
	// Exporter, if set, receives spans instead of an OTLP endpoint (tests).
	Exporter sdktrace.SpanExporter
}

// Module returns the battery configured from the environment.
func Module() kernel.Module { return ModuleWith(Options{}) }

// ModuleWith returns the battery with options.
func ModuleWith(o Options) kernel.Module {
	return kernel.ModuleFunc{ID: "telemetry", Fn: func(k *kernel.Kernel) error { return register(k, o) }}
}

type settings struct {
	traces, metrics string
	headers         map[string]string
	service         string
	ratio           float64
	interval        time.Duration
}

func read(get func(string, string) string) (settings, error) {
	s := settings{service: get("OTEL_SERVICE_NAME", "app"), ratio: 1, interval: time.Minute, headers: map[string]string{}}
	if p := get("OTEL_EXPORTER_OTLP_PROTOCOL", "http/json"); p != "http/json" {
		return s, fmt.Errorf("telemetry: OTEL_EXPORTER_OTLP_PROTOCOL=%s: this build speaks http/json (collectors accept it on :4318)", p)
	}
	base := strings.TrimRight(get("OTEL_EXPORTER_OTLP_ENDPOINT", ""), "/")
	s.traces = get("OTEL_EXPORTER_OTLP_TRACES_ENDPOINT", "")
	s.metrics = get("OTEL_EXPORTER_OTLP_METRICS_ENDPOINT", "")
	if base != "" {
		s.traces = cmpOr(s.traces, base+"/v1/traces")
		s.metrics = cmpOr(s.metrics, base+"/v1/metrics")
	}
	if get("OTEL_TRACES_EXPORTER", "otlp") == "none" {
		s.traces = ""
	}
	if get("OTEL_METRICS_EXPORTER", "otlp") == "none" {
		s.metrics = ""
	}
	for _, u := range []string{s.traces, s.metrics} {
		if u == "" {
			continue
		}
		if p, err := url.Parse(u); err != nil || (p.Scheme != "http" && p.Scheme != "https") || p.Host == "" {
			return s, fmt.Errorf("telemetry: endpoint %q: want an http(s) URL", u)
		}
	}
	for pair := range strings.SplitSeq(get("OTEL_EXPORTER_OTLP_HEADERS", ""), ",") {
		name, val, ok := strings.Cut(pair, "=")
		if !ok {
			continue
		}
		v, err := url.QueryUnescape(strings.TrimSpace(val))
		if err != nil {
			return s, fmt.Errorf("telemetry: OTEL_EXPORTER_OTLP_HEADERS: %w", err)
		}
		s.headers[strings.TrimSpace(name)] = v
	}
	if r := get("OTEL_TRACES_SAMPLER_ARG", ""); r != "" {
		f, err := strconv.ParseFloat(r, 64)
		if err != nil || f < 0 || f > 1 {
			return s, fmt.Errorf("telemetry: OTEL_TRACES_SAMPLER_ARG=%s: want a number from 0 to 1", r)
		}
		s.ratio = f
	}
	if v := get("OTEL_METRIC_EXPORT_INTERVAL", ""); v != "" {
		n, err := strconv.Atoi(v)
		if err != nil || n < 1000 {
			return s, fmt.Errorf("telemetry: OTEL_METRIC_EXPORT_INTERVAL=%s: want milliseconds, at least 1000", v)
		}
		s.interval = time.Duration(n) * time.Millisecond
	}
	return s, nil
}

func cmpOr(a, b string) string {
	if a != "" {
		return a
	}
	return b
}

func register(k *kernel.Kernel, o Options) error {
	get := k.Config.Get
	if get("OTEL_SDK_DISABLED", "") == "true" {
		return nil
	}
	s, err := read(get)
	if err != nil {
		return err
	}
	dev := k.Config.Dev()
	if o.Dev != nil {
		dev = *o.Dev
	}
	if s.traces == "" && s.metrics == "" && o.Exporter == nil && !dev {
		return nil // nothing to send anywhere: leave the no-op providers in place
	}

	res, err := resource.New(context.Background(), resource.WithFromEnv(), resource.WithTelemetrySDK(), resource.WithAttributes(
		attribute.String("service.name", s.service),
		attribute.String("service.version", kernel.Revision()),
		attribute.String("service.instance.id", k.Config.Node),
		attribute.String("deployment.environment.name", string(k.Config.Env)),
	))
	if err != nil && !errors.Is(err, resource.ErrPartialResource) {
		return fmt.Errorf("telemetry: resource: %w", err)
	}
	client := &http.Client{Timeout: 10 * time.Second}
	otel.SetErrorHandler(otel.ErrorHandlerFunc(func(err error) { k.Log.Warn("telemetry", "err", err) }))

	sampler := sdktrace.ParentBased(sdktrace.TraceIDRatioBased(s.ratio))
	if dev {
		sampler = sdktrace.AlwaysSample()
	}
	topts := []sdktrace.TracerProviderOption{sdktrace.WithResource(res), sdktrace.WithSampler(sampler)}
	if s.traces != "" {
		topts = append(topts, sdktrace.WithBatcher(&spanExporter{&poster{url: s.traces, headers: s.headers, client: client}}))
	}
	if o.Exporter != nil {
		topts = append(topts, sdktrace.WithSyncer(o.Exporter))
	}
	if dev {
		rec := newRecorder(200)
		topts = append(topts, sdktrace.WithSpanProcessor(rec))
		rec.mount(k)
		k.AddCommand(ui.Command{Label: "Traces", Href: DevPath, Group: "Development"})
	}
	tp := sdktrace.NewTracerProvider(topts...)
	otel.SetTracerProvider(tp)
	tracing.Enable()
	k.OnStop(tp.Shutdown)

	if s.metrics != "" {
		exp := &metricExporter{&poster{url: s.metrics, headers: s.headers, client: client}}
		mp := sdkmetric.NewMeterProvider(sdkmetric.WithResource(res),
			sdkmetric.WithReader(sdkmetric.NewPeriodicReader(exp, sdkmetric.WithInterval(s.interval))))
		otel.SetMeterProvider(mp)
		k.OnStop(mp.Shutdown)
	}
	return nil
}
