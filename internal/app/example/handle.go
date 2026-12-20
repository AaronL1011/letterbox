package example

import (
	"context"
	"database/sql"
	"errors"

	"github.com/aaronl1011/letterbox/internal/app/example/store"
	"github.com/aaronl1011/letterbox/internal/platform/catalog"
	"github.com/aaronl1011/letterbox/internal/platform/id"
	"github.com/aaronl1011/letterbox/internal/platform/rank"
)

// Handlers decide. They read the projection, declare the version they decided on,
// and emit events. If another writer got there first, the dispatcher re-runs them on
// fresh state.
//
// Rename, done and move can be queued offline and arrive late, so each merges by
// last-writer-wins per field: a change older than the field's last write is a
// no-op (c.Newer). Deletes always win; a late change to a deleted note is refused.

// reader is the read side handlers need (an interface, so tests can fake it).
type reader interface {
	GetNote(ctx context.Context, arg store.GetNoteParams) (store.GetNoteRow, error)
	ListDoneNotes(ctx context.Context, tenant string) ([]store.ListDoneNotesRow, error)
	ListNotes(ctx context.Context, tenant string) ([]store.ListNotesRow, error)
	LastRank(ctx context.Context, tenant string) (string, error)
}

type handlers struct{ q reader }

func (h *handlers) create(ctx context.Context, c *catalog.Cmd, a CreateNote) error {
	noteID := a.NoteID
	if noteID.IsZero() {
		noteID = c.ActionID // deterministic: a retried action yields the same note
	}
	r, err := h.newRank(ctx, c.Tenant, a.After)
	if err != nil {
		return err
	}
	c.ExpectNew(noteID)
	c.Emit(noteID, NoteCreated{NoteID: noteID, Title: a.Title, Rank: r})
	return nil
}

// newRank places a new note just after another, or last: if that note is gone,
// or ranks too close to fit between (notes from before ranks existed).
func (h *handlers) newRank(ctx context.Context, tenant string, after id.ID) (string, error) {
	if !after.IsZero() {
		rows, err := h.q.ListNotes(ctx, tenant)
		if err != nil {
			return "", err
		}
		for i, n := range rows {
			if n.ID != after {
				continue
			}
			next := ""
			if i+1 < len(rows) {
				next = rows[i+1].Rank
			}
			if r, err := rank.Between(n.Rank, next); err == nil && n.Rank != "" {
				return r, nil
			}
			break
		}
	}
	last, err := h.q.LastRank(ctx, tenant)
	if err != nil {
		return "", err
	}
	return rank.After(last)
}

// move puts the note at its new place in the list as shown (rank, then ID).
// rank.Move gives it a rank between its new neighbours, repairing ranks that
// can't order the result (notes from before ranks existed, ties): usually one
// event, plus one per note a repair re-ranks, in the same atomic commit.
func (h *handlers) move(ctx context.Context, c *catalog.Cmd, a MoveNote) error {
	rows, err := h.q.ListNotes(ctx, c.Tenant)
	if err != nil {
		return err
	}
	items := make([]rank.Item[id.ID], len(rows))
	versions := make(map[id.ID]int64, len(rows))
	for i, n := range rows {
		items[i] = rank.Item[id.ID]{Key: n.ID, Rank: n.Rank}
		versions[n.ID] = n.Version
		if n.ID == a.NoteID && !c.Newer(n.RankClock) {
			return nil // moved again since this was decided; the later move stands
		}
	}
	changes, err := rank.Move(items, a.NoteID, a.After)
	switch {
	case errors.Is(err, rank.ErrNoItem):
		return catalog.NotFound("note not found")
	case errors.Is(err, rank.ErrNoAfter):
		return catalog.NotFound("the note to move after wasn't found")
	case err != nil:
		return err
	}
	for _, ch := range changes {
		c.Expect(ch.Key, uint64(versions[ch.Key]))
		c.Emit(ch.Key, NoteMoved{NoteID: ch.Key, Rank: ch.Rank})
	}
	return nil
}

func (h *handlers) rename(ctx context.Context, c *catalog.Cmd, a RenameNote) error {
	n, err := h.get(ctx, c, a.NoteID)
	if err != nil {
		return err
	}
	if n.Title == a.Title || !c.Newer(n.TitleClock) {
		return nil // no change, or renamed later by someone else
	}
	c.Expect(n.ID, uint64(n.Version))
	c.Emit(n.ID, NoteRenamed{NoteID: n.ID, Title: a.Title})
	return nil
}

func (h *handlers) setDone(ctx context.Context, c *catalog.Cmd, a SetNoteDone) error {
	n, err := h.get(ctx, c, a.NoteID)
	if err != nil {
		return err
	}
	if n.Done == a.Done || !c.Newer(n.DoneClock) {
		return nil
	}
	c.Expect(n.ID, uint64(n.Version))
	c.Emit(n.ID, NoteDoneSet{NoteID: n.ID, Done: a.Done})
	return nil
}

func (h *handlers) attach(ctx context.Context, c *catalog.Cmd, a AttachFile) error {
	n, err := h.get(ctx, c, a.NoteID)
	if err != nil {
		return err
	}
	if attachment(n.Attachment) == a.File {
		return nil
	}
	c.Expect(n.ID, uint64(n.Version))
	c.Emit(n.ID, NoteAttached{NoteID: n.ID, File: a.File})
	return nil
}

func (h *handlers) delete(ctx context.Context, c *catalog.Cmd, a DeleteNote) error {
	n, err := h.get(ctx, c, a.NoteID)
	if err != nil {
		return err
	}
	c.Expect(n.ID, uint64(n.Version))
	c.Emit(n.ID, NoteDeleted{NoteID: n.ID})
	return nil
}

func (h *handlers) clearDone(ctx context.Context, c *catalog.Cmd, _ ClearDone) error {
	done, err := h.q.ListDoneNotes(ctx, c.Tenant)
	if err != nil {
		return err
	}
	for _, n := range done { // one atomic batch: all are deleted, or none
		c.Expect(n.ID, uint64(n.Version))
		c.Emit(n.ID, NoteDeleted{NoteID: n.ID})
	}
	return nil
}

func (h *handlers) get(ctx context.Context, c *catalog.Cmd, noteID id.ID) (store.GetNoteRow, error) {
	n, err := h.q.GetNote(ctx, store.GetNoteParams{Tenant: c.Tenant, ID: noteID})
	if errors.Is(err, sql.ErrNoRows) {
		return n, catalog.NotFound("note not found")
	}
	return n, err
}
