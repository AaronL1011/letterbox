package ui

import (
	"context"
	"encoding/json"
	"io"
	"slices"

	"github.com/a-h/templ"
)

// Brand is the app's name and look, as far as the platform needs it: the shell,
// page titles, theme-color, the web app manifest, emails and passkey prompts
// all read it. An app sets it once, in internal/app/app.go (kernel.Brand).
type Brand struct {
	Name        string // "Acme": the shell, titles, emails, passkey prompts
	ShortName   string // under the home-screen icon (default Name)
	Description string // page and installation dialog
	Categories  []string
	Shortcuts   []Shortcut
	Screenshots []Screenshot
	// Mark is drawn before the name in the default shell (default: root/icon.svg).
	Mark   templ.Component
	Colors BrandColors
	Email  BrandEmail // how emails look (Email)
}

// Shortcut is an action in the installed app's launcher menu.
type Shortcut struct {
	Name  string         `json:"name"`
	URL   string         `json:"url"`
	Icons []ManifestIcon `json:"icons,omitempty"`
}

// ManifestIcon is artwork for an installed app or a launcher shortcut.
type ManifestIcon struct {
	Src     string `json:"src"`
	Sizes   string `json:"sizes"`
	Type    string `json:"type"`
	Purpose string `json:"purpose,omitempty"`
}

// Screenshot is a public preview for the browser's install dialog.
type Screenshot struct {
	Src        string `json:"src"`
	Sizes      string `json:"sizes"`
	Type       string `json:"type"`
	FormFactor string `json:"form_factor"`
	Label      string `json:"label"`
}

// BrandEmail is how the app's emails look: CSS colours and font stacks, inline in
// each message. Mail clients don't load web fonts reliably, so name ones people
// have (Georgia, system-ui).
type BrandEmail struct {
	Background, Text, Muted string // the page, its text, and small print
	Accent                  string // the app's name at the top
	Button, ButtonText      string // the action
	Heading, Body           string // font stacks
}

// BrandColors are the browser chrome's colours: theme-color in each scheme, and
// the manifest's. A manifest has one theme and one background colour, read at
// install, and Android paints an installed app's navigation bar and splash screen
// with them in both schemes; so the manifest is served in the scheme the browser
// reports (SchemeHint), Light when it reports none.
type BrandColors struct {
	Light, Dark string // theme-color per prefers-color-scheme, e.g. "#f7f7f8"
}

// DefaultBrand is the template's own.
var DefaultBrand = Brand{
	Name: "bootstrap", Colors: BrandColors{Light: "#f7f7f8", Dark: "#111114"},
	Email: BrandEmail{
		Background: "#ffffff", Text: "#111114", Muted: "#66666f", Accent: "#111114",
		Button: "#4f46e5", ButtonText: "#ffffff",
		Heading: "system-ui, -apple-system, 'Segoe UI', sans-serif", Body: "system-ui, -apple-system, 'Segoe UI', sans-serif",
	},
}

// BrandFrom returns the request's brand (DefaultBrand's values where it's unset).
func BrandFrom(ctx context.Context) Brand { return EnvFrom(ctx).Brand.withDefaults() }

// BrandOf is b with DefaultBrand's values where it's unset.
func BrandOf(b Brand) Brand { return b.withDefaults() }

func (b Brand) withDefaults() Brand {
	if b.Name == "" {
		b.Name = DefaultBrand.Name
	}
	if b.ShortName == "" {
		b.ShortName = b.Name
	}
	if b.Colors.Light == "" {
		b.Colors.Light = DefaultBrand.Colors.Light
	}
	if b.Colors.Dark == "" {
		b.Colors.Dark = DefaultBrand.Colors.Dark
	}
	d, e := DefaultBrand.Email, &b.Email
	for _, f := range []struct {
		v *string
		d string
	}{
		{&e.Background, d.Background}, {&e.Text, d.Text}, {&e.Muted, d.Muted}, {&e.Accent, d.Accent},
		{&e.Button, d.Button}, {&e.ButtonText, d.ButtonText}, {&e.Heading, d.Heading}, {&e.Body, d.Body},
	} {
		if *f.v == "" {
			*f.v = f.d
		}
	}
	return b
}

// ManifestPath is where the web app manifest is served, built from the brand.
const ManifestPath = "/app.webmanifest"

// SchemeHint is the client hint that carries the browser's colour scheme ("light"
// or "dark"). Pages ask for it (Accept-CH), so the browser sends it when it
// fetches the manifest to install the app.
const SchemeHint = "Sec-CH-Prefers-Color-Scheme"

// Manifest is the web app manifest for b, in its dark colours when dark. Icons are
// the root files the app ships (root/icon.svg, and PNGs beside it when it has
// them: has reports which).
func Manifest(b Brand, has func(name string) bool, dark bool) []byte {
	b = b.withDefaults()
	var icons []ManifestIcon
	for _, s := range []string{"192", "512"} {
		if has("root/icon-" + s + ".png") {
			icons = append(icons, ManifestIcon{Src: "/icon-" + s + ".png", Sizes: s + "x" + s, Type: "image/png", Purpose: "any"})
		}
	}
	// Prefer square, static artwork over the header SVG, which may be animated.
	if len(icons) == 0 {
		icons = append(icons, ManifestIcon{Src: "/icon.svg", Sizes: "any", Type: "image/svg+xml", Purpose: "any"})
	}
	if has("root/icon-maskable.png") {
		icons = append(icons, ManifestIcon{Src: "/icon-maskable.png", Sizes: "512x512", Type: "image/png", Purpose: "maskable"})
	}
	color := b.Colors.Light
	if dark {
		color = b.Colors.Dark
	}
	manifest := map[string]any{
		"id": "/", "name": b.Name, "short_name": b.ShortName,
		"start_url": "/", "scope": "/", "display": "standalone",
		"background_color": color, "theme_color": color, "icons": icons,
	}
	if b.Description != "" {
		manifest["description"] = b.Description
	}
	if len(b.Categories) > 0 {
		manifest["categories"] = b.Categories
	}
	if len(b.Shortcuts) > 0 {
		manifest["shortcuts"] = b.Shortcuts
	}
	var previews []Screenshot
	for _, shot := range b.Screenshots {
		if has("root" + shot.Src) {
			previews = append(previews, shot)
		}
	}
	if len(previews) > 0 {
		manifest["screenshots"] = previews
	}
	out, _ := json.MarshalIndent(manifest, "", "  ")
	return out
}

// Layout is a page frame: it renders its children (templ.GetChildren) inside
// ui.Page. Env.Shell is the app's; Shell renders through it.
type Layout func(title string) templ.Component

// Shell frames a page in the app's shell (Env.Shell), or DefaultShell when the
// app has none. Every page, the template's included, renders through it, so an
// app that replaces the shell restyles sign-in, settings and error pages too.
func Shell(title string) templ.Component {
	return templ.ComponentFunc(func(ctx context.Context, w io.Writer) error {
		if s := EnvFrom(ctx).Shell; s != nil {
			return s(title).Render(ctx, w)
		}
		return DefaultShell(title).Render(ctx, w)
	})
}

// HeaderItems are what modules add to the shell header, in order, less any named
// in skip (an app's shell that places those itself, with HeaderItem).
func HeaderItems(ctx context.Context, skip ...string) []templ.Component {
	var out []templ.Component
	for _, c := range EnvFrom(ctx).Header {
		if n, ok := c.(named); ok && slices.Contains(skip, n.name) {
			continue
		}
		out = append(out, c)
	}
	return out
}

// HeaderItem is the header item added under name (Named), or nil. The
// batteries name theirs: "tenant" (the switcher) and "account" (who's signed
// in, and signing out).
func HeaderItem(ctx context.Context, name string) templ.Component {
	for _, c := range EnvFrom(ctx).Header {
		if n, ok := c.(named); ok && n.name == name {
			return n
		}
	}
	return nil
}

// Named names a header item (k.AddHeader(50, ui.Named("tenant", c))), so an
// app's shell can put it somewhere of its own.
func Named(name string, c templ.Component) templ.Component { return named{name, c} }

type named struct {
	name string
	templ.Component
}

// pageTitle is a page's <title>: "Settings · Acme", or just the app's name.
func pageTitle(ctx context.Context, title string) string {
	name := BrandFrom(ctx).Name
	if title == "" || title == name {
		return name
	}
	return title + " · " + name
}
