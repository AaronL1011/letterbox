package tenancy

import (
	"net/mail"
	"strings"
	"time"

	"github.com/aaronl1011/letterbox/internal/platform/catalog"
	"github.com/aaronl1011/letterbox/internal/platform/id"
	"github.com/aaronl1011/letterbox/internal/platform/identity"
)

// Every tenancy event is on the tenant's own aggregate (its ID is the tenant ID),
// in that tenant. Membership changes in one tenant are therefore totally ordered,
// and "there is always an owner" holds under concurrency.

// Managers may rename the tenant, invite, and change or remove members.
var Managers = []identity.Role{identity.Owner, identity.Admin}

// Everyone is every tenant role.
var Everyone = []identity.Role{identity.Owner, identity.Admin, identity.Member, identity.Viewer}

// InviteTTL is how long an invite stays valid.
const InviteTTL = 7 * 24 * time.Hour

// ---- Actions ----

// CreateTenant starts a tenant with the caller as its owner. It's internal: the
// workspaces page runs it in the new tenant on the user's behalf.
type CreateTenant struct {
	Name string `json:"name" doc:"Display name"`
}

func (a CreateTenant) Validate() error { return checkName(a.Name) }

// RenameTenant sets the tenant's display name.
type RenameTenant struct {
	Name string `json:"name" doc:"New display name"`
}

func (a RenameTenant) Validate() error { return checkName(a.Name) }

// Invite asks someone, by email, to join the tenant with a role.
type Invite struct {
	Email string        `json:"email" doc:"Address to invite"`
	Role  identity.Role `json:"role" doc:"Role they join with"`
}

func (a Invite) Validate() error {
	var c catalog.Check
	if _, err := mail.ParseAddress(a.Email); err != nil {
		c.Add("email", "must be an email address")
	}
	if !a.Role.Valid() {
		c.Add("role", "must be one of "+strings.Join(identity.Role("").Values(), ", "))
	}
	return c.Err()
}

// RevokeInvite withdraws a pending invite.
type RevokeInvite struct {
	InviteID id.ID `json:"invite_id"`
}

func (a RevokeInvite) Validate() error {
	var c catalog.Check
	c.ID("invite_id", a.InviteID)
	return c.Err()
}

// AcceptInvite joins the tenant. Internal: the invite page runs it after checking
// that the signed-in user's verified email is the invited one.
type AcceptInvite struct {
	InviteID id.ID  `json:"invite_id"`
	Email    string `json:"email"`
}

// SetRole changes a member's role.
type SetRole struct {
	Actor string        `json:"actor" doc:"The member"`
	Role  identity.Role `json:"role" doc:"Their new role"`
}

func (a SetRole) Validate() error {
	var c catalog.Check
	c.Required("actor", a.Actor)
	if !a.Role.Valid() {
		c.Add("role", "must be one of "+strings.Join(identity.Role("").Values(), ", "))
	}
	return c.Err()
}

// RemoveMember takes someone out of the tenant.
type RemoveMember struct {
	Actor string `json:"actor" doc:"The member"`
}

func (a RemoveMember) Validate() error {
	var c catalog.Check
	c.Required("actor", a.Actor)
	return c.Err()
}

// Leave takes the caller out of the tenant.
type Leave struct{}

// ---- Events ----

type TenantCreated struct {
	Name  string `json:"name"`
	Owner string `json:"owner"`
}

type TenantRenamed struct {
	Name string `json:"name"`
}

type MemberAdded struct {
	Actor    string        `json:"actor"`
	Role     identity.Role `json:"role"`
	InviteID id.ID         `json:"invite_id,omitzero"`
}

type MemberRoleChanged struct {
	Actor string        `json:"actor"`
	Role  identity.Role `json:"role"`
}

type MemberRemoved struct {
	Actor string `json:"actor"`
	Left  bool   `json:"left,omitempty"` // they left, rather than being removed
}

type InviteSent struct {
	InviteID id.ID         `json:"invite_id"`
	Email    string        `json:"email"`
	Role     identity.Role `json:"role"`
	Expires  time.Time     `json:"expires"`
}

type InviteRevoked struct {
	InviteID id.ID `json:"invite_id"`
}

type InviteAccepted struct {
	InviteID id.ID  `json:"invite_id"`
	Actor    string `json:"actor"`
}

func register(c *catalog.Catalog, h *handlers) {
	catalog.DefineAction(c, "tenancy.create.v1", h.create, catalog.Internal(),
		catalog.Doc("Create a tenant owned by the caller"))
	catalog.DefineAction(c, "tenancy.rename.v1", h.rename, catalog.Allow(Managers...),
		catalog.Doc("Rename the current tenant"), catalog.Success(msg.DoneRenamed().Key))
	catalog.DefineAction(c, "tenancy.invite.v1", h.invite, catalog.Allow(Managers...), catalog.RateLimit(30, time.Hour),
		catalog.Doc("Invite someone to the current tenant by email"), catalog.Success(msg.DoneInvited().Key))
	catalog.DefineAction(c, "tenancy.revoke_invite.v1", h.revokeInvite, catalog.Allow(Managers...),
		catalog.Doc("Withdraw a pending invite"), catalog.Success(msg.DoneInviteWithdrawn().Key))
	catalog.DefineAction(c, "tenancy.accept_invite.v1", h.acceptInvite, catalog.Internal(),
		catalog.Doc("Join a tenant through an invite"))
	catalog.DefineAction(c, "tenancy.set_role.v1", h.setRole, catalog.Allow(Managers...),
		catalog.Doc("Change a member's role"), catalog.Success(msg.DoneRoleChanged().Key))
	catalog.DefineAction(c, "tenancy.remove_member.v1", h.removeMember, catalog.Allow(Managers...),
		catalog.Doc("Remove a member from the current tenant"), catalog.Success(msg.DoneMemberRemoved().Key))
	catalog.DefineAction(c, "tenancy.leave.v1", h.leave, catalog.Allow(Everyone...),
		catalog.Doc("Leave the current tenant"))

	catalog.DefineEvent[TenantCreated](c, "tenancy.created.v1")
	catalog.DefineEvent[TenantRenamed](c, "tenancy.renamed.v1")
	catalog.DefineEvent[MemberAdded](c, "tenancy.member_added.v1")
	catalog.DefineEvent[MemberRoleChanged](c, "tenancy.member_role_changed.v1")
	catalog.DefineEvent[MemberRemoved](c, "tenancy.member_removed.v1")
	catalog.DefineEvent[InviteSent](c, "tenancy.invite_sent.v1")
	catalog.DefineEvent[InviteRevoked](c, "tenancy.invite_revoked.v1")
	catalog.DefineEvent[InviteAccepted](c, "tenancy.invite_accepted.v1")
}

func checkName(name string) error {
	var c catalog.Check
	c.Required("name", strings.TrimSpace(name))
	c.MaxLen("name", name, 80)
	return c.Err()
}

// outranks reports whether a manager with role by may grant or change role r.
// Only owners touch ownership.
func outranks(by, r identity.Role) bool {
	return by == identity.Owner || by == identity.System || (by == identity.Admin && r != identity.Owner)
}
