//go:build e2e

package e2e_test

import (
	"strings"
	"testing"

	"github.com/go-rod/rod/lib/input"

	"github.com/aaronl1011/letterbox/e2e"
	"github.com/aaronl1011/letterbox/internal/platform/id"
)

// The M4 exit criterion: the example module works offline, and converges with
// concurrent edits.

// ready opens /example live, with the service worker in control and the page
// saved for offline use.
func ready(p *e2e.Page) *e2e.Page {
	p.Goto("/example").Live()
	p.Wait("page saved offline", func() bool {
		return p.JS(`async () => !!navigator.serviceWorker.controller && !!(await caches.match(location.href))`).Bool()
	})
	return p
}

func state(p *e2e.Page) string {
	return p.JS(`() => document.querySelector("connection-status")?.dataset.state ?? ""`).String()
}

func pendingCount(p *e2e.Page) int { return p.Count("#notes > [data-pending]") }

func rename(p *e2e.Page, note id.ID, title string) {
	p.MustElement("#title-" + note.String()).MustSelectAllText().MustInput(title)
	p.MustElement("#new-note").MustFocus() // blur → change → rename
}

func title(p *e2e.Page, note id.ID) string {
	return p.JS(`(id) => document.querySelector("#title-" + id)?.value ?? ""`, note.String()).String()
}

func done(p *e2e.Page, title string) bool {
	return p.Count(`#notes > li[data-title="`+title+`"][data-done=true]`) == 1
}

// Changes made offline show at once, survive a reload from the saved page, and
// reach everyone once the network is back.
func TestOfflineChangesSyncWhenBackOnline(t *testing.T) {
	e2e.NeedsOfflineExample(t)
	app := e2e.Start(t)
	alice := app.Member(t, "alice@example.com", "Acme")
	bob := app.Join(t, alice, "bob@example.com")
	ids := addNotes(t, alice, "one", "two", "three")
	ready(alice)
	bob.Goto("/example").Live()

	alice.Offline()
	alice.Wait("shows offline", func() bool { return state(alice) == "offline" })
	alice.MustElement("#new-note").MustInput("four").MustType(input.Enter)
	alice.Wait("new note shown", func() bool { return order(alice) == "one,two,three,four" })
	if alice.JS(`() => document.querySelector("#new-note").value`).String() != "" {
		t.Fatal("the form wasn't reset")
	}
	rename(alice, ids[0], "uno")
	alice.Click(`#notes > li[data-title="two"] button[aria-label="Done"]`)
	alice.Click(`#notes > li[data-title="three"] button[aria-label="Delete"]`)
	alice.MustElement(`#notes > li[data-title="four"] [data-handle]`).MustFocus()
	alice.KeyActions().Type(input.Space, input.ArrowUp, input.ArrowUp, input.Space).MustDo()
	alice.Wait("all shown", func() bool { return order(alice) == "four,uno,two" && done(alice, "two") })
	if n := pendingCount(alice); n != 4 {
		t.Fatalf("pending rows = %d, want 4 (four, uno, two, and three hidden)", n)
	}

	// Offline and reloaded at once (the move's write may not have committed yet):
	// the saved page, with the changes still waiting on top.
	alice.Goto("/example")
	alice.Wait("saved page with changes", func() bool { return order(alice) == "four,uno,two" && done(alice, "two") })
	if order(bob) != "one,two,three" {
		t.Fatalf("bob saw offline changes early: %s", order(bob))
	}

	alice.Online()
	alice.Wait("live again", func() bool { return state(alice) == "live" })
	alice.Wait("all confirmed", func() bool { return pendingCount(alice) == 0 })
	bob.Wait("bob sees them", func() bool { return order(bob) == "four,uno,two" && done(bob, "two") })
	for _, p := range []*e2e.Page{alice, bob} {
		p.Goto("/example")
		if order(p) != "four,uno,two" || !done(p, "two") {
			t.Fatalf("after reload: %s", order(p))
		}
	}
}

// An insert after another item (catalog.InsertAfter) shows in its place at once,
// offline, and stays there once the server has it.
func TestOfflineInsertAfterAnother(t *testing.T) {
	e2e.NeedsOfflineExample(t)
	app := e2e.Start(t)
	alice := app.Member(t, "alice@example.com", "Acme")
	ids := addNotes(t, alice, "one", "two", "three")
	ready(alice)

	alice.Offline()
	alice.Wait("shows offline", func() bool { return state(alice) == "offline" })
	alice.JS(`(after) => document.querySelector("#new-note").form.insertAdjacentHTML("beforeend",
		'<input type="hidden" name="after" value="' + after + '">')`, ids[1].String())
	alice.MustElement("#new-note").MustInput("two and a half").MustType(input.Enter)
	alice.Wait("shown after two", func() bool { return order(alice) == "one,two,two and a half,three" })

	alice.Online()
	alice.Wait("confirmed", func() bool { return state(alice) == "live" && pendingCount(alice) == 0 })
	alice.Goto("/example")
	if got := order(alice); got != "one,two,two and a half,three" {
		t.Fatalf("after reload: %s", got)
	}
}

// Concurrent edits converge per field, last writer wins, by when each change was
// made, not when it arrived: an edit made offline before someone else's loses to
// it, one made after wins, and edits to different fields both stay.
func TestConcurrentOfflineEditsConverge(t *testing.T) {
	e2e.NeedsOfflineExample(t)
	app := e2e.Start(t)
	alice := app.Member(t, "alice@example.com", "Acme")
	bob := app.Join(t, alice, "bob@example.com")
	ids := addNotes(t, alice, "a", "b", "c")
	a, b, c := ids[0], ids[1], ids[2]
	ready(alice)
	bob.Goto("/example").Live()

	rename(bob, c, "c by bob") // before Alice's offline edit
	alice.Wait("alice sees bob's c", func() bool { return title(alice, c) == "c by bob" })

	alice.Offline()
	alice.Wait("shows offline", func() bool { return state(alice) == "offline" })
	rename(alice, a, "a by alice")
	alice.Click(`#notes > li[data-title="b"] button[aria-label="Done"]`)
	rename(alice, c, "c by alice")
	alice.Wait("queued", func() bool { return pendingCount(alice) == 3 })

	rename(bob, a, "a by bob") // after Alice's: wins
	rename(bob, b, "b by bob") // another field of the note Alice marked done
	bob.Wait("bob's edits saved", func() bool { return !done(bob, "b by bob") && title(bob, b) == "b by bob" })

	alice.Online()
	alice.Wait("all confirmed", func() bool { return pendingCount(alice) == 0 })
	want := func(p *e2e.Page) bool {
		return title(p, a) == "a by bob" && title(p, b) == "b by bob" && done(p, "b by bob") && title(p, c) == "c by alice"
	}
	for _, p := range []*e2e.Page{alice, bob} {
		p.Wait("converged", func() bool { return want(p) })
		p.Goto("/example")
		if !want(p) {
			t.Fatalf("after reload: a=%q b=%q c=%q", title(p, a), title(p, b), title(p, c))
		}
	}
}

// A queued change the server refuses (its note was deleted meanwhile) is undone,
// with a toast saying why.
func TestRefusedOfflineChangeIsUndone(t *testing.T) {
	e2e.NeedsOfflineExample(t)
	app := e2e.Start(t)
	alice := app.Member(t, "alice@example.com", "Acme")
	bob := app.Join(t, alice, "bob@example.com")
	ids := addNotes(t, alice, "keep", "doomed")
	ready(alice)

	alice.Offline()
	rename(alice, ids[1], "renamed")
	alice.Wait("queued", func() bool { return pendingCount(alice) == 1 })
	bob.HTTP.MustDo(t, "example.delete.v1", map[string]any{"note_id": ids[1]})

	alice.Allow("the server responded with a status of 404")
	alice.Online()
	alice.Wait("refused and undone", func() bool {
		return pendingCount(alice) == 0 && order(alice) == "keep" && alice.Count("#toasts .toast[data-kind=error]") == 1
	})
}

// A form that saves as it changes, for an action that needs the server, says so
// offline and goes back to what's saved: it doesn't show a change that wasn't made.
func TestAnUnsentChangeIsntShown(t *testing.T) {
	e2e.NeedsOfflineExample(t)
	app := e2e.Start(t)
	alice := app.Member(t, "alice@example.com", "Acme")
	ready(alice)
	alice.JS(`() => {
		const f = document.createElement("form");
		f.id = "probe";
		f.setAttribute("hx-post", "/a/tenancy.rename.v1");
		f.setAttribute("hx-trigger", "change");
		f.setAttribute("hx-swap", "none");
		f.innerHTML = '<select name="pick"><option value="a" selected>A</option><option value="b">B</option></select>';
		document.body.append(f);
		htmx.process(f);
	}`)
	alice.Offline()
	alice.JS(`() => {
		const s = document.querySelector("#probe select");
		s.value = "b";
		s.dispatchEvent(new Event("change", { bubbles: true }));
	}`)
	alice.Wait("told, and put back", func() bool {
		return alice.Count("#toasts .toast[data-kind=error]") == 1 && alice.JS(`() => document.querySelector("#probe select").value`).String() == "a"
	})
}

// Changes queued in a tab that's then closed are sent from the next page opened,
// not lost.
func TestQueuedChangesOutliveTheTab(t *testing.T) {
	e2e.NeedsOfflineExample(t)
	app := e2e.Start(t)
	alice := app.Member(t, "alice@example.com", "Acme")
	ready(alice)
	alice.Offline()
	alice.MustElement("#new-note").MustInput("written offline").MustType(input.Enter)
	alice.Wait("queued", func() bool { return pendingCount(alice) == 1 })

	tab := alice.NewTab()
	alice.MustClose()
	alice.Online()
	tab.Goto("/").Wait("sent", func() bool {
		_, body := tab.HTTP.Page(t, "/example")
		return strings.Contains(body, "written offline")
	})
	ready(tab)
	if order(tab) != "written offline" || pendingCount(tab) != 0 {
		t.Fatalf("order = %s, pending = %d", order(tab), pendingCount(tab))
	}
}

// Typing in an item added optimistically survives a live swap (both a sibling
// change from someone else and the item's own server copy arriving).
func TestOptimisticInsertKeepsFocusAcrossSwap(t *testing.T) {
	e2e.NeedsOfflineExample(t)
	app := e2e.Start(t)
	alice := app.Member(t, "alice@example.com", "Acme")
	bob := app.Join(t, alice, "bob@example.com")
	ready(alice)
	ready(bob)

	alice.Offline()
	alice.MustElement("#new-note").MustInput("draft").MustType(input.Enter)
	alice.Wait("shown", func() bool { return alice.Count(`.note[data-optimistic] input[name="title"]`) == 1 })
	alice.JS(`() => {
		const i = document.querySelector('.note[data-optimistic] input[name="title"]');
		i.focus();
		i.setSelectionRange(i.value.length, i.value.length);
	}`)
	alice.Type("ing")
	// While Alice is offline and focused on her optimistic note, Bob adds one,
	// then Alice comes back online: her input keeps focus and "drafting" across
	// both swaps.
	bob.MustElement("#new-note").MustInput("from bob").MustType(input.Enter)
	bob.Wait("bob saved", func() bool { return order(bob) == "from bob" })
	alice.Online()
	alice.Wait("both arrived", func() bool { return pendingCount(alice) == 0 && alice.Count(".note") == 2 })
	got := alice.JS(`() => ({
		focused: document.activeElement?.matches('.note input[name="title"]') ?? false,
		val: document.activeElement?.value ?? "",
	})`)
	if !got.Get("focused").Bool() || got.Get("val").String() != "drafting" {
		t.Fatalf("lost focus or typing across swap: %s", got)
	}

	// An earlier op finishing while a newer optimistic insert is focused doesn't
	// detach or blur the newer insert either (e.g. split: edit then add).
	alice.Offline()
	alice.Click(".note .done-toggle")                                        // op 1: update existing note
	alice.MustElement("#new-note").MustInput("second").MustType(input.Enter) // op 2: insert new note
	alice.Wait("second shown", func() bool { return alice.Count(`.note[data-optimistic] input[name="title"]`) == 1 })
	alice.JS(`() => {
		const i = document.querySelector('.note[data-optimistic] input[name="title"]');
		i.focus();
		i.setSelectionRange(i.value.length, i.value.length);
	}`)
	alice.Type("!")
	alice.Online()
	alice.Wait("all three synced", func() bool { return pendingCount(alice) == 0 && alice.Count(".note") == 3 })
	got = alice.JS(`() => ({
		focused: document.activeElement?.matches('.note input[name="title"]') ?? false,
		val: document.activeElement?.value ?? "",
	})`)
	if !got.Get("focused").Bool() || got.Get("val").String() != "second!" {
		t.Fatalf("earlier op finishing broke focus on newer insert: %s", got)
	}

	// Two rapid LWW toggles on the same field while online: the second must win
	// (online queue jitter behind op 1 must not stamp op 2 earlier than op 1).
	for range 5 {
		alice.Click(".note .done-toggle")
		alice.Click(".note .done-toggle")
	}
	alice.Wait("toggles settled", func() bool { return pendingCount(alice) == 0 })
	alice.Goto("/example").Live()
	if done := alice.JS(`() => document.querySelector(".note")?.dataset.done`).String(); done != "true" {
		t.Fatalf("rapid online toggles ended with done=%q, want true", done)
	}
}
