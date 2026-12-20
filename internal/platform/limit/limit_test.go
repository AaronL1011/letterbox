package limit

import (
	"testing"
	"time"
)

func TestGCRABurstThenSteady(t *testing.T) {
	r := Per(3, 3*time.Second) // burst 3, then one per second
	now := time.Unix(1000, 0)
	var tat time.Time
	for i := range 3 {
		var ok bool
		if tat, ok, _ = GCRA(tat, now, r); !ok {
			t.Fatalf("burst event %d denied", i)
		}
	}
	_, ok, retry := GCRA(tat, now, r)
	if ok || retry != time.Second {
		t.Fatalf("4th: ok=%v retry=%v, want denied for 1s", ok, retry)
	}
	if _, ok, _ = GCRA(tat, now.Add(time.Second), r); !ok {
		t.Fatal("after one interval an event must conform")
	}
}
