package llm_test

import (
	"context"
	"errors"
	"iter"
	"strings"
	"testing"

	"github.com/aaronl1011/letterbox/internal/platform/llm"
)

func env(m map[string]string) func(string, string) string {
	return func(k, def string) string {
		if v, ok := m[k]; ok {
			return v
		}
		return def
	}
}

func TestEndpointsFromEnv(t *testing.T) {
	eps, err := llm.FromEnv(env(map[string]string{
		"APP_LLM_URL": "ollama", "APP_LLM_MODEL": "qwen3:8b",
		"APP_LLM_ENDPOINTS": "big, claude",
		"APP_LLM_BIG_URL":   "openrouter", "APP_LLM_BIG_MODEL": "anthropic/claude-sonnet-4.5", "OPENROUTER_API_KEY": "or-key",
		"APP_LLM_BIG_HEADERS": "X-Title=My App, HTTP-Referer=https://example.com",
		"APP_LLM_CLAUDE_URL":  "https://gateway.example.com/anthropic/v1/", "APP_LLM_CLAUDE_API": "anthropic",
		"APP_LLM_CLAUDE_MODEL": "claude-haiku-4-5", "APP_LLM_CLAUDE_KEY": "k",
	}))
	if err != nil {
		t.Fatal(err)
	}
	if len(eps) != 3 {
		t.Fatalf("got %d endpoints", len(eps))
	}
	d, big, cl := eps[0], eps[1], eps[2]
	if d.Name != "default" || d.API != llm.OpenAI || d.URL != "http://localhost:11434/v1" || !d.Local() || d.Key != "" {
		t.Errorf("default = %+v", d)
	}
	if big.Key != "or-key" || big.Local() || big.Headers["X-Title"] != "My App" || big.Headers["HTTP-Referer"] != "https://example.com" {
		t.Errorf("big = %+v %v", big, big.Headers)
	}
	if cl.API != llm.Anthropic || cl.URL != "https://gateway.example.com/anthropic/v1" {
		t.Errorf("claude = %+v", cl)
	}
	if got := d.Label(); got != "qwen3:8b on localhost:11434" {
		t.Errorf("label = %q", got)
	}
}

func TestEndpointsFromEnvExplainsMistakes(t *testing.T) {
	for _, tc := range []struct {
		env  map[string]string
		want string
	}{
		{map[string]string{"APP_LLM_URL": "ollama"}, "APP_LLM_MODEL is not set"},
		{map[string]string{"APP_LLM_URL": "openai", "APP_LLM_MODEL": "m"}, "APP_LLM_KEY is not set (or OPENAI_API_KEY)"},
		{map[string]string{"APP_LLM_URL": "olama", "APP_LLM_MODEL": "m"}, "want a preset"},
		{map[string]string{"APP_LLM_URL": "fake", "APP_LLM_API": "gemini"}, "APP_LLM_API: want one of openai, anthropic, fake"},
		{map[string]string{"APP_LLM_ENDPOINTS": "fast"}, "APP_LLM_FAST_URL is not set"},
		{map[string]string{"APP_LLM_ENDPOINTS": "Not-OK"}, "isn't a usable name"},
	} {
		_, err := llm.FromEnv(env(tc.env))
		if err == nil || !strings.Contains(err.Error(), tc.want) {
			t.Errorf("%v: err = %v, want %q", tc.env, err, tc.want)
		}
	}
	if eps, err := llm.FromEnv(env(nil)); err != nil || len(eps) != 0 {
		t.Errorf("unconfigured: %v %v", eps, err)
	}
}

type echo struct{}

func (echo) Stream(_ context.Context, r llm.Request) iter.Seq2[llm.Chunk, error] {
	return func(yield func(llm.Chunk, error) bool) { yield(llm.Chunk{Text: r.Endpoint + ":" + r.Model}, nil) }
}

func TestRouterPicksEndpointAndModel(t *testing.T) {
	r := llm.NewRouter()
	if _, err := llm.Collect(r.Stream(t.Context(), llm.Request{})); !errors.Is(err, llm.ErrNoModel) {
		t.Fatalf("empty router: %v", err)
	}
	r.Add(llm.Endpoint{Name: "default", Model: "small"}, echo{})
	r.Add(llm.Endpoint{Name: "big", Model: "large"}, echo{})
	for _, tc := range []struct {
		endpoint, model, want string
	}{{"", "", "default:small"}, {"big", "", "big:large"}, {"big", "x", "big:x"}} {
		req := llm.Request{Endpoint: tc.endpoint, Model: tc.model}
		if got, _ := llm.Collect(r.Stream(t.Context(), req)); got.Text != tc.want {
			t.Errorf("%+v → %q, want %q", req, got.Text, tc.want)
		}
	}
	if _, err := llm.Collect(r.Stream(t.Context(), llm.Request{Endpoint: "nope"})); !errors.Is(err, llm.ErrNoModel) {
		t.Errorf("unknown endpoint: %v", err)
	}
}
