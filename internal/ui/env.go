// Package ui holds shared templ components (page shell, primitives) and the request
// context they render with.
package ui

import (
	"context"
	"net/http"
	"net/url"

	"github.com/a-h/templ"

	"github.com/aaronl1011/letterbox/internal/platform/assets"
	"github.com/aaronl1011/letterbox/internal/platform/identity"
)

// Env is what every template may need from its surroundings.
type Env struct {
	Assets *assets.Assets
	Dev    bool
	// Brand is the app's name and colours; Shell its page frame (nil: DefaultShell).
	Brand Brand
	Shell Layout
	// Header holds items modules add to the shell header (account menu, tenant switcher).
	Header []templ.Component
	// SignIn is the sign-in page's path, or "" when the app has no sign-in.
	SignIn string
	// Commands are offered in the command palette; Search reports whether any
	// search provider is registered (see CommandPalette).
	Commands []Command
	Search   bool
	// Channels are subscribed by every page's stream, besides its own (Stream).
	Channels []string
}

type envKey struct{}

// WithEnv attaches Env to every request context.
func WithEnv(env Env) func(http.Handler) http.Handler {
	return func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			next.ServeHTTP(w, r.WithContext(ContextWithEnv(r.Context(), env)))
		})
	}
}

// ContextWithEnv returns ctx carrying env (for rendering outside a request, e.g. streams).
func ContextWithEnv(ctx context.Context, env Env) context.Context {
	return context.WithValue(ctx, envKey{}, env)
}

// EnvFrom returns the request's Env.
func EnvFrom(ctx context.Context) Env {
	env, _ := ctx.Value(envKey{}).(Env)
	return env
}

// Asset returns the content-hashed URL of a built asset, e.g. Asset(ctx, "app.css").
func Asset(ctx context.Context, name string) string {
	if a := EnvFrom(ctx).Assets; a != nil {
		return a.URL(name)
	}
	return assets.Prefix + name
}

// Preloads returns the URLs of the chunks a built script imports as it starts,
// for <link rel="modulepreload">.
func Preloads(ctx context.Context, name string) []string {
	if a := EnvFrom(ctx).Assets; a != nil {
		return a.Preloads(name)
	}
	return nil
}

// HasAsset reports whether a built asset exists (dev.js only exists in dev builds).
func HasAsset(ctx context.Context, name string) bool {
	a := EnvFrom(ctx).Assets
	return a != nil && a.Has(name)
}

// SignInURL returns the sign-in page that returns to next, or "" without sign-in.
func SignInURL(ctx context.Context, next string) string {
	p := EnvFrom(ctx).SignIn
	if p == "" {
		return ""
	}
	if next == "" || next == "/" {
		return p
	}
	return p + "?" + url.Values{"next": {next}}.Encode()
}

// IsDev reports whether templates should include development helpers.
func IsDev(ctx context.Context) bool { return EnvFrom(ctx).Dev }

type unscopedKey struct{}

// Unscoped marks a render as belonging to no one: a page cached for every visitor
// (OfflinePage). It gets no data-role or data-scope.
func Unscoped(ctx context.Context) context.Context {
	return context.WithValue(ctx, unscopedKey{}, true)
}

// bodyAttrs carries the principal to the client: data-role for role-dependent CSS
// (decision 0011), data-scope so offline state stays with the account and workspace it was
// made in.
func bodyAttrs(ctx context.Context) templ.Attributes {
	if ctx.Value(unscopedKey{}) != nil {
		return nil
	}
	p, _ := identity.From(ctx)
	return templ.Attributes{"data-role": string(p.Role), "data-scope": p.Scope()}
}
