// Package hlc stamps writes for last-writer-wins merges: a hybrid logical clock.
//
// A Timestamp is a string that sorts the way the writes happened:
//
//	0192f3a4b5c6 0003 node-1     (wall ms, 12 hex) (counter, 4 hex) (node)
//
// Clock.Now never goes backwards, so writes through one node are strictly ordered
// even within a millisecond, and the node name breaks ties between nodes. Clock.At
// stamps a write that was made earlier, e.g. offline: it keeps the time it was made,
// so a change made at 10:00 and synced at 12:00 loses to one made at 11:00.
//
// The empty string sorts before every timestamp: state from before clocks existed
// loses to any stamped write.
package hlc

import (
	"fmt"
	"strings"
	"sync"
	"time"
)

// Timestamp is a sortable, comparable write time. Compare with < and >.
type Timestamp = string

// MaxCounter is the largest counter value; past it the clock borrows the next ms.
const MaxCounter = 0xffff

// Clock issues timestamps for one node.
type Clock struct {
	node string
	now  func() time.Time

	mu      sync.Mutex
	wall    int64 // ms of the last timestamp issued by Now
	counter int
}

// New returns a clock for node. now defaults to time.Now (tests pass a fake).
func New(node string, now func() time.Time) *Clock {
	if now == nil {
		now = time.Now
	}
	return &Clock{node: sanitize(node), now: now}
}

// Now returns a timestamp after every one this clock has issued.
func (c *Clock) Now() Timestamp {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.tick(c.now().UnixMilli())
}

// At stamps a write made at t. If t is in the clock's past (an offline change
// synced later), the timestamp keeps t; otherwise it's Now.
func (c *Clock) At(t time.Time) Timestamp {
	ms := t.UnixMilli()
	c.mu.Lock()
	defer c.mu.Unlock()
	if ms < c.wall {
		return format(ms, 0, c.node)
	}
	return c.tick(max(ms, c.now().UnixMilli()))
}

func (c *Clock) tick(ms int64) Timestamp {
	switch {
	case ms > c.wall:
		c.wall, c.counter = ms, 0
	case c.counter < MaxCounter:
		c.counter++
	default: // 65536 stamps in one ms: borrow from the next
		c.wall, c.counter = c.wall+1, 0
	}
	return format(c.wall, c.counter, c.node)
}

// Wall returns the wall time a timestamp records (zero for "" or garbage).
func Wall(ts Timestamp) time.Time {
	var ms int64
	if len(ts) < 16 {
		return time.Time{}
	}
	if _, err := fmt.Sscanf(ts[:12], "%012x", &ms); err != nil {
		return time.Time{}
	}
	return time.UnixMilli(ms).UTC()
}

func format(ms int64, counter int, node string) Timestamp {
	return fmt.Sprintf("%012x%04x%s", ms, counter, node)
}

// sanitize keeps node names short and printable, so timestamps stay compact.
func sanitize(node string) string {
	node = strings.Map(func(r rune) rune {
		if r >= 'a' && r <= 'z' || r >= 'A' && r <= 'Z' || r >= '0' && r <= '9' || r == '-' || r == '_' {
			return r
		}
		return -1
	}, node)
	if len(node) > 16 {
		node = node[:16]
	}
	return node
}
