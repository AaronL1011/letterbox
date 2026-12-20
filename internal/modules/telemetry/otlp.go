package telemetry

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"strconv"
	"time"

	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/codes"
	"go.opentelemetry.io/otel/sdk/instrumentation"
	sdkmetric "go.opentelemetry.io/otel/sdk/metric"
	"go.opentelemetry.io/otel/sdk/metric/metricdata"
	"go.opentelemetry.io/otel/sdk/resource"
	sdktrace "go.opentelemetry.io/otel/sdk/trace"
)

// The official OTLP exporters bring in gRPC and protobuf (about 11 MB of binary).
// Every collector also accepts OTLP over HTTP as JSON, which is what these speak:
// the same data, encoded per the OTLP/JSON mapping (hex IDs, 64-bit ints as strings).

// poster sends OTLP/JSON payloads to one endpoint.
type poster struct {
	url     string
	headers map[string]string
	client  *http.Client
}

func (p *poster) post(ctx context.Context, body any) error {
	b, err := json.Marshal(body)
	if err != nil {
		return err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, p.url, bytes.NewReader(b))
	if err != nil {
		return err
	}
	req.Header.Set("Content-Type", "application/json")
	for k, v := range p.headers {
		req.Header.Set(k, v)
	}
	resp, err := p.client.Do(req)
	if err != nil {
		return fmt.Errorf("otlp: %w", err)
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode/100 != 2 {
		msg, _ := io.ReadAll(io.LimitReader(resp.Body, 512))
		return fmt.Errorf("otlp: %s: %s %s", p.url, resp.Status, bytes.TrimSpace(msg))
	}
	_, _ = io.Copy(io.Discard, resp.Body)
	return nil
}

// spanExporter is an sdktrace.SpanExporter speaking OTLP/HTTP JSON.
type spanExporter struct{ p *poster }

func (e *spanExporter) ExportSpans(ctx context.Context, spans []sdktrace.ReadOnlySpan) error {
	if len(spans) == 0 {
		return nil
	}
	type scopeKey struct {
		res   *resource.Resource
		scope instrumentation.Scope
	}
	groups := map[scopeKey][]any{}
	var order []scopeKey
	for _, s := range spans {
		k := scopeKey{s.Resource(), s.InstrumentationScope()}
		if _, ok := groups[k]; !ok {
			order = append(order, k)
		}
		groups[k] = append(groups[k], spanJSON(s))
	}
	var rs []any
	for _, k := range order {
		rs = append(rs, map[string]any{
			"resource":   resourceJSON(k.res),
			"scopeSpans": []any{map[string]any{"scope": scopeJSON(k.scope), "spans": groups[k]}},
		})
	}
	return e.p.post(ctx, map[string]any{"resourceSpans": rs})
}

func (e *spanExporter) Shutdown(context.Context) error { return nil }

func spanJSON(s sdktrace.ReadOnlySpan) map[string]any {
	sc := s.SpanContext()
	out := map[string]any{
		"traceId":           sc.TraceID().String(),
		"spanId":            sc.SpanID().String(),
		"name":              s.Name(),
		"kind":              int(s.SpanKind()), // the OTel API and OTLP number kinds alike
		"startTimeUnixNano": nanos(s.StartTime()),
		"endTimeUnixNano":   nanos(s.EndTime()),
		"attributes":        attrsJSON(s.Attributes()),
	}
	if p := s.Parent(); p.IsValid() {
		out["parentSpanId"] = p.SpanID().String()
	}
	if st := s.Status(); st.Code != codes.Unset {
		code := 1 // OTLP: 1 = ok, 2 = error (the API has them the other way round)
		if st.Code == codes.Error {
			code = 2
		}
		out["status"] = map[string]any{"code": code, "message": st.Description}
	}
	if evs := s.Events(); len(evs) > 0 {
		var list []any
		for _, ev := range evs {
			list = append(list, map[string]any{"timeUnixNano": nanos(ev.Time), "name": ev.Name, "attributes": attrsJSON(ev.Attributes)})
		}
		out["events"] = list
	}
	if ls := s.Links(); len(ls) > 0 {
		var list []any
		for _, l := range ls {
			list = append(list, map[string]any{
				"traceId": l.SpanContext.TraceID().String(), "spanId": l.SpanContext.SpanID().String(),
				"attributes": attrsJSON(l.Attributes),
			})
		}
		out["links"] = list
	}
	return out
}

func nanos(t time.Time) string { return strconv.FormatInt(t.UnixNano(), 10) }

func resourceJSON(r *resource.Resource) map[string]any {
	if r == nil {
		return map[string]any{"attributes": []any{}}
	}
	return map[string]any{"attributes": attrsJSON(r.Attributes())}
}

func scopeJSON(s instrumentation.Scope) map[string]any {
	return map[string]any{"name": s.Name, "version": s.Version}
}

func attrsJSON(kvs []attribute.KeyValue) []any {
	out := make([]any, 0, len(kvs))
	for _, kv := range kvs {
		out = append(out, map[string]any{"key": string(kv.Key), "value": valueJSON(kv.Value)})
	}
	return out
}

func valueJSON(v attribute.Value) map[string]any {
	switch v.Type() {
	case attribute.BOOL:
		return map[string]any{"boolValue": v.AsBool()}
	case attribute.INT64:
		return map[string]any{"intValue": strconv.FormatInt(v.AsInt64(), 10)}
	case attribute.FLOAT64:
		return map[string]any{"doubleValue": v.AsFloat64()}
	case attribute.BOOLSLICE, attribute.INT64SLICE, attribute.FLOAT64SLICE, attribute.STRINGSLICE:
		var vals []any
		switch v.Type() {
		case attribute.BOOLSLICE:
			for _, b := range v.AsBoolSlice() {
				vals = append(vals, valueJSON(attribute.BoolValue(b)))
			}
		case attribute.INT64SLICE:
			for _, n := range v.AsInt64Slice() {
				vals = append(vals, valueJSON(attribute.Int64Value(n)))
			}
		case attribute.FLOAT64SLICE:
			for _, f := range v.AsFloat64Slice() {
				vals = append(vals, valueJSON(attribute.Float64Value(f)))
			}
		default:
			for _, s := range v.AsStringSlice() {
				vals = append(vals, valueJSON(attribute.StringValue(s)))
			}
		}
		return map[string]any{"arrayValue": map[string]any{"values": vals}}
	default:
		return map[string]any{"stringValue": v.String()}
	}
}

// metricExporter is an sdkmetric.Exporter speaking OTLP/HTTP JSON.
type metricExporter struct{ p *poster }

func (e *metricExporter) Temporality(k sdkmetric.InstrumentKind) metricdata.Temporality {
	return sdkmetric.DefaultTemporalitySelector(k)
}

func (e *metricExporter) Aggregation(k sdkmetric.InstrumentKind) sdkmetric.Aggregation {
	return sdkmetric.DefaultAggregationSelector(k)
}

func (e *metricExporter) Export(ctx context.Context, rm *metricdata.ResourceMetrics) error {
	var scopes []any
	for _, sm := range rm.ScopeMetrics {
		var ms []any
		for _, m := range sm.Metrics {
			if j := metricJSON(m); j != nil {
				ms = append(ms, j)
			}
		}
		if len(ms) > 0 {
			scopes = append(scopes, map[string]any{"scope": scopeJSON(sm.Scope), "metrics": ms})
		}
	}
	if len(scopes) == 0 {
		return nil
	}
	return e.p.post(ctx, map[string]any{"resourceMetrics": []any{map[string]any{
		"resource": resourceJSON(rm.Resource), "scopeMetrics": scopes,
	}}})
}

func (e *metricExporter) ForceFlush(context.Context) error { return nil }
func (e *metricExporter) Shutdown(context.Context) error   { return nil }

func temporality(t metricdata.Temporality) int {
	if t == metricdata.DeltaTemporality {
		return 1
	}
	return 2 // cumulative
}

func metricJSON(m metricdata.Metrics) map[string]any {
	out := map[string]any{"name": m.Name, "description": m.Description, "unit": m.Unit}
	switch d := m.Data.(type) {
	case metricdata.Sum[int64]:
		out["sum"] = map[string]any{"dataPoints": points(d.DataPoints, intValue), "aggregationTemporality": temporality(d.Temporality), "isMonotonic": d.IsMonotonic}
	case metricdata.Sum[float64]:
		out["sum"] = map[string]any{"dataPoints": points(d.DataPoints, floatValue), "aggregationTemporality": temporality(d.Temporality), "isMonotonic": d.IsMonotonic}
	case metricdata.Gauge[int64]:
		out["gauge"] = map[string]any{"dataPoints": points(d.DataPoints, intValue)}
	case metricdata.Gauge[float64]:
		out["gauge"] = map[string]any{"dataPoints": points(d.DataPoints, floatValue)}
	case metricdata.Histogram[int64]:
		out["histogram"] = map[string]any{"dataPoints": histPoints(d.DataPoints), "aggregationTemporality": temporality(d.Temporality)}
	case metricdata.Histogram[float64]:
		out["histogram"] = map[string]any{"dataPoints": histPoints(d.DataPoints), "aggregationTemporality": temporality(d.Temporality)}
	default:
		return nil // exponential histograms and summaries aren't produced by the default aggregations
	}
	return out
}

func intValue(p map[string]any, v int64)     { p["asInt"] = strconv.FormatInt(v, 10) }
func floatValue(p map[string]any, v float64) { p["asDouble"] = v }

func points[N int64 | float64](dps []metricdata.DataPoint[N], set func(map[string]any, N)) []any {
	out := make([]any, 0, len(dps))
	for _, dp := range dps {
		p := map[string]any{"attributes": attrsJSON(dp.Attributes.ToSlice()), "startTimeUnixNano": nanos(dp.StartTime), "timeUnixNano": nanos(dp.Time)}
		set(p, dp.Value)
		out = append(out, p)
	}
	return out
}

func histPoints[N int64 | float64](dps []metricdata.HistogramDataPoint[N]) []any {
	out := make([]any, 0, len(dps))
	for _, dp := range dps {
		counts := make([]string, len(dp.BucketCounts))
		for i, c := range dp.BucketCounts {
			counts[i] = strconv.FormatUint(c, 10)
		}
		p := map[string]any{
			"attributes": attrsJSON(dp.Attributes.ToSlice()), "startTimeUnixNano": nanos(dp.StartTime), "timeUnixNano": nanos(dp.Time),
			"count": strconv.FormatUint(dp.Count, 10), "sum": float64(dp.Sum), "bucketCounts": counts, "explicitBounds": dp.Bounds,
		}
		if v, ok := dp.Min.Value(); ok {
			p["min"] = float64(v)
		}
		if v, ok := dp.Max.Value(); ok {
			p["max"] = float64(v)
		}
		out = append(out, p)
	}
	return out
}
