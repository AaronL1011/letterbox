package kernel_test

import (
	"context"
	"errors"
	"io"
	"net/http"
	"slices"
	"strings"
	"testing"
	"testing/fstest"

	"github.com/a-h/templ"

	"github.com/aaronl1011/letterbox/internal/platform/config"
	"github.com/aaronl1011/letterbox/internal/platform/httpx"
	"github.com/aaronl1011/letterbox/internal/platform/kernel"
	"github.com/aaronl1011/letterbox/internal/platform/kerneltest"
	"github.com/aaronl1011/letterbox/internal/ui"
)

// acmeShell is an app's own frame: it renders its children inside ui.Page.
func acmeShell(title string) templ.Component {
	return templ.ComponentFunc(func(ctx context.Context, w io.Writer) error {
		children := templ.GetChildren(ctx)
		frame := templ.ComponentFunc(func(ctx context.Context, w io.Writer) error {
			if ui.HeaderItem(ctx, "acme") == nil || len(ui.HeaderItems(ctx, "acme")) != 0 {
				return errors.New("the named header item isn't found by name, or isn't skipped")
			}
			_, _ = io.WriteString(w, `<div id="acme-shell">`)
			if err := children.Render(ctx, w); err != nil {
				return err
			}
			_, err := io.WriteString(w, `</div>`)
			return err
		})
		return ui.Page(title).Render(templ.WithChildren(ctx, frame), w)
	})
}

var hello = kernel.ModuleFunc{ID: "hello", Fn: func(k *kernel.Kernel) error {
	k.AddHeader(1, ui.Named("acme", templ.Raw("<b>acme</b>")))
	k.HandleFunc("GET /hello", func(w http.ResponseWriter, r *http.Request) {
		page := templ.WithChildren(r.Context(), templ.Raw("<p>hi</p>"))
		httpx.Render(w, r.WithContext(page), http.StatusOK, ui.Shell("Hello"))
	})
	return nil
}}

// An app's look comes in through its module list: the brand names every page and
// the manifest, its shell frames every page, and its messages reword the platform's.
func TestAnAppsLookReplacesTheTemplates(t *testing.T) {
	brand := ui.Brand{Name: "Acme", Colors: ui.BrandColors{Light: "#fafaf7", Dark: "#1b1a17"}}
	words := fstest.MapFS{"over/en.json": {Data: []byte(`{"ui.offline.heading": "No signal."}`)}}
	h := kerneltest.Start(t, hello, kernel.Shell(acmeShell), kernel.Messages(words, "over"), kernel.Brand(brand))

	code, body := h.Page(t, "/hello")
	for _, want := range []string{`<title>Hello · Acme</title>`, `content="#fafaf7"`, `content="#1b1a17"`, `<div id="acme-shell"><p>hi</p></div>`, `href="/app.webmanifest"`} {
		if code != http.StatusOK || !strings.Contains(body, want) {
			t.Errorf("/hello: %d, missing %s", code, want)
		}
	}
	if _, body := h.Page(t, kernel.OfflinePath); !strings.Contains(body, "No signal.") {
		t.Error("the offline page kept the template's wording")
	}
	_, manifest := h.Page(t, ui.ManifestPath)
	for _, want := range []string{`"name": "Acme"`, `"theme_color": "#fafaf7"`, `"icons": [`, `"purpose": "any"`} {
		if !strings.Contains(manifest, want) {
			t.Errorf("manifest: missing %s in %s", want, manifest)
		}
	}
}

// A manifest's colours are read at install and Android paints an installed app's
// navigation bar and splash screen with them in both schemes, so the manifest is
// served in the scheme the browser reports, and in Light when it reports none.
func TestTheManifestIsInTheBrowsersColourScheme(t *testing.T) {
	brand := ui.Brand{Name: "Acme", Colors: ui.BrandColors{Light: "#fafaf7", Dark: "#1b1a17"}}
	h := kerneltest.Start(t, hello, kernel.Brand(brand))
	if res := h.Client().Get(t, "/hello"); res.Header.Get("Accept-CH") != ui.SchemeHint {
		t.Errorf("a page doesn't ask for the scheme: Accept-CH %q", res.Header.Get("Accept-CH"))
	}
	for scheme, want := range map[string]string{"": "#fafaf7", "light": "#fafaf7", "dark": "#1b1a17"} {
		res := h.Client().Get(t, ui.ManifestPath, ui.SchemeHint, scheme)
		b, _ := io.ReadAll(res.Body)
		_ = res.Body.Close()
		body := string(b)
		if !strings.Contains(body, `"theme_color": "`+want+`"`) || !strings.Contains(body, `"background_color": "`+want+`"`) {
			t.Errorf("scheme %q: want %s in %s", scheme, want, body)
		}
		if !slices.Contains(res.Header.Values("Vary"), ui.SchemeHint) {
			t.Errorf("scheme %q: Vary %v", scheme, res.Header.Values("Vary"))
		}
	}
}

// An override of a message that doesn't exist (renamed in a template upgrade)
// fails at boot, not silently in a corner of the app.
func TestAnOverrideOfAMissingMessageFailsAtBoot(t *testing.T) {
	cfg, _ := config.LoadFrom(func(string) string { return "" })
	cfg.Env, cfg.DataDir = config.Test, t.TempDir()
	words := fstest.MapFS{"over/en.json": {Data: []byte(`{"ui.no_such_message": "x"}`)}}
	if _, err := kernel.New(cfg, kernel.Messages(words, "over")); err == nil || !strings.Contains(err.Error(), "ui.no_such_message") {
		t.Fatalf("booted: %v", err)
	}
}
