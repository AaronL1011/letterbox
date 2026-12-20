package projection_test

import (
	"context"
	"database/sql"
	"errors"
	"sync"
	"testing"
	"testing/fstest"
	"time"

	"github.com/aaronl1011/letterbox/internal/app/example"
	"github.com/aaronl1011/letterbox/internal/platform/catalog"
	"github.com/aaronl1011/letterbox/internal/platform/jobs"
	"github.com/aaronl1011/letterbox/internal/platform/kernel"
	"github.com/aaronl1011/letterbox/internal/platform/kerneltest"
	"github.com/aaronl1011/letterbox/internal/platform/projection"
	"github.com/aaronl1011/letterbox/internal/platform/reactor"
)

// titles is a module added to an app that already has events: its own read model
// of note titles, and a reactor that must cover every note, earlier ones too.
type titles struct {
	files fstest.MapFS
	mu    sync.Mutex
	seen  map[string]bool // note IDs the reactor has handled
	early int             // times the reactor found the jobs queue not yet started
}

// remembered is the job the reactor queues for each note: catching up on start, it
// needs the queue running.
type remembered struct{ Note string }

func newTitles(migrations ...string) *titles {
	t := &titles{files: fstest.MapFS{}, seen: map[string]bool{}}
	names := []string{"0001_titles.sql", "0002_again.sql"}
	for i, m := range migrations {
		t.files[names[i]] = &fstest.MapFile{Data: []byte(m)}
	}
	return t
}

func (m *titles) module() kernel.Module {
	return kernel.ModuleFunc{ID: "titles", Fn: func(k *kernel.Kernel) error {
		k.DB.Migrations("titles", m.files)
		projection.On(k.Projector, func(ctx context.Context, tx *sql.Tx, e catalog.Event[example.NoteCreated]) error {
			_, err := tx.ExecContext(ctx, `INSERT INTO titles (id, title) VALUES (?, ?)`, e.Data.NoteID.String(), e.Data.Title)
			return err
		})
		jobs.Define(k.Jobs, "titles.remembered.v1", func(context.Context, jobs.Job[remembered]) error { return nil })
		reactor.On(k.Reactors, "titles-seen", func(ctx context.Context, e catalog.Event[example.NoteCreated]) error {
			_, err := k.Jobs.Enqueue(ctx, remembered{Note: e.Data.NoteID.String()})
			m.mu.Lock()
			defer m.mu.Unlock()
			if errors.Is(err, jobs.ErrNotStarted) {
				m.early++
			}
			if err != nil {
				return err
			}
			m.seen[e.Data.NoteID.String()] = true
			return nil
		}, reactor.FromStart())
		return nil
	}}
}

func (m *titles) reacted() int {
	m.mu.Lock()
	defer m.mu.Unlock()
	return len(m.seen)
}

func count(t *testing.T, h *kerneltest.Harness) int {
	t.Helper()
	var n int
	if err := h.K.DB.R.QueryRow(`SELECT count(*) FROM titles`).Scan(&n); err != nil {
		t.Fatal(err)
	}
	return n
}

const create = `CREATE TABLE titles (id TEXT PRIMARY KEY, title TEXT NOT NULL) STRICT;`

func TestAddedModuleSeesEarlierEvents(t *testing.T) {
	h := kerneltest.Start(t, example.Module())
	h.MustDo(t, "example.create.v1", map[string]any{"title": "one"})
	h.MustDo(t, "example.create.v1", map[string]any{"title": "two"})
	h.Stop(t)

	m := newTitles(create)
	h = kerneltest.StartIn(t, h.Dir, example.Module(), m.module())
	if n := count(t, h); n != 2 {
		t.Fatalf("rebuilt %d titles, want 2", n)
	}
	h.MustDo(t, "example.create.v1", map[string]any{"title": "three"})
	waitFor(t, func() bool { return count(t, h) == 3 && m.reacted() == 3 })
	if m.early != 0 {
		t.Errorf("the reactor ran before the jobs queue %d times", m.early)
	}
	h.Stop(t)

	// Once rebuilt, a restart replays nothing again (a second insert would fail).
	h = kerneltest.StartIn(t, h.Dir, example.Module(), m.module())
	if n := count(t, h); n != 3 {
		t.Fatalf("after restart %d titles, want 3", n)
	}
	h.Stop(t)

	// A migration marked "-- rebuild" refills the read model it empties.
	m2 := newTitles(create, "-- rebuild\nDELETE FROM titles;")
	h = kerneltest.StartIn(t, h.Dir, example.Module(), m2.module())
	if n := count(t, h); n != 3 {
		t.Fatalf("after a rebuild migration %d titles, want 3", n)
	}
}

func waitFor(t *testing.T, ok func() bool) {
	t.Helper()
	for deadline := time.Now().Add(5 * time.Second); !ok(); time.Sleep(5 * time.Millisecond) {
		if time.Now().After(deadline) {
			t.Fatal("timed out")
		}
	}
}
