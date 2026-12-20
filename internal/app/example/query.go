package example

import (
	"context"
	"strings"

	"github.com/a-h/templ"

	"github.com/aaronl1011/letterbox/internal/app/example/store"
	"github.com/aaronl1011/letterbox/internal/platform/identity"
)

// Queries answer reads for agents (catalog.DefineQuery). A query that returns a
// templ.Component is a view: an assistant shows it in the conversation, rendered
// with current data each time it's seen.
type queries struct{ q *store.Queries }

func (q *queries) find(ctx context.Context, who identity.Principal, f FindNotes) ([]NoteInfo, error) {
	rows, err := q.match(ctx, who, f)
	out := make([]NoteInfo, len(rows))
	for i, n := range rows {
		out[i] = NoteInfo{NoteID: n.ID, Title: n.Title, Done: n.Done}
	}
	return out, err
}

func (q *queries) show(ctx context.Context, who identity.Principal, f ShowNotes) (templ.Component, error) {
	rows, err := q.match(ctx, who, FindNotes(f))
	if err != nil {
		return nil, err
	}
	return notesView(rows), nil
}

func (q *queries) match(ctx context.Context, who identity.Principal, f FindNotes) ([]store.ListNotesRow, error) {
	rows, err := q.q.ListNotes(ctx, who.Tenant)
	if err != nil {
		return nil, err
	}
	out := rows[:0]
	for _, n := range rows {
		if (f.Done == nil || n.Done == *f.Done) && (f.Text == "" || strings.Contains(strings.ToLower(n.Title), strings.ToLower(f.Text))) {
			out = append(out, n)
		}
	}
	return out, nil
}
