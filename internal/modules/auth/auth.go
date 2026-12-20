// Package auth is the sign-in battery: passkeys first, with a magic-link fallback
// that also verifies email addresses. Sessions live in NATS KV, so any node can
// serve any request and signing out takes effect everywhere at once.
//
// It plugs into the kernel's ports: Identify (who is asking), Users (who an actor
// is) and SignInPath. Users and passkeys are event-sourced like everything else, in
// the system tenant. It needs a Mailer (the email battery) to send magic links, and
// uses the kernel's Limiter (the ratelimit battery) to throttle them.
//
//	APP_NAME          shown in emails and passkey prompts (default: the app's kernel.Brand name)
//	APP_SESSION_TTL   idle session lifetime (default 720h; any use extends it)
//
// Remove it by deleting this folder and its line in internal/app/app.go. The app
// then falls back to one anonymous owner.
package auth

import (
	"context"
	"database/sql"
	"embed"
	"errors"
	"fmt"
	"io/fs"
	"net"
	"net/http"
	"time"

	"github.com/go-webauthn/webauthn/webauthn"

	"github.com/aaronl1011/letterbox/internal/modules/auth/store"
	"github.com/aaronl1011/letterbox/internal/platform/id"
	"github.com/aaronl1011/letterbox/internal/platform/identity"
	"github.com/aaronl1011/letterbox/internal/platform/kernel"
	"github.com/aaronl1011/letterbox/internal/platform/stream"
	"github.com/aaronl1011/letterbox/internal/ui"
)

//go:embed migrations/*.sql
var migrations embed.FS

// SignInPath is the sign-in page.
const SignInPath = "/login"

// Auth is the battery's state.
type Auth struct {
	k          *kernel.Kernel
	q          *store.Queries
	sessions   *sessions
	tokens     *tokens
	wa         *webauthn.WebAuthn
	appName    string
	ownerEmail string // optional LETTERBOX_OWNER_EMAIL single-owner lock
}

// Module installs sign-in.
func Module() kernel.Module {
	return kernel.ModuleFunc{ID: "auth", Fn: func(k *kernel.Kernel) error {
		ttl, err := time.ParseDuration(k.Config.Get("APP_SESSION_TTL", "720h"))
		if err != nil || ttl < time.Minute {
			return fmt.Errorf("APP_SESSION_TTL: want a duration ≥ 1m, got %q", k.Config.Get("APP_SESSION_TTL", ""))
		}
		var ownerEmail string
		if raw := k.Config.Get("LETTERBOX_OWNER_EMAIL", ""); raw != "" {
			ownerEmail = NormalizeEmail(raw)
		}
		a := &Auth{
			k:          k,
			q:          store.New(k.DB.R),
			sessions:   &sessions{ttl: ttl, secure: k.Config.Secure()},
			tokens:     &tokens{},
			appName:    k.Config.Get("APP_NAME", k.Brand.Name),
			ownerEmail: ownerEmail,
		}
		// Passkeys are bound to a domain: on a bare IP only magic links work.
		if host := k.Config.PublicURL.Hostname(); net.ParseIP(host) == nil {
			origin := k.Config.PublicURL.Scheme + "://" + k.Config.PublicURL.Host
			a.wa, err = webauthn.New(&webauthn.Config{RPID: host, RPDisplayName: a.appName, RPOrigins: []string{origin}})
			if err != nil {
				return fmt.Errorf("webauthn: %w", err)
			}
		} else {
			k.Log.Warn("auth: APP_PUBLIC_URL is an IP address, so passkeys are off (use localhost or a domain)")
		}

		sub, _ := fs.Sub(migrations, "migrations")
		k.DB.Migrations("auth", sub)
		register(k.Catalog, &handlers{q: a.q})
		project(k.Projector)
		k.OnStart(func(ctx context.Context) error {
			return errors.Join(a.sessions.open(ctx, k.Bus.JS), a.tokens.open(ctx, k.Bus.JS))
		})

		k.Identify = a.identify
		k.Users = a
		k.SignInPath = SignInPath
		k.AddHeader(100, ui.Named("account", accountMenu(a)))
		signedIn := func(p identity.Principal) bool { return p.Authenticated() }
		k.AddCommand(ui.Command{Label: msg.Account().Key, Href: "/account", Group: msg.GoTo().Key, Keywords: "profile passkeys sessions", If: signedIn})
		k.AddCommand(ui.Command{Label: msg.SignIn().Key, Href: SignInPath, Group: msg.Account().Key, If: func(p identity.Principal) bool { return !p.Authenticated() }})
		a.routes()
		return nil
	}}
}

func (a *Auth) routes() {
	k := a.k
	k.HandleFunc("GET "+SignInPath, a.loginPage)
	k.HandleFunc("POST /auth/magic", a.sendMagicLink)
	k.HandleFunc("GET /auth/magic", a.confirmMagicLink)
	k.HandleFunc("POST /auth/magic/confirm", a.useMagicLink)
	if a.wa != nil {
		k.HandleFunc("POST /auth/passkey/login/begin", a.beginPasskeyLogin)
		k.HandleFunc("POST /auth/passkey/login/finish", a.finishPasskeyLogin)
		k.Handle("POST /auth/passkey/register/begin", k.RequireUser(http.HandlerFunc(a.beginPasskeyRegister)))
		k.Handle("POST /auth/passkey/register/finish", k.RequireUser(http.HandlerFunc(a.finishPasskeyRegister)))
	}
	k.HandleFunc("POST /auth/logout", a.logout)
	k.Handle("GET /account", k.RequireUser(http.HandlerFunc(a.accountPage)))
	k.Handle("POST /account/name", k.RequireUser(http.HandlerFunc(a.rename)))
	k.Handle("POST /account/passkeys/remove", k.RequireUser(http.HandlerFunc(a.removePasskey)))
	k.Handle("POST /account/sessions/revoke", k.RequireUser(http.HandlerFunc(a.revokeSession)))
}

// identify is the kernel's Identify port: the session cookie, or a visitor. Without
// a tenancy battery every user is a member of the default tenant.
func (a *Auth) identify(r *http.Request) (identity.Principal, error) {
	key, sess, ok, err := a.sessions.lookup(r.Context(), r)
	if err != nil || !ok {
		return identity.Principal{}, err
	}
	return identity.Principal{
		Actor: sess.User.String(), Session: sessionID(key), Tenant: identity.DefaultTenant, Role: identity.Member,
	}, nil
}

// User implements identity.Directory.
func (a *Auth) User(ctx context.Context, actor string) (identity.User, error) {
	uid, err := id.Parse(actor)
	if err != nil {
		return identity.User{}, identity.ErrUnknownUser
	}
	u, err := a.q.GetUser(ctx, uid)
	if errors.Is(err, sql.ErrNoRows) {
		return identity.User{}, identity.ErrUnknownUser
	}
	if err != nil {
		return identity.User{}, err
	}
	return identity.User{ID: actor, Email: u.Email, Name: u.Name}, nil
}

// system is the principal auth's internal actions run as.
var system = identity.SystemIn(identity.SystemTenant)

// signIn starts a session for user (replacing any current one) and redirects.
func (a *Auth) signIn(w http.ResponseWriter, r *http.Request, user id.ID) error {
	if old, err := a.sessions.destroy(r.Context(), w, r); err == nil && old != "" {
		a.k.Stream.Reset(stream.Selector{Session: old})
	}
	_, err := a.sessions.create(r.Context(), w, r, user)
	return err
}

func (a *Auth) logout(w http.ResponseWriter, r *http.Request) {
	sid, err := a.sessions.destroy(r.Context(), w, r)
	if err != nil {
		a.k.Log.WarnContext(r.Context(), "sign out", "err", err)
	}
	if sid != "" {
		a.k.Stream.Reset(stream.Selector{Session: sid}) // other tabs of this session reload, signed out
	}
	http.Redirect(w, r, SignInPath, http.StatusSeeOther)
}
