package kernel

import (
	"io/fs"
	"net/http"

	"github.com/aaronl1011/letterbox/internal/platform/i18n"
	"github.com/aaronl1011/letterbox/internal/ui"
)

// An app's own look comes in through three lines in internal/app/app.go, each a
// module like any other (docs/guides/new-app.md, "Make it yours"):
//
//	kernel.Brand(ui.Brand{Name: "Acme", Colors: ui.BrandColors{Light: "#fff", Dark: "#000"}}),
//	kernel.Shell(shell.Layout), // the app's page frame, used by every page
//	kernel.Messages(overrides, "overrides"), // the app's wording for platform messages
//
// Its styles need no line: web/theme/tokens.css and web/theme/app.css are layers
// of web/styles/app.css (decision 0038).

// brandModule sets k.Brand before any module registers, wherever it is in the
// list, so batteries can read the name at registration (passkey prompts).
type brandModule struct{ b ui.Brand }

// Brand sets the app's name and colours (ui.Brand).
func Brand(b ui.Brand) Module { return brandModule{b} }

func (brandModule) Name() string           { return "brand" }
func (brandModule) Register(*Kernel) error { return nil } // applied by New, first

// Shell makes l the frame every page renders in (ui.Shell), the template's own
// pages included. l renders its children inside ui.Page.
func Shell(l ui.Layout) Module {
	return ModuleFunc{ID: "shell", Fn: func(k *Kernel) error {
		k.Shell = l
		return nil
	}}
}

// Messages overrides platform messages with the app's wording. dir of fsys holds
// <locale>.json files of fully named keys, as a module's messages are named in
// code ("tenancy.workspaces": "Households"). Each key must exist, with the same
// placeholders and plural forms, so a template upgrade that renames a key fails
// at boot rather than showing the old wording.
func Messages(fsys fs.FS, dir string) Module {
	return ModuleFunc{ID: "messages", Fn: func(*Kernel) error {
		return i18n.Default.Override(fsys, dir)
	}}
}

// serveManifest serves the web app manifest, built from the brand, in the
// colour scheme the browser reports.
func (k *Kernel) serveManifest(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Content-Type", "application/manifest+json")
	w.Header().Set("Cache-Control", "public, max-age=3600, must-revalidate")
	w.Header().Add("Vary", ui.SchemeHint)
	_, _ = w.Write(ui.Manifest(k.Brand, k.Assets.Has, r.Header.Get(ui.SchemeHint) == "dark"))
}
