// Package app is the composition root: the list of modules Letterbox is made of.
// cmd/app runs it, and tests boot the same list.
package app

import (
	"embed"

	"github.com/aaronl1011/letterbox/internal/mail/webmail"
	"github.com/aaronl1011/letterbox/internal/modules/auth"
	"github.com/aaronl1011/letterbox/internal/modules/email"
	"github.com/aaronl1011/letterbox/internal/modules/ratelimit"
	"github.com/aaronl1011/letterbox/internal/modules/telemetry"
	"github.com/aaronl1011/letterbox/internal/modules/uploads"
	"github.com/aaronl1011/letterbox/internal/platform/kernel"
	"github.com/aaronl1011/letterbox/internal/ui"
)

// overrides/<locale>.json rewords platform messages for Letterbox.
//
//go:embed overrides/*.json
var overrides embed.FS

// Brand is Letterbox's visual identity for titles, manifest, auth emails, and passkey prompts.
var Brand = ui.Brand{
	Name:        "letterbox",
	ShortName:   "letterbox",
	Description: "Read and send mail across your accounts and aliases, with separate views for work, personal mail, and messages to read later.",
	Categories:  []string{"productivity"},
	Shortcuts: []ui.Shortcut{{
		Name: "Write a message", URL: "/compose",
		Icons: []ui.ManifestIcon{{Src: "/compose.png", Sizes: "96x96", Type: "image/png"}},
	}},
	Screenshots: []ui.Screenshot{
		{Src: "/screenshots/inbox-wide.png", Sizes: "1280x886", Type: "image/png", FormFactor: "wide", Label: "Inbox and message reader side by side"},
		{Src: "/screenshots/inbox-narrow.png", Sizes: "780x1740", Type: "image/png", FormFactor: "narrow", Label: "Recent mail in the mobile inbox"},
	},
	Colors: ui.BrandColors{Light: "#fffefa", Dark: "#222420"},
	Email: ui.BrandEmail{
		Background: "#fefdf8",
		Text:       "#24291d",
		Muted:      "#6f7568",
		Accent:     "#9e402b",
		Button:     "#24291d",
		ButtonText: "#ffffff",
		Heading:    `-apple-system, BlinkMacSystemFont, "Segoe UI", Roboto, sans-serif`,
		Body:       `-apple-system, BlinkMacSystemFont, "Segoe UI", Roboto, sans-serif`,
	},
}

// Modules returns Letterbox's modules.
func Modules() []kernel.Module {
	return []kernel.Module{
		kernel.Brand(Brand),
		kernel.Messages(overrides, "overrides"),

		// Platform batteries kept for v1.
		telemetry.Module(),
		email.Module(),     // transactional auth emails (magic links) only; not webmail sync
		ratelimit.Module(), // per-IP and per-action limits
		auth.Module(),      // single-owner passkeys + magic links
		uploads.Module(),   // blob store wiring

		// Letterbox webmail.
		webmail.Module(),

		// make new adds modules here
	}
}
