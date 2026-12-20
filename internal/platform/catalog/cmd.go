package catalog

import (
	"fmt"
	"reflect"
	"time"

	"github.com/aaronl1011/letterbox/internal/platform/id"
	"github.com/aaronl1011/letterbox/internal/platform/identity"
)

// Cmd is the handler's view of one action execution. It carries who and where, and it
// collects the expectations and events the handler declares. The dispatcher commits them
// atomically.
type Cmd struct {
	ActionID   id.ID
	ActionName string
	Actor      string
	Tenant     string
	Role       identity.Role // the actor's role in Tenant (identity.System for trusted code)
	Agent      string        // the software acting for Actor, if any (recorded on its events)
	Now        time.Time
	// Clock stamps this action's events (an hlc.Timestamp). It records when the
	// change was made, which for an offline change synced later is in the past.
	Clock string

	cat     *Catalog
	expects map[id.ID]uint64
	order   []id.ID // aggregates in first-expectation order (deterministic commits)
	events  []Pending
	err     error
}

// Pending is an event emitted but not yet committed.
type Pending struct {
	Aggregate id.ID
	Name      string
	Data      any
}

// NewCmd creates a Cmd. The dispatcher uses it, and so do handler tests.
func NewCmd(c *Catalog, actionID id.ID, actionName string, who identity.Principal, now time.Time) *Cmd {
	return &Cmd{
		ActionID: actionID, ActionName: actionName, Actor: who.Actor, Tenant: who.Tenant, Role: who.Role, Agent: who.Agent, Now: now,
		cat: c, expects: map[id.ID]uint64{},
	}
}

// Expect declares that aggregate agg must still be at version (its last event's log
// sequence) when the events commit. If someone else wrote in between, the action is
// retried against fresh state. Version 0 means "must not exist yet".
func (c *Cmd) Expect(agg id.ID, version uint64) {
	if _, seen := c.expects[agg]; !seen {
		c.order = append(c.order, agg)
	}
	c.expects[agg] = version
}

// ExpectNew declares that aggregate agg must not exist yet.
func (c *Cmd) ExpectNew(agg id.ID) { c.Expect(agg, 0) }

// Emit records an event for aggregate agg. The event's type must be registered.
func (c *Cmd) Emit(agg id.ID, event any) {
	t := reflect.TypeOf(event)
	def, ok := c.cat.EventFor(t)
	if !ok {
		if c.err == nil {
			c.err = fmt.Errorf("catalog: emitted unregistered event type %s", t)
		}
		return
	}
	if v, ok := event.(Validator); ok {
		if err := v.Validate(); err != nil && c.err == nil {
			c.err = fmt.Errorf("catalog: emitted invalid %s: %w", def.Name, err)
		}
	}
	c.events = append(c.events, Pending{Aggregate: agg, Name: def.Name, Data: event})
}

// Newer reports whether this action was made after a write stamped clock, so it
// should win a last-writer-wins merge. Handlers keep a clock per mergeable field:
//
//	if !c.Newer(n.TitleClock) {
//		return nil // someone renamed it later; keep theirs
//	}
func (c *Cmd) Newer(clock string) bool { return c.Clock > clock }

// Events returns what the handler emitted.
func (c *Cmd) Events() []Pending { return c.events }

// Expectations returns the declared versions, keyed by aggregate.
func (c *Cmd) Expectations() map[id.ID]uint64 { return c.expects }

// Err reports a misuse recorded during handling (for example an unregistered event).
func (c *Cmd) Err() error { return c.err }
