package example

import (
	"cmp"
	"context"
	"database/sql"
	"errors"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/aaronl1011/letterbox/internal/app/example/store"
	"github.com/aaronl1011/letterbox/internal/platform/catalog"
	"github.com/aaronl1011/letterbox/internal/platform/hlc"
	"github.com/aaronl1011/letterbox/internal/platform/id"
	"github.com/aaronl1011/letterbox/internal/platform/identity"
)

// Deciders are plain functions: given state, when an action runs, then these events
// are emitted under these expectations. No database, no bus.

type fakeReader map[id.ID]store.GetNoteRow

func (f fakeReader) GetNote(_ context.Context, p store.GetNoteParams) (store.GetNoteRow, error) {
	n, ok := f[p.ID]
	if !ok {
		return n, sql.ErrNoRows
	}
	return n, nil
}

func (f fakeReader) ListDoneNotes(context.Context, string) ([]store.ListDoneNotesRow, error) {
	var out []store.ListDoneNotesRow
	for _, n := range f {
		if n.Done {
			out = append(out, store.ListDoneNotesRow{ID: n.ID, Version: n.Version})
		}
	}
	return out, nil
}

func (f fakeReader) LastRank(context.Context, string) (string, error) {
	last := ""
	for _, n := range f {
		last = max(last, n.Rank)
	}
	return last, nil
}

func (f fakeReader) ListNotes(context.Context, string) ([]store.ListNotesRow, error) {
	var out []store.ListNotesRow
	for _, n := range f {
		out = append(out, store.ListNotesRow(n))
	}
	slices.SortFunc(out, func(a, b store.ListNotesRow) int {
		return cmp.Or(strings.Compare(a.Rank, b.Rank), strings.Compare(a.ID.String(), b.ID.String()))
	})
	return out, nil
}

var testClock = hlc.New("test", nil)

func run[A any](t *testing.T, state fakeReader, fn func(*handlers) catalog.Handler[A], a A) (*catalog.Cmd, error) {
	t.Helper()
	return runAt(t, testClock.Now(), state, fn, a)
}

// runAt runs an action stamped with clock (when it was made).
func runAt[A any](t *testing.T, clock string, state fakeReader, fn func(*handlers) catalog.Handler[A], a A) (*catalog.Cmd, error) {
	t.Helper()
	c := catalog.New()
	h := &handlers{q: state}
	register(c, h, &queries{})
	cmd := catalog.NewCmd(c, id.New(), "test", identity.Principal{Actor: "tester", Tenant: "t1", Role: identity.Member}, time.Now())
	cmd.Clock = clock
	err := fn(h)(t.Context(), cmd, a)
	if err == nil {
		err = cmd.Err()
	}
	return cmd, err
}

func TestCreateDefaultsIDToAction(t *testing.T) {
	cmd, err := run(t, fakeReader{}, func(h *handlers) catalog.Handler[CreateNote] { return h.create }, CreateNote{Title: "hi"})
	if err != nil {
		t.Fatal(err)
	}
	evs := cmd.Events()
	if len(evs) != 1 || evs[0].Aggregate != cmd.ActionID {
		t.Fatalf("events = %+v", evs)
	}
	if v, ok := cmd.Expectations()[cmd.ActionID]; !ok || v != 0 {
		t.Fatalf("want ExpectNew, got %v", cmd.Expectations())
	}
}

// A note added after another goes between it and the next; after one that's gone,
// last.
func TestCreateAfterAnother(t *testing.T) {
	a, b := id.New(), id.New()
	state := fakeReader{a: {ID: a, Rank: "a0"}, b: {ID: b, Rank: "a1"}}
	for _, tc := range []struct {
		after    id.ID
		min, max string
	}{{a, "a0", "a1"}, {b, "a1", "~"}, {id.New(), "a1", "~"}, {id.ID{}, "a1", "~"}} {
		cmd, err := run(t, state, func(h *handlers) catalog.Handler[CreateNote] { return h.create }, CreateNote{Title: "hi", After: tc.after})
		if err != nil {
			t.Fatal(err)
		}
		r := cmd.Events()[0].Data.(NoteCreated).Rank
		if r <= tc.min || r >= tc.max {
			t.Errorf("after %v: rank %q, want between %q and %q", tc.after, r, tc.min, tc.max)
		}
	}
}

func TestRenameExpectsCurrentVersion(t *testing.T) {
	n := id.New()
	state := fakeReader{n: {ID: n, Title: "old", Version: 7}}
	cmd, err := run(t, state, func(h *handlers) catalog.Handler[RenameNote] { return h.rename }, RenameNote{NoteID: n, Title: "new"})
	if err != nil {
		t.Fatal(err)
	}
	if cmd.Expectations()[n] != 7 {
		t.Fatalf("expect = %v", cmd.Expectations())
	}
	if got := cmd.Events()[0].Data.(NoteRenamed).Title; got != "new" {
		t.Fatalf("title = %q", got)
	}
}

func TestRenameUnchangedEmitsNothing(t *testing.T) {
	n := id.New()
	state := fakeReader{n: {ID: n, Title: "same", Version: 3}}
	cmd, err := run(t, state, func(h *handlers) catalog.Handler[RenameNote] { return h.rename }, RenameNote{NoteID: n, Title: "same"})
	if err != nil || len(cmd.Events()) != 0 {
		t.Fatalf("err=%v events=%v", err, cmd.Events())
	}
}

func TestMissingNoteIsNotFound(t *testing.T) {
	_, err := run(t, fakeReader{}, func(h *handlers) catalog.Handler[DeleteNote] { return h.delete }, DeleteNote{NoteID: id.New()})
	var e *catalog.Error
	if !errors.As(err, &e) || e.Code != catalog.CodeNotFound {
		t.Fatalf("err = %v", err)
	}
}

func TestClearDoneEmitsOnePerDoneNote(t *testing.T) {
	a, b, c := id.New(), id.New(), id.New()
	state := fakeReader{
		a: {ID: a, Done: true, Version: 1},
		b: {ID: b, Done: false, Version: 2},
		c: {ID: c, Done: true, Version: 3},
	}
	cmd, err := run(t, state, func(h *handlers) catalog.Handler[ClearDone] { return h.clearDone }, ClearDone{})
	if err != nil {
		t.Fatal(err)
	}
	if len(cmd.Events()) != 2 || cmd.Expectations()[a] != 1 || cmd.Expectations()[c] != 3 {
		t.Fatalf("events=%v expects=%v", cmd.Events(), cmd.Expectations())
	}
}

func TestValidation(t *testing.T) {
	c := catalog.New()
	register(c, &handlers{q: fakeReader{}}, &queries{})
	def, _ := c.LookupAction("example.create.v1")
	for _, payload := range []string{`{"title":""}`, `{"title":"` + string(make([]byte, 201)) + `"}`, `{"nope":1}`, `[]`} {
		if _, err := def.Decode([]byte(payload)); err == nil {
			t.Errorf("%s: want error", payload)
		}
	}
	if _, err := def.Decode([]byte(`{"title":"ok"}`)); err != nil {
		t.Fatal(err)
	}
}

func TestCreateGoesLast(t *testing.T) {
	a := id.New()
	cmd, err := run(t, fakeReader{a: {ID: a, Rank: "a3"}}, func(h *handlers) catalog.Handler[CreateNote] { return h.create }, CreateNote{Title: "hi"})
	if err != nil {
		t.Fatal(err)
	}
	if e := cmd.Events()[0].Data.(NoteCreated); e.Rank <= "a3" {
		t.Fatalf("rank %q isn't after a3", e.Rank)
	}
}

// notes builds a fake list with these ranks, in ID order (so ties sort as listed).
func notes(ranks ...string) (fakeReader, []id.ID) {
	f := fakeReader{}
	var ids []id.ID
	for i, r := range ranks {
		n := id.New()
		f[n] = store.GetNoteRow{ID: n, Rank: r, Version: int64(10 + i)}
		ids = append(ids, n)
	}
	return f, ids
}

// moveAndApply runs a move and applies its events to the fake, returning the new
// order as indexes into ids.
func moveAndApply(t *testing.T, f fakeReader, ids []id.ID, a MoveNote) []int {
	t.Helper()
	cmd, err := run(t, f, func(h *handlers) catalog.Handler[MoveNote] { return h.move }, a)
	if err != nil {
		t.Fatal(err)
	}
	for _, e := range cmd.Events() {
		m := e.Data.(NoteMoved)
		if cmd.Expectations()[m.NoteID] != uint64(f[m.NoteID].Version) {
			t.Fatalf("%v moved without expecting its version", m.NoteID)
		}
		n := f[m.NoteID]
		n.Rank = m.Rank
		f[m.NoteID] = n
	}
	rows, _ := f.ListNotes(t.Context(), "")
	var out []int
	for _, r := range rows {
		out = append(out, slices.Index(ids, r.ID))
	}
	return out
}

func TestMoveRanksBetweenNeighbours(t *testing.T) {
	f, ids := notes("a0", "a1", "a2")
	cmd, _ := run(t, f, func(h *handlers) catalog.Handler[MoveNote] { return h.move }, MoveNote{NoteID: ids[2], After: ids[0]})
	if len(cmd.Events()) != 1 {
		t.Fatalf("a plain move is one event, got %d", len(cmd.Events()))
	}
	if got := moveAndApply(t, f, ids, MoveNote{NoteID: ids[2], After: ids[0]}); !slices.Equal(got, []int{0, 2, 1}) {
		t.Fatalf("order = %v", got)
	}
	if got := moveAndApply(t, f, ids, MoveNote{NoteID: ids[1]}); !slices.Equal(got, []int{1, 0, 2}) {
		t.Fatalf("to the top: %v", got)
	}
	if got := moveAndApply(t, f, ids, MoveNote{NoteID: ids[1], After: ids[2]}); !slices.Equal(got, []int{0, 2, 1}) {
		t.Fatalf("to the end: %v", got)
	}

	// A tie is repaired locally, not by re-ranking everything after it.
	tf, tids := notes("a0", "a1", "a1", "a2", "a3", "a4")
	cmd, _ = run(t, tf, func(h *handlers) catalog.Handler[MoveNote] { return h.move }, MoveNote{NoteID: tids[0], After: tids[1]})
	if len(cmd.Events()) != 2 {
		t.Fatalf("tie repair: %d events, want 2 (the moved note and its tied neighbour)", len(cmd.Events()))
	}

	cmd, _ = run(t, f, func(h *handlers) catalog.Handler[MoveNote] { return h.move }, MoveNote{NoteID: ids[2], After: ids[0]})
	if len(cmd.Events()) != 0 {
		t.Fatalf("no-op move emitted %+v", cmd.Events())
	}
	if _, err := run(t, f, func(h *handlers) catalog.Handler[MoveNote] { return h.move }, MoveNote{NoteID: ids[0], After: id.New()}); catalog.AsError(err).Code != catalog.CodeNotFound {
		t.Fatalf("unknown neighbour: %v", err)
	}
}

// Notes from before ranks existed all have rank "", and notes created at once can
// tie. Moves still land where asked, repairing ranks as they go.
func TestMoveRepairsEmptyAndTiedRanks(t *testing.T) {
	for _, c := range []struct {
		name  string
		ranks []string
		move  func(ids []id.ID) MoveNote
		want  []int
	}{
		{"empty, to top", []string{"", "", ""}, func(ids []id.ID) MoveNote { return MoveNote{NoteID: ids[2]} }, []int{2, 0, 1}},
		{"empty, to middle", []string{"", "", ""}, func(ids []id.ID) MoveNote { return MoveNote{NoteID: ids[0], After: ids[1]} }, []int{1, 0, 2}},
		{"empty, to end", []string{"", "", ""}, func(ids []id.ID) MoveNote { return MoveNote{NoteID: ids[0], After: ids[2]} }, []int{1, 2, 0}},
		{"empty then ranked", []string{"", "", "a0", "a1"}, func(ids []id.ID) MoveNote { return MoveNote{NoteID: ids[3], After: ids[0]} }, []int{0, 3, 1, 2}},
		{"tie", []string{"a0", "a1", "a1", "a2"}, func(ids []id.ID) MoveNote { return MoveNote{NoteID: ids[0], After: ids[1]} }, []int{1, 0, 2, 3}},
		{"tie, long tail", []string{"a0", "a0", "a1", "a2", "a3", "a4"}, func(ids []id.ID) MoveNote { return MoveNote{NoteID: ids[2]} }, []int{2, 0, 1, 3, 4, 5}},
	} {
		f, ids := notes(c.ranks...)
		if got := moveAndApply(t, f, ids, c.move(ids)); !slices.Equal(got, c.want) {
			t.Errorf("%s: order = %v, want %v", c.name, got, c.want)
		}
		// And the repaired list keeps working: the last note to the top.
		last := ids[c.want[len(c.want)-1]]
		got := moveAndApply(t, f, ids, MoveNote{NoteID: last})
		if got[0] != c.want[len(c.want)-1] || !slices.Equal(got[1:], c.want[:len(c.want)-1]) {
			t.Errorf("%s: then last to top = %v", c.name, got)
		}
	}
}

// A change made offline before someone else's, but synced after it, loses on that
// field and leaves the others alone.
func TestLateChangesLoseToLaterOnes(t *testing.T) {
	t1, t2, t3 := testClock.Now(), testClock.Now(), testClock.Now()
	n, other := id.New(), id.New()
	f := fakeReader{ // renamed and moved at t3, done last set at t1
		n:     {ID: n, Title: "theirs", Rank: "a1", Version: 7, TitleClock: t3, DoneClock: t1, RankClock: t3},
		other: {ID: other, Title: "other", Rank: "a0", Version: 2},
	}
	late := func(cmd *catalog.Cmd, err error) int {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
		return len(cmd.Events())
	}
	// Made at t2, arriving now.
	if n := late(runAt(t, t2, f, func(h *handlers) catalog.Handler[RenameNote] { return h.rename }, RenameNote{NoteID: n, Title: "mine"})); n != 0 {
		t.Fatal("a late rename overwrote a later one")
	}
	if n := late(runAt(t, t2, f, func(h *handlers) catalog.Handler[MoveNote] { return h.move }, MoveNote{NoteID: n})); n != 0 {
		t.Fatal("a late move overrode a later one")
	}
	if n := late(runAt(t, t2, f, func(h *handlers) catalog.Handler[SetNoteDone] { return h.setDone }, SetNoteDone{NoteID: n, Done: true})); n != 1 {
		t.Fatal("done was last set before t2, so the change should apply")
	}
	if n := late(run(t, f, func(h *handlers) catalog.Handler[RenameNote] { return h.rename }, RenameNote{NoteID: n, Title: "mine"})); n != 1 {
		t.Fatal("a newer rename should win")
	}
}
