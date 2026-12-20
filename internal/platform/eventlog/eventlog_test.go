package eventlog_test

import (
	"errors"
	"testing"
	"time"

	"github.com/aaronl1011/letterbox/internal/platform/bus"
	"github.com/aaronl1011/letterbox/internal/platform/catalog"
	"github.com/aaronl1011/letterbox/internal/platform/eventlog"
	"github.com/aaronl1011/letterbox/internal/platform/id"
	"github.com/aaronl1011/letterbox/internal/platform/identity"
)

type Happened struct {
	N int `json:"n"`
}

func open(t *testing.T) (*eventlog.Log, *catalog.Catalog) {
	t.Helper()
	b, err := bus.Start(bus.Options{StoreDir: t.TempDir(), Name: "test"})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = b.Close(t.Context()) })
	l, err := eventlog.Open(t.Context(), b.Conn, b.JS)
	if err != nil {
		t.Fatal(err)
	}
	c := catalog.New()
	catalog.DefineEvent[Happened](c, "test.happened.v1")
	return l, c
}

func cmd(c *catalog.Catalog) *catalog.Cmd {
	return catalog.NewCmd(c, id.New(), "test.do.v1", identity.Principal{Actor: "me", Tenant: "t1"}, time.Now())
}

func TestExpectNewAndVersion(t *testing.T) {
	l, c := open(t)
	agg := id.New()

	c1 := cmd(c)
	c1.ExpectNew(agg)
	c1.Emit(agg, Happened{1})
	envs, err := l.Append(t.Context(), c1)
	if err != nil || len(envs) != 1 || envs[0].Seq != 1 {
		t.Fatalf("append: %v %+v", err, envs)
	}

	again := cmd(c)
	again.ExpectNew(agg)
	again.Emit(agg, Happened{2})
	if _, err := l.Append(t.Context(), again); !errors.Is(err, eventlog.ErrConflict) {
		t.Fatalf("ExpectNew on existing aggregate: %v", err)
	}

	stale := cmd(c)
	stale.Expect(agg, 0)
	stale.Emit(agg, Happened{3})
	if _, err := l.Append(t.Context(), stale); !errors.Is(err, eventlog.ErrConflict) {
		t.Fatalf("stale version: %v", err)
	}

	fresh := cmd(c)
	fresh.Expect(agg, 1)
	fresh.Emit(agg, Happened{4})
	if _, err := l.Append(t.Context(), fresh); err != nil {
		t.Fatalf("fresh version: %v", err)
	}
}

func TestBatchIsAllOrNothing(t *testing.T) {
	l, c := open(t)
	a, b := id.New(), id.New()
	seed := cmd(c)
	seed.Emit(a, Happened{1})
	if _, err := l.Append(t.Context(), seed); err != nil {
		t.Fatal(err)
	}

	bad := cmd(c)
	bad.ExpectNew(b)  // fine
	bad.Expect(a, 99) // stale: the whole batch must fail
	bad.Emit(b, Happened{2})
	bad.Emit(b, Happened{3})
	bad.Emit(a, Happened{4})
	if _, err := l.Append(t.Context(), bad); !errors.Is(err, eventlog.ErrConflict) {
		t.Fatalf("want conflict, got %v", err)
	}
	if head, _ := l.LastSeq(t.Context()); head != 1 {
		t.Fatalf("partial batch committed: head = %d", head)
	}

	good := cmd(c)
	good.ExpectNew(b)
	good.Expect(a, 1)
	good.Emit(b, Happened{2})
	good.Emit(b, Happened{3})
	good.Emit(a, Happened{4})
	envs, err := l.Append(t.Context(), good)
	if err != nil {
		t.Fatal(err)
	}
	if envs[0].Seq != 2 || envs[2].Seq != 4 {
		t.Fatalf("seqs = %d..%d", envs[0].Seq, envs[2].Seq)
	}

	got, err := l.Read(t.Context(), eventlog.AggregateFilter("t1", b), 1, 10)
	if err != nil || len(got) != 2 || got[0].Name != "test.happened.v1" || got[1].Action != good.ActionID {
		t.Fatalf("read: %v %+v", err, got)
	}
}

func TestDuplicateAction(t *testing.T) {
	l, c := open(t)
	for _, n := range []int{1, 3} { // single publish and atomic batch
		c1 := cmd(c)
		for i := range n {
			c1.Emit(id.New(), Happened{i})
		}
		if _, err := l.Append(t.Context(), c1); err != nil {
			t.Fatal(err)
		}
		if _, err := l.Append(t.Context(), c1); !errors.Is(err, eventlog.ErrDuplicate) {
			t.Fatalf("n=%d: want duplicate, got %v", n, err)
		}
	}
}
