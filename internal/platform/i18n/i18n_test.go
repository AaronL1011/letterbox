package i18n_test

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"testing/fstest"

	"github.com/aaronl1011/letterbox/internal/platform/i18n"
)

func files(m map[string]string) fstest.MapFS {
	fs := fstest.MapFS{}
	for name, body := range m {
		fs["messages/"+name] = &fstest.MapFile{Data: []byte(body)}
	}
	return fs
}

func bundle(t *testing.T) *i18n.Bundle {
	t.Helper()
	b := i18n.NewBundle()
	err := b.Add("notes", files(map[string]string{
		"en.json": `{"left": {"=0": "Nothing left", "one": "{count} note left", "other": "{count} notes left"},
		             "renamed": "{who} renamed it to “{title}”", "only_en": "English only"}`,
		"de.json": `{"left": {"one": "{count} Notiz übrig", "other": "{count} Notizen übrig"}, "renamed": "{who} hat sie in „{title}“ umbenannt"}`,
		"pl.json": `{"left": {"one": "{count} notatka", "few": "{count} notatki", "many": "{count} notatek", "other": "{count} notatki"}}`,
	}), "messages")
	if err != nil {
		t.Fatal(err)
	}
	return b
}

func TestTextPluralsAndFallback(t *testing.T) {
	b := bundle(t)
	left := func(n int) i18n.Msg { return i18n.Msg{Key: "notes.left", Args: []any{"count", n}} }
	for _, c := range []struct {
		locale string
		m      i18n.Msg
		want   string
	}{
		{"en", left(0), "Nothing left"}, // an exact form wins
		{"en", left(1), "1 note left"},
		{"en", left(3), "3 notes left"},
		{"de", left(0), "0 Notizen übrig"}, // no =0 in German: its plural rule
		{"de", left(1), "1 Notiz übrig"},
		{"pl", left(3), "3 notatki"}, // Polish: few
		{"pl", left(5), "5 notatek"}, // many
		{"de", i18n.Msg{Key: "notes.renamed", Args: []any{"who", "Ada", "title", "Milch"}}, "Ada hat sie in „Milch“ umbenannt"},
		{"de", i18n.Msg{Key: "notes.only_en"}, "English only"}, // untranslated: the source text
		{"de", i18n.Msg{Key: "notes.nope"}, "notes.nope"},
	} {
		if got := b.Locale(c.locale).Text(c.m); got != c.want {
			t.Errorf("%s %v = %q, want %q", c.locale, c.m, got, c.want)
		}
	}
}

func TestBadMessagesAreRefused(t *testing.T) {
	for name, fs := range map[string]map[string]string{
		"no source":          {"de.json": `{"a": "x"}`},
		"unknown key":        {"en.json": `{"a": "x"}`, "de.json": `{"b": "y"}`},
		"unknown argument":   {"en.json": `{"a": "hi {name}"}`, "de.json": `{"a": "hallo {wer}"}`},
		"plural mismatch":    {"en.json": `{"a": {"one": "x", "other": "y"}}`, "de.json": `{"a": "z"}`},
		"plural sans other":  {"en.json": `{"a": {"one": "x"}}`},
		"bad form":           {"en.json": `{"a": {"some": "x", "other": "y"}}`},
		"bad locale name":    {"en.json": `{}`, "german.json": `{}`},
		"not a message":      {"en.json": `{"a": 3}`},
		"non-canonical name": {"en.json": `{}`, "pt_BR.json": `{}`},
	} {
		if err := i18n.NewBundle().Add("x", files(fs), "messages"); err == nil {
			t.Errorf("%s: accepted", name)
		}
	}
}

func TestNegotiation(t *testing.T) {
	b := bundle(t)
	for _, c := range []struct{ cookie, accept, want string }{
		{"", "de-AT,de;q=0.9,en;q=0.8", "de"}, // a regional variant matches its language
		{"", "fr-FR,fr;q=0.9", "en"},          // nothing covered: the source
		{"pl", "de", "pl"},                    // a choice beats the browser
		{"xx-bogus", "de", "de"},
		{"", "", "en"},
	} {
		r := httptest.NewRequest(http.MethodGet, "/", nil)
		if c.accept != "" {
			r.Header.Set("Accept-Language", c.accept)
		}
		if c.cookie != "" {
			r.Header.Set("Cookie", i18n.Cookie+"="+c.cookie)
		}
		if got := b.Negotiate(r).String(); got != c.want {
			t.Errorf("cookie %q accept %q: %s, want %s", c.cookie, c.accept, got, c.want)
		}
	}
	if d := i18n.NewBundle().Match("ar").Dir(); d != "ltr" { // ar isn't covered: the source
		t.Errorf("dir = %s", d)
	}
}

func TestRenderEscapesAndClientIsScriptSafe(t *testing.T) {
	b := i18n.NewBundle()
	if err := b.Add("web", files(map[string]string{"en.json": `{"x": "</script><b>{n}</b>"}`}), "messages"); err != nil {
		t.Fatal(err)
	}
	ctx := i18n.With(context.Background(), b.Locale("en"))
	var sb strings.Builder
	_ = i18n.Msg{Key: "web.x", Args: []any{"n", "<i>"}}.Render(ctx, &sb)
	if strings.Contains(sb.String(), "<") {
		t.Errorf("render = %s", sb.String())
	}
	if c := string(b.Locale("en").Client()); strings.Contains(c, "</") || !strings.Contains(c, `"x"`) {
		t.Errorf("client = %s", c)
	}
}

func TestOverridesReplaceWording(t *testing.T) {
	b := bundle(t)
	err := b.Override(files(map[string]string{
		"en.json": `{"notes.renamed": "{who} called it “{title}”", "notes.left": {"one": "{count} thing", "other": "{count} things"}}`,
	}), "messages")
	if err != nil {
		t.Fatal(err)
	}
	renamed := i18n.Msg{Key: "notes.renamed", Args: []any{"who", "Sam", "title", "Milk"}}
	if got := b.Locale("en").Text(renamed); got != "Sam called it “Milk”" {
		t.Errorf("en: %q", got)
	}
	if got := b.Locale("en").Text(i18n.Msg{Key: "notes.left", Args: []any{"count", 2}}); got != "2 things" {
		t.Errorf("plural: %q", got)
	}
	// A locale's own translation stays: override each locale you ship.
	if got := b.Locale("de").Text(renamed); got != "Sam hat sie in „Milk“ umbenannt" {
		t.Errorf("de: %q", got)
	}
	for name, f := range map[string]string{
		"unknown key":      `{"notes.gone": "x"}`,
		"unknown argument": `{"notes.renamed": "{whom}"}`,
		"plural mismatch":  `{"notes.left": "x"}`,
	} {
		if err := bundle(t).Override(files(map[string]string{"en.json": f}), "messages"); err == nil {
			t.Errorf("%s: accepted", name)
		}
	}
}
