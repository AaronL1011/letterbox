//go:build e2e

package e2e_test

import (
	"context"
	"encoding/json"
	"os"
	"strings"
	"testing"

	"github.com/a-h/templ"
	"github.com/go-rod/rod/lib/input"
	"github.com/go-rod/rod/lib/proto"

	"github.com/aaronl1011/letterbox/e2e"
	"github.com/aaronl1011/letterbox/internal/platform/richtext"
	"github.com/aaronl1011/letterbox/internal/ui"
)

// field puts a form with a <rich-text> on the page (the component loads when one
// appears), focuses it, and returns the platform's modifier key.
func field(t *testing.T, value string) (*e2e.Page, input.Key) {
	t.Helper()
	app := e2e.Start(t)
	p := app.Member(t, "alice@example.com", "Acme")
	p.Goto("/example").Live()
	p.JS(`(v) => {
		const f = document.createElement("form");
		f.id = "f";
		f.innerHTML = '<rich-text class="input" name="text" aria-label="Text"></rich-text>';
		f.firstChild.setAttribute("value", v);
		f.addEventListener("rich:split", (e) => { if (window.cancel) { e.preventDefault(); window.got = ["split", e.detail] } });
		f.addEventListener("rich:merge", (e) => { window.got = ["merge"] });
		f.addEventListener("rich:paste", (e) => { if (window.cancel) { e.preventDefault(); window.got = ["paste", e.detail] } });
		f.addEventListener("rich:leave", (e) => { e.preventDefault(); window.got = ["leave", e.detail] });
		f.addEventListener("rich:remote", (e) => { window.got = ["remote", e.detail] });
		f.addEventListener("change", () => { window.changes = (window.changes ?? 0) + 1 });
		document.querySelector("main").prepend(f);
	}`, value)
	p.Wait("loaded", func() bool { return p.JS(`() => !!customElements.get("rich-text")`).Bool() })
	p.Click("rich-text")
	mod := input.ControlLeft
	if p.JS(`() => /Mac/.test(navigator.platform)`).Bool() {
		mod = input.MetaLeft
	}
	return p, mod
}

func value(p *e2e.Page) string {
	return p.JS(`() => document.querySelector("rich-text").value`).Str()
}

func posted(p *e2e.Page) string {
	return p.JS(`() => new FormData(document.getElementById("f")).get("text")`).Str()
}

func waitValue(t *testing.T, p *e2e.Page, want string) {
	t.Helper()
	p.Wait("value "+want, func() bool { return value(p) == want })
}

func blur(p *e2e.Page) {
	p.JS(`() => document.activeElement?.blur()`)
}

func got(p *e2e.Page) string {
	return p.JS(`() => JSON.stringify(window.got ?? null)`).Str()
}

// The browser's copy of the format (web/lib/richtext.ts) gives what the Go one
// does, for the shared cases and the random ones.
func TestRichTextFormatAgreesWithGo(t *testing.T) {
	var ins []string
	for _, file := range []string{"cases.json", "random.json"} {
		b, err := os.ReadFile("../internal/platform/richtext/testdata/" + file)
		if err != nil {
			t.Fatal(err)
		}
		var cs []struct{ In string }
		if err := json.Unmarshal(b, &cs); err != nil {
			t.Fatal(err)
		}
		for _, c := range cs {
			ins = append(ins, c.In)
		}
	}
	p, _ := field(t, "")
	var out [][3]string
	if err := json.Unmarshal([]byte(p.JS(`(ins) => {
		const f = customElements.get("rich-text").format;
		return JSON.stringify(ins.map((s) => [f.parse(s), f.html(s), f.plain(s)]));
	}`, ins).Str()), &out); err != nil {
		t.Fatal(err)
	}
	for i, in := range ins {
		want := [3]string{richtext.Parse(in), richtext.HTML(in), richtext.Plain(in)}
		for k, what := range []string{"Parse", "HTML", "Plain"} {
			if out[i][k] != want[k] {
				t.Errorf("%s(%q): browser %q, Go %q", what, in, out[i][k], want[k])
			}
		}
	}
}

func TestRichTextTypingAndMarks(t *testing.T) {
	p, mod := field(t, "")
	keys := func(k ...input.Key) {
		a := p.KeyActions().Press(mod)
		for _, x := range k {
			a = a.Type(x)
		}
		a.Release(mod).MustDo()
	}

	p.Type("a b")
	waitValue(t, p, "a b")
	if posted(p) != "a b" {
		t.Fatalf("the form posts %q", posted(p))
	}

	keys('b') // bold what's typed next
	p.Type("c")
	waitValue(t, p, "a b**c**")
	if !p.JS(`() => document.querySelector('.rich-bar [data-mark="b"]').getAttribute("aria-pressed") === "true"`).Bool() {
		t.Error("the format bar doesn't show bold")
	}

	// (A synthetic ⌘A doesn't select in headless Chrome.)
	all := func() { p.JS(`() => { const r = document.querySelector("rich-text"); r.focusAt(0, r.textLength) }`) }
	all()
	keys('i') // italicise everything
	waitValue(t, p, "_a b**c**_")
	keys('z')
	waitValue(t, p, "a b**c**")
	p.KeyActions().Press(mod).Press(input.ShiftLeft).Type('z').Release(input.ShiftLeft).Release(mod).MustDo()
	waitValue(t, p, "_a b**c**_")
	keys('z')
	waitValue(t, p, "a b**c**")

	// Code, from the format bar: the field keeps its focus and selection.
	all()
	p.Click(`.rich-bar [data-mark="c"]`)
	waitValue(t, p, "`a b`**`c`**")
	if !p.JS(`() => document.activeElement === document.querySelector("rich-text")`).Bool() {
		t.Error("the format bar took the focus")
	}
	keys('e')
	waitValue(t, p, "a b**c**")

	// A link, with ⌘K, on the selection.
	all()
	keys('k')
	p.Wait("address asked for", func() bool { return p.JS(`() => document.activeElement?.type === "url"`).Bool() })
	p.Type("example.org")
	p.KeyActions().Type(input.Enter).MustDo()
	waitValue(t, p, "[a b**c**](https://example.org)")
	if p.Count(`rich-text a[href="https://example.org"]`) != 1 {
		t.Error("the link isn't shown")
	}

	// Marks typed into the markup by the browser are put back into the allowed ones.
	p.JS(`() => { const r = document.querySelector("rich-text"); r.innerHTML = "<div><u>x</u> <b>y</b></div><div>z</div>"; r.dispatchEvent(new InputEvent("input", { bubbles: true })) }`)
	waitValue(t, p, "x **y**\nz")

	// Typing changed it: change on blur.
	blur(p)
	p.Wait("change raised", func() bool { return p.JS(`() => window.changes === 1`).Bool() })
	p.JS(`() => document.getElementById("f").reset()`)
	waitValue(t, p, "")
}

// A toggled mark stays on across spaces until toggled off again: Markdown can't
// close ** or _ after a space, so the editor holds the mark until the next word
// and bridges the space between them.
func TestRichTextMarksStayAcrossSpaces(t *testing.T) {
	p, mod := field(t, "")
	keys := func(k input.Key) { p.KeyActions().Press(mod).Type(k).Release(mod).MustDo() }
	pressed := func(m string) bool {
		return p.JS(`(m) => document.querySelector('.rich-bar [data-mark="' + m + '"]').getAttribute("aria-pressed") === "true"`, m).Bool()
	}
	reset := func() {
		p.JS(`() => { const r = document.querySelector("rich-text"); r.value = ""; r.focusAt(0) }`)
		waitValue(t, p, "")
	}

	// Bold across words, then toggled off.
	keys('b')
	p.Type("one ")
	waitValue(t, p, "**one** ")
	if !pressed("b") {
		t.Error("bold turned off on space")
	}
	p.Type("two")
	waitValue(t, p, "**one two**")
	keys('b')
	p.Type(" three")
	waitValue(t, p, "**one two** three")

	// Italic across words, then toggled off after the space.
	reset()
	keys('i')
	p.Type("one two ")
	waitValue(t, p, "_one two_ ")
	if !pressed("i") {
		t.Error("italic turned off on space")
	}
	keys('i')
	if pressed("i") {
		t.Error("italic didn't toggle off after a space")
	}
	p.Type("three")
	waitValue(t, p, "_one two_ three")

	// Code across words, then toggled off.
	reset()
	keys('e')
	p.Type("foo bar")
	waitValue(t, p, "`foo bar`")
	keys('e')
	p.Type(" baz")
	waitValue(t, p, "`foo bar` baz")

	// Bold + italic together: turning italic off keeps bold going across the space.
	reset()
	keys('b')
	keys('i')
	p.Type("a b ")
	waitValue(t, p, "**_a b_** ")
	keys('i')
	p.Type("c ")
	waitValue(t, p, "**_a b_ c** ")
	keys('b')
	p.Type("d")
	waitValue(t, p, "**_a b_ c** d")

	// Toggling bold on before a leading space keeps it for the next word.
	reset()
	p.Type("hi")
	keys('b')
	p.Type(" there")
	waitValue(t, p, "hi **there**")
}

func TestRichTextEnterBackspaceAndPaste(t *testing.T) {
	p, _ := field(t, "")
	p.Type("one two")
	waitValue(t, p, "one two")

	// Shift+Enter is a line break; Enter splits, if the page takes it, else it's one too.
	p.KeyActions().Press(input.ShiftLeft).Type(input.Enter).Release(input.ShiftLeft).MustDo()
	p.Type("x")
	waitValue(t, p, "one two\nx")
	p.KeyActions().Type(input.Backspace, input.Backspace).MustDo()
	waitValue(t, p, "one two")
	for range 3 {
		p.KeyActions().Type(input.ArrowLeft).MustDo()
	}
	p.JS(`() => { window.cancel = true }`)
	p.KeyActions().Type(input.Enter).MustDo()
	p.Wait("split", func() bool { return got(p) == `["split",{"before":"one ","after":"two"}]` })
	if value(p) != "one two" {
		t.Fatalf("a split the page took changed the text: %q", value(p))
	}
	p.JS(`() => { window.cancel = false }`)
	p.KeyActions().Type(input.Enter).MustDo()
	waitValue(t, p, "one \ntwo")

	// Backspace at the start asks to merge.
	p.JS(`() => document.querySelector("rich-text").focusAt(0)`)
	p.KeyActions().Type(input.Backspace).MustDo()
	p.Wait("merge", func() bool { return got(p) == `["merge"]` })

	// An arrow key at the first or last line offers to leave; mid-line it moves.
	p.KeyActions().Type(input.ArrowUp).MustDo()
	p.Wait("leave up", func() bool { return got(p) == `["leave",{"direction":"up"}]` })
	p.JS(`() => { window.got = null; document.querySelector("rich-text").focusAt(1) }`)
	p.KeyActions().Type(input.ArrowRight).MustDo()
	p.Settle()
	if got(p) != "null" {
		t.Errorf("left from mid-line: %s", got(p))
	}
	p.JS(`() => { const r = document.querySelector("rich-text"); r.focusAt(r.textLength) }`)
	p.KeyActions().Type(input.ArrowDown).MustDo()
	p.Wait("leave down", func() bool { return got(p) == `["leave",{"direction":"down"}]` })

	// Pasted HTML keeps only the allowed marks; several paragraphs ask first.
	paste := `(html) => {
		const dt = new DataTransfer();
		dt.setData("text/html", html);
		dt.setData("text/plain", "plain");
		document.querySelector("rich-text").dispatchEvent(new ClipboardEvent("paste", { clipboardData: dt, bubbles: true, cancelable: true }));
	}`
	p.JS(`() => document.querySelector("rich-text").value = ""`)
	p.JS(paste, `<span style="font-weight:700">bold</span> <u>under</u> <a href="javascript:alert(1)">bad</a> <a href="https://x.org">good</a>`)
	waitValue(t, p, "**bold** under bad [good](https://x.org)")
	p.JS(`() => { document.querySelector("rich-text").value = ""; window.cancel = true }`)
	p.JS(paste, `<b style="font-weight:normal"><p><b>x</b></p><p></p><p>y</p></b>`)
	p.Wait("paste", func() bool { return got(p) == `["paste",{"texts":["**x**","y"]}]` })
	p.JS(`() => { window.cancel = false }`)
	p.JS(paste, `<p><b>x</b></p><p>y</p>`)
	waitValue(t, p, "**x**\ny")
}

// While you type, the server's text waits until you've finished, and loses to yours
// if you changed it since.
func TestRichTextHoldsBackWhileFocused(t *testing.T) {
	p, _ := field(t, "mine")
	morph := `(v) => htmx.swap({ target: document.querySelector("rich-text"), swap: "outerMorph", sourceElement: document.querySelector("rich-text"),
		text: '<rich-text name="text" aria-label="Text" value="' + v + '"><textarea name="text">' + v + '</textarea><span>' + v + '</span></rich-text>' })`

	p.JS(morph, "theirs")
	p.Wait("told", func() bool { return got(p) == `["remote",{"value":"theirs"}]` })
	if value(p) != "mine" || p.Count("rich-text textarea") != 0 || !p.JS(`() => document.activeElement === document.querySelector("rich-text")`).Bool() {
		t.Fatalf("the morph changed the field while focused: %q", value(p))
	}
	blur(p)
	waitValue(t, p, "theirs")

	p.Click("rich-text")
	p.JS(morph, "again")
	p.Wait("told", func() bool { return got(p) == `["remote",{"value":"again"}]` })
	p.Type("!")
	blur(p)
	p.Settle()
	if v := value(p); !strings.Contains(v, "!") || strings.Contains(v, "again") {
		t.Fatalf("typed since, yet the server's text won: %q", v)
	}

	// Typing BEFORE the remote update arrives also wins on blur without another keystroke.
	p.Click("rich-text")
	p.Type("?")
	p.JS(morph, "before")
	p.Wait("told again", func() bool { return got(p) == `["remote",{"value":"before"}]` })
	blur(p)
	p.Settle()
	if v := value(p); !strings.Contains(v, "?") || strings.Contains(v, "before") {
		t.Fatalf("typed before remote update, yet the server's text won: %q", v)
	}

	// Not focused: it takes it at once.
	p.JS(morph, "later")
	waitValue(t, p, "later")

	// Moving or detaching and re-inserting keeps the typed value instead of resetting to the value attribute.
	p.Click("rich-text")
	p.Type("!")
	waitValue(t, p, "later!")
	p.JS(`() => {
		const r = document.querySelector("rich-text"), parent = r.parentNode;
		r.remove();
		parent.append(r);
		r.focusAt(r.textLength);
	}`)
	if value(p) != "later!" {
		t.Fatalf("reconnecting wiped typed value: %q", value(p))
	}
	p.Type("?")
	waitValue(t, p, "later!?")
}

// An input method's composition is left alone until it ends.
func TestRichTextComposition(t *testing.T) {
	p, _ := field(t, "")
	p.Type("a ")
	waitValue(t, p, "a ")
	p.JS(`() => { window.node = document.querySelector("rich-text").firstChild }`)
	if err := (proto.InputImeSetComposition{Text: "にほ", SelectionStart: 2, SelectionEnd: 2}).Call(p); err != nil {
		t.Fatal(err)
	}
	p.Settle()
	if !p.JS(`() => document.querySelector("rich-text").firstChild === window.node`).Bool() {
		t.Error("the markup was redrawn during a composition")
	}
	if v := value(p); v != "a " {
		t.Errorf("the value took a composition before it ended: %q", v)
	}
	p.Type("日本")
	waitValue(t, p, "a 日本")
}

// Without JavaScript, ui.RichText is a textarea of the stored form; with it, the
// formatted text, before and after the component loads, and only one field posts.
func TestRichTextWithoutJavaScript(t *testing.T) {
	var b strings.Builder
	if err := ui.RichText("text", "**hi**", templ.Attributes{"aria-label": "Text"}).Render(context.Background(), &b); err != nil {
		t.Fatal(err)
	}
	app := e2e.Start(t)
	show := func(p *e2e.Page) string {
		p.JS(`(h) => document.querySelector("main").insertAdjacentHTML("afterbegin", '<form id="f">' + h + '</form>')`, b.String())
		return p.JS(`() => [...document.querySelectorAll("#f textarea, #f strong")].filter((el) => el.checkVisibility()).map((el) => el.tagName + ":" + el.textContent).join() + " " + new FormData(document.getElementById("f")).getAll("text").join()`).Str()
	}

	off := app.Member(t, "alice@example.com", "Acme")
	if err := (proto.EmulationSetScriptExecutionDisabled{Value: true}).Call(off); err != nil {
		t.Fatal(err)
	}
	off.Goto("/example")
	if got := show(off); got != "TEXTAREA:**hi** **hi**" {
		t.Errorf("without JavaScript: %s", got)
	}

	on := app.Member(t, "bob@example.com", "Bobs")
	on.Goto("/example").Live()
	if got := show(on); got != "STRONG:hi **hi**" {
		t.Errorf("with JavaScript, before the component loads: %s", got)
	}
	on.Wait("loaded", func() bool { return on.Count("#f textarea") == 0 })
	if got := on.JS(`() => new FormData(document.getElementById("f")).getAll("text").join("|")`).Str(); got != "**hi**" {
		t.Errorf("once loaded, the form posts %q", got)
	}
}
