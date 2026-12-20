// Package i18n translates the interface. Each package keeps its messages in
// messages/<locale>.json; the Source locale (en) defines the keys, and
// `make gen` turns it into typed Go (messages_gen.go: msg.NotesEmpty(),
// msg.NotesLeft(count)) and, for web/messages, TypeScript (web/gen/messages.ts).
// The generated file registers the package's messages, so deleting a package
// deletes its messages too.
//
//	{
//	  "notes.empty": "No notes yet.",
//	  "notes.left":  {"one": "{count} note left", "other": "{count} notes left"},
//	  "note.renamed": "{who} renamed it to “{title}”"
//	}
//
// A message is a string with {placeholders}, or an object of CLDR plural forms
// (zero one two few many other, and exact "=0", "=1"…) chosen by its count. In
// templ, a message renders itself (@msg.NotesEmpty()) or gives its text
// (placeholder={ i18n.T(ctx, msg.NewNote()) }).
//
// Requests are served in the best match for the lang cookie, then
// Accept-Language, among the locales the messages cover (Middleware). A key
// missing from a locale falls back to the source text.
package i18n

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"io/fs"
	"maps"
	"net/http"
	"path"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"

	"github.com/a-h/templ"
	"golang.org/x/text/feature/plural"
	"golang.org/x/text/language"
)

// Source is the locale whose messages define the keys (and the fallback).
const Source = "en"

// Cookie names the locale someone chose (SetHandler).
const Cookie = "lang"

// Msg is a message to show: its key and arguments (name, value pairs). Use the
// generated constructors rather than building one.
type Msg struct {
	Key  string
	Args []any
}

// Render writes the message, escaped, in the context's locale: a Msg is a templ
// component.
func (m Msg) Render(ctx context.Context, w io.Writer) error {
	_, err := io.WriteString(w, templ.EscapeString(T(ctx, m)))
	return err
}

// T is the message's text in the context's locale.
func T(ctx context.Context, m Msg) string { return From(ctx).Text(m) }

// message is one parsed message: plain text, or plural forms.
type message struct {
	text   string
	forms  map[string]string // plural category or "=N" → text
	params []string          // placeholders, in order of first use
}

func (m message) plural() bool { return m.forms != nil }

var placeholderRe = regexp.MustCompile(`\{([A-Za-z_][A-Za-z0-9_]*)\}`)

var categories = []string{"zero", "one", "two", "few", "many", "other"}

func parseMessage(raw json.RawMessage) (message, error) {
	var s string
	if err := json.Unmarshal(raw, &s); err == nil {
		return message{text: s, params: placeholders(s)}, nil
	}
	var forms map[string]string
	if err := json.Unmarshal(raw, &forms); err != nil {
		return message{}, fmt.Errorf("want a string or an object of plural forms")
	}
	if _, ok := forms["other"]; !ok {
		return message{}, fmt.Errorf(`plural forms need "other"`)
	}
	m := message{forms: forms, params: []string{"count"}}
	for _, k := range slices.Sorted(maps.Keys(forms)) {
		if _, err := strconv.Atoi(strings.TrimPrefix(k, "=")); !slices.Contains(categories, k) && (k[0] != '=' || err != nil) {
			return message{}, fmt.Errorf("plural form %q: want one of %v or =N", k, categories)
		}
		for _, p := range placeholders(forms[k]) {
			if !slices.Contains(m.params, p) {
				m.params = append(m.params, p)
			}
		}
	}
	return m, nil
}

func placeholders(s string) []string {
	var out []string
	for _, m := range placeholderRe.FindAllStringSubmatch(s, -1) {
		if !slices.Contains(out, m[1]) {
			out = append(out, m[1])
		}
	}
	return out
}

// Messages is one package's messages, parsed: locale → key → message.
type Messages struct {
	Namespace string
	Locales   map[string]map[string]message
}

// Keys lists the source keys, sorted.
func (m *Messages) Keys() []string { return slices.Sorted(maps.Keys(m.Locales[Source])) }

// Params lists a source message's placeholders (count first for a plural).
func (m *Messages) Params(key string) []string { return m.Locales[Source][key].params }

// Plural reports whether a source message has plural forms.
func (m *Messages) Plural(key string) bool { return m.Locales[Source][key].plural() }

// Text is a source message's text (its "other" form, for a plural).
func (m *Messages) Text(key string) string {
	msg := m.Locales[Source][key]
	if msg.plural() {
		return msg.forms["other"]
	}
	return msg.text
}

// Missing lists the source keys locale doesn't translate.
func (m *Messages) Missing(locale string) []string {
	var out []string
	for _, k := range m.Keys() {
		if _, ok := m.Locales[locale][k]; !ok {
			out = append(out, k)
		}
	}
	return out
}

// Parse reads a package's messages: every <locale>.json in dir of fsys. It
// checks them against the source locale: no keys it lacks, no placeholders it
// doesn't use, plural where it's plural.
func Parse(namespace string, fsys fs.FS, dir string) (*Messages, error) {
	files, err := fs.Glob(fsys, path.Join(dir, "*.json"))
	if err != nil {
		return nil, err
	}
	m := &Messages{Namespace: namespace, Locales: map[string]map[string]message{}}
	for _, f := range files {
		locale := strings.TrimSuffix(path.Base(f), ".json")
		tag, err := language.Parse(locale)
		if err != nil || tag.String() != locale {
			return nil, fmt.Errorf("i18n: %s: name it after a BCP 47 locale (en, de, pt-BR), got %q", f, locale)
		}
		b, err := fs.ReadFile(fsys, f)
		if err != nil {
			return nil, err
		}
		var raw map[string]json.RawMessage
		if err := json.Unmarshal(b, &raw); err != nil {
			return nil, fmt.Errorf("i18n: %s: %w", f, err)
		}
		msgs := map[string]message{}
		for k, v := range raw {
			msg, err := parseMessage(v)
			if err != nil {
				return nil, fmt.Errorf("i18n: %s: %q: %w", f, k, err)
			}
			msgs[k] = msg
		}
		m.Locales[locale] = msgs
	}
	src, ok := m.Locales[Source]
	if !ok {
		return nil, fmt.Errorf("i18n: %s: no %s.json (the source locale)", dir, Source)
	}
	for locale, msgs := range m.Locales {
		for k, msg := range msgs {
			s, ok := src[k]
			switch {
			case !ok:
				return nil, fmt.Errorf("i18n: %s/%s.json: %q isn't in %s.json", dir, locale, k, Source)
			case s.plural() != msg.plural():
				return nil, fmt.Errorf("i18n: %s/%s.json: %q: plural in one locale, not the other", dir, locale, k)
			}
			for _, p := range msg.params {
				if !slices.Contains(s.params, p) {
					return nil, fmt.Errorf("i18n: %s/%s.json: %q: {%s} isn't in the %s text", dir, locale, k, p, Source)
				}
			}
		}
	}
	return m, nil
}

// Bundle is every registered package's messages.
type Bundle struct {
	mu       sync.RWMutex
	msgs     map[string]map[string]message // locale → namespaced key → message
	matcher  language.Matcher
	tags     []language.Tag // Source first
	locales  map[string]*Locale
	clientNS string
}

// Default holds the messages generated code registers.
var Default = NewBundle()

// NewBundle returns an empty bundle.
func NewBundle() *Bundle {
	b := &Bundle{msgs: map[string]map[string]message{Source: {}}, clientNS: "web"}
	b.reindex()
	return b
}

// Register adds a package's messages to Default. Generated code calls it from
// init, and its files were checked when it was generated, so it panics on bad
// ones (an edit since: run make gen).
func Register(namespace string, fsys fs.FS, dir string) {
	if err := Default.Add(namespace, fsys, dir); err != nil {
		panic(err)
	}
}

// Add parses a package's messages into the bundle, under namespace.
func (b *Bundle) Add(namespace string, fsys fs.FS, dir string) error {
	m, err := Parse(namespace, fsys, dir)
	if err != nil {
		return err
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	for locale, msgs := range m.Locales {
		if b.msgs[locale] == nil {
			b.msgs[locale] = map[string]message{}
		}
		for k, msg := range msgs {
			b.msgs[locale][namespace+"."+k] = msg
		}
	}
	b.reindex()
	return nil
}

// Override replaces registered messages with an app's wording: <locale>.json
// files in dir of fsys whose keys are full names ("tenancy.workspaces"). Each
// must be a registered key, plural where it's plural, using only its
// placeholders. An override in a locale the bundle doesn't cover yet adds it.
func (b *Bundle) Override(fsys fs.FS, dir string) error {
	files, err := fs.Glob(fsys, path.Join(dir, "*.json"))
	if err != nil {
		return err
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	pending := map[string]map[string]message{}
	for _, f := range files {
		locale := strings.TrimSuffix(path.Base(f), ".json")
		if tag, err := language.Parse(locale); err != nil || tag.String() != locale {
			return fmt.Errorf("i18n: override %s: name it after a BCP 47 locale (en, de, pt-BR)", f)
		}
		raw := map[string]json.RawMessage{}
		data, err := fs.ReadFile(fsys, f)
		if err == nil {
			err = json.Unmarshal(data, &raw)
		}
		if err != nil {
			return fmt.Errorf("i18n: override %s: %w", f, err)
		}
		pending[locale] = map[string]message{}
		for k, v := range raw {
			msg, err := parseMessage(v)
			if err != nil {
				return fmt.Errorf("i18n: override %s: %q: %w", f, k, err)
			}
			src, ok := b.msgs[Source][k]
			switch {
			case !ok:
				return fmt.Errorf("i18n: override %s: %q isn't a message (renamed upstream?)", f, k)
			case src.plural() != msg.plural():
				return fmt.Errorf("i18n: override %s: %q: plural in one, not the other", f, k)
			}
			for _, p := range msg.params {
				if !slices.Contains(src.params, p) {
					return fmt.Errorf("i18n: override %s: %q: {%s} isn't one of its placeholders", f, k, p)
				}
			}
			pending[locale][k] = msg
		}
	}
	for locale, msgs := range pending {
		if b.msgs[locale] == nil {
			b.msgs[locale] = map[string]message{}
		}
		maps.Copy(b.msgs[locale], msgs)
	}
	b.reindex()
	return nil
}

func (b *Bundle) reindex() {
	b.tags = []language.Tag{language.MustParse(Source)}
	for _, l := range slices.Sorted(maps.Keys(b.msgs)) {
		if l != Source {
			b.tags = append(b.tags, language.MustParse(l))
		}
	}
	b.matcher = language.NewMatcher(b.tags)
	b.locales = map[string]*Locale{}
	for _, t := range b.tags {
		b.locales[t.String()] = &Locale{Tag: t, b: b}
	}
}

// Locales lists the locales any messages cover, the source first.
func (b *Bundle) Locales() []*Locale {
	b.mu.RLock()
	defer b.mu.RUnlock()
	out := make([]*Locale, len(b.tags))
	for i, t := range b.tags {
		out[i] = b.locales[t.String()]
	}
	return out
}

// Locale returns a covered locale by name (nil if it isn't one).
func (b *Bundle) Locale(name string) *Locale {
	b.mu.RLock()
	defer b.mu.RUnlock()
	return b.locales[name]
}

// Match picks the best covered locale for preferences, most preferred first
// (BCP 47 names or Accept-Language headers).
func (b *Bundle) Match(prefs ...string) *Locale {
	b.mu.RLock()
	defer b.mu.RUnlock()
	var want []language.Tag
	for _, p := range prefs {
		if tags, _, err := language.ParseAcceptLanguage(p); err == nil {
			want = append(want, tags...)
		}
	}
	_, i, conf := b.matcher.Match(want...)
	if conf == language.No {
		i = 0
	}
	return b.locales[b.tags[i].String()]
}

// Locale is a language the interface is served in.
type Locale struct {
	Tag language.Tag
	b   *Bundle

	client atomic.Pointer[[]byte]
}

// String is its BCP 47 name.
func (l *Locale) String() string { return l.Tag.String() }

// NameKey is the message that names each locale in itself ("Deutsch"), for
// language pickers. (x/text can name languages, but its tables cost 2.5 MB.)
const NameKey = "ui.language"

// Name is its name in itself, from its NameKey message (else its BCP 47 name).
func (l *Locale) Name() string {
	l.b.mu.RLock()
	defer l.b.mu.RUnlock()
	if m, ok := l.b.msgs[l.Tag.String()][NameKey]; ok && !m.plural() {
		return m.text
	}
	return l.Tag.String()
}

// Dir is the text direction: "rtl" or "ltr".
func (l *Locale) Dir() string {
	if s, conf := l.Tag.Script(); conf != language.No {
		switch s.String() {
		case "Arab", "Hebr", "Thaa", "Syrc", "Nkoo", "Adlm", "Rohg":
			return "rtl"
		}
	}
	return "ltr"
}

func (l *Locale) lookup(key string) (message, bool) {
	l.b.mu.RLock()
	defer l.b.mu.RUnlock()
	if m, ok := l.b.msgs[l.Tag.String()][key]; ok {
		return m, true
	}
	m, ok := l.b.msgs[Source][key]
	return m, ok
}

// Text renders m in this locale.
func (l *Locale) Text(m Msg) string {
	msg, ok := l.lookup(m.Key)
	if !ok {
		return m.Key
	}
	args := map[string]any{}
	for i := 0; i+1 < len(m.Args); i += 2 {
		if k, ok := m.Args[i].(string); ok {
			args[k] = m.Args[i+1]
		}
	}
	text := msg.text
	if msg.plural() {
		text = l.form(msg.forms, args["count"])
	}
	return fill(text, args)
}

// form picks a plural form for count.
func (l *Locale) form(forms map[string]string, count any) string {
	n, _ := count.(int)
	if s, ok := forms["="+strconv.Itoa(n)]; ok {
		return s
	}
	var cat string
	switch plural.Cardinal.MatchPlural(l.Tag, n, 0, 0, 0, 0) {
	case plural.Zero:
		cat = "zero"
	case plural.One:
		cat = "one"
	case plural.Two:
		cat = "two"
	case plural.Few:
		cat = "few"
	case plural.Many:
		cat = "many"
	}
	if s, ok := forms[cat]; ok {
		return s
	}
	return forms["other"]
}

func fill(text string, args map[string]any) string {
	if !strings.Contains(text, "{") {
		return text
	}
	return placeholderRe.ReplaceAllStringFunc(text, func(p string) string {
		if v, ok := args[p[1:len(p)-1]]; ok {
			return fmt.Sprint(v)
		}
		return p
	})
}

// Client is the JSON of the web package's messages in this locale (missing
// ones in the source text), for the browser's t() (web/lib/i18n.ts).
func (l *Locale) Client() []byte {
	if b := l.client.Load(); b != nil {
		return *b
	}
	l.b.mu.RLock()
	prefix := l.b.clientNS + "."
	out := map[string]any{}
	for _, locale := range []string{Source, l.Tag.String()} {
		for k, m := range l.b.msgs[locale] {
			if after, ok := strings.CutPrefix(k, prefix); ok {
				if m.plural() {
					out[after] = m.forms
				} else {
					out[after] = m.text
				}
			}
		}
	}
	l.b.mu.RUnlock()
	b, _ := json.Marshal(out)
	b = []byte(strings.ReplaceAll(string(b), "</", `<\/`)) // safe inside <script>
	l.client.Store(&b)
	return b
}

type ctxKey struct{}

// With returns ctx serving locale l.
func With(ctx context.Context, l *Locale) context.Context { return context.WithValue(ctx, ctxKey{}, l) }

// From is the context's locale: the source locale if none was chosen.
func From(ctx context.Context) *Locale {
	if l, ok := ctx.Value(ctxKey{}).(*Locale); ok && l != nil {
		return l
	}
	return Default.Locales()[0]
}

// Negotiate picks a request's locale: the lang cookie, then Accept-Language.
func (b *Bundle) Negotiate(r *http.Request) *Locale {
	var prefs []string
	if c, err := r.Cookie(Cookie); err == nil {
		prefs = append(prefs, c.Value)
	}
	return b.Match(append(prefs, r.Header.Get("Accept-Language"))...)
}

// Middleware serves each request in its negotiated locale. With one locale it
// does nothing.
func (b *Bundle) Middleware(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if len(b.Locales()) > 1 {
			w.Header().Add("Vary", "Accept-Language")
			r = r.WithContext(With(r.Context(), b.Negotiate(r)))
		}
		next.ServeHTTP(w, r)
	})
}
