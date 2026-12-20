// Package identity carries who is making a request, in which tenant and with which
// role, through a context. It defines the seams auth and tenancy batteries plug into
// (Resolver, Directory). Without them, everyone is one anonymous owner of one tenant,
// so a fresh app works before any auth exists.
package identity

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"regexp"
	"slices"
)

// Role is a principal's role within a tenant. Apps may define more.
type Role string

const (
	Owner  Role = "owner"  // everything, including ownership and deleting the tenant
	Admin  Role = "admin"  // manage members and settings
	Member Role = "member" // read and write
	Viewer Role = "viewer" // read only

	// System is the in-process principal for trusted code (auth flows, jobs,
	// reactors). HTTP resolvers never produce it.
	System Role = "system"
)

// Values lists the assignable roles (codegen turns this into an enum).
func (Role) Values() []string { return []string{"owner", "admin", "member", "viewer"} }

// Valid reports whether r is an assignable role.
func (r Role) Valid() bool { return slices.Contains(r.Values(), string(r)) }

// Writers are the roles allowed to run an action that declares no policy.
var Writers = []Role{Owner, Admin, Member}

// Readers are every member role: the default for queries.
var Readers = []Role{Owner, Admin, Member, Viewer}

// Principal is the acting identity for a request.
type Principal struct {
	Actor   string // stable user (or agent) identifier; "" for a signed-out visitor
	Session string // the session behind the request, if any (targeted stream resets)
	Tenant  string // isolation boundary: data, subjects and streams are scoped to it
	Role    Role   // role in Tenant; "" when not a member of any tenant
	// Agent names the software acting for Actor ("" when it's the person
	// themselves): the in-app assistant, or a connected agent such as an MCP
	// client. It has the actor's rights, never more, and is recorded on every
	// event it causes.
	Agent string
}

// Authenticated reports whether the principal is a known actor.
func (p Principal) Authenticated() bool { return p.Actor != "" }

// InTenant reports whether the principal acts within a tenant.
func (p Principal) InTenant() bool { return p.Tenant != "" && p.Role != "" }

// Scope names who and where, "<actor>/<tenant>" ("" for a visitor). Pages carry it
// (<body data-scope>) so offline state made under one scope is never sent, or
// shown, under another.
func (p Principal) Scope() string {
	if !p.Authenticated() {
		return ""
	}
	return p.Actor + "/" + p.Tenant
}

// Roles reports actor's current role in tenant ("" if not a member). Long-lived
// delegations (agent runs, API keys) use it to act with today's rights, not the
// ones they started with.
type Roles func(ctx context.Context, actor, tenant string) (Role, error)

// DefaultRoles is the Roles of an app without a tenancy battery: everyone is in
// the default tenant, the anonymous visitor as its owner (see Anonymous) and
// signed-in users as members.
func DefaultRoles(_ context.Context, actor, tenant string) (Role, error) {
	switch {
	case actor == "" || tenant != DefaultTenant:
		return "", nil
	case actor == "anonymous":
		return Owner, nil
	}
	return Member, nil
}

// Resolver derives a Principal from a request. A signed-out visitor is the zero
// Principal with a nil error; an error means identity couldn't be determined.
type Resolver func(r *http.Request) (Principal, error)

// DefaultTenant is the one tenant of an app without a tenancy battery.
const DefaultTenant = "default"

// SystemTenant holds events that belong to no tenant (users, credentials).
const SystemTenant = "system"

// Anonymous is the default resolver: everyone is the owner of one shared tenant.
func Anonymous(*http.Request) (Principal, error) {
	return Principal{Actor: "anonymous", Tenant: DefaultTenant, Role: Owner}, nil
}

// SystemIn returns the trusted in-process principal for tenant.
func SystemIn(tenant string) Principal {
	return Principal{Actor: "system", Tenant: tenant, Role: System}
}

var tenantRe = regexp.MustCompile(`^[a-z0-9][a-z0-9_-]{0,62}$`)

// ValidTenant reports whether t is safe to use as a NATS subject token and SQL key.
func ValidTenant(t string) error {
	if !tenantRe.MatchString(t) {
		return fmt.Errorf("identity: invalid tenant %q", t)
	}
	return nil
}

type ctxKey struct{}

// With stores p in ctx.
func With(ctx context.Context, p Principal) context.Context {
	return context.WithValue(ctx, ctxKey{}, p)
}

// From returns the principal in ctx and whether one was set.
func From(ctx context.Context) (Principal, bool) {
	p, ok := ctx.Value(ctxKey{}).(Principal)
	return p, ok
}

// User is what the rest of the app may know about an actor.
type User struct {
	ID    string
	Email string
	Name  string
}

// Label is the friendliest available name.
func (u User) Label() string {
	switch {
	case u.Name != "":
		return u.Name
	case u.Email != "":
		return u.Email
	}
	return u.ID
}

// ErrUnknownUser is returned by a Directory for an actor it doesn't know.
var ErrUnknownUser = errors.New("identity: unknown user")

// Directory looks users up. The auth battery provides one.
type Directory interface {
	User(ctx context.Context, actor string) (User, error)
}

// Nobody is the default Directory: every actor is known only by its ID.
type Nobody struct{}

func (Nobody) User(_ context.Context, actor string) (User, error) {
	if actor == "" {
		return User{}, ErrUnknownUser
	}
	return User{ID: actor, Name: actor}, nil
}
