package tenancy

import (
	"context"
	"database/sql"
	"errors"
	"strings"
	"time"

	"github.com/aaronl1011/letterbox/internal/modules/tenancy/store"
	"github.com/aaronl1011/letterbox/internal/platform/catalog"
	"github.com/aaronl1011/letterbox/internal/platform/id"
	"github.com/aaronl1011/letterbox/internal/platform/identity"
)

type reader interface {
	GetTenant(ctx context.Context, id id.ID) (store.GetTenantRow, error)
	GetMember(ctx context.Context, arg store.GetMemberParams) (identity.Role, error)
	CountOwners(ctx context.Context, tenantID id.ID) (int64, error)
	GetInvite(ctx context.Context, id id.ID) (store.GetInviteRow, error)
	PendingInviteFor(ctx context.Context, arg store.PendingInviteForParams) (id.ID, error)
}

type handlers struct{ q reader }

func (h *handlers) create(ctx context.Context, c *catalog.Cmd, a CreateTenant) error {
	tid, err := id.Parse(c.Tenant)
	if err != nil || c.Actor == "" || c.Actor == "system" {
		return catalog.Invalid("", "a tenant is created by a user, in its own new ID")
	}
	c.ExpectNew(tid)
	c.Emit(tid, TenantCreated{Name: strings.TrimSpace(a.Name), Owner: c.Actor})
	c.Emit(tid, MemberAdded{Actor: c.Actor, Role: identity.Owner})
	return nil
}

func (h *handlers) rename(ctx context.Context, c *catalog.Cmd, a RenameTenant) error {
	t, err := h.tenant(ctx, c)
	if err != nil {
		return err
	}
	if name := strings.TrimSpace(a.Name); name != t.Name {
		c.Emit(t.ID, TenantRenamed{Name: name})
	}
	return nil
}

func (h *handlers) invite(ctx context.Context, c *catalog.Cmd, a Invite) error {
	t, err := h.tenant(ctx, c)
	if err != nil {
		return err
	}
	if !outranks(c.Role, a.Role) {
		return catalog.Forbidden("only owners can invite owners")
	}
	email := normalizeEmail(a.Email)
	_, err = h.q.PendingInviteFor(ctx, store.PendingInviteForParams{TenantID: t.ID, Email: email, ExpiresAt: stamp(c.Now)})
	if err == nil {
		return catalog.Invalid("email", "already invited: revoke that invite to send a new one")
	} else if !errors.Is(err, sql.ErrNoRows) {
		return err
	}
	c.Emit(t.ID, InviteSent{InviteID: id.New(), Email: email, Role: a.Role, Expires: c.Now.Add(InviteTTL).UTC().Truncate(time.Second)})
	return nil
}

func (h *handlers) revokeInvite(ctx context.Context, c *catalog.Cmd, a RevokeInvite) error {
	t, err := h.tenant(ctx, c)
	if err != nil {
		return err
	}
	if inv, err := h.q.GetInvite(ctx, a.InviteID); err != nil || inv.TenantID != t.ID {
		return notFound(err, "no such invite")
	}
	c.Emit(t.ID, InviteRevoked(a))
	return nil
}

func (h *handlers) acceptInvite(ctx context.Context, c *catalog.Cmd, a AcceptInvite) error {
	t, err := h.tenant(ctx, c)
	if err != nil {
		return err
	}
	inv, err := h.q.GetInvite(ctx, a.InviteID)
	switch {
	case err != nil || inv.TenantID != t.ID:
		return notFound(err, "this invite was withdrawn or already used")
	case inv.ExpiresAt <= stamp(c.Now):
		return catalog.NotFound("this invite has expired")
	case inv.Email != normalizeEmail(a.Email):
		return catalog.Forbidden("this invite is for another email address")
	case c.Actor == "" || c.Actor == "system":
		return catalog.Invalid("", "an invite is accepted by a user")
	}
	c.Emit(t.ID, InviteAccepted{InviteID: inv.ID, Actor: c.Actor})
	if _, err := h.role(ctx, t.ID, c.Actor); errors.Is(err, errNotMember) {
		c.Emit(t.ID, MemberAdded{Actor: c.Actor, Role: inv.Role, InviteID: inv.ID})
	} else if err != nil {
		return err
	}
	return nil
}

func (h *handlers) setRole(ctx context.Context, c *catalog.Cmd, a SetRole) error {
	t, err := h.tenant(ctx, c)
	if err != nil {
		return err
	}
	current, err := h.role(ctx, t.ID, a.Actor)
	if err != nil {
		return err
	}
	if current == a.Role {
		return nil
	}
	if !outranks(c.Role, current) || !outranks(c.Role, a.Role) {
		return catalog.Forbidden("only owners can change ownership")
	}
	if current == identity.Owner {
		if err := h.notLastOwner(ctx, t.ID); err != nil {
			return err
		}
	}
	c.Emit(t.ID, MemberRoleChanged(a))
	return nil
}

func (h *handlers) removeMember(ctx context.Context, c *catalog.Cmd, a RemoveMember) error {
	if a.Actor == c.Actor {
		return h.leave(ctx, c, Leave{})
	}
	t, err := h.tenant(ctx, c)
	if err != nil {
		return err
	}
	current, err := h.role(ctx, t.ID, a.Actor)
	if err != nil {
		return err
	}
	if !outranks(c.Role, current) {
		return catalog.Forbidden("only owners can remove owners")
	}
	if current == identity.Owner {
		if err := h.notLastOwner(ctx, t.ID); err != nil {
			return err
		}
	}
	c.Emit(t.ID, MemberRemoved{Actor: a.Actor})
	return nil
}

func (h *handlers) leave(ctx context.Context, c *catalog.Cmd, _ Leave) error {
	t, err := h.tenant(ctx, c)
	if err != nil {
		return err
	}
	current, err := h.role(ctx, t.ID, c.Actor)
	if err != nil {
		return err
	}
	if current == identity.Owner {
		if err := h.notLastOwner(ctx, t.ID); err != nil {
			return err
		}
	}
	c.Emit(t.ID, MemberRemoved{Actor: c.Actor, Left: true})
	return nil
}

// tenant loads the command's tenant and pins its version: every change in a tenant
// is checked against the membership it was decided on.
func (h *handlers) tenant(ctx context.Context, c *catalog.Cmd) (store.GetTenantRow, error) {
	tid, err := id.Parse(c.Tenant)
	if err != nil {
		return store.GetTenantRow{}, catalog.NotFound("no such tenant")
	}
	t, err := h.q.GetTenant(ctx, tid)
	if err != nil {
		return t, notFound(err, "no such tenant")
	}
	c.Expect(t.ID, uint64(t.Version))
	return t, nil
}

var errNotMember = catalog.NotFound("not a member")

func (h *handlers) role(ctx context.Context, tenant id.ID, actor string) (identity.Role, error) {
	r, err := h.q.GetMember(ctx, store.GetMemberParams{TenantID: tenant, Actor: actor})
	if errors.Is(err, sql.ErrNoRows) {
		return "", errNotMember
	}
	return r, err
}

func (h *handlers) notLastOwner(ctx context.Context, tenant id.ID) error {
	n, err := h.q.CountOwners(ctx, tenant)
	if err != nil {
		return err
	}
	if n <= 1 {
		return catalog.Invalid("", "a tenant needs an owner: make someone else owner first")
	}
	return nil
}

func notFound(err error, msg string) error {
	if err == nil || errors.Is(err, sql.ErrNoRows) {
		return catalog.NotFound(msg)
	}
	return err
}

func normalizeEmail(s string) string { return strings.ToLower(strings.TrimSpace(s)) }

// stamp is the stored time format: RFC 3339 UTC at second precision, which sorts
// and compares as text.
func stamp(t time.Time) string { return t.UTC().Format("2006-01-02T15:04:05Z") }
