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
