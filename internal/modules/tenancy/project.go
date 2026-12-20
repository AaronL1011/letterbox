package tenancy

import (
	"context"
	"database/sql"

	"github.com/aaronl1011/letterbox/internal/modules/tenancy/store"
	"github.com/aaronl1011/letterbox/internal/platform/catalog"
	"github.com/aaronl1011/letterbox/internal/platform/projection"
)

func project(p *projection.Projector) {
	projection.On(p, func(ctx context.Context, tx *sql.Tx, e catalog.Event[TenantCreated]) error {
		return store.New(tx).InsertTenant(ctx, store.InsertTenantParams{
			ID: e.Aggregate, Name: e.Data.Name, CreatedAt: stamp(e.Time), Version: int64(e.Seq),
		})
	})
	// on handles a later tenant event: bump the tenant's version, then apply it.
	on := func(apply func(ctx context.Context, q *store.Queries, m catalog.Meta) error) func(context.Context, *sql.Tx, catalog.Meta) error {
		return func(ctx context.Context, tx *sql.Tx, m catalog.Meta) error {
			q := store.New(tx)
			if err := q.BumpTenant(ctx, store.BumpTenantParams{Version: int64(m.Seq), ID: m.Aggregate}); err != nil {
				return err
			}
			return apply(ctx, q, m)
		}
	}
	projection.On(p, func(ctx context.Context, tx *sql.Tx, e catalog.Event[TenantRenamed]) error {
		return on(func(ctx context.Context, q *store.Queries, m catalog.Meta) error {
			return q.RenameTenant(ctx, store.RenameTenantParams{Name: e.Data.Name, Version: int64(m.Seq), ID: m.Aggregate})
		})(ctx, tx, e.Meta)
	})
	projection.On(p, func(ctx context.Context, tx *sql.Tx, e catalog.Event[MemberAdded]) error {
		return on(func(ctx context.Context, q *store.Queries, m catalog.Meta) error {
			return q.InsertMember(ctx, store.InsertMemberParams{TenantID: m.Aggregate, Actor: e.Data.Actor, Role: e.Data.Role, JoinedAt: stamp(m.Time)})
		})(ctx, tx, e.Meta)
	})
	projection.On(p, func(ctx context.Context, tx *sql.Tx, e catalog.Event[MemberRoleChanged]) error {
		return on(func(ctx context.Context, q *store.Queries, m catalog.Meta) error {
			return q.SetMemberRole(ctx, store.SetMemberRoleParams{Role: e.Data.Role, TenantID: m.Aggregate, Actor: e.Data.Actor})
		})(ctx, tx, e.Meta)
	})
	projection.On(p, func(ctx context.Context, tx *sql.Tx, e catalog.Event[MemberRemoved]) error {
		return on(func(ctx context.Context, q *store.Queries, m catalog.Meta) error {
			return q.DeleteMember(ctx, store.DeleteMemberParams{TenantID: m.Aggregate, Actor: e.Data.Actor})
		})(ctx, tx, e.Meta)
	})
	projection.On(p, func(ctx context.Context, tx *sql.Tx, e catalog.Event[InviteSent]) error {
		return on(func(ctx context.Context, q *store.Queries, m catalog.Meta) error {
			return q.InsertInvite(ctx, store.InsertInviteParams{
				ID: e.Data.InviteID, TenantID: m.Aggregate, Email: e.Data.Email, Role: e.Data.Role,
				InvitedBy: m.Actor, CreatedAt: stamp(m.Time), ExpiresAt: stamp(e.Data.Expires),
			})
		})(ctx, tx, e.Meta)
	})
	projection.On(p, func(ctx context.Context, tx *sql.Tx, e catalog.Event[InviteRevoked]) error {
		return on(func(ctx context.Context, q *store.Queries, _ catalog.Meta) error {
			return q.DeleteInvite(ctx, e.Data.InviteID)
		})(ctx, tx, e.Meta)
	})
	projection.On(p, func(ctx context.Context, tx *sql.Tx, e catalog.Event[InviteAccepted]) error {
		return on(func(ctx context.Context, q *store.Queries, _ catalog.Meta) error {
			return q.DeleteInvite(ctx, e.Data.InviteID)
		})(ctx, tx, e.Meta)
	})
}
