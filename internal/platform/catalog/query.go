package catalog

import (
	"context"
	"fmt"
	"reflect"
	"slices"

	"github.com/aaronl1011/letterbox/internal/platform/identity"
)

// QueryHandler answers a query for who. It reads state and returns a value that
// marshals to JSON; it never changes anything.
type QueryHandler[Q, R any] func(ctx context.Context, who identity.Principal, q Q) (R, error)

// QueryDef describes a registered query: a typed, read-only question, such as
// "list notes". Pages read their own SQL directly; queries exist for callers that
// only know the catalog, which today means agents (catalog.Agent).
type QueryDef struct {
	Name   string
	Doc    string
	Type   reflect.Type // the parameters
	Result reflect.Type
	Roles  []identity.Role // identity.Readers unless declared with Allow
	Agent  Autonomy        // Direct to offer it to agents

	decode func([]byte) (any, error)
	run    func(context.Context, identity.Principal, any) (any, error)
}

// Decode parses and validates a JSON payload into the query's struct.
func (d *QueryDef) Decode(payload []byte) (any, error) { return d.decode(payload) }

// Run answers a decoded query.
func (d *QueryDef) Run(ctx context.Context, who identity.Principal, v any) (any, error) {
	return d.run(ctx, who, v)
}

// Authorize reports whether p may ask the query.
func (d *QueryDef) Authorize(p identity.Principal) error {
	switch {
	case p.Role == identity.System:
		return nil
	case !p.Authenticated():
		return &Error{Code: CodeUnauthorized, Message: "sign in to continue"}
	case !p.InTenant():
		return Forbidden("join or create a workspace first")
	case !slices.Contains(d.Roles, p.Role):
		return Forbidden("a " + string(p.Role) + " can't see that here")
	}
	return nil
}

// DefineQuery registers a query. Options: Doc, Allow (default: every member role)
// and Agent(Direct).
//
//	catalog.DefineQuery(c, "notes.list.v1", h.list, catalog.Doc("List notes"), catalog.Agent(catalog.Direct))
func DefineQuery[Q, R any](c *Catalog, name string, h QueryHandler[Q, R], opts ...Option) {
	t := reflect.TypeFor[Q]()
	mustStruct(t, name)
	o := apply(opts)
	switch {
	case o.agent == Confirm:
		panic(fmt.Sprintf("catalog: query %s: queries change nothing, so there's nothing to confirm (use Direct)", name))
	case o.internal, o.limit != nil, o.offline != nil, o.success != "":
		panic(fmt.Sprintf("catalog: query %s: only Doc, Allow and Agent apply to queries", name))
	}
	mustAgent(name, o)
	roles := o.roles
	if roles == nil {
		roles = identity.Readers
	}
	def := &QueryDef{
		Name: name, Doc: o.doc, Type: t, Result: reflect.TypeFor[R](), Roles: roles, Agent: o.agent,
		decode: func(b []byte) (any, error) {
			var q Q
			if err := decodeStrict(b, &q); err != nil {
				return nil, Invalid("", "malformed payload: "+err.Error())
			}
			if err := validate(&q); err != nil {
				return nil, err
			}
			return q, nil
		},
		run: func(ctx context.Context, who identity.Principal, v any) (any, error) { return h(ctx, who, v.(Q)) },
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	if _, dup := c.queries[name]; dup {
		panic(fmt.Sprintf("catalog: query %q registered twice", name))
	}
	if _, dup := c.actions[name]; dup {
		panic(fmt.Sprintf("catalog: %q is already an action", name))
	}
	c.queries[name] = def
}

// LookupQuery returns a registered query by name.
func (c *Catalog) LookupQuery(name string) (*QueryDef, bool) {
	c.mu.RLock()
	defer c.mu.RUnlock()
	d, ok := c.queries[name]
	return d, ok
}

// Queries returns all queries sorted by name.
func (c *Catalog) Queries() []*QueryDef { return sorted(c, c.queries) }
