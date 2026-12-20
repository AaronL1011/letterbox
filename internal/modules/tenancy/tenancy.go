// Package tenancy is the multi-tenant battery: tenants (shown as "workspaces"),
// memberships with roles, email invites, and a switcher. It plugs into the kernel's
// Scope port: for each signed-in request it picks the tenant (the one last
// switched to, else the first) and the caller's role there. Everything downstream
// (action policies, queries, subjects, streams) is scoped by that.
//
// Membership changes take effect at once: a member who is removed or whose role
// changes has their live streams reset, so their tabs reload with the new view.
//
// It works with any identity battery. With auth, invites are accepted by signing in
// with the invited (thereby verified) email address. Remove it by deleting this
// folder and its line in internal/app/app.go: every user then shares the default
// tenant.
package tenancy

import (
	"context"
	"database/sql"
	"embed"
	"errors"
	"io/fs"
	"net/http"
	"net/url"
	"time"

	"github.com/aaronl1011/letterbox/internal/modules/tenancy/store"
	"github.com/aaronl1011/letterbox/internal/platform/catalog"
	"github.com/aaronl1011/letterbox/internal/platform/httpx"
	"github.com/aaronl1011/letterbox/internal/platform/i18n"
	"github.com/aaronl1011/letterbox/internal/platform/id"
	"github.com/aaronl1011/letterbox/internal/platform/identity"
	"github.com/aaronl1011/letterbox/internal/platform/kernel"
	"github.com/aaronl1011/letterbox/internal/platform/mail"
	"github.com/aaronl1011/letterbox/internal/platform/projection"
	"github.com/aaronl1011/letterbox/internal/platform/reactor"
	"github.com/aaronl1011/letterbox/internal/platform/stream"
	"github.com/aaronl1011/letterbox/internal/ui"
)

//go:embed migrations/*.sql
var migrations embed.FS

// Paths.
const (
	WorkspacesPath = "/workspaces"
	SettingsPath   = "/workspace"
)

type tenancy struct {
	k      *kernel.Kernel
	q      *store.Queries
	secure bool
}

// Module installs tenancy.
func Module() kernel.Module {
	return kernel.ModuleFunc{ID: "tenancy", Fn: func(k *kernel.Kernel) error {
		t := &tenancy{k: k, q: store.New(k.DB.R), secure: k.Config.Secure()}
		sub, _ := fs.Sub(migrations, "migrations")
		k.DB.Migrations("tenancy", sub)
		register(k.Catalog, &handlers{q: t.q})
		project(k.Projector)

		// Node-local: tabs of a member whose access changed reload under the new rules.
		projection.AfterCommit(k.Projector, func(_ context.Context, e catalog.Event[MemberRemoved]) {
			k.Stream.ResetLocal(stream.Selector{Tenant: e.Tenant, Actor: e.Data.Actor})
		})
		projection.AfterCommit(k.Projector, func(_ context.Context, e catalog.Event[MemberRoleChanged]) {
			k.Stream.ResetLocal(stream.Selector{Tenant: e.Tenant, Actor: e.Data.Actor})
		})
		// Once per cluster: email the invite.
		reactor.On(k.Reactors, "tenancy-invite-mail", t.mailInvite)

		k.Scope = t.scope
		k.Roles = t.role
		k.NoTenantPath = WorkspacesPath
		k.AddHeader(50, ui.Named("tenant", switcher(t)))
		k.AddCommand(ui.Command{Label: msg.CommandSettings().Key, Href: SettingsPath, Group: msg.CommandGoTo().Key, Keywords: "members invite roles",
			If: func(p identity.Principal) bool { return p.InTenant() }})
		k.AddCommand(ui.Command{Label: msg.SwitchWorkspace().Key, Href: WorkspacesPath, Group: msg.CommandGoTo().Key, Keywords: "tenant new create",
			If: func(p identity.Principal) bool { return p.Authenticated() }})

		k.Handle("GET "+WorkspacesPath, k.RequireUser(http.HandlerFunc(t.workspacesPage)))
		k.Handle("POST "+WorkspacesPath, k.RequireUser(http.HandlerFunc(t.create)))
		k.Handle("POST "+WorkspacesPath+"/switch", k.RequireUser(http.HandlerFunc(t.switchTo)))
		k.Handle("GET "+SettingsPath, k.RequireMember(http.HandlerFunc(t.settingsPage)))
		k.Handle("GET /invites/{id}", k.RequireUser(http.HandlerFunc(t.invitePage)))
		k.Handle("POST /invites/{id}", k.RequireUser(http.HandlerFunc(t.accept)))
		return nil
	}}
}

// scope picks the tenant a signed-in request acts in: the tenant cookie if the
// caller is still a member there, else their first tenant, else none.
func (t *tenancy) scope(r *http.Request, p identity.Principal) (identity.Principal, error) {
	ctx := r.Context()
	p.Tenant, p.Role = "", ""
	if c, err := r.Cookie(t.cookieName()); err == nil {
		if tid, err := id.Parse(c.Value); err == nil {
			role, err := t.q.GetMember(ctx, store.GetMemberParams{TenantID: tid, Actor: p.Actor})
			if err == nil {
				p.Tenant, p.Role = tid.String(), role
				return p, nil
			}
			if !errors.Is(err, sql.ErrNoRows) {
				return p, err
			}
		}
	}
	ms, err := t.q.ListMemberships(ctx, p.Actor)
	if err != nil || len(ms) == 0 {
		return p, err
	}
	p.Tenant, p.Role = ms[0].ID.String(), ms[0].Role
	return p, nil
}

// role is actor's current role in tenant, "" if they aren't a member.
func (t *tenancy) role(ctx context.Context, actor, tenant string) (identity.Role, error) {
	tid, err := id.Parse(tenant)
	if err != nil {
		return "", nil //nolint:nilerr // not a workspace ID (the default tenant): nobody's a member
	}
	role, err := t.q.GetMember(ctx, store.GetMemberParams{TenantID: tid, Actor: actor})
	if errors.Is(err, sql.ErrNoRows) {
		return "", nil
	}
	return role, err
}

func (t *tenancy) cookieName() string {
	if t.secure {
		return "__Host-tenant"
	}
	return "tenant"
}

func (t *tenancy) remember(w http.ResponseWriter, tenant id.ID) {
	http.SetCookie(w, &http.Cookie{
		Name: t.cookieName(), Value: tenant.String(), Path: "/", MaxAge: 400 * 24 * 3600,
		HttpOnly: true, Secure: t.secure, SameSite: http.SameSiteLaxMode,
	})
}

// onBehalf is the principal for internal actions a page runs for its user in
// tenant: trusted (the page checked the rules), but recorded as the user's.
func onBehalf(p identity.Principal, tenant id.ID) identity.Principal {
	return identity.Principal{Actor: p.Actor, Session: p.Session, Tenant: tenant.String(), Role: identity.System}
}

func (t *tenancy) workspacesPage(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	p, _ := identity.From(ctx)
	ms, err := t.q.ListMemberships(ctx, p.Actor)
	if err != nil {
		httpx.Error(w, r, err)
		return
	}
	var invites []store.ListInvitesForEmailRow
	if u, err := t.k.Users.User(ctx, p.Actor); err == nil && u.Email != "" {
		invites, err = t.q.ListInvitesForEmail(ctx, store.ListInvitesForEmailParams{Email: normalizeEmail(u.Email), ExpiresAt: stamp(time.Now())})
		if err != nil {
			httpx.Error(w, r, err)
			return
		}
	}
	next := httpx.SafeNext(r.URL.Query().Get("next"), "/")
	httpx.Render(w, r, http.StatusOK, workspacesPage(ms, invites, p.Tenant, next))
}

func (t *tenancy) create(w http.ResponseWriter, r *http.Request) {
	p, _ := identity.From(r.Context())
	tid := id.New()
	_, err := t.k.Actions.Do(r.Context(), onBehalf(p, tid), CreateTenant{Name: r.PostFormValue("name")})
	if err != nil {
		httpx.Render(w, r, catalog.AsError(err).Status(), ui.ActionErrorPage(catalog.AsError(err), WorkspacesPath))
		return
	}
	t.remember(w, tid)
	t.k.Stream.Reset(stream.Selector{Session: p.Session})
	http.Redirect(w, r, httpx.SafeNext(r.PostFormValue("next"), "/"), http.StatusSeeOther)
}

func (t *tenancy) switchTo(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	p, _ := identity.From(ctx)
	tid, err := id.Parse(r.PostFormValue("tenant"))
	if err == nil {
		_, err = t.q.GetMember(ctx, store.GetMemberParams{TenantID: tid, Actor: p.Actor})
	}
	if err != nil {
		httpx.Render(w, r, http.StatusNotFound, ui.ActionErrorPage(catalog.NotFound(i18n.T(ctx, msg.NotAMember())), WorkspacesPath))
		return
	}
	t.remember(w, tid)
	if tid.String() != p.Tenant {
		// Other tabs of this session reload into the new tenant, so no tab shows
		// one tenant while acting in another.
		t.k.Stream.Reset(stream.Selector{Session: p.Session})
	}
	http.Redirect(w, r, httpx.SafeNext(r.PostFormValue("next"), "/"), http.StatusSeeOther)
}

// member is a member as shown on the settings page.
type member struct {
	Actor, Label, Email string
	Role                identity.Role
	Online, You         bool
}

func (t *tenancy) settingsPage(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	p, _ := identity.From(ctx)
	tid, _ := id.Parse(p.Tenant)
	tn, err := t.q.GetTenant(ctx, tid)
	if err != nil {
		httpx.Error(w, r, err)
		return
	}
	rows, err := t.q.ListMembers(ctx, tid)
	if err != nil {
		httpx.Error(w, r, err)
		return
	}
	online, err := t.k.Presence.Online(ctx, p.Tenant)
	if err != nil {
		t.k.Log.WarnContext(ctx, "presence", "err", err)
	}
	members := make([]member, 0, len(rows))
	for _, m := range rows {
		mm := member{Actor: m.Actor, Label: m.Actor, Role: m.Role, Online: online[m.Actor], You: m.Actor == p.Actor}
		if u, err := t.k.Users.User(ctx, m.Actor); err == nil {
			mm.Label, mm.Email = u.Label(), u.Email
		}
		members = append(members, mm)
	}
	var invites []store.ListInvitesRow
	if canManage(p.Role) {
		if invites, err = t.q.ListInvites(ctx, store.ListInvitesParams{TenantID: tid, ExpiresAt: stamp(time.Now())}); err != nil {
			httpx.Error(w, r, err)
			return
		}
	}
	httpx.Render(w, r, http.StatusOK, settingsPage(tn, p.Role, members, invites))
}

func (t *tenancy) invitePage(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	p, _ := identity.From(ctx)
	inv, email, problem := t.checkInvite(ctx, r, p)
	httpx.Render(w, r, http.StatusOK, invitePage(inv, email, problem))
}

func (t *tenancy) accept(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	p, _ := identity.From(ctx)
	inv, email, problem := t.checkInvite(ctx, r, p)
	if problem != "" {
		httpx.Render(w, r, http.StatusOK, invitePage(inv, email, problem))
		return
	}
	if _, err := t.k.Actions.Do(ctx, onBehalf(p, inv.TenantID), AcceptInvite{InviteID: inv.ID, Email: email}); err != nil {
		httpx.Render(w, r, http.StatusOK, invitePage(inv, email, catalog.AsError(err).Message))
		return
	}
	t.remember(w, inv.TenantID)
	t.k.Stream.Reset(stream.Selector{Session: p.Session})
	http.Redirect(w, r, "/", http.StatusSeeOther)
}

// checkInvite loads the invite in the URL and says why the caller can't accept it.
func (t *tenancy) checkInvite(ctx context.Context, r *http.Request, p identity.Principal) (store.GetInviteRow, string, string) {
	iid, err := id.Parse(r.PathValue("id"))
	if err != nil {
		return store.GetInviteRow{}, "", i18n.T(ctx, msg.InviteBadLink())
	}
	inv, err := t.q.GetInvite(ctx, iid)
	if err != nil {
		return inv, "", i18n.T(ctx, msg.InviteGone())
	}
	if inv.ExpiresAt <= stamp(time.Now()) {
		return inv, "", i18n.T(ctx, msg.InviteExpired())
	}
	u, err := t.k.Users.User(ctx, p.Actor)
	if err != nil || normalizeEmail(u.Email) != inv.Email {
		return inv, u.Email, i18n.T(ctx, msg.InviteOtherEmail(inv.Email))
	}
	return inv, u.Email, ""
}

func (t *tenancy) mailInvite(ctx context.Context, e catalog.Event[InviteSent]) error {
	inv, err := t.q.GetInvite(ctx, e.Data.InviteID)
	if errors.Is(err, sql.ErrNoRows) {
		return nil // revoked (or accepted) before we got to it
	}
	if err != nil {
		return err
	}
	from := e.Actor
	if u, err := t.k.Users.User(ctx, e.Actor); err == nil {
		from = u.Label()
	}
	link := t.k.Config.PublicURL.JoinPath("/invites", url.PathEscape(inv.ID.String())).String()
	html, err := mail.Render(ctx, inviteEmailHTML(t.k.Brand, from, inv.TenantName, roleName(ctx, inv.Role), link))
	if err != nil {
		return err
	}
	text, err := mail.Render(ctx, inviteEmailText(from, inv.TenantName, roleName(ctx, inv.Role), link))
	if err != nil {
		return err
	}
	return t.k.Mailer.Send(ctx, mail.Message{
		To: inv.Email, Subject: i18n.T(ctx, msg.EmailSubject(from, inv.TenantName)), Text: text, HTML: html, Tag: "tenancy.invite",
	})
}

func canManage(r identity.Role) bool { return r == identity.Owner || r == identity.Admin }
