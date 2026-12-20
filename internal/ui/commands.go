package ui

import (
	"context"

	"github.com/aaronl1011/letterbox/internal/platform/identity"
)

// Command is an entry in the command palette.
type Command struct {
	// Label and Group are message keys (msg.X().Key), so apps can reword and
	// translate them, or plain text.
	Label    string
	Href     string
	Group    string // shown beside the label, e.g. "Go to" or "Notes"
	Keywords string // extra words that match, e.g. "settings members"
	// If, when set, decides whether the viewer is offered the command.
	If func(identity.Principal) bool
}

// Search finds commands for a query typed into the palette (at least two
// characters). It runs as the request's principal, so it must scope its results
// (e.g. to the tenant).
type Search func(ctx context.Context, q string) ([]Command, error)

func visibleCommands(ctx context.Context) []Command {
	p, _ := identity.From(ctx)
	var out []Command
	for _, c := range EnvFrom(ctx).Commands {
		if c.If == nil || c.If(p) {
			out = append(out, c)
		}
	}
	return out
}
