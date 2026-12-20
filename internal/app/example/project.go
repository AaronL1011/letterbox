package example

import (
	"context"
	"database/sql"
	"encoding/json"
	"time"

	"github.com/aaronl1011/letterbox/internal/app/example/store"
	"github.com/aaronl1011/letterbox/internal/platform/blob"
	"github.com/aaronl1011/letterbox/internal/platform/catalog"
	"github.com/aaronl1011/letterbox/internal/platform/projection"
)

// Projections apply facts to the read model. They're deterministic, they don't
// validate, and they touch only this module's tables. Each mergeable field keeps
// the clock of its last write (e.Clock), which handlers compare with Cmd.Newer.

func project(p *projection.Projector) {
	projection.On(p, func(ctx context.Context, tx *sql.Tx, e catalog.Event[NoteCreated]) error {
		return store.New(tx).InsertNote(ctx, store.InsertNoteParams{
			Tenant: e.Tenant, ID: e.Data.NoteID, Title: e.Data.Title, Rank: e.Data.Rank,
			Version: int64(e.Seq), CreatedAt: ts(e.Time), UpdatedAt: ts(e.Time), Clock: e.Clock,
		})
	})
	projection.On(p, func(ctx context.Context, tx *sql.Tx, e catalog.Event[NoteRenamed]) error {
		return store.New(tx).RenameNote(ctx, store.RenameNoteParams{
			Title: e.Data.Title, Clock: e.Clock, Version: int64(e.Seq), UpdatedAt: ts(e.Time), Tenant: e.Tenant, ID: e.Data.NoteID,
		})
	})
	projection.On(p, func(ctx context.Context, tx *sql.Tx, e catalog.Event[NoteDoneSet]) error {
		return store.New(tx).SetNoteDone(ctx, store.SetNoteDoneParams{
			Done: e.Data.Done, Clock: e.Clock, Version: int64(e.Seq), UpdatedAt: ts(e.Time), Tenant: e.Tenant, ID: e.Data.NoteID,
		})
	})
	projection.On(p, func(ctx context.Context, tx *sql.Tx, e catalog.Event[NoteMoved]) error {
		return store.New(tx).SetNoteRank(ctx, store.SetNoteRankParams{
			Rank: e.Data.Rank, Clock: e.Clock, Version: int64(e.Seq), UpdatedAt: ts(e.Time), Tenant: e.Tenant, ID: e.Data.NoteID,
		})
	})
	projection.On(p, func(ctx context.Context, tx *sql.Tx, e catalog.Event[NoteAttached]) error {
		b, err := json.Marshal(e.Data.File)
		if err != nil {
			return err
		}
		return store.New(tx).AttachToNote(ctx, store.AttachToNoteParams{
			Attachment: string(b), Version: int64(e.Seq), UpdatedAt: ts(e.Time), Tenant: e.Tenant, ID: e.Data.NoteID,
		})
	})
	projection.On(p, func(ctx context.Context, tx *sql.Tx, e catalog.Event[NoteDeleted]) error {
		return store.New(tx).DeleteNote(ctx, store.DeleteNoteParams{Tenant: e.Tenant, ID: e.Data.NoteID})
	})
}

// attachment reads the attachment column.
func attachment(col string) blob.File {
	var f blob.File
	if col != "" {
		_ = json.Unmarshal([]byte(col), &f)
	}
	return f
}

func ts(t time.Time) string { return t.UTC().Format(time.RFC3339Nano) }
