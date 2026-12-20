package catalog

import "fmt"

// Autonomy is how far an agent may go with an action on its own.
type Autonomy string

const (
	// Never: agents don't see it. This is the default, so exposing an action to
	// agents is always a decision made beside it.
	Never Autonomy = ""
	// Direct: an agent may run it as the person it acts for. Use it for queries
	// and for changes that are easy to see and undo.
	Direct Autonomy = "direct"
	// Confirm: an agent may only propose it. The person sees the exact action and
	// approves or declines it, and only then does it run, as them.
	Confirm Autonomy = "confirm"
)

// Values lists the exposed levels (codegen turns this into an enum).
func (Autonomy) Values() []string { return []string{string(Direct), string(Confirm)} }

// Agent exposes an action (Direct or Confirm) or a query (Direct) to agents: the
// in-app assistant and agents connected over MCP. They see its name, Doc and JSON
// Schema, and run it through the same authorization and validation as a person,
// with the rights of the person they act for.
func Agent(a Autonomy) Option { return func(o *options) { o.agent = a } }

func mustAgent(name string, o options) {
	switch o.agent {
	case Never, Direct, Confirm:
	default:
		panic(fmt.Sprintf("catalog: %s: unknown autonomy %q", name, o.agent))
	}
	if o.agent != Never && o.internal {
		panic(fmt.Sprintf("catalog: %s: internal actions can't be offered to agents", name))
	}
}
