package catalog

import (
	"encoding/json"
	"fmt"
	"time"

	"github.com/aaronl1011/letterbox/internal/platform/id"
)

// Meta is everything known about an event besides its payload.
type Meta struct {
	Seq       uint64    `json:"seq"`       // position in the log, which is also the aggregate's version after this event
	ID        id.ID     `json:"id"`        // unique event ID
	Name      string    `json:"name"`      // registered event name, e.g. example.created.v1
	Tenant    string    `json:"tenant"`    // isolation boundary
	Aggregate id.ID     `json:"aggregate"` // the entity this event belongs to
	Actor     string    `json:"actor,omitempty"`
	Agent     string    `json:"agent,omitempty"` // the software that acted for Actor, if any (identity.Principal.Agent)
	Action    id.ID     `json:"action"`          // causation: the action that produced it
	Time      time.Time `json:"time"`            // when it was committed
	Clock     string    `json:"clock,omitempty"` // when it was decided, as an hlc.Timestamp (last-writer-wins)
	Trace     string    `json:"-"`               // the W3C traceparent of the span that committed it, if traced
}

// Envelope is an event as stored and sent on the wire: metadata plus raw JSON data.
type Envelope struct {
	Meta
	Data json.RawMessage `json:"data"`
}

// Event is an envelope with its payload decoded into the registered Go type.
type Event[E any] struct {
	Meta
	Data E
}

// Decode turns an envelope into a typed event.
func Decode[E any](env Envelope) (Event[E], error) {
	var e E
	if err := json.Unmarshal(env.Data, &e); err != nil {
		return Event[E]{}, fmt.Errorf("decode %s (seq %d): %w", env.Name, env.Seq, err)
	}
	return Event[E]{Meta: env.Meta, Data: e}, nil
}
