package telemetry

import (
	"cmp"
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"slices"
	"strings"
	"sync"
	"time"

	"go.opentelemetry.io/otel/codes"
	sdktrace "go.opentelemetry.io/otel/sdk/trace"
	"go.opentelemetry.io/otel/trace"

	"github.com/aaronl1011/letterbox/internal/platform/httpx"
	"github.com/aaronl1011/letterbox/internal/platform/kernel"
)

// DevPath is where the trace viewer is served in development.
const DevPath = "/_dev/traces"

// recorder keeps the latest traces in memory for the dev viewer. It's a span
// processor, so it sees every sampled span as it ends.
type recorder struct {
	mu     sync.Mutex
	traces map[trace.TraceID]*devTrace
	order  []trace.TraceID // oldest first
	max    int
}

type devTrace struct {
	ID    trace.TraceID
	Spans []devSpan
}

type devSpan struct {
	ID, Parent trace.SpanID
	Name       string
	Kind       trace.SpanKind
	Start, End time.Time
	Attrs      []attr
	Err        string
	Links      []trace.SpanContext
	Events     []string
}

type attr struct{ Key, Value string }

func newRecorder(max int) *recorder {
	return &recorder{traces: map[trace.TraceID]*devTrace{}, max: max}
}

func (r *recorder) OnStart(context.Context, sdktrace.ReadWriteSpan) {}
func (r *recorder) Shutdown(context.Context) error                  { return nil }
func (r *recorder) ForceFlush(context.Context) error                { return nil }

func (r *recorder) OnEnd(s sdktrace.ReadOnlySpan) {
	ds := devSpan{
		ID: s.SpanContext().SpanID(), Parent: s.Parent().SpanID(), Name: s.Name(), Kind: s.SpanKind(),
		Start: s.StartTime(), End: s.EndTime(),
	}
	for _, kv := range s.Attributes() {
		ds.Attrs = append(ds.Attrs, attr{string(kv.Key), kv.Value.String()})
	}
	if st := s.Status(); st.Code == codes.Error {
		ds.Err = cmp.Or(st.Description, "error")
	}
	for _, l := range s.Links() {
		ds.Links = append(ds.Links, l.SpanContext)
	}
	for _, e := range s.Events() {
		ds.Events = append(ds.Events, e.Name)
	}
	tid := s.SpanContext().TraceID()
	r.mu.Lock()
	defer r.mu.Unlock()
	t, ok := r.traces[tid]
	if !ok {
		t = &devTrace{ID: tid}
		r.traces[tid] = t
		r.order = append(r.order, tid)
		if len(r.order) > r.max {
			delete(r.traces, r.order[0])
			r.order = r.order[1:]
		}
	}
	t.Spans = append(t.Spans, ds)
}

// summary is one line in the trace list.
type summary struct {
	ID    string
	Name  string
	Start time.Time
	Took  time.Duration
	Spans int
	Err   bool
}

func (r *recorder) list(q string) []summary {
	r.mu.Lock()
	defer r.mu.Unlock()
	out := make([]summary, 0, len(r.order))
	for i := len(r.order) - 1; i >= 0; i-- {
		t := r.traces[r.order[i]]
		rows := waterfall(t.Spans)
		if len(rows) == 0 {
			continue
		}
		s := summary{ID: t.ID.String(), Name: rows[0].Name, Start: rows[0].Start, Spans: len(t.Spans)}
		end := rows[0].End
		for _, sp := range t.Spans {
			s.Start = minTime(s.Start, sp.Start)
			if sp.End.After(end) {
				end = sp.End
			}
			s.Err = s.Err || sp.Err != ""
		}
		s.Took = end.Sub(s.Start)
		if q != "" && !strings.Contains(strings.ToLower(s.Name), strings.ToLower(q)) {
			continue
		}
		out = append(out, s)
	}
	return out
}

func minTime(a, b time.Time) time.Time {
	if b.Before(a) {
		return b
	}
	return a
}

func (r *recorder) get(id string) (devTrace, bool) {
	tid, err := trace.TraceIDFromHex(id)
	if err != nil {
		return devTrace{}, false
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	t, ok := r.traces[tid]
	if !ok {
		return devTrace{}, false
	}
	return devTrace{ID: t.ID, Spans: slices.Clone(t.Spans)}, true
}

// row is a span placed in a waterfall: its depth, and its bar on a 0–1000 scale.
type row struct {
	devSpan
	Depth         int
	Offset, Width float64
	At            time.Duration // since the trace began
}

func (r row) Took() time.Duration { return r.End.Sub(r.Start) }

// waterfall orders spans as a tree (children by start time) and places them on
// the trace's time scale. Spans whose parent isn't here (an untraced caller, a
// span still running) start trees of their own.
func waterfall(spans []devSpan) []row {
	if len(spans) == 0 {
		return nil
	}
	have := map[trace.SpanID]bool{}
	start, end := spans[0].Start, spans[0].End
	for _, s := range spans {
		have[s.ID] = true
		start = minTime(start, s.Start)
		if s.End.After(end) {
			end = s.End
		}
	}
	total := max(float64(end.Sub(start)), 1)
	kids := map[trace.SpanID][]devSpan{}
	var roots []devSpan
	for _, s := range spans {
		if s.Parent.IsValid() && have[s.Parent] {
			kids[s.Parent] = append(kids[s.Parent], s)
		} else {
			roots = append(roots, s)
		}
	}
	byStart := func(a, b devSpan) int { return a.Start.Compare(b.Start) }
	slices.SortStableFunc(roots, byStart)
	out := make([]row, 0, len(spans))
	var walk func(s devSpan, depth int)
	walk = func(s devSpan, depth int) {
		off := float64(s.Start.Sub(start)) / total * 1000
		w := max(float64(s.End.Sub(s.Start))/total*1000, 2)
		out = append(out, row{devSpan: s, Depth: min(depth, 12), Offset: off, Width: min(w, 1000-off), At: s.Start.Sub(start)})
		cs := kids[s.ID]
		slices.SortStableFunc(cs, byStart)
		for _, c := range cs {
			walk(c, depth+1)
		}
	}
	for _, r := range roots {
		walk(r, 0)
	}
	return out
}

func (r *recorder) mount(k *kernel.Kernel) {
	k.HandleFunc("GET "+DevPath, func(w http.ResponseWriter, req *http.Request) {
		list := r.list(req.URL.Query().Get("q"))
		if req.URL.Query().Get("format") == "json" {
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(list)
			return
		}
		w.Header().Set("Cache-Control", "no-store")
		if req.Header.Get("HX-Request") != "" {
			httpx.Render(w, req, http.StatusOK, traceList(list))
			return
		}
		httpx.Render(w, req, http.StatusOK, tracesPage(list, req.URL.Query().Get("q")))
	})
	k.HandleFunc("GET "+DevPath+"/{id}", func(w http.ResponseWriter, req *http.Request) {
		t, ok := r.get(req.PathValue("id"))
		if !ok {
			http.NotFound(w, req)
			return
		}
		rows := waterfall(t.Spans)
		if req.URL.Query().Get("format") == "json" {
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(rows)
			return
		}
		w.Header().Set("Cache-Control", "no-store")
		httpx.Render(w, req, http.StatusOK, tracePage(t.ID.String(), rows))
	})
}

func ms(d time.Duration) string {
	switch {
	case d < time.Millisecond:
		return fmt.Sprintf("%dµs", d.Microseconds())
	case d < 10*time.Second:
		return fmt.Sprintf("%.1fms", float64(d.Microseconds())/1000)
	default:
		return d.Round(100 * time.Millisecond).String()
	}
}

func kindLabel(k trace.SpanKind) string {
	switch k {
	case trace.SpanKindServer:
		return "server"
	case trace.SpanKindClient:
		return "client"
	case trace.SpanKindProducer:
		return "producer"
	case trace.SpanKindConsumer:
		return "consumer"
	default:
		return ""
	}
}
