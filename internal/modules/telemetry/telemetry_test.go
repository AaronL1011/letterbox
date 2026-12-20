package telemetry_test

import (
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"go.opentelemetry.io/otel/sdk/trace/tracetest"

	"github.com/aaronl1011/letterbox/internal/app/example"
	"github.com/aaronl1011/letterbox/internal/modules/telemetry"
	"github.com/aaronl1011/letterbox/internal/platform/config"
	"github.com/aaronl1011/letterbox/internal/platform/kernel"
	"github.com/aaronl1011/letterbox/internal/platform/kerneltest"
)

// One trace follows a change from the request that made it to the tab it was
// streamed to, through dispatch, the handler, the log, the projection and the
// stream render, each span the child of the one before.
func TestOneTraceFromRequestToStream(t *testing.T) {
	exp := tracetest.NewInMemoryExporter()
	dev := true
	h := kerneltest.Start(t, telemetry.ModuleWith(telemetry.Options{Exporter: exp, Dev: &dev}), example.Module())
	s := h.Stream(t, "", "", example.Channel)
	h.MustDo(t, "example.create.v1", map[string]any{"title": "traced"})
	s.Next(t)

	want := []string{"POST /a/{name}", "action example.create.v1", "handle", "append", "project example.created.v1", "stream example.created.v1", "sse send"}
	var spans tracetest.SpanStubs
	for range 100 {
		spans = exp.GetSpans()
		if has(spans, "sse send") {
			break
		}
		time.Sleep(20 * time.Millisecond)
	}
	byName := map[string]tracetest.SpanStub{}
	for _, sp := range spans {
		byName[sp.Name] = sp
	}
	root, ok := byName[want[0]]
	if !ok {
		t.Fatalf("no request span in %v", names(spans))
	}
	parentOf := map[string]string{
		"action example.create.v1":   "POST /a/{name}",
		"handle":                     "action example.create.v1",
		"append":                     "action example.create.v1",
		"project example.created.v1": "append",
		"stream example.created.v1":  "append",
		"sse send":                   "stream example.created.v1",
	}
	for _, n := range want {
		sp, ok := byName[n]
		if !ok {
			t.Fatalf("no %q span in %v", n, names(spans))
		}
		if sp.SpanContext.TraceID() != root.SpanContext.TraceID() {
			t.Errorf("%q is in another trace", n)
		}
		if p := parentOf[n]; p != "" && sp.Parent.SpanID() != byName[p].SpanContext.SpanID() {
			t.Errorf("%q's parent isn't %q", n, p)
		}
	}
	if attr(byName["action example.create.v1"], "action.outcome") != "ok" || attr(root, "http.route") != "/a/{name}" {
		t.Errorf("attributes: %+v / %+v", byName["action example.create.v1"].Attributes, root.Attributes)
	}

	// The dev viewer lists the trace and draws its waterfall.
	tid := root.SpanContext.TraceID().String()
	code, page := h.Page(t, telemetry.DevPath)
	if code != http.StatusOK || !strings.Contains(page, tid) {
		t.Fatalf("trace list (%d) lacks %s", code, tid)
	}
	code, page = h.Page(t, telemetry.DevPath+"/"+tid)
	if code != http.StatusOK || !strings.Contains(page, "sse send") || !strings.Contains(page, "<rect") {
		t.Fatalf("waterfall (%d): %s", code, page)
	}
}

func has(spans tracetest.SpanStubs, name string) bool {
	for _, s := range spans {
		if s.Name == name {
			return true
		}
	}
	return false
}

func names(spans tracetest.SpanStubs) []string {
	var out []string
	for _, s := range spans {
		out = append(out, s.Name)
	}
	return out
}

func attr(s tracetest.SpanStub, key string) string {
	for _, a := range s.Attributes {
		if string(a.Key) == key {
			return a.Value.String()
		}
	}
	return ""
}

// Spans and metrics reach a collector as OTLP/HTTP JSON.
func TestExportsOTLPJSON(t *testing.T) {
	var mu sync.Mutex
	got := map[string][]map[string]any{}
	collector := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		b, _ := io.ReadAll(r.Body)
		var body map[string]any
		if r.Header.Get("Content-Type") != "application/json" || json.Unmarshal(b, &body) != nil || r.Header.Get("Api-Key") != "s3cret" {
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		mu.Lock()
		got[r.URL.Path] = append(got[r.URL.Path], body)
		mu.Unlock()
	}))
	defer collector.Close()
	dev := false
	h := kerneltest.StartWith(t, kerneltest.Options{Env: map[string]string{
		"OTEL_EXPORTER_OTLP_ENDPOINT": collector.URL,
		"OTEL_EXPORTER_OTLP_HEADERS":  "api-key=s3cret",
		"OTEL_SERVICE_NAME":           "probe",
		"OTEL_METRIC_EXPORT_INTERVAL": "1000",
	}}, telemetry.ModuleWith(telemetry.Options{Dev: &dev}), example.Module())
	h.MustDo(t, "example.create.v1", map[string]any{"title": "exported"})
	h.Stop(t) // flushes both

	mu.Lock()
	defer mu.Unlock()
	traces, metrics := got["/v1/traces"], got["/v1/metrics"]
	if len(traces) == 0 || len(metrics) == 0 {
		t.Fatalf("collector got %d trace and %d metric payloads", len(traces), len(metrics))
	}
	b, _ := json.Marshal(traces)
	for _, want := range []string{`"stringValue":"probe"`, `"name":"action example.create.v1"`, `"kind":2`, `"traceId":"`} {
		if !strings.Contains(string(b), want) {
			t.Errorf("traces lack %s", want)
		}
	}
	b, _ = json.Marshal(metrics)
	for _, want := range []string{`"name":"app.action.duration"`, `"name":"http.server.request.duration"`, `"histogram"`, `"explicitBounds"`} {
		if !strings.Contains(string(b), want) {
			t.Errorf("metrics lack %s", want)
		}
	}
}

func TestBadSettingsFailAtBoot(t *testing.T) {
	for env, want := range map[string]string{
		"OTEL_EXPORTER_OTLP_PROTOCOL": "grpc",
		"OTEL_TRACES_SAMPLER_ARG":     "2",
		"OTEL_EXPORTER_OTLP_ENDPOINT": "localhost:4318",
	} {
		dir := t.TempDir()
		cfg, _ := config.LoadFrom(func(k string) string {
			return map[string]string{env: want, "APP_ENV": "test", "APP_DATA_DIR": dir}[k]
		})
		k, err := kernel.New(cfg, telemetry.Module())
		if k != nil {
			_ = k.Stop(t.Context())
		}
		if err == nil || !strings.Contains(err.Error(), "telemetry") {
			t.Errorf("%s=%s: err = %v", env, want, err)
		}
	}
}
