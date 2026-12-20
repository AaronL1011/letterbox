// Package anthropic speaks the Anthropic Messages API (Claude models, directly or
// through a gateway that keeps the API's shape). Point an endpoint's URL at the
// base, e.g. https://api.anthropic.com/v1.
package anthropic

import (
	"context"
	"encoding/json"
	"fmt"
	"iter"
	"net/url"
	"strings"

	"github.com/aaronl1011/letterbox/internal/platform/llm"
)

// Version is the API version sent with every request.
const Version = "2023-06-01"

// DefaultMaxTokens is used when a request sets none (the API requires a limit).
const DefaultMaxTokens = 4096

// Provider talks to one endpoint.
type Provider struct {
	ep  llm.Endpoint
	url string
}

// New returns a provider for ep.
func New(ep llm.Endpoint) (*Provider, error) {
	u, err := url.Parse(ep.URL)
	if err != nil {
		return nil, fmt.Errorf("anthropic: endpoint %s: %w", ep.Name, err)
	}
	u.Path = strings.TrimRight(u.Path, "/") + "/messages"
	return &Provider{ep: ep, url: u.String()}, nil
}

type block struct {
	Type      string          `json:"type"`
	Text      string          `json:"text,omitempty"`
	ID        string          `json:"id,omitempty"`
	Name      string          `json:"name,omitempty"`
	Input     json.RawMessage `json:"input,omitempty"`
	ToolUseID string          `json:"tool_use_id,omitempty"`
	Content   string          `json:"content,omitempty"`
	IsError   bool            `json:"is_error,omitempty"`
}

type message struct {
	Role    string  `json:"role"`
	Content []block `json:"content"`
}

type tool struct {
	Name        string          `json:"name"`
	Description string          `json:"description,omitempty"`
	InputSchema json.RawMessage `json:"input_schema"`
}

type request struct {
	Model       string    `json:"model"`
	System      string    `json:"system,omitempty"`
	Messages    []message `json:"messages"`
	Tools       []tool    `json:"tools,omitempty"`
	MaxTokens   int       `json:"max_tokens"`
	Temperature *float64  `json:"temperature,omitempty"`
	Stream      bool      `json:"stream"`
}

// Body builds the request body. Turns alternate between user and assistant, so
// tool results (and any user text after them) merge into one user turn.
func Body(r llm.Request) any {
	req := request{Model: r.Model, System: r.System, MaxTokens: r.MaxTokens, Temperature: r.Temperature, Stream: true}
	if req.MaxTokens == 0 {
		req.MaxTokens = DefaultMaxTokens
	}
	add := func(role string, b ...block) {
		if n := len(req.Messages); n > 0 && req.Messages[n-1].Role == role {
			req.Messages[n-1].Content = append(req.Messages[n-1].Content, b...)
			return
		}
		req.Messages = append(req.Messages, message{Role: role, Content: b})
	}
	for _, m := range r.Messages {
		switch m.Role {
		case llm.User:
			add("user", block{Type: "text", Text: m.Text})
		case llm.Assistant:
			var bs []block
			if m.Text != "" {
				bs = append(bs, block{Type: "text", Text: m.Text})
			}
			for _, c := range m.Calls {
				in := c.Args
				if len(in) == 0 || in[0] != '{' {
					in = json.RawMessage("{}") // the API takes objects only
				}
				bs = append(bs, block{Type: "tool_use", ID: c.ID, Name: c.Name, Input: in})
			}
			if len(bs) == 0 {
				bs = append(bs, block{Type: "text", Text: "…"})
			}
			add("assistant", bs...)
		case llm.ToolResult:
			add("user", block{Type: "tool_result", ToolUseID: m.CallID, Content: m.Text, IsError: m.Error})
		}
	}
	for _, t := range r.Tools {
		req.Tools = append(req.Tools, tool{Name: t.Name, Description: t.Description, InputSchema: t.Schema})
	}
	return req
}

type event struct {
	Type    string `json:"type"`
	Index   int    `json:"index"`
	Message struct {
		Usage struct {
			In  int `json:"input_tokens"`
			Out int `json:"output_tokens"`
		} `json:"usage"`
	} `json:"message"`
	ContentBlock block `json:"content_block"`
	Delta        struct {
		Type        string `json:"type"`
		Text        string `json:"text"`
		PartialJSON string `json:"partial_json"`
		StopReason  string `json:"stop_reason"`
	} `json:"delta"`
	Usage struct {
		Out int `json:"output_tokens"`
	} `json:"usage"`
	Error struct {
		Type    string `json:"type"`
		Message string `json:"message"`
	} `json:"error"`
}

// Stream implements llm.Provider.
func (p *Provider) Stream(ctx context.Context, r llm.Request) iter.Seq2[llm.Chunk, error] {
	return func(yield func(llm.Chunk, error) bool) {
		headers := map[string]string{"anthropic-version": Version}
		if p.ep.Key != "" {
			headers["x-api-key"] = p.ep.Key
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
		var usage llm.Usage
		stop := ""
		for ev, err := range llm.Events(p.ep, resp.Body) {
			if err != nil {
				if ctx.Err() != nil {
					err = ctx.Err()
				}
				yield(llm.Chunk{}, err)
				return
			}
			var e event
			if err := json.Unmarshal([]byte(ev.Data), &e); err != nil {
				yield(llm.Chunk{}, &llm.Error{Endpoint: p.ep.Name, Message: "unreadable event: " + err.Error()})
				return
			}
			switch e.Type {
			case "message_start":
				usage.In, usage.Out = e.Message.Usage.In, e.Message.Usage.Out
			case "content_block_start":
				if e.ContentBlock.Type == "tool_use" {
					calls[e.Index] = &partial{id: e.ContentBlock.ID, name: e.ContentBlock.Name}
				}
			case "content_block_delta":
				switch e.Delta.Type {
				case "text_delta":
					if !yield(llm.Chunk{Text: e.Delta.Text}, nil) {
						return
					}
				case "input_json_delta":
					if pc := calls[e.Index]; pc != nil {
						pc.args.WriteString(e.Delta.PartialJSON)
					}
				}
			case "content_block_stop":
				if pc := calls[e.Index]; pc != nil {
					a := strings.TrimSpace(pc.args.String())
					if a == "" {
						a = "{}"
					}
					delete(calls, e.Index)
					if !yield(llm.Chunk{Call: &llm.Call{ID: pc.id, Name: pc.name, Args: llm.ValidArgs(a)}}, nil) {
						return
					}
				}
			case "message_delta":
				if e.Delta.StopReason != "" {
					stop = e.Delta.StopReason
				}
				if e.Usage.Out > 0 {
					usage.Out = e.Usage.Out
				}
			case "error":
				yield(llm.Chunk{}, &llm.Error{
					Endpoint: p.ep.Name, Message: e.Error.Message,
					Retryable: e.Error.Type == "overloaded_error" || e.Error.Type == "rate_limit_error" || e.Error.Type == "api_error",
				})
				return
			}
		}
		switch stop {
		case "end_turn", "stop_sequence", "":
			stop = llm.StopEnd
		case "tool_use":
			stop = llm.StopTools
		case "max_tokens":
			stop = llm.StopLength
		}
		yield(llm.Chunk{Stop: stop, Usage: &usage}, nil)
	}
}
