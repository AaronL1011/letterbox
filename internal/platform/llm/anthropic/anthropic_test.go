package anthropic_test

import (
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"reflect"
	"testing"

	"github.com/aaronl1011/letterbox/internal/platform/llm"
	"github.com/aaronl1011/letterbox/internal/platform/llm/anthropic"
)

func TestStreamsTextAndToolCalls(t *testing.T) {
	fixture, _ := os.ReadFile("testdata/tools.sse")
	var sent map[string]any
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/v1/messages" || r.Header.Get("x-api-key") != "k" || r.Header.Get("anthropic-version") != anthropic.Version {
			t.Errorf("request: %s %v", r.URL.Path, r.Header)
		}
		b, _ := io.ReadAll(r.Body)
		_ = json.Unmarshal(b, &sent)
		w.Header().Set("Content-Type", "text/event-stream")
		_, _ = w.Write(fixture)
	}))
	defer srv.Close()
	p, _ := anthropic.New(llm.Endpoint{Name: "a", URL: srv.URL + "/v1", Key: "k"})

	reply, err := llm.Collect(p.Stream(t.Context(), llm.Request{
		Model: "claude", System: "Be brief.",
		Messages: []llm.Message{
			{Role: llm.User, Text: "Add milk and eggs"},
			{Role: llm.Assistant, Text: "On it.", Calls: []llm.Call{
				{ID: "t1", Name: "example_create_v1", Args: json.RawMessage(`{"title":"Milk"}`)},
				{ID: "t2", Name: "example_create_v1", Args: json.RawMessage(`{"title":"Eggs"}`)},
			}},
			{Role: llm.ToolResult, CallID: "t1", Text: `{"ok":true}`},
			{Role: llm.ToolResult, CallID: "t2", Text: `no`, Error: true},
			{Role: llm.User, Text: "and bread"},
		},
		Tools: []llm.Tool{{Name: "example_create_v1", Schema: json.RawMessage(`{"type":"object"}`)}},
	}))
	if err != nil {
		t.Fatal(err)
	}
	want := []llm.Call{{ID: "toolu_1", Name: "example_create_v1", Args: json.RawMessage(`{"title": "Milk"}`)}}
	if reply.Text != "Adding it." || !reflect.DeepEqual(reply.Calls, want) || reply.Stop != llm.StopTools || reply.Usage != (llm.Usage{In: 120, Out: 42}) {
		t.Errorf("reply = %+v", reply)
	}

	// Turns alternate: both tool results and the follow-up share one user turn.
	msgs := sent["messages"].([]any)
	if len(msgs) != 3 {
		t.Fatalf("messages = %v", msgs)
	}
	third := msgs[2].(map[string]any)["content"].([]any)
	kinds := []string{}
	for _, b := range third {
		kinds = append(kinds, b.(map[string]any)["type"].(string))
	}
	if !reflect.DeepEqual(kinds, []string{"tool_result", "tool_result", "text"}) || third[1].(map[string]any)["is_error"] != true {
		t.Errorf("third turn = %v", third)
	}
	if sent["system"] != "Be brief." || sent["max_tokens"] != float64(anthropic.DefaultMaxTokens) {
		t.Errorf("wire: %v", sent)
	}
}
