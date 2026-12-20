// Package fake provides models that need no network: Script plays back replies
// for tests, and Dev is a stand-in for development that calls tools on command,
// so the whole agent loop can be tried before any model is connected.
package fake

import (
	"context"
	"encoding/json"
	"iter"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/aaronl1011/letterbox/internal/platform/llm"
)

// Turn is one scripted reply.
type Turn struct {
	Text  string
	Calls []llm.Call
	Err   error // fail instead of replying
}

// Say is a reply that's only text.
func Say(text string) Turn { return Turn{Text: text} }

// Call is a reply asking for one tool, with args marshalled to JSON.
func Call(tool string, args any) Turn {
	b, _ := json.Marshal(args)
	return Turn{Calls: []llm.Call{{Name: tool, Args: b}}}
}

// Script replies with its turns in order, then fails. It records every request.
type Script struct {
	mu       sync.Mutex
	turns    []Turn
	requests []llm.Request
	// Gate, if set, is waited on before each reply (tests use it to hold a run open).
	Gate chan struct{}
}

// NewScript returns a script of turns.
func NewScript(turns ...Turn) *Script { return &Script{turns: turns} }

// Then appends turns.
func (s *Script) Then(turns ...Turn) *Script {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.turns = append(s.turns, turns...)
	return s
}

// Requests returns what the script was asked so far.
func (s *Script) Requests() []llm.Request {
	s.mu.Lock()
	defer s.mu.Unlock()
	return slices.Clone(s.requests)
}

// Stream implements llm.Provider.
func (s *Script) Stream(ctx context.Context, r llm.Request) iter.Seq2[llm.Chunk, error] {
	return func(yield func(llm.Chunk, error) bool) {
		if s.Gate != nil {
			select {
			case <-s.Gate:
			case <-ctx.Done():
				yield(llm.Chunk{}, ctx.Err())
				return
			}
		}
		s.mu.Lock()
		s.requests = append(s.requests, r)
		if len(s.turns) == 0 {
			s.mu.Unlock()
			yield(llm.Chunk{}, &llm.Error{Endpoint: r.Endpoint, Message: "fake: script exhausted"})
			return
		}
		t := s.turns[0]
		s.turns = s.turns[1:]
		s.mu.Unlock()
		play(ctx, t, 0, yield)
	}
}

func play(ctx context.Context, t Turn, delay time.Duration, yield func(llm.Chunk, error) bool) {
	if t.Err != nil {
		yield(llm.Chunk{}, t.Err)
		return
	}
	for i, w := range strings.SplitAfter(t.Text, " ") {
		if w == "" {
			continue
		}
		if delay > 0 && i > 0 {
			select {
			case <-time.After(delay):
			case <-ctx.Done():
				yield(llm.Chunk{}, ctx.Err())
				return
			}
		}
		if !yield(llm.Chunk{Text: w}, nil) {
			return
		}
	}
	for i, c := range t.Calls {
		if c.ID == "" {
			c.ID = "call_" + string(rune('a'+i))
		}
		if len(c.Args) == 0 {
			c.Args = json.RawMessage("{}")
		}
		if !yield(llm.Chunk{Call: &c}, nil) {
			return
		}
	}
	stop := llm.StopEnd
	if len(t.Calls) > 0 {
		stop = llm.StopTools
	}
	words := len(strings.Fields(t.Text))
	yield(llm.Chunk{Stop: stop, Usage: &llm.Usage{In: 1, Out: words}}, nil)
}

// Dev is a development stand-in for a model. It understands two commands:
//
//	/tools               list the tools it was offered
//	/<tool> {json args}  call a tool, e.g. /example_create_v1 {"title":"Milk"}
//
// It answers anything else with a hint, and reports tool results in words.
// Text streams a word at a time, like a real model.
func Dev() llm.Provider { return dev{delay: 25 * time.Millisecond} }

type dev struct{ delay time.Duration }

func (d dev) Stream(ctx context.Context, r llm.Request) iter.Seq2[llm.Chunk, error] {
	return func(yield func(llm.Chunk, error) bool) {
		play(ctx, devTurn(r), d.delay, yield)
	}
}

func devTurn(r llm.Request) Turn {
	if len(r.Messages) == 0 {
		return Say("Hello.")
	}
	last := r.Messages[len(r.Messages)-1]
	if last.Role == llm.ToolResult {
		var b strings.Builder
		for _, m := range slices.Backward(r.Messages) {
			if m.Role != llm.ToolResult {
				break
			}
			if m.Error {
				b.WriteString("That didn't work: ")
			} else {
				b.WriteString("Done: ")
			}
			b.WriteString(clip(m.Text, 300))
			b.WriteString(" ")
		}
		return Say(strings.TrimSpace(b.String()))
	}
	text := strings.TrimSpace(last.Text)
	if text == "/tools" {
		if len(r.Tools) == 0 {
			return Say("I wasn't offered any tools.")
		}
		var b strings.Builder
		b.WriteString("I can call:")
		for _, t := range r.Tools {
			b.WriteString("\n• " + t.Name + " — " + t.Description)
		}
		return Say(b.String())
	}
	if name, args, ok := strings.Cut(strings.TrimPrefix(text, "/"), " "); strings.HasPrefix(text, "/") {
		if !ok {
			args = "{}"
		}
		for _, t := range r.Tools {
			if t.Name == name {
				return Turn{Calls: []llm.Call{{Name: name, Args: llm.ValidArgs(strings.TrimSpace(args))}}}
			}
		}
		return Say("I don't have a tool called " + name + ". Try /tools.")
	}
	return Say("I'm the development stand-in for a model, so I only follow commands: /tools lists what I can do, " +
		"and /<tool> {json} calls one. Connect a real model with APP_LLM_URL and APP_LLM_MODEL (for example " +
		"APP_LLM_URL=ollama APP_LLM_MODEL=qwen3:8b).")
}

func clip(s string, n int) string {
	if len(s) <= n {
		return s
	}
	return s[:n] + "…"
}
