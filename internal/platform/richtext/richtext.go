// Package richtext owns the stored form of rich text: a small, strict subset of
// Markdown, so the assistant, search, email and plain-text exports read it as text.
//
//	**bold**  _italic_  `code`  [text](https://…)  a newline  \ escapes \ * _ ` [ ]
//
// Bold, italic and links nest; code holds no other marks and no newline. An
// underscore only marks italics at a word's edge, so snake_case stays text, and
// a link's address must be http, https, mailto or tel, or it stays text.
//
// Parse gives the canonical form, which is what's stored. It never refuses input
// (from the assistant, or a form without JavaScript): odd input is read as
// literally as it can be. HTML renders it safely and Plain strips the marks.
//
// web/lib/richtext.ts is the same code for the browser's <rich-text> field. Both
// run testdata/cases.json and testdata/random.json, so they agree exactly; change
// one, change the other.
package richtext

import (
	"fmt"
	"slices"
	"strings"
	"unicode"
	"unicode/utf8"
)

// Parse returns s in canonical form.
func Parse(s string) string { return format(parse(s)) }

// HTML returns s as safe markup: escaped, links with rel="noopener nofollow",
// bare http(s) addresses linked (data-auto), newlines as <br>.
func HTML(s string) string { return html(parse(s)) }

// Plain returns the text of s without marks.
func Plain(s string) string { return string(parse(s).chars) }

// Len returns the length of s's plain text, in characters: what limits count.
func Len(s string) int { return utf8.RuneCountInString(Plain(s)) }

// mark is what applies to one character.
type mark struct {
	b, i, c bool
	link    string
}

// doc is text with a mark per character.
type doc struct {
	chars []rune
	marks []mark
}

func (d *doc) add(r rune, m mark) {
	d.chars = append(d.chars, r)
	d.marks = append(d.marks, m)
}

// ---- Parsing ----

// A token is a character, a newline, a code span, a ** or _ delimiter, or a
// link's [ or ](url).
type token struct {
	kind  byte   // 't' text, 'n' newline, 'c' code, 'd' delimiter, '[' or ']'
	text  string // t, c: the text; d: ** or _; ]: the source, if it isn't a link
	url   string // ]
	open  bool   // d: it may open a mark
	close bool   // d: it may close one
	pair  int    // the index of the token it pairs with, or -1
}

func parse(s string) doc {
	s = strings.ReplaceAll(strings.ReplaceAll(s, "\r\n", "\n"), "\r", "\n")
	toks := tokens([]rune(s))
	match(toks)
	return canon(build(toks))
}

func escapable(r rune) bool { return strings.ContainsRune("\\*_`[]", r) }

func tokens(rs []rune) []token {
	at := func(i int) rune { // -1: none
		if i < 0 || i >= len(rs) {
			return -1
		}
		return rs[i]
	}
	var toks []token
	text := func(s string) { toks = append(toks, token{kind: 't', text: s, pair: -1}) }
	for i := 0; i < len(rs); i++ {
		r := rs[i]
		switch {
		case r == '\\' && escapable(at(i+1)):
			text(string(rs[i+1]))
			i++
		case r == '\n':
			toks = append(toks, token{kind: 'n', pair: -1})
		case r == '`':
			code, end := codeSpan(rs, i)
			if end < 0 {
				text("`")
				continue
			}
			toks = append(toks, token{kind: 'c', text: code, pair: -1})
			i = end
		case r == '*' && at(i+1) == '*':
			prev, next := at(i-1), at(i+2)
			toks = append(toks, token{kind: 'd', text: "**", pair: -1,
				open: next >= 0 && !space(next), close: prev >= 0 && !space(prev)})
			i++
		case r == '_':
			prev, next := at(i-1), at(i+1)
			toks = append(toks, token{kind: 'd', text: "_", pair: -1,
				open:  next >= 0 && !space(next) && (prev < 0 || !word(prev)),
				close: prev >= 0 && !space(prev) && (next < 0 || !word(next))})
		case r == '[':
			toks = append(toks, token{kind: '[', pair: -1})
		case r == ']' && at(i+1) == '(':
			end := i + 2
			for end < len(rs) && rs[end] != ')' && !space(rs[end]) {
				end++
			}
			url := string(rs[i+2 : min(end, len(rs))])
			if end >= len(rs) || rs[end] != ')' || !linkable(url) {
				text("]")
				continue
			}
			toks = append(toks, token{kind: ']', text: string(rs[i : end+1]), url: url, pair: -1})
			i = end
		default:
			text(string(r))
		}
	}
	return toks
}

// codeSpan reads the code span opening at rs[start]: its text and the index of
// its closing backtick, or -1 if it doesn't close on this line or is empty.
// Inside, only \` and \\ are escapes.
func codeSpan(rs []rune, start int) (string, int) {
	var b strings.Builder
	for i := start + 1; i < len(rs); i++ {
		switch r := rs[i]; {
		case r == '\\' && i+1 < len(rs) && (rs[i+1] == '`' || rs[i+1] == '\\'):
			b.WriteRune(rs[i+1])
			i++
		case r == '`':
			if b.Len() == 0 {
				return "", -1
			}
			return b.String(), i
		case r == '\n':
			return "", -1
		default:
			b.WriteRune(r)
		}
	}
	return "", -1
}

// match pairs delimiters and brackets, innermost first: a closer takes the
// nearest opener of its kind, unless a [ is in between, and whatever is still
// open between them stays text. A link can't hold another, so a matched link
// turns every [ still open outside it back into text.
func match(toks []token) {
	var stack []int
	for i := range toks {
		t := &toks[i]
		switch t.kind {
		case 'd':
			if t.close {
				for k := len(stack) - 1; k >= 0; k-- {
					o := &toks[stack[k]]
					if o.kind == '[' || (o.text == t.text && stack[k] == i-1) {
						break
					}
					if o.text == t.text {
						o.pair, t.pair = i, stack[k]
						stack = stack[:k]
						break
					}
				}
			}
			if t.pair < 0 && t.open {
				stack = append(stack, i)
			}
		case '[':
			stack = append(stack, i)
		case ']':
			for k := len(stack) - 1; k >= 0; k-- {
				if toks[stack[k]].kind != '[' {
					continue
				}
				if stack[k] != i-1 {
					toks[stack[k]].pair, t.pair = i, stack[k]
					stack = slices.DeleteFunc(stack[:k], func(j int) bool { return toks[j].kind == '[' })
				}
				break
			}
		}
	}
}

func build(toks []token) doc {
	var d doc
	var bold, italic int
	link := ""
	for i, t := range toks {
		m := mark{b: bold > 0, i: italic > 0, link: link}
		switch {
		case t.kind == 'n':
			d.add('\n', m)
		case t.kind == 'c':
			m.c = true
			for _, r := range t.text {
				d.add(r, m)
			}
		case t.pair < 0 && t.kind == '[':
			d.add('[', m)
		case t.pair < 0:
			for _, r := range t.text {
				d.add(r, m)
			}
		case t.kind == '[':
			link = toks[t.pair].url
		case t.kind == ']':
			link = ""
		default: // a paired delimiter
			n := 1
			if t.pair < i {
				n = -1
			}
			if t.text == "**" {
				bold += n
			} else {
				italic += n
			}
		}
	}
	return d
}

// ---- The canonical form ----

// canon makes d storable, so it reads back the same:
//   - Code holds no newline.
//   - Italics don't touch a letter or digit outside them: their _ couldn't mark them.
//   - No ** or _ is written beside a space on its inside, where it couldn't open or
//     close: the space leaves that mark instead (a bold or italic space looks the
//     same). Where they're written depends on how marks overlap, so this asks the
//     writer (walk).
func canon(d doc) doc {
	n := len(d.chars)
	for i, r := range d.chars {
		if r == '\n' {
			d.marks[i].c = false
		}
	}
	for changed := true; changed; {
		changed = false
		for s := 0; s < n; {
			if !d.marks[s].i {
				s++
				continue
			}
			e := s
			for e < n && d.marks[e].i {
				e++
			}
			if (s > 0 && word(d.chars[s-1])) || (e < n && word(d.chars[e])) {
				for k := s; k < e; k++ {
					d.marks[k].i = false
				}
				changed = true
			}
			s = e
		}
		unset := func(k byte, at int) {
			if (k == 'b' || k == 'i') && space(d.chars[at]) {
				if k == 'b' {
					d.marks[at].b = false
				} else {
					d.marks[at].i = false
				}
				changed = true
			}
		}
		walk(d, func(k byte, _ mark, at int) { unset(k, at) }, func(k byte, _ mark, at int) { unset(k, at-1) }, func(run) {})
	}
	return d
}

// A run is characters with the same marks.
type run struct {
	text []rune
	mark mark
}

func runs(d doc) []run {
	var out []run
	for i, r := range d.chars {
		if len(out) > 0 && out[len(out)-1].mark == d.marks[i] {
			out[len(out)-1].text = append(out[len(out)-1].text, r)
			continue
		}
		out = append(out, run{[]rune{r}, d.marks[i]})
	}
	return out
}

// walk visits d's runs, opening and closing marks around them as a stack:
// links outermost, then bold, then italics, then code, so the output nests. at is
// the index of the character after the mark opens or closes.
func walk(d doc, open, close func(kind byte, m mark, at int), text func(run)) {
	type frame struct {
		kind byte
		mark mark
	}
	var stack []frame
	has := func(k byte, m mark, top mark) bool {
		switch k {
		case 'L':
			return m.link != "" && m.link == top.link
		case 'b':
			return m.b
		case 'i':
			return m.i
		}
		return m.c
	}
	opened := func(k byte) bool { return slices.ContainsFunc(stack, func(f frame) bool { return f.kind == k }) }
	at := 0
	pop := func(to int) {
		for to >= 0 && len(stack) > to {
			f := stack[len(stack)-1]
			stack = stack[:len(stack)-1]
			close(f.kind, f.mark, at)
		}
	}
	for _, r := range runs(d) {
		j := slices.IndexFunc(stack, func(f frame) bool { return !has(f.kind, r.mark, f.mark) })
		// Code holds nothing, so it closes before another mark opens.
		if c := slices.IndexFunc(stack, func(f frame) bool { return f.kind == 'c' }); c >= 0 && (j < 0 || c < j) &&
			slices.ContainsFunc([]byte("Lbi"), func(k byte) bool { return has(k, r.mark, r.mark) && !opened(k) }) {
			j = c
		}
		pop(j)
		for _, k := range []byte("Lbic") {
			if has(k, r.mark, r.mark) && !opened(k) {
				stack = append(stack, frame{k, r.mark})
				open(k, r.mark, at)
			}
		}
		text(r)
		at += len(r.text)
	}
	pop(0)
}

var delims = map[byte]string{'b': "**", 'i': "_", 'c': "`"}

func format(d doc) string {
	var b strings.Builder
	walk(d, func(k byte, _ mark, _ int) {
		if k == 'L' {
			b.WriteByte('[')
		} else {
			b.WriteString(delims[k])
		}
	}, func(k byte, m mark, _ int) {
		if k == 'L' {
			b.WriteString("](" + escapeURL(m.link) + ")")
		} else {
			b.WriteString(delims[k])
		}
	}, func(r run) {
		for i, c := range r.text {
			last := i == len(r.text)-1
			// A backslash needs escaping only where it would escape what follows.
			slash := c == '\\' && (last || escapable(r.text[i+1]))
			switch {
			case r.mark.c && (c == '`' || (slash && (last || r.text[i+1] == '`' || r.text[i+1] == '\\'))):
				b.WriteByte('\\')
			case r.mark.c, c == '\\' && !slash:
			case c == '_' && i > 0 && !last && word(r.text[i-1]) && word(r.text[i+1]):
			case escapable(c):
				b.WriteByte('\\')
			}
			b.WriteRune(c)
		}
	})
	return b.String()
}

// escapeURL keeps an address on one token: no spaces or parentheses.
func escapeURL(u string) string {
	var b strings.Builder
	for _, r := range u {
		if r == '(' || r == ')' || space(r) {
			for _, c := range []byte(string(r)) {
				fmt.Fprintf(&b, "%%%02X", c)
			}
			continue
		}
		b.WriteRune(r)
	}
	return b.String()
}

// ---- HTML ----

var tags = map[byte]string{'b': "strong", 'i': "em", 'c': "code"}

func html(d doc) string {
	var b strings.Builder
	walk(d, func(k byte, m mark, _ int) {
		if k == 'L' {
			b.WriteString(`<a href="` + escape(m.link) + `" rel="noopener nofollow" target="_blank">`)
		} else {
			b.WriteString("<" + tags[k] + ">")
		}
	}, func(k byte, _ mark, _ int) {
		if k == 'L' {
			b.WriteString("</a>")
		} else {
			b.WriteString("</" + tags[k] + ">")
		}
	}, func(r run) {
		if r.mark.link != "" || r.mark.c {
			b.WriteString(lines(r.text))
			return
		}
		b.WriteString(autolink(r.text))
	})
	return b.String()
}

// autolink links bare http(s) addresses, leaving off trailing punctuation and a
// closing parenthesis it didn't open.
func autolink(rs []rune) string {
	var b strings.Builder
	from := 0
	for i := 0; i < len(rs); i++ {
		rest := string(rs[i:min(i+8, len(rs))])
		if !strings.HasPrefix(rest, "https://") && !strings.HasPrefix(rest, "http://") {
			continue
		}
		end := i
		for end < len(rs) && !space(rs[end]) && rs[end] != '<' && rs[end] != '>' {
			end++
		}
		for end > i {
			c := rs[end-1]
			url := string(rs[i:end])
			if strings.ContainsRune(".,:;!?'\"]}", c) || (c == ')' && strings.Count(url, "(") < strings.Count(url, ")")) {
				end--
				continue
			}
			break
		}
		if end-i <= len(rest[:strings.Index(rest, "//")+2]) { // nothing after the scheme
			continue
		}
		url := string(rs[i:end])
		b.WriteString(lines(rs[from:i]))
		b.WriteString(`<a href="` + escape(url) + `" rel="noopener nofollow" target="_blank" data-auto>` + escape(url) + "</a>")
		from, i = end, end-1
	}
	b.WriteString(lines(rs[from:]))
	return b.String()
}

func lines(rs []rune) string { return strings.ReplaceAll(escape(string(rs)), "\n", "<br>") }

var escaper = strings.NewReplacer("&", "&amp;", "<", "&lt;", ">", "&gt;", `"`, "&#34;", "'", "&#39;")

func escape(s string) string { return escaper.Replace(s) }

// ---- Characters ----

// linkable reports whether u may be a link's address.
func linkable(u string) bool {
	scheme, _, ok := strings.Cut(u, ":")
	return ok && slices.Contains([]string{"http", "https", "mailto", "tel"}, strings.ToLower(scheme))
}

// space is unicode.IsSpace, spelt out so the browser's copy matches it.
func space(r rune) bool {
	switch {
	case r >= '\t' && r <= '\r', r == ' ', r == 0x85, r == 0xA0, r == 0x1680,
		r >= 0x2000 && r <= 0x200A, r == 0x2028, r == 0x2029, r == 0x202F, r == 0x205F, r == 0x3000:
		return true
	}
	return false
}

func word(r rune) bool { return unicode.IsLetter(r) || unicode.IsNumber(r) }
