// Package example is the template's reference module: a tiny shared notes list that
// exercises every platform mechanism end to end. It covers typed actions and
// events, deciders with optimistic concurrency, an atomic multi-event commit, a
// SQLite projection with sqlc queries, live stream partials, and progressive
// enhancement. On the client it uses the UI kit: a sortable list saved as ranks,
// a confirm dialog, a modal read straight from the event log (history), palette
// commands and search, a hotkey and a success toast.
//
// Everything is scoped to the caller's tenant: rows, subjects and streams. Viewers
// see the list but not the controls (CSS, via data-write), and the action policies
// refuse their writes regardless.
//
// Copy it to start a module, or delete the folder and its line in internal/app/app.go.
package example

import (
	"context"
	"database/sql"
	"embed"
	"encoding/json"
	"io/fs"
	"net/http"
	"slices"
	"time"

	"github.com/a-h/templ"

	"github.com/aaronl1011/letterbox/internal/app/example/store"
	"github.com/aaronl1011/letterbox/internal/platform/catalog"
	"github.com/aaronl1011/letterbox/internal/platform/eventlog"
	"github.com/aaronl1011/letterbox/internal/platform/httpx"
	"github.com/aaronl1011/letterbox/internal/platform/i18n"
	"github.com/aaronl1011/letterbox/internal/platform/id"
	"github.com/aaronl1011/letterbox/internal/platform/identity"
	"github.com/aaronl1011/letterbox/internal/platform/kernel"
	"github.com/aaronl1011/letterbox/internal/platform/projection"
	"github.com/aaronl1011/letterbox/internal/platform/stream"
	"github.com/aaronl1011/letterbox/internal/ui"
)

//go:embed migrations/*.sql
var migrations embed.FS

// Module wires the example into the kernel.
func Module() kernel.Module {
	return kernel.ModuleFunc{ID: "example", Fn: func(k *kernel.Kernel) error {
		sub, _ := fs.Sub(migrations, "migrations")
		k.DB.Migrations("example", sub)

		reads := store.New(k.DB.R)
		register(k.Catalog, &handlers{q: reads}, &queries{q: reads})
		project(k.Projector)
		live(k.Stream, reads)

		k.Handle("GET /example", k.RequireMember(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { page(w, r, k) })))
		k.Handle("GET /example/notes/{id}/history", k.RequireMember(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { history(w, r, k, reads) })))

		k.AddCommand(ui.Command{Label: "Notes", Href: "/example", Group: "Go to", Keywords: "example"})
		k.AddSearch(func(ctx context.Context, q string) ([]ui.Command, error) {
			who, _ := identity.From(ctx)
			if !who.InTenant() {
				return nil, nil
			}
			rows, err := reads.SearchNotes(ctx, store.SearchNotesParams{Tenant: who.Tenant, Query: q})
			out := make([]ui.Command, 0, len(rows))
			for _, n := range rows {
				out = append(out, ui.Command{Label: n.Title, Href: "/example#" + rowID(n.ID.String()), Group: "Note"})
			}
			return out, err
		})
		return nil
	}}
}

func page(w http.ResponseWriter, r *http.Request, k *kernel.Kernel) {
	who, _ := identity.From(r.Context())
	var notes []store.ListNotesRow
	var cursor uint64
	// One snapshot gives both the rows and the log position they reflect.
	err := k.DB.Read(r.Context(), func(tx *sql.Tx) error {
		var err error
		if notes, err = store.New(tx).ListNotes(r.Context(), who.Tenant); err != nil {
			return err
		}
		cursor, err = projection.Cursor(r.Context(), tx)
		return err
	})
	if err != nil {
		httpx.Error(w, r, err)
		return
	}
	httpx.Render(w, r, http.StatusOK, Page(notes, cursor))
}

// live renders events as stream partials. Rows are read back from the projection
// (already committed when the hub renders), so every partial shows current state.
func live(h *stream.Hub, q *store.Queries) {
	row := func(ctx context.Context, m catalog.Meta, view func(store.ListNotesRow) templ.Component) templ.Component {
		n, err := q.GetNote(ctx, store.GetNoteParams{Tenant: m.Tenant, ID: m.Aggregate})
		if err != nil {
			return nil // deleted since; a later event says so
		}
		return view(store.ListNotesRow(n))
	}
	stream.On(h, Channel, func(ctx context.Context, e catalog.Event[NoteCreated]) templ.Component {
		return row(ctx, e.Meta, appended)
	})
	stream.On(h, Channel, func(ctx context.Context, e catalog.Event[NoteRenamed]) templ.Component {
		return row(ctx, e.Meta, morphed)
	})
	stream.On(h, Channel, func(ctx context.Context, e catalog.Event[NoteDoneSet]) templ.Component {
		return row(ctx, e.Meta, morphed)
	})
	stream.On(h, Channel, func(ctx context.Context, e catalog.Event[NoteAttached]) templ.Component {
		return row(ctx, e.Meta, attached)
	})
	stream.On(h, Channel, func(ctx context.Context, e catalog.Event[NoteMoved]) templ.Component {
		notes, err := q.ListNotes(ctx, e.Tenant)
		if err != nil {
			return nil
		}
		return reordered(notes)
	})
	stream.On(h, Channel, func(_ context.Context, e catalog.Event[NoteDeleted]) templ.Component {
		return removed(e.Data.NoteID.String())
	})
}

// entry is one line of a note's history.
type entry struct {
	Who  string
	What i18n.Msg
	At   time.Time
}

// history reads a note's events from the log (the source of truth), so it shows
// every change, including ones no projection keeps. It opens as a dialog from the
// list (ui.OpenModal) and is a page of its own without JavaScript.
func history(w http.ResponseWriter, r *http.Request, k *kernel.Kernel, q *store.Queries) {
	who, _ := identity.From(r.Context())
	noteID, err := id.Parse(r.PathValue("id"))
	if err != nil {
		http.NotFound(w, r)
		return
	}
	n, err := q.GetNote(r.Context(), store.GetNoteParams{Tenant: who.Tenant, ID: noteID})
	if err != nil {
		http.NotFound(w, r) // only this tenant's live notes
		return
	}
	envs, err := k.Events.Read(r.Context(), eventlog.AggregateFilter(who.Tenant, noteID), 1, uint64(n.Version))
	if err != nil {
		httpx.Error(w, r, err)
		return
	}
	entries := make([]entry, 0, len(envs))
	for _, env := range envs {
		name := env.Actor
		if u, err := k.Users.User(r.Context(), env.Actor); err == nil {
			name = u.Label()
		}
		entries = append(entries, entry{Who: name, What: describe(env), At: env.Time})
	}
	slices.Reverse(entries) // newest first
	httpx.Render(w, r, http.StatusOK, historyModal(httpx.IsHTMX(r), n, entries))
}

func describe(env catalog.Envelope) i18n.Msg {
	var d struct {
		Title string `json:"title"`
		Done  bool   `json:"done"`
		File  struct {
			Name string `json:"name"`
		} `json:"file"`
	}
	_ = json.Unmarshal(env.Data, &d)
	switch env.Name {
	case "example.created.v1":
		return msg.DidCreated(d.Title)
	case "example.renamed.v1":
		return msg.DidRenamed(d.Title)
	case "example.done_set.v1":
		if d.Done {
			return msg.DidDone()
		}
		return msg.DidUndone()
	case "example.moved.v1":
		return msg.DidMoved()
	case "example.attached.v1":
		return msg.DidAttached(d.File.Name)
	}
	return i18n.Msg{Key: env.Name}
}

func historyURL(noteID string) string { return "/example/notes/" + noteID + "/history" }

func rowID(noteID string) string { return "note-" + noteID }

func boolStr(b bool) string {
	if b {
		return "true"
	}
	return "false"
}
