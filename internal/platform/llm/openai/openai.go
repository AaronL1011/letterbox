// Package openai speaks the OpenAI Chat Completions API, which nearly every model
// server implements: OpenAI, OpenRouter, Ollama, LM Studio, vLLM, llama.cpp,
// Groq, Gemini (its OpenAI endpoint), Mistral, DeepSeek, Together, xAI, LiteLLM
// and most gateways. Point an endpoint's URL at the server's base (the part
// before /chat/completions).
package openai

import (
	"context"
	"encoding/json"
	"fmt"
	"iter"
	"net/url"
	"sort"
	"strings"

	"github.com/aaronl1011/letterbox/internal/platform/llm"
)

// Provider talks to one endpoint.
type Provider struct {
	ep  llm.Endpoint
	url string
}

// New returns a provider for ep (ep.URL is the base, e.g. http://localhost:11434/v1).
func New(ep llm.Endpoint) (*Provider, error) {
	u, err := url.Parse(ep.URL)
	if err != nil {
		return nil, fmt.Errorf("openai: endpoint %s: %w", ep.Name, err)
	}
	u.Path = strings.TrimRight(u.Path, "/") + "/chat/completions" // keeps any query (Azure's api-version)
	return &Provider{ep: ep, url: u.String()}, nil
}

type message struct {
	Role       string     `json:"role"`
	Content    *string    `json:"content"`
	ToolCalls  []toolCall `json:"tool_calls,omitempty"`
	ToolCallID string     `json:"tool_call_id,omitempty"`
}

type toolCall struct {
	Index    *int   `json:"index,omitempty"`
	ID       string `json:"id,omitempty"`
	Type     string `json:"type,omitempty"`
	Function struct {
		Name      string `json:"name,omitempty"`
		Arguments string `json:"arguments"`
	} `json:"function"`
}

type tool struct {
	Type     string `json:"type"`
	Function struct {
		Name        string          `json:"name"`
		Description string          `json:"description,omitempty"`
		Parameters  json.RawMessage `json:"parameters"`
	} `json:"function"`
}

type request struct {
	Model         string    `json:"model"`
	Messages      []message `json:"messages"`
	Tools         []tool    `json:"tools,omitempty"`
	MaxTokens     int       `json:"max_tokens,omitempty"`
	Temperature   *float64  `json:"temperature,omitempty"`
	Stream        bool      `json:"stream"`
	StreamOptions struct {
		IncludeUsage bool `json:"include_usage"`
	} `json:"stream_options"`
}

type chunk struct {
	Choices []struct {
		Delta struct {
			Content   string     `json:"content"`
			ToolCalls []toolCall `json:"tool_calls"`
		} `json:"delta"`
		FinishReason string `json:"finish_reason"`
	} `json:"choices"`
	Usage *struct {
		Prompt     int `json:"prompt_tokens"`
		Completion int `json:"completion_tokens"`
	} `json:"usage"`
	Error *struct {
		Message string `json:"message"`
	} `json:"error"`
}

func str(s string) *string { return &s }

// Body builds the request body (exported for tests of what goes on the wire).
func Body(r llm.Request) any {
	req := request{Model: r.Model, MaxTokens: r.MaxTokens, Temperature: r.Temperature, Stream: true}
	req.StreamOptions.IncludeUsage = true
	if r.System != "" {
		req.Messages = append(req.Messages, message{Role: "system", Content: str(r.System)})
	}
	for _, m := range r.Messages {
		switch m.Role {
		case llm.User:
			req.Messages = append(req.Messages, message{Role: "user", Content: str(m.Text)})
		case llm.Assistant:
			msg := message{Role: "assistant"}
			if m.Text != "" || len(m.Calls) == 0 {
				msg.Content = str(m.Text)
			}
			for _, c := range m.Calls {
				var tc toolCall
				tc.ID, tc.Type, tc.Function.Name, tc.Function.Arguments = c.ID, "function", c.Name, string(args(c.Args))
				msg.ToolCalls = append(msg.ToolCalls, tc)
			}
			req.Messages = append(req.Messages, msg)
		case llm.ToolResult:
			req.Messages = append(req.Messages, message{Role: "tool", Content: str(m.Text), ToolCallID: m.CallID})
		}
	}
	for _, t := range r.Tools {
		var tl tool
		tl.Type, tl.Function.Name, tl.Function.Description, tl.Function.Parameters = "function", t.Name, t.Description, t.Schema
		req.Tools = append(req.Tools, tl)
	}
	return req
}

func args(a json.RawMessage) json.RawMessage {
	if len(a) == 0 {
		return json.RawMessage("{}")
	}
	return a
}

// Stream implements llm.Provider.
func (p *Provider) Stream(ctx context.Context, r llm.Request) iter.Seq2[llm.Chunk, error] {
	return func(yield func(llm.Chunk, error) bool) {
		headers := map[string]string{}
		if p.ep.Key != "" {
			headers["Authorization"] = "Bearer " + p.ep.Key
		}
		resp, err := llm.Post(ctx, p.ep, p.url, headers, Body(r))
		if err != nil {
			yield(llm.Chunk{}, err)
			return
		}
		type partial struct {
			id, name string
			args     strings.Builder
		}
		calls := map[int]*partial{}
		var usage *llm.Usage
		stop := ""
		for ev, err := range llm.Events(p.ep, resp.Body) {
			if err != nil {
				if ctx.Err() != nil {
					err = ctx.Err()
				}
				yield(llm.Chunk{}, err)
				return
			}
			if ev.Data == "[DONE]" {
				break
			}
			var c chunk
			if err := json.Unmarshal([]byte(ev.Data), &c); err != nil {
				yield(llm.Chunk{}, &llm.Error{Endpoint: p.ep.Name, Message: "unreadable chunk: " + err.Error()})
				return
			}
			if c.Error != nil {
				yield(llm.Chunk{}, &llm.Error{Endpoint: p.ep.Name, Message: c.Error.Message, Retryable: true})
				return
			}
			if c.Usage != nil {
				usage = &llm.Usage{In: c.Usage.Prompt, Out: c.Usage.Completion}
			}
			for _, ch := range c.Choices {
				if ch.Delta.Content != "" && !yield(llm.Chunk{Text: ch.Delta.Content}, nil) {
					return
				}
				for i, tc := range ch.Delta.ToolCalls {
					idx := i
					if tc.Index != nil {
						idx = *tc.Index
					}
					pc := calls[idx]
					if pc == nil {
						pc = &partial{}
						calls[idx] = pc
					}
					if tc.ID != "" {
						pc.id = tc.ID
					}
					if tc.Function.Name != "" {
						pc.name = tc.Function.Name
					}
					pc.args.WriteString(tc.Function.Arguments)
				}
				if ch.FinishReason != "" {
					stop = ch.FinishReason
				}
			}
		}
		idxs := make([]int, 0, len(calls))
		for i := range calls {
			idxs = append(idxs, i)
		}
		sort.Ints(idxs)
		for _, i := range idxs {
			pc := calls[i]
			a := strings.TrimSpace(pc.args.String())
			if a == "" {
				a = "{}"
			}
			a = string(llm.ValidArgs(a))
			if pc.id == "" {
				pc.id = fmt.Sprintf("call_%d", i)
			}
			if !yield(llm.Chunk{Call: &llm.Call{ID: pc.id, Name: pc.name, Args: json.RawMessage(a)}}, nil) {
				return
			}
		}
		switch stop {
		case "stop", "":
			stop = llm.StopEnd
		case "tool_calls", "function_call":
			stop = llm.StopTools
		}
		if len(calls) > 0 {
			stop = llm.StopTools // some servers say "stop" even with calls
		}
		yield(llm.Chunk{Stop: stop, Usage: usage}, nil)
	}
}
