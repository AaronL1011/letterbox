package richtext

import (
	"encoding/json"
	"flag"
	"math/rand/v2"
	"os"
	"regexp"
	"slices"
	"strings"
	"testing"
)

// Case is one line of testdata/cases.json or random.json, which the browser's
// copy of this package (web/lib/richtext.ts) runs too: e2e/richtext_test.go.
type Case struct {
	Why   string  `json:"why,omitempty"`
	In    string  `json:"in"`
	Out   *string `json:"out,omitempty"`   // the canonical form; In if missing
	HTML  *string `json:"html,omitempty"`  // if given
	Plain *string `json:"plain,omitempty"` // if given
}

func load(t *testing.T, file string) []Case {
	t.Helper()
	b, err := os.ReadFile("testdata/" + file)
	if err != nil {
		t.Fatal(err)
	}
	var cs []Case
	if err := json.Unmarshal(b, &cs); err != nil {
		t.Fatal(err)
	}
	return cs
}

func check(t *testing.T, c Case) {
	t.Helper()
	want := c.In
	if c.Out != nil {
		want = *c.Out
	}
	if got := Parse(c.In); got != want {
		t.Errorf("%s: Parse(%q) = %q, want %q", c.Why, c.In, got, want)
	}
	if got := Parse(want); got != want {
		t.Errorf("%s: the canonical form %q isn't stable: %q", c.Why, want, got)
	}
	if c.HTML != nil {
		if got := HTML(c.In); got != *c.HTML {
			t.Errorf("%s: HTML(%q) =\n %s\nwant\n %s", c.Why, c.In, got, *c.HTML)
		}
	}
	if c.Plain != nil {
		if got := Plain(c.In); got != *c.Plain {
			t.Errorf("%s: Plain(%q) = %q, want %q", c.Why, c.In, got, *c.Plain)
		}
	}
}

func TestCases(t *testing.T) {
	for _, c := range load(t, "cases.json") {
		check(t, c)
	}
}

var update = flag.Bool("update", false, "rewrite testdata/random.json")

// random.json is random input with Go's answers, so the browser's copy is held
// to the same on far more than the hand-written cases. go test -update rewrites it.
func TestRandomCases(t *testing.T) {
	if *update {
		r := rand.New(rand.NewPCG(1, 2))
		var cs []Case
		for range 400 {
			in := randomSource(r)
			out, html, plain := Parse(in), HTML(in), Plain(in)
			cs = append(cs, Case{In: in, Out: &out, HTML: &html, Plain: &plain})
		}
		b, err := json.MarshalIndent(cs, "", " ")
		if err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile("testdata/random.json", append(b, '\n'), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	for _, c := range load(t, "random.json") {
		check(t, c)
	}
}

// Any input: its canonical form is stable and keeps its text, so a field never
// gains or loses characters by being saved.
func TestParseIsStableAndKeepsText(t *testing.T) {
	r := rand.New(rand.NewPCG(3, 4))
	for range 20000 {
		in := randomSource(r)
		out := Parse(in)
		if again := Parse(out); again != out {
			t.Fatalf("Parse(%q) = %q, but Parse of that = %q", in, out, again)
		}
		if Plain(out) != Plain(in) {
			t.Fatalf("Parse(%q) = %q changed the text: %q, was %q", in, out, Plain(out), Plain(in))
		}
	}
}

// Any marks the editor can make: once canonical, they're written so they read
// back exactly.
func TestFormatReadsBack(t *testing.T) {
	r := rand.New(rand.NewPCG(5, 6))
	links := []string{"", "", "https://x.org", "mailto:a@b.c", "https://w.org/a (b)"}
	alphabet := []rune("ab _*`[]\\\n().é1 _ab")
	for range 20000 {
		var d doc
		m := mark{}
		for range r.IntN(12) {
			if r.IntN(3) == 0 {
				m = mark{b: r.IntN(2) == 0, i: r.IntN(2) == 0, c: r.IntN(4) == 0, link: links[r.IntN(len(links))]}
			}
			d.add(alphabet[r.IntN(len(alphabet))], m)
		}
		d = canon(d)
		s := format(d)
		back := parse(s)
		for i := range back.marks {
			if back.marks[i].link != "" { // addresses are escaped on the way out
				back.marks[i].link = strings.NewReplacer("%20", " ", "%28", "(", "%29", ")").Replace(back.marks[i].link)
			}
		}
		if !slices.Equal(back.chars, d.chars) || !slices.Equal(back.marks, d.marks) {
			t.Fatalf("%q read back differently:\n got %v %v\nwant %v %v", s, string(back.chars), back.marks, string(d.chars), d.marks)
		}
	}
}

func TestLen(t *testing.T) {
	if n := Len("**ab** [é](https://x.org)"); n != 4 {
		t.Fatalf("Len = %d, want 4", n)
	}
}

func randomSource(r *rand.Rand) string {
	parts := []string{"a", "b", " ", "**", "_", "`", "[", "]", "](https://x.org)", "](javascript:x)", "\\", "\n", "é", "1", "(", ")", "https://y.org/a", " ", "x_y", "*", "\u00a0", "\r\n"}
	var b strings.Builder
	for range r.IntN(16) {
		b.WriteString(parts[r.IntN(len(parts))])
	}
	return b.String()
}

// ownTags matches the markup HTML writes; anything else is an escaping bug.
var ownTags = regexp.MustCompile(`</?(strong|em|code)>|<br>|<a href="[^"<>]*" rel="noopener nofollow" target="_blank"( data-auto)?>|</a>`)

// go test -fuzz Fuzz ./internal/platform/richtext
func FuzzParse(f *testing.F) {
	for _, c := range []string{"**a _b_ c**", "[x](https://x.org)", "`a\\`b`", "snake_case", "***a***"} {
		f.Add(c)
	}
	f.Fuzz(func(t *testing.T, in string) {
		out := Parse(in)
		if again := Parse(out); again != out {
			t.Fatalf("Parse(%q) = %q, but Parse of that = %q", in, out, again)
		}
		if Plain(out) != Plain(in) {
			t.Fatalf("Parse(%q) = %q changed the text", in, out)
		}
		if rest := ownTags.ReplaceAllString(HTML(in), ""); strings.ContainsAny(rest, "<>") {
			t.Fatalf("HTML(%q) has markup of its own: %q", in, rest)
		}
	})
}
