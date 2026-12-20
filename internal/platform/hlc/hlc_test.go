package hlc

import (
	"sync"
	"testing"
	"time"
)

func fixed(ms int64) func() time.Time { return func() time.Time { return time.UnixMilli(ms) } }

func TestNowIsStrictlyIncreasing(t *testing.T) {
	c := New("n1", fixed(1_000))
	prev := c.Now()
	for range 100_000 { // past the counter's range within one ms
		ts := c.Now()
		if ts <= prev {
			t.Fatalf("%q after %q", ts, prev)
		}
		prev = ts
	}
}

func TestNowSurvivesWallClockGoingBack(t *testing.T) {
	ms := int64(5_000)
	c := New("n1", func() time.Time { return time.UnixMilli(ms) })
	a := c.Now()
	ms = 4_000
	if b := c.Now(); b <= a {
		t.Fatalf("clock went back: %q after %q", b, a)
	}
}

func TestAtKeepsPastTimes(t *testing.T) {
	c := New("n1", fixed(10_000))
	now := c.Now()
	past := c.At(time.UnixMilli(2_000))
	if past >= now {
		t.Fatalf("past write %q should sort before %q", past, now)
	}
	if Wall(past) != time.UnixMilli(2_000).UTC() {
		t.Fatalf("Wall(%q) = %v", past, Wall(past))
	}
	if recent := c.At(time.UnixMilli(10_000)); recent <= now {
		t.Fatalf("a write at the clock's own time must be newest: %q vs %q", recent, now)
	}
	if future := c.At(time.UnixMilli(20_000)); Wall(future) != time.UnixMilli(20_000).UTC() {
		t.Fatalf("future stamp %q", future)
	}
}

func TestOrdering(t *testing.T) {
	a := New("a", fixed(1_000)).Now()
	b := New("b", fixed(1_000)).Now()
	if a >= b || a <= "" {
		t.Fatalf("order: %q %q", a, b)
	}
	if later := New("a", fixed(1_001)).Now(); later <= b {
		t.Fatalf("a later ms wins over any node: %q vs %q", later, b)
	}
	if New("x y/z!", nil).node != "xyz" {
		t.Fatal("node names are sanitized")
	}
}

func TestConcurrentUse(t *testing.T) {
	c := New("n", nil)
	var mu sync.Mutex
	seen := map[string]bool{}
	var wg sync.WaitGroup
	for range 8 {
		wg.Go(func() {
			for range 1000 {
				ts := c.Now()
				mu.Lock()
				if seen[ts] {
					t.Errorf("duplicate %q", ts)
				}
				seen[ts] = true
				mu.Unlock()
			}
		})
	}
	wg.Wait()
}
