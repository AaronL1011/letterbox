// Package llm is a provider-neutral interface to language models, plus a router
// over named endpoints. Adapters (one package each, raw net/http, no SDKs) speak
// to the model servers:
//
//	llm/openai     the OpenAI-compatible Chat Completions API: OpenAI, OpenRouter,
//	               Ollama, LM Studio, vLLM, llama.cpp, Groq, Gemini, Mistral, …
//	llm/anthropic  the Anthropic Messages API
//	llm/fake       scripted replies for tests and offline development
//
// Code that needs a model asks the router for a stream, naming an endpoint or
// taking the default:
//
//	for c, err := range k.Models.Stream(ctx, llm.Request{Messages: msgs}) { … }
//	reply, err := llm.Collect(k.Models.Stream(ctx, req))
//
// Endpoints come from configuration (FromEnv), so connecting a different model,
// local or hosted, is a change of environment, not of code.
package llm

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"iter"
	"strings"
)

// Role is who wrote a message.
type Role string

const (
	User       Role = "user"
	Assistant  Role = "assistant"
	ToolResult Role = "tool" // a tool's result, answering one of the assistant's calls
)

// Message is one turn of a conversation.
type Message struct {
	Role   Role
	Text   string
	Calls  []Call // assistant: the tools it asked to run
	CallID string // tool: the call this answers
	Error  bool   // tool: the result is an error
}

// Call is a model asking for a tool to run.
type Call struct {
	ID   string          `json:"id"`
	Name string          `json:"name"`
	Args json.RawMessage `json:"args"`
}

// Tool is something a model may call: a name, what it does and a JSON Schema for
// its arguments.
type Tool struct {
	Name        string
	Description string
	Schema      json.RawMessage
}

// Request asks for one reply.
type Request struct {
	Endpoint    string // a configured endpoint's name ("" = the default)
	Model       string // overrides the endpoint's model
	System      string
	Messages    []Message
	Tools       []Tool
	MaxTokens   int      // 0 = the endpoint's default
	Temperature *float64 // nil = the model's default
}

// Usage counts tokens, as reported by the endpoint.
type Usage struct {
	In  int `json:"in"`
	Out int `json:"out"`
}

// Chunk is one piece of a streamed reply. Text arrives in pieces; a tool call
// arrives once, complete. The final chunk carries Stop and, if the endpoint
// reports it, Usage.
type Chunk struct {
	Text  string
	Call  *Call
	Usage *Usage
	Stop  string // "end", "tools", "length" or the endpoint's own reason
}

// Stop reasons, normalised across adapters.
const (
	StopEnd    = "end"    // the model finished
	StopTools  = "tools"  // the model wants tool results
	StopLength = "length" // the token limit cut it off
)

// Provider streams replies from a model.
type Provider interface {
	Stream(ctx context.Context, r Request) iter.Seq2[Chunk, error]
}

// ProviderFunc adapts a function into a Provider.
type ProviderFunc func(ctx context.Context, r Request) iter.Seq2[Chunk, error]

func (f ProviderFunc) Stream(ctx context.Context, r Request) iter.Seq2[Chunk, error] {
	return f(ctx, r)
}

// Reply is a whole reply, collected from a stream.
type Reply struct {
	Text  string
	Calls []Call
	Usage Usage
	Stop  string
}

// Collect reads a stream to the end.
func Collect(s iter.Seq2[Chunk, error]) (Reply, error) {
	var r Reply
	var b strings.Builder
	for c, err := range s {
		if err != nil {
			r.Text = b.String()
			return r, err
		}
		b.WriteString(c.Text)
		if c.Call != nil {
			r.Calls = append(r.Calls, *c.Call)
		}
		if c.Usage != nil {
			r.Usage = *c.Usage
		}
		if c.Stop != "" {
			r.Stop = c.Stop
		}
	}
	r.Text = b.String()
	return r, nil
}

// ErrNoModel means no endpoint is configured (or the one named doesn't exist).
var ErrNoModel = errors.New("llm: no model is connected")

// Error is an endpoint refusing or failing a request.
type Error struct {
	Endpoint  string
	Status    int // HTTP status, 0 for a network failure
	Message   string
	Retryable bool // a rate limit, overload or network failure: worth trying again later
}

func (e *Error) Error() string {
	if e.Status == 0 {
		return fmt.Sprintf("llm %s: %s", e.Endpoint, e.Message)
	}
	return fmt.Sprintf("llm %s: %d %s", e.Endpoint, e.Status, e.Message)
}

// Retryable reports whether err is worth trying again later.
func Retryable(err error) bool {
	var e *Error
	return errors.As(err, &e) && e.Retryable
}

// ValidArgs returns a call's arguments as valid JSON: as they are if they parse,
// else as a JSON string of what the model wrote (which no tool accepts, so the
// model is told and can try again).
func ValidArgs(s string) json.RawMessage {
	if json.Valid([]byte(s)) {
		return json.RawMessage(s)
	}
	b, _ := json.Marshal(s)
	return b
}

// Fail returns a stream that yields only err.
func Fail(err error) iter.Seq2[Chunk, error] {
	return func(yield func(Chunk, error) bool) { yield(Chunk{}, err) }
}
