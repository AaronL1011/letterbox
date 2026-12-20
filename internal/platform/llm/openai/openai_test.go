package openai_test

import (
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"reflect"
	"testing"

	"github.com/aaronl1011/letterbox/internal/platform/llm"
	"github.com/aaronl1011/letterbox/internal/platform/llm/openai"
)

// conversation exercises every message kind: text, calls, results (one an error).
var conversation = llm.Request{
	Model:  "m",
	System: "Be brief.",
	Messages: []llm.Message{
		{Role: llm.User, Text: "Add milk and eggs"},
		{Role: llm.Assistant, Calls: []llm.Call{{ID: "c1", Name: "example_create_v1", Args: json.RawMessage(`{"title":"Milk"}`)}}},
		{Role: llm.ToolResult, CallID: "c1", Text: `{"ok":true}`},
		{Role: llm.User, Text: "thanks"},
	},
	Tools: []llm.Tool{{Name: "example_create_v1", Description: "Create a note", Schema: json.RawMessage(`{"type":"object"}`)}},
}

func server(t *testing.T, status int, body string, got *map[string]any) llm.Endpoint {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/v1/chat/completions" || r.Header.Get("Authorization") != "Bearer sk-test" || r.Header.Get("X-Title") != "app" {
			t.Errorf("request: %s %v", r.URL.Path, r.Header)
		}
		if got != nil {
			b, _ := io.ReadAll(r.Body)
			_ = json.Unmarshal(b, got)
		}
		w.Header().Set("Content-Type", "text/event-stream")
		w.WriteHeader(status)
		_, _ = io.WriteString(w, body)
	}))
	t.Cleanup(srv.Close)
	return llm.Endpoint{Name: "test", URL: srv.URL + "/v1", Key: "sk-test", Headers: map[string]string{"X-Title": "app"}}
}

func TestStreamsTextAndToolCalls(t *testing.T) {
	fixture, _ := os.ReadFile("testdata/tools.sse")
	var sent map[string]any
	p, _ := openai.New(server(t, 200, string(fixture), &sent))
	var texts []string
	reply, err := llm.Collect(func(yield func(llm.Chunk, error) bool) {
		for c, err := range p.Stream(t.Context(), conversation) {
			if c.Text != "" {
				texts = append(texts, c.Text)
			}
			if !yield(c, err) {
				return
			}
		}
	})
	if err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(texts, []string{"Adding ", "both."}) {
		t.Errorf("text arrived as %q", texts)
	}
	want := []llm.Call{
		{ID: "call_A", Name: "example_create_v1", Args: json.RawMessage(`{"title":"Milk"}`)},
		{ID: "call_B", Name: "example_create_v1", Args: json.RawMessage(`{"title":"Eggs"}`)},
	}
	if !reflect.DeepEqual(reply.Calls, want) || reply.Stop != llm.StopTools || reply.Usage != (llm.Usage{In: 120, Out: 31}) {
		t.Errorf("reply = %+v", reply)
	}

	msgs := sent["messages"].([]any)
	roles := []string{}
	for _, m := range msgs {
		roles = append(roles, m.(map[string]any)["role"].(string))
	}
	if !reflect.DeepEqual(roles, []string{"system", "user", "assistant", "tool", "user"}) {
		t.Errorf("roles = %v", roles)
	}
	call := msgs[2].(map[string]any)["tool_calls"].([]any)[0].(map[string]any)["function"].(map[string]any)
	if call["arguments"] != `{"title":"Milk"}` || msgs[3].(map[string]any)["tool_call_id"] != "c1" || sent["stream"] != true {
		t.Errorf("wire: %v", sent)
	}
}

func TestErrorsCarryTheServersMessage(t *testing.T) {
	for _, tc := range []struct {
		status    int
		body      string
		message   string
		retryable bool
	}{
		{401, `{"error":{"message":"Incorrect API key provided","type":"invalid_request_error"}}`, "Incorrect API key provided", false},
		{404, `{"error":"model 'qwen9' not found"}`, "model 'qwen9' not found", false},
		{429, `{"error":{"message":"Rate limit reached"}}`, "Rate limit reached", true},
		{503, `upstream unavailable`, "upstream unavailable", true},
	} {
		p, _ := openai.New(server(t, tc.status, tc.body, nil))
		_, err := llm.Collect(p.Stream(t.Context(), conversation))
		var e *llm.Error
		if !errors.As(err, &e) || e.Status != tc.status || e.Message != tc.message || e.Retryable != tc.retryable {
			t.Errorf("%d: %#v", tc.status, err)
		}
	}
}

func TestUnreachableEndpointIsRetryable(t *testing.T) {
	p, _ := openai.New(llm.Endpoint{Name: "gone", URL: "http://127.0.0.1:1/v1"})
	_, err := llm.Collect(p.Stream(t.Context(), conversation))
	if !llm.Retryable(err) {
		t.Fatalf("err = %v", err)
	}
}
