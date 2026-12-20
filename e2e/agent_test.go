//go:build e2e

package e2e_test

import (
	"strings"
	"testing"

	"github.com/aaronl1011/letterbox/e2e"
	"github.com/aaronl1011/letterbox/internal/platform/id"
	"github.com/aaronl1011/letterbox/internal/platform/llm"
	"github.com/aaronl1011/letterbox/internal/platform/llm/fake"
)

// The assistant, in a browser: a question starts a conversation, tools run and
// show their results, a proposal waits for a click, and replies arrive live.
func TestAssistantConversation(t *testing.T) {
	app := e2e.Start(t)
	p := app.Member(t, "alice@example.com", "Acme")
	old := addNotes(t, p, "Old idea")[0]
	script := fake.NewScript(
		fake.Turn{Text: "Adding it, and showing your notes.", Calls: []llm.Call{
			{ID: "a", Name: "example_create_v1", Args: []byte(`{"title":"Call the bank"}`)},
			{ID: "b", Name: "example_show_v1", Args: []byte(`{}`)},
		}},
		fake.Turn{Text: "Should I delete the old one?", Calls: []llm.Call{{Name: "example_delete_v1", Args: []byte(`{"note_id":"` + old.String() + `"}`)}}},
		fake.Say("Done: deleted “Old idea”."),
	)
	app.K.Models.Add(llm.Endpoint{Name: "test", API: llm.Fake, Model: "script"}, script)

	p.Goto("/assistant").Live()
	p.MustElement("#agent-text").MustInput("Remind me to call the bank")
	p.Click(".agent-composer .btn.primary")
	p.Wait("on the conversation's page", func() bool { return strings.HasPrefix(p.Path(), "/assistant/") }).Live()
	p.Wait("the proposal", func() bool { return p.Has("Approve") })
	if !p.Has("Call the bank") || !p.Has("Adding it, and showing your notes.") {
		t.Fatal("the tool results and reply aren't shown")
	}
	if p.Count(".agent-view li") != 2 {
		t.Fatalf("the notes view shows %d notes, want 2", p.Count(".agent-view li"))
	}
	p.Shot("proposal")
	p.Click(".agent-proposal .btn.primary")
	p.Wait("the final reply", func() bool { return p.Has("Done: deleted") })
	// Views are live: the deleted note is gone from the one shown earlier.
	p.Wait("the view updated", func() bool { return p.Count(".agent-view li") == 1 })
	p.Shot("done")
	if _, body := p.HTTP.Page(t, "/example"); strings.Contains(body, "Old idea") {
		t.Fatal("the approved delete didn't happen")
	}
	_ = id.New
}

// Connecting your own agent: a key is shown once, with a client config to paste.
func TestAgentConnections(t *testing.T) {
	app := e2e.Start(t)
	p := app.Member(t, "alice@example.com", "Acme")
	app.K.Models.Add(llm.Endpoint{Name: "local", API: llm.OpenAI, URL: "http://localhost:11434/v1", Model: "qwen3:8b"}, fake.Dev())
	p.Goto("/assistant/connections")
	p.MustElement("#key-name").MustInput("Claude on my laptop")
	p.Click("form[action='/assistant/connections/keys'] .btn.primary")
	p.Wait("the key", func() bool { return p.Has("Copy it now") })
	if !p.Has("agk_") || !p.Has(`"Authorization": "Bearer agk_`) {
		t.Fatal("the key or its config isn't shown")
	}
	p.Shot("key")
	p.Goto("/assistant/connections")
	if p.Has("Copy it now") || !p.Has("Claude on my laptop") {
		t.Fatal("the secret is shown again, or the key isn't listed")
	}
}
