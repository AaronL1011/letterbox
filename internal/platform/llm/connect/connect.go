// Package connect turns endpoint configuration into a working llm.Router. It
// knows which adapter speaks each API (llm.Endpoint.API); Register adds one for
// another API (a cloud SDK, an in-process model) without touching anything else:
//
//	connect.Register("bedrock", func(ep llm.Endpoint) (llm.Provider, error) { return bedrock.New(ep) })
//
// then APP_LLM_API=bedrock selects it.
package connect

import (
	"fmt"
	"slices"
	"strings"
	"sync"

	"github.com/aaronl1011/letterbox/internal/platform/llm"
	"github.com/aaronl1011/letterbox/internal/platform/llm/anthropic"
	"github.com/aaronl1011/letterbox/internal/platform/llm/fake"
	"github.com/aaronl1011/letterbox/internal/platform/llm/openai"
)

// Adapter makes a provider for an endpoint.
type Adapter func(llm.Endpoint) (llm.Provider, error)

var (
	mu       sync.RWMutex
	adapters = map[string]Adapter{
		llm.OpenAI:    func(ep llm.Endpoint) (llm.Provider, error) { return openai.New(ep) },
		llm.Anthropic: func(ep llm.Endpoint) (llm.Provider, error) { return anthropic.New(ep) },
		llm.Fake:      func(llm.Endpoint) (llm.Provider, error) { return fake.Dev(), nil },
	}
)

// Register adds (or replaces) the adapter for an API. Call it before the kernel
// starts, e.g. from an init function or cmd/app's main.
func Register(api string, a Adapter) {
	mu.Lock()
	defer mu.Unlock()
	adapters[api] = a
}

// APIs lists the APIs there are adapters for.
func APIs() []string {
	mu.RLock()
	defer mu.RUnlock()
	out := make([]string, 0, len(adapters))
	for k := range adapters {
		out = append(out, k)
	}
	slices.Sort(out)
	return out
}

// Provider makes the provider for one endpoint.
func Provider(ep llm.Endpoint) (llm.Provider, error) {
	mu.RLock()
	a, ok := adapters[ep.API]
	mu.RUnlock()
	if !ok {
		return nil, fmt.Errorf("llm endpoint %s: no adapter for API %q (have %s)", ep.Name, ep.API, strings.Join(APIs(), ", "))
	}
	p, err := a(ep)
	if err != nil {
		return nil, fmt.Errorf("llm endpoint %s: %w", ep.Name, err)
	}
	return p, nil
}

// Env connects the endpoints configured in the environment (llm.FromEnv) to r.
func Env(r *llm.Router, get func(key, def string) string) error {
	eps, err := llm.FromEnv(get, APIs()...)
	if err != nil {
		return err
	}
	for _, ep := range eps {
		p, err := Provider(ep)
		if err != nil {
			return err
		}
		r.Add(ep, p)
	}
	return nil
}
