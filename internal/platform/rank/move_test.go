package rank

import (
	"errors"
	"slices"
	"strconv"
	"testing"
)

// list makes items 0…n-1 with the given ranks.
func list(ranks ...string) []Item[int] {
	out := make([]Item[int], len(ranks))
	for i, r := range ranks {
		out[i] = Item[int]{Key: i + 1, Rank: r} // keys from 1: 0 means "first"
	}
	return out
}

// apply writes changes and returns the keys in list order (rank, then key).
func apply(items []Item[int], changes []Item[int]) []int {
	for _, ch := range changes {
		for i := range items {
			if items[i].Key == ch.Key {
				items[i].Rank = ch.Rank
			}
		}
	}
	slices.SortStableFunc(items, func(a, b Item[int]) int {
		if a.Rank != b.Rank {
			if a.Rank < b.Rank {
				return -1
			}
			return 1
		}
		return a.Key - b.Key
	})
	keys := make([]int, len(items))
	for i, it := range items {
		keys[i] = it.Key
	}
	return keys
}

func TestMove(t *testing.T) {
	for _, c := range []struct {
		name        string
		ranks       []string
		key, after  int
		want        []int
		wantChanges int
	}{
		{"between neighbours", []string{"a0", "a1", "a2"}, 3, 1, []int{1, 3, 2}, 1},
		{"to the top", []string{"a0", "a1", "a2"}, 2, 0, []int{2, 1, 3}, 1},
		{"to the end", []string{"a0", "a1", "a2"}, 2, 3, []int{1, 3, 2}, 1},
		{"already there", []string{"a0", "a1", "a2"}, 2, 1, []int{1, 2, 3}, 0},
		{"empty, to top", []string{"", "", ""}, 3, 0, []int{3, 1, 2}, -1},
		{"empty, to middle", []string{"", "", ""}, 1, 2, []int{2, 1, 3}, -1},
		{"empty, to end", []string{"", "", ""}, 1, 3, []int{2, 3, 1}, -1},
		{"empty then ranked", []string{"", "", "a0", "a1"}, 4, 1, []int{1, 4, 2, 3}, -1},
		{"tie, repaired locally", []string{"a0", "a1", "a1", "a2", "a3", "a4"}, 1, 2, []int{2, 1, 3, 4, 5, 6}, 2},
		{"tie, long tail", []string{"a0", "a0", "a1", "a2", "a3", "a4"}, 3, 0, []int{3, 1, 2, 4, 5, 6}, -1},
	} {
		items := list(c.ranks...)
		changes, err := Move(items, c.key, c.after)
		if err != nil {
			t.Fatalf("%s: %v", c.name, err)
		}
		if c.wantChanges >= 0 && len(changes) != c.wantChanges {
			t.Errorf("%s: %d changes, want %d", c.name, len(changes), c.wantChanges)
		}
		if got := apply(items, changes); !slices.Equal(got, c.want) {
			t.Errorf("%s: order %v, want %v", c.name, got, c.want)
		}
		// The repaired list keeps working: the last item to the top.
		last := c.want[len(c.want)-1]
		changes, err = Move(items, last, 0)
		if err != nil {
			t.Fatalf("%s, then: %v", c.name, err)
		}
		if got := apply(items, changes); got[0] != last || !slices.Equal(got[1:], c.want[:len(c.want)-1]) {
			t.Errorf("%s: then last to top = %v", c.name, got)
		}
	}
}

func TestMoveMissing(t *testing.T) {
	items := list("a0", "a1")
	if _, err := Move(items, 9, 0); !errors.Is(err, ErrNoItem) {
		t.Errorf("unknown item: %v", err)
	}
	if _, err := Move(items, 1, 9); !errors.Is(err, ErrNoAfter) {
		t.Errorf("unknown neighbour: %v", err)
	}
}

// Many moves give valid ranks and the order asked for, from a list with empty
// and tied ranks.
func TestMoveManyTimes(t *testing.T) {
	items := list("", "", "a0", "a0", "a1")
	for i := range 500 {
		keys := apply(items, nil)
		key := keys[(i*7)%len(keys)]
		after := 0
		if i%3 != 0 {
			after = keys[(i*5)%len(keys)]
		}
		if after == key {
			continue
		}
		changes, err := Move(items, key, after)
		if err != nil {
			t.Fatal(err)
		}
		for _, ch := range changes {
			if err := Validate(ch.Rank); err != nil {
				t.Fatalf("rank %q: %v (step %s)", ch.Rank, err, strconv.Itoa(i))
			}
		}
		got := apply(items, changes)
		at := slices.Index(got, key)
		if (after == 0 && at != 0) || (after != 0 && (at == 0 || got[at-1] != after)) {
			t.Fatalf("move %d after %d: %v", key, after, got)
		}
	}
}
