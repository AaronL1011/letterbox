// Package catalog is the registry of every message in the system: actions (commands
// that ask for change) and events (facts that record it). Both are plain Go structs
// with versioned names. Everything else, from wire decoding and validation to the event
// log, projections, streams, generated TypeScript and agent tool schemas, is derived
// from what is registered here.
//
//	catalog.DefineAction(c, "example.create.v1", createNote, catalog.Doc("Create a note"))
//	catalog.DefineEvent[NoteCreated](c, "example.created.v1")
//
// Authorization is declared beside the action it guards. Without a policy an action
// needs a signed-in principal with a writing role (owner, admin or member):
//
//	catalog.DefineAction(c, "tenancy.invite.v1", invite, catalog.Allow(identity.Owner, identity.Admin))
//	catalog.DefineAction(c, "auth.register.v1", register, catalog.Internal())
//	catalog.DefineAction(c, "example.create.v1", create, catalog.RateLimit(60, time.Minute))
//
// Agents (the in-app assistant, or any agent connected over MCP) see only what is
// marked for them, and act with the rights of the person they act for:
//
//	catalog.DefineAction(c, "example.create.v1", create, catalog.Agent(catalog.Direct))
//	catalog.DefineAction(c, "example.delete.v1", del, catalog.Agent(catalog.Confirm))
//	catalog.DefineQuery(c, "notes.list.v1", list, catalog.Agent(catalog.Direct))
package catalog

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"maps"
	"reflect"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/aaronl1011/letterbox/internal/platform/identity"
	"github.com/aaronl1011/letterbox/internal/platform/limit"
)

// Handler decides what an action means. It reads whatever state it needs, declares
// concurrency expectations, and emits events on the Cmd. It must not write state
// directly: events are the only way data changes.
type Handler[A any] func(ctx context.Context, c *Cmd, a A) error

// Validator is implemented by actions (and events) that check their own invariants.
type Validator interface{ Validate() error }

// ActionDef describes a registered action.
type ActionDef struct {
	Name string
	Doc  string
	Type reflect.Type

	// Roles may run the action (identity.Writers unless declared with Allow).
	Roles []identity.Role
	// Internal actions run only for the in-process system principal: they aren't
	// routable over HTTP and aren't offered to agents.
	Internal bool
	// Limit, if set, rate-limits the action per actor.
	Limit *limit.Rate
	// Success, if set, is shown to the user after the action commits (a toast with
	// JavaScript, a flash message on the next page without).
	Success string
	// Offline, if set, lets clients queue the action while offline and show its
	// effect at once (see Offline).
	Offline *OfflineOp
	// Agent says whether agents may run the action, and how (see Agent).
	Agent Autonomy

	decode func([]byte) (any, error)
	check  func(any) (any, error)
	handle func(context.Context, *Cmd, any) error
}

// Decode parses and validates a JSON payload into the action's struct. Unknown fields
// are rejected, because the wire contract is strict.
func (d *ActionDef) Decode(payload []byte) (any, error) { return d.decode(payload) }

// Check validates an already-typed action value (in-process dispatch).
func (d *ActionDef) Check(v any) (any, error) { return d.check(v) }

// Authorize reports whether p may run the action. It doesn't reveal internal
// actions: to anyone but the system they don't exist.
func (d *ActionDef) Authorize(p identity.Principal) error {
	switch {
	case p.Role == identity.System:
		return nil
	case d.Internal:
		return NotFound("unknown action " + d.Name)
	case !p.Authenticated():
		return &Error{Code: CodeUnauthorized, Message: "sign in to continue"}
	case !p.InTenant():
		return Forbidden("join or create a workspace first")
	case !slices.Contains(d.Roles, p.Role):
		return Forbidden("a " + string(p.Role) + " can't do that here")
	}
	return nil
}

// Handle runs the handler with a value from Decode.
func (d *ActionDef) Handle(ctx context.Context, c *Cmd, v any) error { return d.handle(ctx, c, v) }

// EventDef describes a registered event.
type EventDef struct {
	Name string
	Doc  string
	Type reflect.Type
}

// Option configures a registration.
type Option func(*options)

type options struct {
	doc      string
	roles    []identity.Role
	internal bool
	limit    *limit.Rate
	success  string
	offline  *OfflineOp
	agent    Autonomy
}

// Doc attaches a human (and agent) readable description.
func Doc(s string) Option { return func(o *options) { o.doc = s } }

// Allow restricts an action to principals with one of roles.
func Allow(roles ...identity.Role) Option { return func(o *options) { o.roles = roles } }

// Internal makes an action callable only by trusted in-process code.
func Internal() Option { return func(o *options) { o.internal = true } }

// RateLimit allows each actor n runs of the action per period (bursts up to n).
func RateLimit(n int, per time.Duration) Option {
	return func(o *options) { r := limit.Per(n, per); o.limit = &r }
}

// Success sets the message shown when the action succeeds, e.g. "Invite sent",
// or a message key to show it translated (msg.Cleared().Key, see i18n).
// Most actions need none: their effect is visible as it streams in.
func Success(msg string) Option { return func(o *options) { o.success = msg } }

// OfflineOp says how a client applies an action to a synced collection before the
// server has it: optimistically, and from the outbox while offline. The server
// still decides; clients show its answer once it arrives.
type OfflineOp struct {
	Collection string `json:"collection"`      // the collection's name (data-collection in markup)
	Kind       string `json:"kind"`            // insert, update, delete or move
	ID         string `json:"id"`              // the payload field naming the item
	After      string `json:"after,omitempty"` // move, insert: the field naming the item it follows
}

// Offline kinds.
const (
	OfflineInsert = "insert" // add an item (the ID defaults to the action ID), last or after another
	OfflineUpdate = "update" // set the payload's other fields on the item
	OfflineDelete = "delete" // remove the item
	OfflineMove   = "move"   // place the item after another, or first
)

// Offline marks an action as safe to queue offline. Its changes should merge by
// last-writer-wins (Cmd.Newer), since a queued change can arrive long after it was
// made. Use with Insert, InsertAfter, Update, Delete or Move:
//
//	catalog.DefineAction(c, "example.rename.v1", h.rename, catalog.Offline(catalog.Update("notes", "note_id")))
func Offline(op OfflineOp) Option { return func(o *options) { o.offline = &op } }

// Insert adds an item to collection; id is the payload field with its ID.
func Insert(collection, id string) OfflineOp {
	return OfflineOp{Collection: collection, Kind: OfflineInsert, ID: id}
}

// InsertAfter adds an item to collection right after the one named by the payload
// field after, or last if that's empty or not shown. The server should place it
// the same way, or the item jumps once the server's order arrives.
func InsertAfter(collection, id, after string) OfflineOp {
	return OfflineOp{Collection: collection, Kind: OfflineInsert, ID: id, After: after}
}

// Update sets the payload's other fields on the item named by id.
func Update(collection, id string) OfflineOp {
	return OfflineOp{Collection: collection, Kind: OfflineUpdate, ID: id}
}

// Delete removes the item named by id.
func Delete(collection, id string) OfflineOp {
	return OfflineOp{Collection: collection, Kind: OfflineDelete, ID: id}
}

// Move places the item named by id right after the one named by after (first if empty).
func Move(collection, id, after string) OfflineOp {
	return OfflineOp{Collection: collection, Kind: OfflineMove, ID: id, After: after}
}

// Catalog holds every registered action, query and event.
type Catalog struct {
	mu       sync.RWMutex
	actions  map[string]*ActionDef
	queries  map[string]*QueryDef
	events   map[string]*EventDef
	byType   map[reflect.Type]*EventDef
	byAction map[reflect.Type]*ActionDef
}

// New returns an empty catalog.
func New() *Catalog {
	return &Catalog{
		actions: map[string]*ActionDef{}, queries: map[string]*QueryDef{}, events: map[string]*EventDef{},
		byType: map[reflect.Type]*EventDef{}, byAction: map[reflect.Type]*ActionDef{},
	}
}

// nameRe enforces versioned, dotted, lower-case names: domain.verb.vN.
var nameRe = regexp.MustCompile(`^[a-z][a-z0-9_]*(\.[a-z][a-z0-9_]*)+\.v[1-9][0-9]*$`)

// DefineAction registers an action type with its handler. Registration errors are
// programming errors and panic at startup (the kernel reports which module).
func DefineAction[A any](c *Catalog, name string, h Handler[A], opts ...Option) {
	t := reflect.TypeFor[A]()
	mustStruct(t, name)
	o := apply(opts)
	roles := o.roles
	if roles == nil {
		roles = identity.Writers
	}
	if o.offline != nil {
		mustOffline(t, name, *o.offline)
	}
	mustAgent(name, o)
	def := &ActionDef{
		Name: name, Doc: o.doc, Type: t, Roles: roles, Internal: o.internal, Limit: o.limit, Success: o.success,
		Offline: o.offline, Agent: o.agent,
		check: func(v any) (any, error) {
			a, ok := v.(A)
			if !ok {
				return nil, fmt.Errorf("catalog: %s takes %s, got %T", name, t, v)
			}
			if err := validate(&a); err != nil {
				return nil, err
			}
			return a, nil
		},
		decode: func(b []byte) (any, error) {
			var a A
			if err := decodeStrict(b, &a); err != nil {
				return nil, Invalid("", "malformed payload: "+err.Error())
			}
			if err := validate(&a); err != nil {
				return nil, err
			}
			return a, nil
		},
		handle: func(ctx context.Context, cmd *Cmd, v any) error { return h(ctx, cmd, v.(A)) },
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	if _, dup := c.actions[name]; dup {
		panic(fmt.Sprintf("catalog: action %q registered twice", name))
	}
	if _, dup := c.queries[name]; dup {
		panic(fmt.Sprintf("catalog: %q is already a query", name))
	}
	if prev, dup := c.byAction[t]; dup {
		panic(fmt.Sprintf("catalog: type %s already registered as %q", t, prev.Name))
	}
	c.actions[name] = def
	c.byAction[t] = def
}

// DefineEvent registers an event type.
func DefineEvent[E any](c *Catalog, name string, opts ...Option) {
	t := reflect.TypeFor[E]()
	mustStruct(t, name)
	o := apply(opts)
	c.mu.Lock()
	defer c.mu.Unlock()
	if _, dup := c.events[name]; dup {
		panic(fmt.Sprintf("catalog: event %q registered twice", name))
	}
	if prev, dup := c.byType[t]; dup {
		panic(fmt.Sprintf("catalog: type %s already registered as %q", t, prev.Name))
	}
	def := &EventDef{Name: name, Doc: o.doc, Type: t}
	c.events[name] = def
	c.byType[t] = def
}

// LookupAction returns a registered action by name.
func (c *Catalog) LookupAction(name string) (*ActionDef, bool) {
	c.mu.RLock()
	defer c.mu.RUnlock()
	d, ok := c.actions[name]
	return d, ok
}

// LookupEvent returns a registered event by name.
func (c *Catalog) LookupEvent(name string) (*EventDef, bool) {
	c.mu.RLock()
	defer c.mu.RUnlock()
	d, ok := c.events[name]
	return d, ok
}

// ActionFor returns the action registered for a Go type.
func (c *Catalog) ActionFor(t reflect.Type) (*ActionDef, bool) {
	c.mu.RLock()
	defer c.mu.RUnlock()
	d, ok := c.byAction[t]
	return d, ok
}

// EventFor returns the event registered for a Go type.
func (c *Catalog) EventFor(t reflect.Type) (*EventDef, bool) {
	c.mu.RLock()
	defer c.mu.RUnlock()
	d, ok := c.byType[t]
	return d, ok
}

// EventName returns the registered name of E, or an error naming the missing type.
func EventName[E any](c *Catalog) (string, error) {
	t := reflect.TypeFor[E]()
	if d, ok := c.EventFor(t); ok {
		return d.Name, nil
	}
	return "", fmt.Errorf("catalog: event type %s is not registered", t)
}

// Actions returns all actions sorted by name.
func (c *Catalog) Actions() []*ActionDef { return sorted(c, c.actions) }

// Events returns all events sorted by name.
func (c *Catalog) Events() []*EventDef { return sorted(c, c.events) }

func sorted[T any](c *Catalog, m map[string]*T) []*T {
	c.mu.RLock()
	defer c.mu.RUnlock()
	keys := make([]string, 0, len(m))
	for k := range m {
		keys = append(keys, k)
	}
	slices.Sort(keys)
	out := make([]*T, len(keys))
	for i, k := range keys {
		out[i] = m[k]
	}
	return out
}

// Module returns the domain part of a message name ("notes" for "example.create.v1").
func Module(name string) string {
	m, _, _ := strings.Cut(name, ".")
	return m
}

func mustStruct(t reflect.Type, name string) {
	if !nameRe.MatchString(name) {
		panic(fmt.Sprintf("catalog: %q is not a valid name (want domain.verb.vN, lower-case)", name))
	}
	if t.Kind() != reflect.Struct {
		panic(fmt.Sprintf("catalog: %q must be a struct type, got %s", name, t))
	}
}

var collectionRe = regexp.MustCompile(`^[a-z][a-z0-9_-]*$`)

func mustOffline(t reflect.Type, name string, op OfflineOp) {
	fail := func(msg string) { panic(fmt.Sprintf("catalog: %s: Offline: %s", name, msg)) }
	if !collectionRe.MatchString(op.Collection) {
		fail(fmt.Sprintf("collection %q must be lower-case letters, digits, - or _", op.Collection))
	}
	if !slices.Contains([]string{OfflineInsert, OfflineUpdate, OfflineDelete, OfflineMove}, op.Kind) {
		fail("unknown kind " + strconv.Quote(op.Kind))
	}
	fields := jsonFields(t)
	if !fields[op.ID] {
		fail(fmt.Sprintf("%s has no field %q", t, op.ID))
	}
	if (op.Kind == OfflineMove || op.After != "") && !fields[op.After] {
		fail(fmt.Sprintf("%s has no field %q", t, op.After))
	}
}

func jsonFields(t reflect.Type) map[string]bool {
	out := map[string]bool{}
	for i := range t.NumField() {
		f := t.Field(i)
		if f.Anonymous && f.Type.Kind() == reflect.Struct {
			maps.Copy(out, jsonFields(f.Type))
			continue
		}
		if !f.IsExported() {
			continue
		}
		name, _, _ := strings.Cut(f.Tag.Get("json"), ",")
		switch name {
		case "-":
			continue
		case "":
			name = f.Name
		}
		out[name] = true
	}
	return out
}

func apply(opts []Option) options {
	var o options
	for _, fn := range opts {
		fn(&o)
	}
	return o
}

func validate(v any) error {
	if val, ok := v.(Validator); ok {
		return val.Validate()
	}
	if val, ok := reflect.ValueOf(v).Elem().Interface().(Validator); ok {
		return val.Validate()
	}
	return nil
}

func decodeStrict(b []byte, v any) error {
	if len(bytes.TrimSpace(b)) == 0 {
		b = []byte("{}")
	}
	dec := json.NewDecoder(bytes.NewReader(b))
	dec.DisallowUnknownFields()
	if err := dec.Decode(v); err != nil {
		return err
	}
	if dec.More() {
		return fmt.Errorf("trailing data after JSON value")
	}
	return nil
}
