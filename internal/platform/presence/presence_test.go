package presence

import (
	"context"
	"log/slog"
	"maps"
	"slices"
	"testing"
	"time"

	"github.com/aaronl1011/letterbox/internal/platform/bus"
	"github.com/aaronl1011/letterbox/internal/platform/identity"
)

func TestKeysRoundTripAnyActor(t *testing.T) {
	for _, s := range []string{"0198c3a2-7f00-7000-8000-000000000000", "anonymous", "a.b*c>d e", "ünï=code", ""} {
		enc := sanitize(s)
		for _, c := range enc {
			if c == '.' || c == '*' || c == '>' || c == ' ' {
				t.Fatalf("%q → %q has a separator", s, enc)
			}
		}
		if got := unsanitize(enc); got != s {
			t.Fatalf("%q → %q → %q", s, enc, got)
		}
	}
	for _, place := range []string{"", "note:1", "="} {
		k := sanitize("t") + "." + placeToken(place) + ".a.n.1"
		if s, ok := parse(k); !ok || s.place != place {
			t.Fatalf("place %q → %q → %+v", place, k, s)
		}
	}
}

// node is one tracker and the changes it heard.
type node struct {
	*Tracker
	heard chan Change
}

// nodes starts n trackers on one bus, as n nodes of a cluster would be.
func nodes(t *testing.T, n int) []node {
	t.Helper()
	b, err := bus.Start(bus.Options{StoreDir: t.TempDir(), Name: "test"})
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(func() { cancel(); _ = b.Close(context.Background()) })
	out := make([]node, n)
	for i := range out {
		nd := node{New("node-"+string(rune('a'+i)), slog.New(slog.DiscardHandler)), make(chan Change, 16)}
		nd.OnChange(func(_ context.Context, c Change) { nd.heard <- c })
		if err := nd.Start(ctx, b.JS, func() []Stream { return nil }); err != nil {
			t.Fatal(err)
		}
		out[i] = nd
	}
	return out
}

func (n node) expect(t *testing.T, want Change) {
	t.Helper()
	select {
	case c := <-n.heard:
		if c != want {
			t.Fatalf("%s heard %+v, want %+v", n.node, c, want)
		}
	case <-time.After(5 * time.Second):
		t.Fatalf("%s heard nothing, want %+v", n.node, want)
	}
}

func (n node) quiet(t *testing.T) {
	t.Helper()
	select {
	case c := <-n.heard:
		t.Fatalf("%s heard %+v", n.node, c)
	case <-time.After(300 * time.Millisecond):
	}
}

func here(t *testing.T, n node, place string) []string {
	t.Helper()
	m, err := n.Here(t.Context(), "acme", place)
	if err != nil {
		t.Fatal(err)
	}
	return slices.Sorted(maps.Keys(m))
}

var sam = identity.Principal{Tenant: "acme", Actor: "sam", Role: identity.Member}

func TestArrivalsAndDeparturesReachEveryNode(t *testing.T) {
	ns := nodes(t, 2)
	a, b := ns[0], ns[1]
	note := "note:1"
	tab := Stream{Who: sam, Place: note, ID: "1"}

	// Sam opens the note on node a: both nodes hear it, and both can say so.
	a.Touch(t.Context(), tab)
	arrived := Change{Tenant: "acme", Actor: "sam", Place: note, Here: true}
	a.expect(t, arrived)
	b.expect(t, arrived)
	if got := here(t, b, note); !slices.Equal(got, []string{"sam"}) {
		t.Fatalf("here: %v", got)
	}
	if got := here(t, b, "note:2"); len(got) != 0 {
		t.Fatalf("at another note: %v", got)
	}
	if on, _ := b.Online(t.Context(), "acme"); !on["sam"] {
		t.Fatalf("online: %v", on)
	}

	// A heartbeat isn't news, nor a second tab (here on node b), nor closing one of two.
	a.Touch(t.Context(), tab)
	other := Stream{Who: sam, Place: note, ID: "1"}
	b.Touch(t.Context(), other)
	a.quiet(t)
	a.Leave(t.Context(), tab)
	a.quiet(t)
	b.quiet(t)

	// Closing the last one is: at once, not at the next heartbeat.
	b.Leave(t.Context(), other)
	left := Change{Tenant: "acme", Actor: "sam", Place: note}
	a.expect(t, left)
	b.expect(t, left)
	if got := here(t, a, note); len(got) != 0 {
		t.Fatalf("here after leaving: %v", got)
	}

	// A stream that names no place is somewhere in the tenant.
	a.Touch(t.Context(), Stream{Who: sam, ID: "2"})
	b.expect(t, Change{Tenant: "acme", Actor: "sam", Here: true})
	if got := here(t, b, note); len(got) != 0 {
		t.Fatalf("a placeless stream is at the note: %v", got)
	}

	// The system and principals outside a tenant are never present.
	a.Touch(t.Context(), Stream{Who: identity.Principal{Tenant: "acme", Actor: "bot", Role: identity.System}, ID: "3"})
	a.Touch(t.Context(), Stream{Who: identity.Principal{Actor: "anon"}, ID: "4"})
	b.quiet(t)
}

// A node that dies sends no Leave: its entries expire, and every other node hears
// them go.
func TestADeadNodesStreamsLeaveWithinTheTTL(t *testing.T) {
	ttl := TTL
	TTL = time.Second // the shortest a bucket's markers may live
	t.Cleanup(func() { TTL = ttl })
	ns := nodes(t, 2)
	a, b := ns[0], ns[1]

	a.Touch(t.Context(), Stream{Who: sam, Place: "note:1", ID: "1"})
	b.expect(t, Change{Tenant: "acme", Actor: "sam", Place: "note:1", Here: true})
	began := time.Now()
	b.expect(t, Change{Tenant: "acme", Actor: "sam", Place: "note:1"})
	if took := time.Since(began); took > 3*TTL {
		t.Fatalf("left after %s", took)
	}
	if got := here(t, b, "note:1"); len(got) != 0 {
		t.Fatalf("here after expiry: %v", got)
	}
}
