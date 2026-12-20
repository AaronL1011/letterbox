package auth

import (
	"context"
	"database/sql"
	"time"

	"github.com/aaronl1011/letterbox/internal/modules/auth/store"
	"github.com/aaronl1011/letterbox/internal/platform/catalog"
	"github.com/aaronl1011/letterbox/internal/platform/projection"
)

func project(p *projection.Projector) {
	ts := func(m catalog.Meta) string { return m.Time.UTC().Format(time.RFC3339Nano) }
	projection.On(p, func(ctx context.Context, tx *sql.Tx, e catalog.Event[UserRegistered]) error {
		return store.New(tx).InsertUser(ctx, store.InsertUserParams{
			ID: e.Data.UserID, Email: e.Data.Email, Name: e.Data.Name, CreatedAt: ts(e.Meta), Version: int64(e.Seq),
		})
	})
	projection.On(p, func(ctx context.Context, tx *sql.Tx, e catalog.Event[UserRenamed]) error {
		return store.New(tx).RenameUser(ctx, store.RenameUserParams{Name: e.Data.Name, Version: int64(e.Seq), ID: e.Data.UserID})
	})
	projection.On(p, func(ctx context.Context, tx *sql.Tx, e catalog.Event[PasskeyAdded]) error {
		q := store.New(tx)
		if err := q.BumpUser(ctx, store.BumpUserParams{Version: int64(e.Seq), ID: e.Data.UserID}); err != nil {
			return err
		}
		return q.InsertPasskey(ctx, store.InsertPasskeyParams{
			ID: e.Data.CredentialID, UserID: e.Data.UserID, Name: e.Data.Name,
			Credential: string(e.Data.Credential), CreatedAt: ts(e.Meta),
		})
	})
	projection.On(p, func(ctx context.Context, tx *sql.Tx, e catalog.Event[PasskeyUsed]) error {
		q := store.New(tx)
		if err := q.BumpUser(ctx, store.BumpUserParams{Version: int64(e.Seq), ID: e.Data.UserID}); err != nil {
			return err
		}
		return q.TouchPasskey(ctx, store.TouchPasskeyParams{
			Credential: string(e.Data.Credential), LastUsedAt: sql.NullString{String: ts(e.Meta), Valid: true}, ID: e.Data.CredentialID,
		})
	})
	projection.On(p, func(ctx context.Context, tx *sql.Tx, e catalog.Event[PasskeyRemoved]) error {
		q := store.New(tx)
		if err := q.BumpUser(ctx, store.BumpUserParams{Version: int64(e.Seq), ID: e.Data.UserID}); err != nil {
			return err
		}
		return q.DeletePasskey(ctx, e.Data.CredentialID)
	})
}
