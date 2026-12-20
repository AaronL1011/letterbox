package tenancy

import (
	"context"
	"database/sql"
	"errors"
	"testing"
	"time"

	"github.com/aaronl1011/letterbox/internal/modules/tenancy/store"
	"github.com/aaronl1011/letterbox/internal/platform/catalog"
	"github.com/aaronl1011/letterbox/internal/platform/id"
	"github.com/aaronl1011/letterbox/internal/platform/identity"
)

// One tenant's state, for deciders.
type fake struct {
	tenant  store.GetTenantRow
	members map[string]identity.Role
	invites map[id.ID]store.GetInviteRow
}

func newFake(members map[string]identity.Role) *fake {
	return &fake{
		tenant:  store.GetTenantRow{ID: tid, Name: "Acme", Version: 7},
		members: members, invites: map[id.ID]store.GetInviteRow{},
	}
}

var tid = id.New()

func (f *fake) GetTenant(_ context.Context, x id.ID) (store.GetTenantRow, error) {
	if x != f.tenant.ID {
		return store.GetTenantRow{}, sql.ErrNoRows
	}
	return f.tenant, nil
}

func (f *fake) GetMember(_ context.Context, p store.GetMemberParams) (identity.Role, error) {
	if r, ok := f.members[p.Actor]; ok && p.TenantID == f.tenant.ID {
		return r, nil
	}
	return "", sql.ErrNoRows
}

func (f *fake) CountOwners(context.Context, id.ID) (int64, error) {
	var n int64
	for _, r := range f.members {
		if r == identity.Owner {
			n++
		}
	}
	return n, nil
}

func (f *fake) GetInvite(_ context.Context, x id.ID) (store.GetInviteRow, error) {
	if inv, ok := f.invites[x]; ok {
		return inv, nil
	}
	return store.GetInviteRow{}, sql.ErrNoRows
}

func (f *fake) PendingInviteFor(_ context.Context, p store.PendingInviteForParams) (id.ID, error) {
	for _, inv := range f.invites {
		if inv.Email == p.Email && inv.ExpiresAt > p.ExpiresAt {
			return inv.ID, nil
		}
	}
	return id.Nil, sql.ErrNoRows
}

func run[A any](t *testing.T, f *fake, actor string, fn func(*handlers) catalog.Handler[A], a A) (*catalog.Cmd, error) {
	t.Helper()
	c := catalog.New()
	h := &handlers{q: f}
	register(c, h)
	role := f.members[actor]
	if role == "" {
		role = identity.System // an internal action run on the actor's behalf
	}
	cmd := catalog.NewCmd(c, id.New(), "test", identity.Principal{Actor: actor, Tenant: tid.String(), Role: role}, time.Now())
	err := fn(h)(t.Context(), cmd, a)
	if err == nil {
		err = cmd.Err()
	}
	return cmd, err
}

func code(err error) catalog.Code {
	var e *catalog.Error
	if errors.As(err, &e) {
		return e.Code
	}
	if err != nil {
		return catalog.CodeInternal
	}
	return ""
}

func names(c *catalog.Cmd) []string {
	var out []string
	for _, e := range c.Events() {
		out = append(out, e.Name)
	}
	return out
}

func TestEveryChangePinsTheTenantVersion(t *testing.T) {
	f := newFake(map[string]identity.Role{"ann": identity.Owner, "bo": identity.Member})
	cmd, err := run(t, f, "ann", func(h *handlers) catalog.Handler[SetRole] { return h.setRole }, SetRole{Actor: "bo", Role: identity.Admin})
	if err != nil {
		t.Fatal(err)
	}
	if v, ok := cmd.Expectations()[tid]; !ok || v != 7 {
		t.Fatalf("expectations = %v", cmd.Expectations())
	}
	if ev := cmd.Events(); len(ev) != 1 || ev[0].Aggregate != tid {
		t.Fatalf("events = %+v", ev)
	}
}

func TestOnlyOwnersTouchOwnership(t *testing.T) {
	f := newFake(map[string]identity.Role{"ann": identity.Owner, "al": identity.Admin, "bo": identity.Member})
	setRole := func(h *handlers) catalog.Handler[SetRole] { return h.setRole }
	remove := func(h *handlers) catalog.Handler[RemoveMember] { return h.removeMember }
	invite := func(h *handlers) catalog.Handler[Invite] { return h.invite }
	try := func(_ *catalog.Cmd, err error) error { return err }
	cases := []struct {
		name string
		err  error
	}{
		{"admin grants owner", try(run(t, f, "al", setRole, SetRole{Actor: "bo", Role: identity.Owner}))},
		{"admin demotes owner", try(run(t, f, "al", setRole, SetRole{Actor: "ann", Role: identity.Member}))},
		{"admin removes owner", try(run(t, f, "al", remove, RemoveMember{Actor: "ann"}))},
		{"admin invites owner", try(run(t, f, "al", invite, Invite{Email: "x@example.com", Role: identity.Owner}))},
	}
	for _, c := range cases {
		if code(c.err) != catalog.CodeForbidden {
			t.Errorf("%s: %v, want forbidden", c.name, c.err)
		}
	}
	// Admins do manage everyone else.
	if _, err := run(t, f, "al", setRole, SetRole{Actor: "bo", Role: identity.Viewer}); err != nil {
		t.Fatal(err)
	}
}

func TestATenantAlwaysHasAnOwner(t *testing.T) {
	f := newFake(map[string]identity.Role{"ann": identity.Owner, "bo": identity.Member})
	if _, err := run(t, f, "ann", func(h *handlers) catalog.Handler[Leave] { return h.leave }, Leave{}); code(err) != catalog.CodeInvalid {
		t.Fatalf("last owner leaves: %v", err)
	}
	if _, err := run(t, f, "ann", func(h *handlers) catalog.Handler[SetRole] { return h.setRole }, SetRole{Actor: "ann", Role: identity.Admin}); code(err) != catalog.CodeInvalid {
		t.Fatalf("last owner steps down: %v", err)
	}
	f.members["bo"] = identity.Owner
	cmd, err := run(t, f, "ann", func(h *handlers) catalog.Handler[Leave] { return h.leave }, Leave{})
	if err != nil || len(cmd.Events()) != 1 {
		t.Fatalf("an owner of two leaves: %v", err)
	}
}

func TestInvites(t *testing.T) {
	f := newFake(map[string]identity.Role{"ann": identity.Owner})
	cmd, err := run(t, f, "ann", func(h *handlers) catalog.Handler[Invite] { return h.invite }, Invite{Email: " Bo@Example.com", Role: identity.Member})
	if err != nil {
		t.Fatal(err)
	}
	sent := cmd.Events()[0].Data.(InviteSent)
	if sent.Email != "bo@example.com" || !sent.Expires.After(time.Now().Add(InviteTTL-time.Minute)) {
		t.Fatalf("sent = %+v", sent)
	}
	inv := store.GetInviteRow{ID: sent.InviteID, TenantID: tid, Email: sent.Email, Role: sent.Role, ExpiresAt: stamp(sent.Expires), TenantName: "Acme"}
	f.invites[inv.ID] = inv

	// One pending invite per address.
	if _, err := run(t, f, "ann", func(h *handlers) catalog.Handler[Invite] { return h.invite }, Invite{Email: "bo@example.com", Role: identity.Viewer}); code(err) != catalog.CodeInvalid {
		t.Fatalf("second invite: %v", err)
	}
	// Only the invited address can accept.
	accept := func(h *handlers) catalog.Handler[AcceptInvite] { return h.acceptInvite }
	if _, err := run(t, f, "eve", accept, AcceptInvite{InviteID: inv.ID, Email: "eve@example.com"}); code(err) != catalog.CodeForbidden {
		t.Fatalf("wrong address: %v", err)
	}
	cmd, err = run(t, f, "bo", accept, AcceptInvite{InviteID: inv.ID, Email: "bo@example.com"})
	if err != nil {
		t.Fatal(err)
	}
	if got := names(cmd); len(got) != 2 || got[1] != "tenancy.member_added.v1" {
		t.Fatalf("accept = %v", got)
	}
	// A member accepting again just uses up the invite.
	f.members["bo"] = identity.Member
	cmd, err = run(t, f, "bo", accept, AcceptInvite{InviteID: inv.ID, Email: "bo@example.com"})
	if err != nil || len(cmd.Events()) != 1 {
		t.Fatalf("re-accept: %v %v", names(cmd), err)
	}
	// Expired invites can't be accepted.
	inv.ExpiresAt = stamp(time.Now().Add(-time.Second))
	f.invites[inv.ID] = inv
	if _, err := run(t, f, "cy", accept, AcceptInvite{InviteID: inv.ID, Email: "bo@example.com"}); code(err) != catalog.CodeNotFound {
		t.Fatalf("expired: %v", err)
	}
}
