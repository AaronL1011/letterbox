//go:build e2e

package e2e_test

import (
	"database/sql"
	"strings"
	"testing"

	"github.com/go-rod/rod/lib/input"
	"github.com/go-rod/rod/lib/proto"

	"github.com/aaronl1011/letterbox/e2e"
	"github.com/aaronl1011/letterbox/internal/platform/id"
)

func addNotes(t *testing.T, p *e2e.Page, titles ...string) []id.ID {
	t.Helper()
	var ids []id.ID
	for _, title := range titles {
		n := id.New()
		p.HTTP.MustDo(t, "example.create.v1", map[string]any{"note_id": n, "title": title})
		ids = append(ids, n)
	}
	return ids
}

func order(p *e2e.Page) string {
	return p.JS(`() => [...document.querySelectorAll("#notes > li:not([hidden])")].map(li => li.dataset.title).join(",")`).String()
}

// Errors come back as toasts; field errors land on their inputs instead.
func TestToastsAndFieldErrors(t *testing.T) {
	app := e2e.Start(t)
	p := app.Member(t, "alice@example.com", "Acme")
	p.Goto("/example").Live()

	// A field error (the browser's own checks removed, as a stale client might).
	p.JS(`() => { const i = document.querySelector("#new-note"); i.removeAttribute("required"); i.focus() }`)
	p.MustElement("#new-note").MustType(input.Enter)
	p.Wait("title marked invalid", func() bool {
		return p.JS(`() => document.querySelector("#new-note").getAttribute("aria-invalid") === "true"`).Bool()
	})
	if p.Count("#toasts .toast") != 0 {
		t.Fatal("a field error also made a toast")
	}
	p.MustElement("#new-note").MustInput("fixed")
	if p.JS(`() => document.querySelector("#new-note").hasAttribute("aria-invalid")`).Bool() {
		t.Fatal("typing didn't clear the error")
	}

	// Any other error is a toast, with a working dismiss button.
	p.JS(`() => htmx.ajax("POST", "/a/example.delete.v1", {values: {note_id: crypto.randomUUID()}, swap: "none"})`)
	p.Wait("error toast", func() bool { return p.Count(`#toasts .toast[data-kind="error"]`) == 1 && p.Has("note not found") })
	p.MustElement(`#toasts .toast [data-dismiss]`).MustClick()
	p.Wait("toast dismissed", func() bool { return p.Count("#toasts .toast") == 0 })

	// toast() from script times out by itself.
	p.JS(`() => { const t = document.createElement("div"); t.className = "toast"; t.dataset.timeout = "300";
		t.textContent = "brief"; document.querySelector("toast-stack").append(t) }`)
	p.Wait("toast timed out", func() bool { return p.Count("#toasts .toast") == 0 })
}

// A field saved on change (renamed in place) commits on Enter, as on blur: one
// save, and the page stays (Enter's native submit would post the form again and
// reload it, losing focus and open menus).
func TestEnterInAFieldSavedOnChange(t *testing.T) {
	app := e2e.Start(t)
	p := app.Member(t, "alice@example.com", "Acme")
	ids := addNotes(t, p, "one")
	p.Goto("/example").Live()
	p.JS(`() => { window.stayed = true }`)
	p.MustElement("#title-" + ids[0].String()).MustSelectAllText().MustInput("uno").MustType(input.Enter)
	p.Wait("saved", func() bool {
		var n int
		_ = app.K.DB.R.QueryRowContext(t.Context(), `SELECT count(*) FROM example_notes WHERE title = 'uno'`).Scan(&n)
		return n == 1
	})
	p.Settle()
	if !p.JS(`() => !!window.stayed`).Bool() {
		t.Fatal("Enter reloaded the page")
	}
	if !p.JS(`(s) => document.activeElement === document.querySelector(s)`, "#title-"+ids[0].String()).Bool() {
		t.Fatal("the field lost its focus")
	}
}

// hx-confirm asks in a dialog; cancelling does nothing, confirming runs the action
// and its catalog.Success message is toasted.
func TestConfirmDialogAndSuccessToast(t *testing.T) {
	app := e2e.Start(t)
	p := app.Member(t, "alice@example.com", "Acme")
	ids := addNotes(t, p, "done one", "keep")
	p.HTTP.MustDo(t, "example.set_done.v1", map[string]any{"note_id": ids[0], "done": true})
	p.Goto("/example").Live()

	clear := func() { p.MustElementR("button", "^Clear done$").MustClick() }
	clear()
	p.Wait("confirm dialog", func() bool { return p.Count("dialog.confirm[open]") == 1 && p.Has("Delete every done note?") })
	p.MustElementR("dialog.confirm button", "Cancel").MustClick()
	p.Settle()
	if p.Count("dialog.confirm") != 0 || p.Count("#notes > li") != 2 {
		t.Fatal("cancel didn't cancel")
	}
	clear()
	p.MustElementR("dialog.confirm button", "Clear done").MustClick()
	p.Wait("done note removed", func() bool { return p.Count("#notes > li") == 1 })
	p.Wait("success toast", func() bool { return p.Has("Cleared done notes") })
}

// ⌘K: go to a page, run a page command, find a note through search.
func TestCommandPalette(t *testing.T) {
	app := e2e.Start(t)
	p := app.Member(t, "alice@example.com", "Acme")
	addNotes(t, p, "Quarterly plan", "Groceries")
	p.Goto("/example").Live()
	mod := input.ControlLeft
	if p.JS(`() => /Mac/.test(navigator.platform)`).Bool() {
		mod = input.MetaLeft
	}
	open := func() {
		p.KeyActions().Press(mod).Type('k').Release(mod).MustDo()
		p.Wait("palette open", func() bool { return p.Count("dialog.palette[open]") == 1 })
	}
	pick := func(q string) {
		p.MustElement(".palette-input").MustInput(q)
		p.Settle()
		p.KeyActions().Type(input.Enter).MustDo()
	}

	open()
	pick("new note") // a page command: focuses the input
	p.Wait("new-note focused", func() bool { return p.JS(`() => document.activeElement?.id === "new-note"`).Bool() })

	open()
	pick("quart") // server search
	p.Wait("jumped to the note", func() bool {
		return p.JS(`() => location.hash.startsWith("#note-") && document.querySelector(":target")?.dataset.title === "Quarterly plan"`).Bool()
	})

	open()
	pick("mmbrs") // fuzzy: letters in order, here in a keyword (an app may reword the label)
	p.Wait("on workspace settings", func() bool { return p.Path() == "/workspace" })
	p.MustWaitLoad() // the address changes before the new page's script has run

	// Escape closes; the hotkey reopens on any page.
	open()
	p.KeyActions().Type(input.Escape).MustDo()
	p.Wait("palette closed", func() bool { return p.Count("dialog.palette[open]") == 0 })
}

// Drag a note to the top with the mouse, then move one down with the keyboard.
// Another member sees each move; a reload shows the saved order.
func TestSortableList(t *testing.T) {
	app := e2e.Start(t)
	alice := app.Member(t, "alice@example.com", "Acme").Motion() // FLIP animations on
	addNotes(t, alice, "one", "two", "three")
	alice.Goto("/example").Live()
	tab := alice.NewTab()
	tab.Goto("/example").Live()

	handle := func(label string) *proto.DOMRect {
		return alice.MustElement(`#notes > li[data-title="` + label + `"] [data-handle]`).MustShape().Box()
	}
	from, to := handle("three"), handle("one")
	m := alice.Mouse
	m.MustMoveTo(from.X+from.Width/2, from.Y+from.Height/2)
	m.MustDown(proto.InputMouseButtonLeft)
	for i := 1; i <= 12; i++ { // a real drag: many small moves
		y := from.Y + from.Height/2 + (to.Y-from.Y-10)*float64(i)/12
		m.MustMoveTo(from.X+from.Width/2, y)
	}
	m.MustUp(proto.InputMouseButtonLeft)
	alice.Wait("dragged to the top", func() bool { return order(alice) == "three,one,two" })
	tab.Wait("other tab reordered", func() bool { return order(tab) == "three,one,two" })

	h := alice.MustElement(`#notes > li[data-title="three"] [data-handle]`)
	h.MustFocus()
	alice.KeyActions().Type(input.Space).MustDo()
	if !strings.Contains(alice.MustElement("sortable-list [aria-live]").MustText(), "Picked up three") {
		t.Fatal("pick-up not announced")
	}
	alice.KeyActions().Type(input.ArrowDown, input.ArrowDown, input.Space).MustDo()
	alice.Wait("moved by keyboard", func() bool { return order(alice) == "one,two,three" })
	tab.Wait("other tab reordered again", func() bool { return order(tab) == "one,two,three" })
	alice.Wait("saved", func() bool { return pendingCount(alice) == 0 }) // (the other tab may show it first)

	alice.Goto("/example")
	if order(alice) != "one,two,three" {
		t.Fatalf("saved order = %s", order(alice))
	}
}

// Notes from before ranks existed (rank "") reorder too: live in another tab, and
// still in the new order after a reload.
func TestSortableListWithUnrankedNotes(t *testing.T) {
	app := e2e.Start(t)
	alice := app.Member(t, "alice@example.com", "Acme")
	addNotes(t, alice, "one", "two", "three")
	if err := app.K.DB.Write(t.Context(), func(tx *sql.Tx) error {
		_, err := tx.ExecContext(t.Context(), `UPDATE example_notes SET rank = ''`)
		return err
	}); err != nil {
		t.Fatal(err)
	}
	alice.Goto("/example").Live()
	before := order(alice) // ties sort by ID: creation order
	if before != "one,two,three" {
		t.Fatalf("unranked order = %s", before)
	}
	tab := alice.NewTab()
	tab.Goto("/example").Live()

	alice.MustElement(`#notes > li[data-title="three"] [data-handle]`).MustFocus()
	alice.KeyActions().Type(input.Space, input.ArrowUp, input.ArrowUp, input.Space).MustDo()
	alice.Wait("moved", func() bool { return order(alice) == "three,one,two" })
	tab.Wait("other tab reordered", func() bool { return order(tab) == "three,one,two" })
	alice.Wait("saved", func() bool { return pendingCount(alice) == 0 }) // (the other tab may show it first)
	alice.Goto("/example")
	if order(alice) != "three,one,two" {
		t.Fatalf("after reload = %s", order(alice))
	}
	tab.Goto("/example")
	if order(tab) != "three,one,two" {
		t.Fatalf("other tab after reload = %s", order(tab))
	}
}

// Sortable lists nest: sections (in a div, not a ul) that sort, each a list that
// sorts. Each moves only its own items, by drag or keyboard.
func TestNestedSortableLists(t *testing.T) {
	app := e2e.Start(t)
	p := app.Member(t, "alice@example.com", "Acme")
	p.Goto("/example").Live()
	p.JS(`() => {
		const inner = (s) => '<sortable-list><ul class="inner">' +
			[1, 2].map((i) => '<li data-id="' + s + i + '"><button type="button" data-handle>⠿</button>' + s + i + '</li>').join("") +
			'</ul></sortable-list>';
		document.querySelector("main").insertAdjacentHTML("beforeend", '<sortable-list id="outer"><div>' +
			["a", "b", "c"].map((s) => '<section data-id="' + s + '" data-label="' + s + '"><button type="button" data-handle>⠿</button>' + inner(s) + '</section>').join("") +
			'</div></sortable-list>');
		window.moves = [];
		document.addEventListener("sortable:move", (e) => window.moves.push(e.detail.id + ">" + e.detail.after));
	}`)
	sections := func() string {
		return p.JS(`() => [...document.querySelectorAll("#outer > div > section")].map((s) => s.dataset.id).join(",")`).String()
	}
	rows := func(s string) string {
		return p.JS(`(s) => [...document.querySelectorAll('#outer section[data-id="' + s + '"] li')].map((li) => li.dataset.id).join(",")`, s).String()
	}
	moves := func() string { return p.JS(`() => window.moves.join(" ")`).String() }

	// A row, by keyboard: only its list moves it, and its section stays put.
	p.MustElement(`li[data-id="b2"] [data-handle]`).MustFocus()
	p.KeyActions().Type(input.Space, input.ArrowUp, input.Space).MustDo()
	p.Wait("row moved", func() bool { return rows("b") == "b2,b1" })
	outer := p.JS(`() => document.querySelector("#outer > [aria-live]").textContent`).String()
	if s, m := sections(), moves(); s != "a,b,c" || m != "b2>" || outer != "" {
		t.Fatalf("after a row's move: sections %s, moves %q, the sections announced %q", s, m, outer)
	}

	// A section, by keyboard, then by drag: its rows go with it.
	p.MustElement(`section[data-id="c"] > [data-handle]`).MustFocus()
	p.KeyActions().Type(input.Space, input.ArrowUp, input.Space).MustDo()
	p.Wait("section moved", func() bool { return sections() == "a,c,b" })
	box := func(sel string) *proto.DOMRect { return p.MustElement(sel).MustShape().Box() }
	from, to := box(`section[data-id="a"] > [data-handle]`), box(`section[data-id="b"]`)
	m := p.Mouse
	m.MustMoveTo(from.X+from.Width/2, from.Y+from.Height/2)
	m.MustDown(proto.InputMouseButtonLeft)
	for i := 1; i <= 12; i++ {
		m.MustMoveTo(from.X+from.Width/2, from.Y+from.Height/2+(to.Y+to.Height-from.Y)*float64(i)/12)
	}
	m.MustUp(proto.InputMouseButtonLeft)
	p.Wait("section dragged last", func() bool { return sections() == "c,b,a" })
	if r, m := rows("b"), moves(); r != "b2,b1" || m != "b2> c>a a>b" {
		t.Fatalf("after the sections' moves: rows %s, moves %q", r, m)
	}
}

// The history link opens a dialog read from the event log; Escape closes and
// removes it. Without JavaScript the same link is a page.
func TestHistoryModal(t *testing.T) {
	app := e2e.Start(t)
	p := app.Member(t, "alice@example.com", "Acme")
	ids := addNotes(t, p, "Draft")
	p.HTTP.MustDo(t, "example.rename.v1", map[string]any{"note_id": ids[0], "title": "Final"})
	p.Goto("/example").Live()
	p.MustElement(`li[data-title="Final"] a[aria-label="History"]`).MustClick()
	p.Wait("history dialog", func() bool {
		return p.Count("#dialogs dialog[open]") == 1 && p.Has("renamed it to “Final”") && p.Has("alice@example.com")
	})
	if p.Path() != "/example" {
		t.Fatal("the dialog navigated")
	}
	p.KeyActions().Type(input.Escape).MustDo()
	p.Wait("dialog removed", func() bool { return p.Count("#dialogs dialog") == 0 })
}

// The palette's button shows its shortcut to a mouse, not to a finger.
func TestPaletteShortcutNotOnTouch(t *testing.T) {
	app := e2e.Start(t)
	p := app.Member(t, "alice@example.com", "Acme")
	p.Goto("/example").Live()
	shown := func() bool {
		return p.JS(`() => { const k = document.querySelector(".palette-open kbd"); return !!k && k.checkVisibility() }`).Bool()
	}
	if !shown() {
		t.Fatal("the shortcut isn't shown with a mouse")
	}
	touch := 5
	if err := (proto.EmulationSetTouchEmulationEnabled{Enabled: true, MaxTouchPoints: &touch}).Call(p); err != nil {
		t.Fatal(err)
	}
	p.Wait("shortcut hidden on touch", func() bool { return !shown() })
}

// The browser installs the app from a manifest in its own colour scheme: Android
// paints an installed app's navigation bar and splash screen with the manifest's
// colours, read once, in both schemes (a light strip under a dark app, before).
func TestTheManifestIsInTheBrowsersScheme(t *testing.T) {
	app := e2e.Start(t)
	p := app.Visitor(t)
	for _, scheme := range []string{"dark", "light"} {
		media := proto.EmulationSetEmulatedMedia{Features: []*proto.EmulationMediaFeature{{Name: "prefers-color-scheme", Value: scheme}}}
		if err := media.Call(p); err != nil {
			t.Fatal(err)
		}
		p.Goto("/")
		want := p.JS(`(s) => document.querySelector('meta[name="theme-color"][media="(prefers-color-scheme: ' + s + ')"]').content`, scheme).Str()
		m, err := proto.PageGetAppManifest{}.Call(p)
		if err != nil {
			t.Fatal(err)
		}
		if !strings.Contains(m.Data, `"theme_color": "`+want+`"`) || !strings.Contains(m.Data, `"background_color": "`+want+`"`) {
			t.Errorf("%s: want %s in %s", scheme, want, m.Data)
		}
	}
}

// Wheel input, unlike scrollIntoView, won't scroll an overflow:hidden container.
func TestMailboxDialogScrolling(t *testing.T) {
	p := e2e.Start(t).SignIn(t, "alex@example.com")
	p.Goto("/")
	for _, tc := range []struct {
		width, height int
		dialog, last  string
	}{
		{390, 568, "editAddressDialog", ".lb-helper-box"},
		{740, 320, "editAddressDialog", "button[type=submit]"},
		{740, 320, "helpDialog", ".lb-dialog-notice"},
	} {
		p.MustSetViewport(tc.width, tc.height, 1, false)
		p.JS(`id => document.getElementById(id).showModal()`, tc.dialog)
		p.Mouse.MustMoveTo(float64(tc.width)/2, float64(tc.height)/2).MustScroll(0, 1000)
		p.Wait("scroll to end of "+tc.dialog, func() bool {
			return p.JS(`selector => {
				const dlg = document.querySelector('dialog[open]');
				const visible = el => {
					const r = el.getBoundingClientRect();
					return el.contains(document.elementFromPoint(r.left + r.width / 2, r.bottom - 4));
				};
				const save = dlg.querySelector('button[type=submit]');
				return visible(dlg.querySelector(selector)) && (!save || visible(save));
			}`, tc.last).Bool()
		})
		p.Shot(tc.dialog + "-" + tc.last)
		p.JS(`() => document.querySelector('dialog[open]').close()`)
	}
}

// On a narrow phone a row of controls wraps, so a growing field keeps a usable
// width instead of being squeezed to nothing (the invite's email: "sam@e").
func TestNarrowRowsWrap(t *testing.T) {
	app := e2e.Start(t)
	p := app.Member(t, "alice@example.com", "Acme")
	p.MustSetViewport(360, 740, 2, true)
	p.Goto("/workspace")
	if w := p.JS(`() => document.getElementById("inv-email").getBoundingClientRect().width`).Num(); w < 180 {
		t.Fatalf("the invite's email field is %.0f px wide on a phone", w)
	}
}

// With JavaScript off, every action still works as a plain form post, and a
// catalog.Success message arrives as a flash on the next page.
func TestWorksWithoutJavaScript(t *testing.T) {
	app := e2e.Start(t)
	p := app.Member(t, "alice@example.com", "Acme")
	if err := (proto.EmulationSetScriptExecutionDisabled{Value: true}).Call(p); err != nil {
		t.Fatal(err)
	}
	p.Goto("/example")
	if p.Count("command-palette .palette-open:not([hidden])") != 0 {
		t.Fatal("script ran")
	}
	p.Click("#new-note").Type("no script").Click("form[action$='example.create.v1'] button")
	p.Wait("note added", func() bool { return p.Count("#notes > li") == 1 })
	p.Click(`#notes button[aria-label="Done"]`)
	p.Wait("marked done", func() bool { return p.Count("#notes > li[data-done=true]") == 1 })
	p.Click("form[action$='example.clear_done.v1'] button") // no confirm without JS
	p.Wait("cleared, with a flash", func() bool { return p.Count("#notes > li") == 0 && p.Has("Cleared done notes") })
}

// A component few pages use (here the sortable list) loads when its element first
// appears: not with a page that has none, but once one is added, and from the
// service worker's cache when offline.
func TestLazyComponentsLoadWhenNeeded(t *testing.T) {
	app := e2e.Start(t)
	alice := app.Member(t, "alice@example.com", "Acme")
	alice.Goto("/").Wait("the page's script ran", func() bool {
		return alice.JS(`() => !!customElements.get("connection-status")`).Bool()
	})
	loaded := func() bool { return alice.JS(`() => !!customElements.get("sortable-list")`).Bool() }
	fetched := `() => performance.getEntriesByType("resource").some((e) => e.name.includes("/media/sortable-list-"))`
	if loaded() || alice.JS(fetched).Bool() {
		t.Fatal("the sortable list loaded on a page without one")
	}
	alice.Wait("chunk precached", func() bool {
		return alice.JS(`async () => {
			if (!navigator.serviceWorker.controller) return false;
			for (const name of await caches.keys())
				for (const req of await (await caches.open(name)).keys())
					if (req.url.includes("/media/sortable-list-")) return true;
			return false;
		}`).Bool()
	})

	alice.Offline()
	alice.JS(`() => document.body.insertAdjacentHTML("beforeend", "<sortable-list></sortable-list>")`)
	alice.Wait("loaded once one appeared, offline", loaded)
	alice.Online()

	alice.Goto("/example").Live() // Live waits for the page's components
	if !loaded() {
		t.Fatal("not loaded on a page with one")
	}
}
