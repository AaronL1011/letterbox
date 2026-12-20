package live_test

import (
	"context"
	"testing"
	"time"

	"github.com/aaronl1011/letterbox/internal/mail/live"
	"github.com/aaronl1011/letterbox/internal/platform/bus"
)

func startBus(t *testing.T) *bus.Bus {
	t.Helper()
	b, err := bus.Start(bus.Options{
		StoreDir: t.TempDir(),
		Name:     "live-test",
	})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = b.Close(context.Background()) })
	return b
}

func TestSubscriberNeverRegressesOrDropsFinalRevision(t *testing.T) {
	b := startBus(t)
	broker := live.New(b.Conn)
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	ch, err := broker.Subscribe(ctx, "owner", 10, nil)
	if err != nil {
		t.Fatal(err)
	}
	// Race the catch-up cursor with reordered and duplicate publications.
	for _, rev := range []uint64{9, 11, 14, 12, 14, 16} {
		if err := broker.Publish(live.Signal{OwnerID: "owner", Revision: rev}); err != nil {
			t.Fatal(err)
		}
	}
	deadline := time.After(3 * time.Second)
	for seen := uint64(10); seen != 16; {
		select {
		case sig := <-ch:
			if sig.Revision <= seen {
				t.Fatalf("cursor regressed from %d to %d", seen, sig.Revision)
			}
			seen = sig.Revision
		case <-deadline:
			t.Fatal("final revision did not arrive")
		}
	}
	cancel()
	select {
	case _, ok := <-ch:
		if ok {
			t.Fatal("unexpected signal after cancellation")
		}
	case <-deadline:
		t.Fatal("subscription did not close")
	}
}

func TestBrokerOwnerIsolationAndReconnectRecovery(t *testing.T) {
	b := startBus(t)
	broker := live.New(b.Conn)

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	// Subscribe owner-a and owner-b at revision 0.
	chA, err := broker.Subscribe(ctx, "owner-a", 0, func(context.Context, string) (uint64, error) { return 0, nil })
	if err != nil {
		t.Fatal(err)
	}
	chB, err := broker.Subscribe(ctx, "owner-b", 0, func(context.Context, string) (uint64, error) { return 0, nil })
	if err != nil {
		t.Fatal(err)
	}

	// Publish invalidation for owner-a.
	if err := broker.Publish(live.Signal{
		OwnerID:   "owner-a",
		AccountID: "acc-personal",
		Revision:  5,
		Views:     []string{"inbox"},
	}); err != nil {
		t.Fatal(err)
	}

	select {
	case sig := <-chA:
		if sig.Revision != 5 || sig.OwnerID != "owner-a" {
			t.Fatalf("unexpected signal for owner-a: %+v", sig)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for owner-a signal")
	}

	// owner-b must not receive owner-a's signal.
	select {
	case sig := <-chB:
		t.Fatalf("owner-b leaked owner-a signal: %+v", sig)
	case <-time.After(150 * time.Millisecond):
	}

	// Reconnect recovery: client reconnects with sinceRev=2 while committed revision is 5.
	chReconnect, err := broker.Subscribe(ctx, "owner-a", 2, func(context.Context, string) (uint64, error) {
		return 5, nil
	})
	if err != nil {
		t.Fatal(err)
	}
	select {
	case sig := <-chReconnect:
		if sig.Revision != 5 {
			t.Fatalf("expected catch-up revision 5, got %+v", sig)
		}
	case <-time.After(time.Second):
		t.Fatal("expected immediate catch-up signal on reconnect")
	}
}
