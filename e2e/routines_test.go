//go:build e2e

package e2e_test

import (
	"strings"
	"testing"

	"github.com/aaronl1011/letterbox/e2e"
	"github.com/aaronl1011/letterbox/internal/platform/llm"
	"github.com/aaronl1011/letterbox/internal/platform/llm/fake"
)

// A routine made on its page and run now lands in its own conversation, where
// its change waits as a proposal; the routine links to it.
func TestRoutineFromItsPage(t *testing.T) {
	app := e2e.Start(t)
	app.K.Models.Add(llm.Endpoint{Name: "test", API: llm.Fake, Model: "script"}, fake.NewScript(
		fake.Turn{Text: "Proposing a note.", Calls: []llm.Call{{Name: "example_create_v1", Args: []byte(`{"title":"Water the plants"}`)}}},
		fake.Say("Done."),
	))
	p := app.Member(t, "alice@example.com", "Acme")
	p.Goto("/assistant/routines")
	p.MustElement(`input[name=name]`).MustInput("Plants")
	p.MustElement(`textarea[name=instructions]`).MustInput("Remind me to water the plants.")
	p.Click(`form[action$="agent.set_routine.v1"] button`)
	p.Wait("the routine", func() bool { return p.Has("Weekdays at 9:00 (UTC)") })
	p.Shot("routines")

	p.Click(`form[action$="agent.run_routine.v1"] button`)
	p.Wait("its run, waiting for a decision", func() bool {
		return strings.HasPrefix(p.Path(), "/assistant/") && p.Has("Proposing a note.") && p.Count(`button[value=true]`) == 1
	})
	p.Shot("run")
	if !p.Has("Routine") {
		t.Fatal("the run isn't marked as a routine's")
	}
	p.Goto("/assistant/routines")
	if p.Count(`a[href^="/assistant/0"]`) != 1 {
		t.Fatal("no link to the last run")
	}
}

// Picking a language switches the page, and the next ones. The picker is in the
// footer, or in a menu of an app's own shell (opened first).
func TestLanguagePicker(t *testing.T) {
	app := e2e.Start(t)
	p := app.Member(t, "alice@example.com", "Acme")
	p.Goto("/example").Live()
	p.Reveal(`select[name=lang]`)
	// Its chevron is the theme's, kept as far from the edge as the text is: the
	// text stops short of it.
	chevron := p.JS(`() => {
		const s = getComputedStyle(document.querySelector("select[name=lang]"));
		const at = s.backgroundPositionX.split(",").map((x) => parseFloat(x.split("-").pop())); // calc(100% - 12px)
		return s.appearance === "none" && at.every((x) => x >= parseFloat(s.paddingLeft)) &&
			parseFloat(s.paddingRight) > Math.max(...at) + parseFloat(s.backgroundSize);
	}`).Bool()
	if !chevron {
		t.Fatal("the select's chevron isn't drawn inside its padding")
	}
	p.MustElement(`select[name=lang]`).MustSelect("Deutsch")
	p.Wait("German", func() bool { return p.JS(`() => document.documentElement.lang`).Str() == "de" })
	p.Live()
	p.Shot("de")
	signOut := p.JS(`() => document.querySelector('form[action="/auth/logout"] button').textContent.trim()`).Str()
	if !p.Has("Noch keine Notizen.") || signOut != "Abmelden" {
		t.Fatal("the page isn't in German")
	}
	// Strings made in the browser too: the confirm dialog's.
	p.Click(`form[action$="example.clear_done.v1"] button`)
	p.Wait("a German dialog", func() bool { return p.Has("Abbrechen") })
}
