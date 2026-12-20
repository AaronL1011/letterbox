package reactor_test

import (
	"context"
	"errors"
	"sync"
	"testing"
	"time"

	"github.com/aaronl1011/letterbox/internal/app/example"
	"github.com/aaronl1011/letterbox/internal/platform/catalog"
	"github.com/aaronl1011/letterbox/internal/platform/kernel"
	"github.com/aaronl1011/letterbox/internal/platform/kerneltest"
	"github.com/aaronl1011/letterbox/internal/platform/reactor"
)

// A reactor sees each committed event, is retried when it fails, reads projections
// that already include the event, and isn't called again once it succeeded.
func TestReactorRetriesThenRunsOnce(t *testing.T) {
	var mu sync.Mutex
	calls := map[string]int{}
	rows := 0
	done := make(chan struct{}, 4)
	mod := kernel.ModuleFunc{ID: "probe", Fn: func(k *kernel.Kernel) error {
		reactor.On(k.Reactors, "probe", func(ctx context.Context, e catalog.Event[example.NoteCreated]) error {
			mu.Lock()
			calls[e.Data.Title]++
			n := calls[e.Data.Title]
			mu.Unlock()
			if n == 1 && e.Data.Title == "flaky" {
				return errors.New("transient")
			}
			var count int
			_ = k.DB.R.QueryRowContext(ctx, `SELECT count(*) FROM example_notes WHERE id = ?`, e.Data.NoteID).Scan(&count)
			mu.Lock()
			rows += count
			mu.Unlock()
			done <- struct{}{}
			return nil
		})
		return nil
	}}
	h := kerneltest.Start(t, example.Module(), mod)
	h.MustDo(t, "example.create.v1", map[string]any{"title": "steady"})
	h.MustDo(t, "example.create.v1", map[string]any{"title": "flaky"})
	for range 2 {
		select {
		case <-done:
		case <-time.After(10 * time.Second):
			t.Fatal("reactor didn't finish")
		}
	}
	time.Sleep(300 * time.Millisecond) // no extra deliveries
	mu.Lock()
	defer mu.Unlock()
	if calls["steady"] != 1 || calls["flaky"] != 2 {
		t.Fatalf("calls = %v", calls)
	}
	if rows != 2 {
		t.Fatal("reactor ran before the projection had the row")
	}
}
