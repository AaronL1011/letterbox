package example

import (
	"github.com/aaronl1011/letterbox/internal/platform/blob"
	"github.com/aaronl1011/letterbox/internal/platform/catalog"
	"github.com/aaronl1011/letterbox/internal/platform/id"
)

// The module's wire contract. Changing a message's shape means adding a .v2 beside it.

// ---- Actions (requests to change) ----

// CreateNote adds a note. NoteID is optional, and it defaults to the action ID, so
// a client that wants to reference the note before the server answers (offline,
// optimistic UI) can choose the ID up front.
type CreateNote struct {
	NoteID id.ID  `json:"note_id,omitzero" doc:"Client-chosen UUIDv7; defaults to the action ID"`
	Title  string `json:"title" doc:"What the note says (1–200 characters)"`
	After  id.ID  `json:"after,omitzero" doc:"The note it goes just after; last if empty"`
}

func (a CreateNote) Validate() error {
	var c catalog.Check
	c.Required("title", a.Title)
	c.MaxLen("title", a.Title, 200)
	return c.Err()
}

// RenameNote changes a note's title.
type RenameNote struct {
	NoteID id.ID  `json:"note_id" doc:"Which note: its ID, from finding it"`
	Title  string `json:"title" doc:"New title (1–200 characters)"`
}

func (a RenameNote) Validate() error {
	var c catalog.Check
	c.ID("note_id", a.NoteID)
	c.Required("title", a.Title)
	c.MaxLen("title", a.Title, 200)
	return c.Err()
}

// SetNoteDone marks a note done or not done. It's a value, not a toggle, so repeats
// and offline replays are harmless.
type SetNoteDone struct {
	NoteID id.ID `json:"note_id" doc:"Which note: its ID, from finding it"`
	Done   bool  `json:"done"`
}

func (a SetNoteDone) Validate() error {
	var c catalog.Check
	c.ID("note_id", a.NoteID)
	return c.Err()
}

// DeleteNote removes a note.
type DeleteNote struct {
	NoteID id.ID `json:"note_id" doc:"Which note: its ID, from finding it"`
}

func (a DeleteNote) Validate() error {
	var c catalog.Check
	c.ID("note_id", a.NoteID)
	return c.Err()
}

// ClearDone deletes every done note in one atomic commit.
type ClearDone struct{}

// MoveNote puts a note right after another one (After), or first (After empty).
// Naming the neighbour rather than an index keeps concurrent moves meaningful.
type MoveNote struct {
	NoteID id.ID `json:"note_id" doc:"Which note: its ID, from finding it"`
	After  id.ID `json:"after,omitzero" doc:"The ID of the note it should follow; empty for first"`
}

func (a MoveNote) Validate() error {
	var c catalog.Check
	c.ID("note_id", a.NoteID)
	if a.After == a.NoteID {
		c.Add("after", "can't be the note itself")
	}
	return c.Err()
}

// AttachFile attaches a file to a note, replacing any it had. From a form, the
// file is the multipart part named "file"; as JSON, it names a file already
// uploaded (POST /files). The accept and max tags are checked as it's stored.
type AttachFile struct {
	NoteID id.ID     `json:"note_id" doc:"Which note: its ID, from finding it"`
	File   blob.File `json:"file" accept:"image/*,application/pdf,text/*" max:"10MB" doc:"An image, PDF or text file, up to 10 MB"`
}

func (a AttachFile) Validate() error {
	var c catalog.Check
	c.ID("note_id", a.NoteID)
	if a.File.IsZero() {
		c.Add("file", "choose a file")
	}
	return c.Err()
}

// ---- Queries (reads, for agents) ----

// FindNotes lists notes, optionally only those whose title contains Text, or
// only done or not-done ones.
type FindNotes struct {
	Text string `json:"text,omitempty" doc:"Only notes whose title contains this (any case)"`
	Done *bool  `json:"done,omitempty" doc:"Only done (true) or not-done (false) notes"`
}

// NoteInfo is a note as a query returns it, in list order.
type NoteInfo struct {
	NoteID id.ID  `json:"note_id"`
	Title  string `json:"title"`
	Done   bool   `json:"done"`
}

// ShowNotes shows notes to the person (a view): the same filters as FindNotes.
type ShowNotes FindNotes

// ---- Events (facts) ----

type NoteCreated struct {
	NoteID id.ID  `json:"note_id"`
	Title  string `json:"title"`
	Rank   string `json:"rank,omitempty"` // added after v1 shipped: optional, so old events still decode
}

type NoteRenamed struct {
	NoteID id.ID  `json:"note_id"`
	Title  string `json:"title"`
}

type NoteDoneSet struct {
	NoteID id.ID `json:"note_id"`
	Done   bool  `json:"done"`
}

type NoteDeleted struct {
	NoteID id.ID `json:"note_id"`
}

// NoteAttached names the note's file (the bytes are in the file store).
type NoteAttached struct {
	NoteID id.ID     `json:"note_id"`
	File   blob.File `json:"file"`
}

type NoteMoved struct {
	NoteID id.ID  `json:"note_id"`
	Rank   string `json:"rank"`
}

func register(c *catalog.Catalog, h *handlers, q *queries) {
	// Offline: these apply at once in the page and queue while offline (the synced
	// collection "notes" in views.templ). Clear done needs the server: it acts on
	// whatever is done when it runs.
	//
	// Agents: they may add, edit and reorder notes directly; deleting asks the
	// person first (catalog.Confirm).
	direct, confirm := catalog.Agent(catalog.Direct), catalog.Agent(catalog.Confirm)
	catalog.DefineAction(c, "example.create.v1", h.create, catalog.Doc("Create a note"),
		catalog.Offline(catalog.InsertAfter("notes", "note_id", "after")), direct)
	catalog.DefineAction(c, "example.rename.v1", h.rename, catalog.Doc("Rename a note"),
		catalog.Offline(catalog.Update("notes", "note_id")), direct)
	catalog.DefineAction(c, "example.set_done.v1", h.setDone, catalog.Doc("Mark a note done or not done"),
		catalog.Offline(catalog.Update("notes", "note_id")), direct)
	catalog.DefineAction(c, "example.delete.v1", h.delete, catalog.Doc("Delete a note"),
		catalog.Offline(catalog.Delete("notes", "note_id")), confirm)
	catalog.DefineAction(c, "example.clear_done.v1", h.clearDone, catalog.Doc("Delete all done notes"),
		catalog.Success(msg.Cleared().Key), confirm)
	catalog.DefineAction(c, "example.move.v1", h.move, catalog.Doc("Move a note to just after another one, or to the top"),
		catalog.Offline(catalog.Move("notes", "note_id", "after")), direct)
	// Agents can't attach: they have no file to give (the default, catalog.Never).
	catalog.DefineAction(c, "example.attach.v1", h.attach, catalog.Doc("Attach a file to a note"),
		catalog.Success(msg.Attached().Key))

	catalog.DefineQuery(c, "example.find.v1", q.find, catalog.Doc("Find notes, with their IDs"), direct)
	catalog.DefineQuery(c, "example.show.v1", q.show, catalog.Doc("Show notes"), direct)

	catalog.DefineEvent[NoteCreated](c, "example.created.v1")
	catalog.DefineEvent[NoteRenamed](c, "example.renamed.v1")
	catalog.DefineEvent[NoteDoneSet](c, "example.done_set.v1")
	catalog.DefineEvent[NoteDeleted](c, "example.deleted.v1")
	catalog.DefineEvent[NoteMoved](c, "example.moved.v1")
	catalog.DefineEvent[NoteAttached](c, "example.attached.v1")
}
