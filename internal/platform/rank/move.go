package rank

import "errors"

// Item is one entry of a ranked list, as a projection holds it.
type Item[K comparable] struct {
	Key  K
	Rank string
}

// Errors from Move.
var (
	ErrNoItem  = errors.New("rank: the item to move isn't in the list")
	ErrNoAfter = errors.New("rank: the item to move after isn't in the list")
)

// Move works out the ranks that put key right after the item after, or first
// when after is the zero key. items is the list as shown: by rank, then key.
// It returns the items whose rank changes, with their new ranks, in list
// order; none if key is already there.
//
// Usually that's the moved item alone. Ranks that can't order the result are
// repaired on the way, re-ranking only what has to change: empty ones (rows
// from before ranks existed) and ties (two items created at once). A handler
// emits one event per item returned, in one atomic commit:
//
//	changes, err := rank.Move(rows, a.NoteID, a.After)
//	for _, ch := range changes {
//	    c.Expect(ch.Key, versions[ch.Key])
//	    c.Emit(ch.Key, NoteMoved{NoteID: ch.Key, Rank: ch.Rank})
//	}
func Move[K comparable](items []Item[K], key, after K) ([]Item[K], error) {
	from := -1
	for i, it := range items {
		if it.Key == key {
			from = i
			break
		}
	}
	if from < 0 {
		return nil, ErrNoItem
	}
	order := make([]Item[K], 0, len(items))
	order = append(order, items[:from]...)
	order = append(order, items[from+1:]...)
	at := 0
	var zero K
	if after != zero {
		prev := -1
		for i, it := range order {
			if it.Key == after {
				prev = i
				break
			}
		}
		if prev < 0 {
			return nil, ErrNoAfter
		}
		at = prev + 1
	}
	if at == from {
		return nil, nil // already there
	}
	order = append(order[:at], append([]Item[K]{items[from]}, order[at:]...)...)

	// Walk the new order keeping every rank that still sorts after the previous
	// one, and re-rank the rest (always the moved item). Past the moved item, the
	// first kept rank means the remainder is in order already.
	usable := func(r, prev string) bool { return r != "" && Validate(r) == nil && r > prev }
	var out []Item[K]
	prev := ""
	for k, it := range order {
		if k != at && usable(it.Rank, prev) {
			prev = it.Rank
			if k > at {
				break
			}
			continue
		}
		// Fit between prev and the next rank that can stay, so a repair touches
		// only the items that need it.
		hi := ""
		for j := k + 1; j < len(order); j++ {
			if j != at && usable(order[j].Rank, prev) {
				hi = order[j].Rank
				break
			}
		}
		r, err := Between(prev, hi)
		if err != nil {
			return nil, err
		}
		out = append(out, Item[K]{Key: it.Key, Rank: r})
		prev = r
	}
	return out, nil
}
