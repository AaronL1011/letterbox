package llm

import (
	"context"
	"fmt"
	"iter"
	"net"
	"net/url"
	"regexp"
	"slices"
	"strings"
	"sync"

	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/metric"
	"go.opentelemetry.io/otel/trace"

	"github.com/aaronl1011/letterbox/internal/platform/tracing"
)

// APIs an endpoint may speak.
const (
	OpenAI    = "openai"    // Chat Completions, which most servers implement
	Anthropic = "anthropic" // Messages
	Fake      = "fake"      // scripted, no network (llm/fake)
)

// Endpoint is one configured model server.
type Endpoint struct {
	Name    string            // how code and people pick it ("default", "fast", "local", …)
	API     string            // OpenAI, Anthropic or Fake
	URL     string            // base URL, e.g. http://localhost:11434/v1
	Key     string            `json:"-"` // API key, if the server needs one
	Model   string            // the model to ask for
	Headers map[string]string `json:"-"` // extra request headers (gateways, attribution)
}

// Local reports whether the endpoint runs on this machine or private network,
// so data sent to it stays there.
func (e Endpoint) Local() bool {
	if e.API == Fake {
		return true
	}
	u, err := url.Parse(e.URL)
	if err != nil {
		return false
	}
	h := u.Hostname()
	if h == "localhost" || strings.HasSuffix(h, ".localhost") || strings.HasSuffix(h, ".local") || strings.HasSuffix(h, ".internal") {
		return true
	}
	ip := net.ParseIP(h)
	return ip != nil && (ip.IsLoopback() || ip.IsPrivate())
}

// Label describes the endpoint for people: "qwen3 on localhost:11434".
func (e Endpoint) Label() string {
	if e.API == Fake {
		return "fake model (scripted, for development)"
	}
	host := e.URL
	if u, err := url.Parse(e.URL); err == nil && u.Host != "" {
		host = u.Host
	}
	return e.Model + " on " + host
}

// preset is a well-known server, so configuration can name it instead of a URL.
type preset struct {
	api, url, keyEnv string
}

// Presets are the servers APP_LLM_URL may name directly. Hosted ones read their
// conventional key variable (OPENAI_API_KEY, …) when APP_LLM_KEY is unset.
var presets = map[string]preset{
	"openai":     {OpenAI, "https://api.openai.com/v1", "OPENAI_API_KEY"},
	"anthropic":  {Anthropic, "https://api.anthropic.com/v1", "ANTHROPIC_API_KEY"},
	"openrouter": {OpenAI, "https://openrouter.ai/api/v1", "OPENROUTER_API_KEY"},
	"gemini":     {OpenAI, "https://generativelanguage.googleapis.com/v1beta/openai", "GEMINI_API_KEY"},
	"groq":       {OpenAI, "https://api.groq.com/openai/v1", "GROQ_API_KEY"},
	"mistral":    {OpenAI, "https://api.mistral.ai/v1", "MISTRAL_API_KEY"},
	"deepseek":   {OpenAI, "https://api.deepseek.com/v1", "DEEPSEEK_API_KEY"},
	"together":   {OpenAI, "https://api.together.xyz/v1", "TOGETHER_API_KEY"},
	"xai":        {OpenAI, "https://api.x.ai/v1", "XAI_API_KEY"},
	"ollama":     {OpenAI, "http://localhost:11434/v1", ""},
	"lmstudio":   {OpenAI, "http://localhost:1234/v1", ""},
	"vllm":       {OpenAI, "http://localhost:8000/v1", ""},
	"fake":       {Fake, "", ""},
}

// Presets lists the names APP_LLM_URL accepts in place of a URL.
func Presets() []string {
	out := make([]string, 0, len(presets))
	for k := range presets {
		out = append(out, k)
	}
	slices.Sort(out)
	return out
}

var nameRe = regexp.MustCompile(`^[a-z][a-z0-9_]{0,31}$`)

// FromEnv reads endpoints from configuration (get returns def when key is unset):
//
//	APP_LLM_URL       a preset (ollama, openai, anthropic, openrouter, …) or a base URL
//	APP_LLM_MODEL     the model, e.g. qwen3:8b or anthropic/claude-sonnet-4.5
//	APP_LLM_KEY       the API key (default: the preset's own variable, e.g. OPENAI_API_KEY)
//	APP_LLM_API       openai or anthropic (default: the preset's, else openai)
//	APP_LLM_HEADERS   extra headers: "Name=value, Other=value"
//
// make the "default" endpoint. More are named in APP_LLM_ENDPOINTS ("fast,local")
// and configured the same way with the name inserted: APP_LLM_FAST_URL, … No
// configuration means no endpoints. apis lists the APIs that may be named
// (default: OpenAI, Anthropic and Fake; llm/connect passes its adapters').
func FromEnv(get func(key, def string) string, apis ...string) ([]Endpoint, error) {
	if len(apis) == 0 {
		apis = []string{OpenAI, Anthropic, Fake}
	}
	var out []Endpoint
	var errs []string
	read := func(name, prefix string) {
		raw := get(prefix+"URL", "")
		if raw == "" {
			if name != "default" {
				errs = append(errs, prefix+"URL is not set")
			}
			return
		}
		ep := Endpoint{Name: name, Model: get(prefix+"MODEL", ""), API: get(prefix+"API", "")}
		keyEnv := ""
		if p, ok := presets[strings.ToLower(raw)]; ok {
			ep.URL, keyEnv = p.url, p.keyEnv
			if ep.API == "" {
				ep.API = p.api
			}
		} else {
			u, err := url.Parse(raw)
			if err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Host == "" {
				errs = append(errs, fmt.Sprintf("%sURL: want a preset (%s) or an http(s) URL, got %q", prefix, strings.Join(Presets(), ", "), raw))
				return
			}
			ep.URL = strings.TrimRight(raw, "/")
		}
		if ep.API == "" {
			ep.API = OpenAI
		}
		ep.Key = get(prefix+"KEY", "")
		if ep.Key == "" && keyEnv != "" {
			ep.Key = get(keyEnv, "")
		}
		switch {
		case !slices.Contains(apis, ep.API):
			errs = append(errs, fmt.Sprintf("%sAPI: want one of %s, got %q", prefix, strings.Join(apis, ", "), ep.API))
			return
		case ep.Model == "" && ep.API != Fake:
			errs = append(errs, prefix+"MODEL is not set (the model to use, e.g. qwen3:8b)")
			return
		case ep.Key == "" && !ep.Local() && keyEnv != "":
			errs = append(errs, fmt.Sprintf("%sKEY is not set (or %s)", prefix, keyEnv))
			return
		}
		if h := get(prefix+"HEADERS", ""); h != "" {
			ep.Headers = map[string]string{}
			for kv := range strings.SplitSeq(h, ",") {
				k, v, ok := strings.Cut(kv, "=")
				if k = strings.TrimSpace(k); !ok || k == "" {
					errs = append(errs, fmt.Sprintf("%sHEADERS: want Name=value pairs, got %q", prefix, kv))
					continue
				}
				ep.Headers[k] = strings.TrimSpace(v)
			}
		}
		out = append(out, ep)
	}
	read("default", "APP_LLM_")
	for n := range strings.SplitSeq(get("APP_LLM_ENDPOINTS", ""), ",") {
		n = strings.ToLower(strings.TrimSpace(n))
		switch {
		case n == "":
		case !nameRe.MatchString(n) || n == "default":
			errs = append(errs, fmt.Sprintf("APP_LLM_ENDPOINTS: %q isn't a usable name (lower-case letters, digits, _)", n))
		default:
			read(n, "APP_LLM_"+strings.ToUpper(n)+"_")
		}
	}
	if len(errs) > 0 {
		return out, fmt.Errorf("llm: %s", strings.Join(errs, "; "))
	}
	return out, nil
}

// Router is a Provider over named endpoints. The first one added is the default.
type Router struct {
	mu    sync.RWMutex
	order []string
	eps   map[string]routed
}

type routed struct {
	ep Endpoint
	p  Provider
}

// NewRouter returns a router with no endpoints: every request fails with ErrNoModel.
func NewRouter() *Router { return &Router{eps: map[string]routed{}} }

// Add connects an endpoint (replacing one of the same name).
func (r *Router) Add(ep Endpoint, p Provider) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if _, ok := r.eps[ep.Name]; !ok {
		r.order = append(r.order, ep.Name)
	}
	r.eps[ep.Name] = routed{ep, p}
}

// Endpoints lists the connected endpoints, the default first.
func (r *Router) Endpoints() []Endpoint {
	r.mu.RLock()
	defer r.mu.RUnlock()
	out := make([]Endpoint, len(r.order))
	for i, n := range r.order {
		out[i] = r.eps[n].ep
	}
	return out
}

// Lookup returns an endpoint by name ("" = the default).
func (r *Router) Lookup(name string) (Endpoint, bool) {
	r.mu.RLock()
	defer r.mu.RUnlock()
	if name == "" {
		if len(r.order) == 0 {
			return Endpoint{}, false
		}
		name = r.order[0]
	}
	e, ok := r.eps[name]
	return e.ep, ok
}

// Stream sends req to its endpoint, using the endpoint's model unless req names one.
func (r *Router) Stream(ctx context.Context, req Request) iter.Seq2[Chunk, error] {
	ep, ok := r.Lookup(req.Endpoint)
	if !ok {
		if req.Endpoint != "" {
			return Fail(fmt.Errorf("%w: no endpoint named %q", ErrNoModel, req.Endpoint))
		}
		return Fail(ErrNoModel)
	}
	r.mu.RLock()
	p := r.eps[ep.Name].p
	r.mu.RUnlock()
	req.Endpoint = ep.Name
	if req.Model == "" {
		req.Model = ep.Model
	}
	return traced(ctx, ep, req, p)
}

var tokens, _ = tracing.Meter().Int64Histogram("gen_ai.client.token.usage", metric.WithUnit("{token}"),
	metric.WithDescription("Tokens used per model call"),
	metric.WithExplicitBucketBoundaries(1, 4, 16, 64, 256, 1024, 4096, 16384, 65536, 262144, 1048576))

// traced wraps a model call in a GenAI client span ("chat <model>") and records
// its token usage.
func traced(ctx context.Context, ep Endpoint, req Request, p Provider) iter.Seq2[Chunk, error] {
	return func(yield func(Chunk, error) bool) {
		ctx, span := tracing.Start(ctx, "chat "+req.Model, trace.WithSpanKind(trace.SpanKindClient), trace.WithAttributes(
			tracing.String("gen_ai.operation.name", "chat"), tracing.String("gen_ai.provider.name", ep.API),
			tracing.String("gen_ai.request.model", req.Model), tracing.String("app.llm.endpoint", ep.Name),
			tracing.Int("app.llm.messages", len(req.Messages)), tracing.Int("app.llm.tools", len(req.Tools))))
		var err error
		var usage *Usage
		stop, chunks := "", 0
		defer func() {
			span.SetAttributes(tracing.Int("app.llm.chunks", chunks))
			if stop != "" {
				span.SetAttributes(attribute.StringSlice("gen_ai.response.finish_reasons", []string{stop}))
			}
			if usage != nil {
				span.SetAttributes(tracing.Int("gen_ai.usage.input_tokens", usage.In), tracing.Int("gen_ai.usage.output_tokens", usage.Out))
				attrs := func(kind string) metric.MeasurementOption {
					return metric.WithAttributes(tracing.String("gen_ai.operation.name", "chat"), tracing.String("gen_ai.provider.name", ep.API),
						tracing.String("gen_ai.request.model", req.Model), tracing.String("gen_ai.token.type", kind))
				}
				tokens.Record(ctx, int64(usage.In), attrs("input"))
				tokens.Record(ctx, int64(usage.Out), attrs("output"))
			}
			tracing.End(span, err)
		}()
		for c, e := range p.Stream(ctx, req) {
			if e != nil {
				err = e
			} else {
				chunks++
				if c.Usage != nil {
					usage = c.Usage
				}
				if c.Stop != "" {
					stop = c.Stop
				}
			}
			if !yield(c, e) {
				return
			}
		}
	}
}
