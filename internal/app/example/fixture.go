package example

import "github.com/aaronl1011/letterbox/internal/platform/kernel"

// With returns mods with the example added if it isn't among them. The platform's
// own tests (internal/app, e2e/) run against the example, so an app can take it out
// of internal/app/app.go, and stop serving it, while keeping it as their fixture.
func With(mods []kernel.Module) []kernel.Module {
	for _, m := range mods {
		if m.Name() == "example" {
			return mods
		}
	}
	return append(mods, Module())
}
