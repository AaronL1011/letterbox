// Package stream pushes committed changes to browsers over Server-Sent Events.
//
// The node's projector feeds a hub after each commit. The hub renders every event
// once per channel, into HTML partials that htmx morphs into the page, and keeps the
// results in a ring buffer. Each SSE connection only copies bytes from the ring. That
// means there are no per-connection consumers, fan-out costs memory bandwidth only,
// and a reconnect with Last-Event-ID resumes exactly where it left off. If a gap
// outlives the ring, it's replayed from the event log. If it's too old even for that,
// the client is told to reload (stream.reset).
//
// Connections belong to a principal. When what someone may see changes (sign-out,
// a tenant switch, a role change, removal from a tenant), Reset tells their open
// tabs to reload, on every node. Each connection also re-resolves its principal
// periodically, which bounds staleness for changes nobody announced (expiry).
//
// Modules declare channels and how events render on them:
//
//	stream.On(k.Stream, "notes", func(ctx context.Context, e catalog.Event[NoteCreated]) templ.Component {
//	    return noteAppended(e.Data) // e.g. <hx-partial hx-target="#notes" hx-swap="beforeend">…
//	})
//
// A private channel (Private) carries each event only to its actor's own streams,
// for things like a person's conversation with an assistant. An addressed channel
// (Addressed) carries each event only to the member it names, such as the
// recipient of a notification: someone other than whoever caused it. Push sends
// ephemeral partials (progress, typing, streamed text) that aren't events: they
// aren't stored or replayed, and a tab that isn't connected misses them.
package stream

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"log/slog"
	"reflect"
	"slices"
	"sort"
	"strconv"
	"strings"
	"sync"

	"github.com/a-h/templ"
	"github.com/nats-io/nats.go"
	"go.opentelemetry.io/otel/trace"

	"github.com/aaronl1011/letterbox/internal/platform/catalog"
	"github.com/aaronl1011/letterbox/internal/platform/eventlog"
	"github.com/aaronl1011/letterbox/internal/platform/i18n"
	"github.com/aaronl1011/letterbox/internal/platform/identity"
	"github.com/aaronl1011/letterbox/internal/platform/projection"
	"github.com/aaronl1011/letterbox/internal/platform/tracing"
)

// RingSize is how many rendered events each node keeps for reconnects.
const RingSize = 4096

// MaxReplay bounds a catch-up from the log. Beyond it, the client reloads instead.
const MaxReplay = 10_000

type renderFunc func(ctx context.Context, env catalog.Envelope) (templ.Component, error)

type renderReg struct {
	channel string
	typ     reflect.Type
	fn      renderFunc
}

// frame is one event, rendered for every channel that carries it.
type frame struct {
	seq    uint64
	tenant string
	actor  string            // who caused it
	to     map[string]string // channel → the one actor it's for (private and addressed channels)
	name   string
	html   map[string][]byte // channel → SSE "data:" lines, in the source locale
	json   []byte            // SSE "data:" line with the envelope JSON
	trace  string            // traceparent of its render span, when traced

	// Other locales: rendered with the frame for those open streams use, and
	// on demand (a reconnect) for the rest.
	hub    *Hub
	env    catalog.Envelope
	mu     sync.Mutex
	locale map[string]map[string][]byte // locale → channel → data
}

// in is the frame's HTML in a locale.
func (f *frame) in(locale string) map[string][]byte {
	if locale == "" || locale == i18n.Source || f.hub == nil {
		return f.html
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	if m, ok := f.locale[locale]; ok {
		return m
	}
	l := i18n.Default.Locale(locale)
	if l == nil {
		return f.html
	}
	m := f.hub.renderHTML(i18n.With(f.hub.BaseContext(), l), f.env, f.hub.renderers[f.env.Name])
	if f.locale == nil {
		f.locale = map[string]map[string][]byte{}
	}
	f.locale[locale] = m
	return m
}

// Hub fans committed events out to stream connections.
type Hub struct {
	cat  *catalog.Catalog
	proj *projection.Projector
	log  *slog.Logger
	el   *eventlog.Log

	// BaseContext is the context renderers run with (e.g. carrying the UI Env).
	BaseContext func() context.Context
	// OnOpen and OnClose, if set, run when a stream opens and closes (the kernel
	// uses them for presence).
	OnOpen, OnClose func(context.Context, Open)

	regs      []renderReg
	renderers map[string][]renderReg // event name → renderers
	channels  map[string]bool
	addressed map[string]func(catalog.Envelope) string // channel → who each event is for

	inMu    sync.Mutex
	inbox   [][]catalog.Envelope
	inReady chan struct{}

	nc      *nats.Conn
	connMu  sync.Mutex
	conns   map[*conn]struct{}
	lastID  uint64
	locales map[string]int // open streams by locale (other than the source)

	mu      sync.RWMutex // read by every stream at once when an event lands
	ring    []*frame     // ascending seq
	floor   uint64       // ring holds every frame with seq in (floor, head]
	head    uint64
	init    bool
	changed chan struct{}
}

// New creates a hub and subscribes it to the projector.
func New(c *catalog.Catalog, p *projection.Projector, log *slog.Logger) *Hub {
	h := &Hub{
		cat: c, proj: p, log: log.With("component", "stream"),
		BaseContext: context.Background,
		channels:    map[string]bool{},
		addressed:   map[string]func(catalog.Envelope) string{},
		conns:       map[*conn]struct{}{},
		locales:     map[string]int{},
		inReady:     make(chan struct{}, 1),
		changed:     make(chan struct{}),
	}
	p.Subscribe(h.enqueue)
	return h
}

// Channel declares a channel without renderers. Use it for JSON-only channels.
func (h *Hub) Channel(name string) { h.channels[name] = true }

// On renders events of type E onto a channel. The component should produce
// <hx-partial> / hx-swap-oob elements, and it's rendered once per event, not once per
// viewer. Return nil to skip an event.
func On[E any](h *Hub, channel string, fn func(ctx context.Context, e catalog.Event[E]) templ.Component) {
	h.channels[channel] = true
	h.regs = append(h.regs, renderReg{
		channel: channel,
		typ:     reflect.TypeFor[E](),
		fn: func(ctx context.Context, env catalog.Envelope) (templ.Component, error) {
			e, err := catalog.Decode[E](env)
			if err != nil {
				return nil, err
			}
			return fn(ctx, e), nil
		},
	})
}

// Private declares a channel whose events reach only their actor's streams (the
// event's Meta.Actor), in that actor's tenant. Partials on it may show things
// only that person should see.
func (h *Hub) Private(name string) {
	h.Addressed(name, func(env catalog.Envelope) string { return env.Actor })
}

// Addressed declares a channel whose events each reach one member: the actor to
// returns for the event (a recipient in its payload, say), in the event's tenant.
// Like a private channel's, its partials may show what only that member should
// see; and like any channel's, they're kept and replayed on reconnect. An event to
// returns "" for reaches nobody.
func (h *Hub) Addressed(name string, to func(catalog.Envelope) string) {
	h.channels[name] = true
	h.addressed[name] = to
}

// HasChannel reports whether a channel is declared.
func (h *Hub) HasChannel(name string) bool { return h.channels[name] }

// Start resolves renderers and begins rendering. ctx bounds the hub's lifetime. nc,
// if set, carries resets between nodes.
func (h *Hub) Start(ctx context.Context, el *eventlog.Log, nc *nats.Conn) error {
	h.el = el
	if nc != nil {
		sub, err := nc.Subscribe(resetSubject, func(m *nats.Msg) {
			var sel Selector
			if json.Unmarshal(m.Data, &sel) == nil {
				h.ResetLocal(sel)
			}
		})
		if err != nil {
			return fmt.Errorf("stream: reset subscription: %w", err)
		}
		psub, err := nc.Subscribe(pushSubject, func(m *nats.Msg) {
			var p push
			if json.Unmarshal(m.Data, &p) == nil {
				h.pushLocal(p)
			}
		})
		if err != nil {
			return fmt.Errorf("stream: push subscription: %w", err)
		}
		h.nc = nc
		go func() { <-ctx.Done(); _ = sub.Unsubscribe(); _ = psub.Unsubscribe() }()
	}
	h.renderers = map[string][]renderReg{}
	for _, r := range h.regs {
		def, ok := h.cat.EventFor(r.typ)
		if !ok {
			return fmt.Errorf("stream: renderer for unregistered event type %s", r.typ)
		}
		h.renderers[def.Name] = append(h.renderers[def.Name], r)
	}
	go h.run(ctx)
	return nil
}

// resetSubject and pushSubject carry cluster-wide resets and pushes (core NATS,
// not the event log).
const (
	resetSubject = "app.stream.reset"
	pushSubject  = "app.stream.push"
)

// Selector picks connections by principal, and by the place their page names
// (ui.StreamAt). Empty fields match anything, but at least one must be set.
type Selector struct {
	Tenant  string `json:"tenant,omitempty"`
	Actor   string `json:"actor,omitempty"`
	Session string `json:"session,omitempty"`
	Place   string `json:"place,omitempty"`
}

func (s Selector) matches(c *conn) bool {
	if s == (Selector{}) {
		return false
	}
	p := c.who
	return (s.Tenant == "" || s.Tenant == p.Tenant) &&
		(s.Actor == "" || s.Actor == p.Actor) &&
		(s.Session == "" || s.Session == p.Session) &&
		(s.Place == "" || s.Place == c.place)
}

// Open is one open stream: who, the place its page names ("" for none), and an ID
// unique on this node.
type Open struct {
	Who   identity.Principal
	Place string
	ID    string
}

// conn is one open stream.
type conn struct {
	who      identity.Principal
	place    string
	id       string
	channels []string
	locale   string
	once     sync.Once
	reset    chan struct{}
	push     chan []byte // encoded SSE messages (Push)
}

func (c *conn) kick() { c.once.Do(func() { close(c.reset) }) }

// Reset tells matching connections on every node to reload.
func (h *Hub) Reset(sel Selector) {
	h.ResetLocal(sel)
	if h.nc != nil {
		b, _ := json.Marshal(sel)
		if err := h.nc.Publish(resetSubject, b); err != nil {
			h.log.Warn("reset broadcast failed", "err", err)
		}
	}
}

// ResetLocal tells matching connections on this node to reload. Use it from
// projection.AfterCommit hooks, which already run on every node.
func (h *Hub) ResetLocal(sel Selector) {
	h.connMu.Lock()
	defer h.connMu.Unlock()
	for c := range h.conns {
		if sel.matches(c) {
			c.kick()
		}
	}
}

func (h *Hub) track(who identity.Principal, place string, channels []string, locale string) (*conn, func()) {
	c := &conn{who: who, place: place, channels: channels, locale: locale, reset: make(chan struct{}), push: make(chan []byte, 256)}
	h.connMu.Lock()
	h.lastID++
	c.id = strconv.FormatUint(h.lastID, 36)
	h.conns[c] = struct{}{}
	if locale != i18n.Source {
		h.locales[locale]++
	}
	h.connMu.Unlock()
	return c, func() {
		h.connMu.Lock()
		delete(h.conns, c)
		if locale != i18n.Source {
			if h.locales[locale]--; h.locales[locale] <= 0 {
				delete(h.locales, locale)
			}
		}
		h.connMu.Unlock()
	}
}

// inUse lists the locales (other than the source) open streams use.
func (h *Hub) inUse() []string {
	h.connMu.Lock()
	defer h.connMu.Unlock()
	out := make([]string, 0, len(h.locales))
	for l := range h.locales {
		out = append(out, l)
	}
	return out
}

// push is one ephemeral partial on its way to matching connections.
type push struct {
	Sel     Selector          `json:"sel"`
	Channel string            `json:"ch"`
	Data    []byte            `json:"data"`              // SSE data lines, in the source locale
	Locales map[string][]byte `json:"locales,omitempty"` // and in every other locale
}

// Push renders c once (per locale) and sends it to the open streams on channel that sel
// matches, on every node. It isn't an event: it has no sequence, isn't kept for
// reconnects and may be dropped by a slow client, so use it for things a later
// event supersedes (streamed text, progress). sel must name a tenant, and an
// actor too on a private channel.
func (h *Hub) Push(ctx context.Context, sel Selector, channel string, c templ.Component) error {
	p, err := h.render1(sel, channel, c)
	if err != nil {
		return err
	}
	if h.nc == nil {
		h.pushLocal(p)
		return nil
	}
	b, err := json.Marshal(p)
	if err != nil {
		return err
	}
	return h.nc.Publish(pushSubject, b) // every node, this one included, delivers it
}

// PushLocal is Push to this node's streams only: for code that runs on every node
// already, such as presence.Tracker.OnChange.
func (h *Hub) PushLocal(ctx context.Context, sel Selector, channel string, c templ.Component) error {
	p, err := h.render1(sel, channel, c)
	if err == nil {
		h.pushLocal(p)
	}
	return err
}

// render1 renders a push in every locale.
func (h *Hub) render1(sel Selector, channel string, c templ.Component) (push, error) {
	switch {
	case !h.channels[channel]:
		return push{}, fmt.Errorf("stream: push to undeclared channel %q", channel)
	case sel.Tenant == "":
		return push{}, fmt.Errorf("stream: push needs a tenant")
	case h.addressed[channel] != nil && sel.Actor == "":
		return push{}, fmt.Errorf("stream: push to private or addressed channel %q needs an actor", channel)
	}
	var p push
	p.Sel, p.Channel = sel, channel
	for _, l := range i18n.Default.Locales() {
		var buf bytes.Buffer
		if err := c.Render(i18n.With(h.BaseContext(), l), &buf); err != nil {
			return push{}, err
		}
		if l.String() == i18n.Source {
			p.Data = dataLines(buf.Bytes())
		} else {
			if p.Locales == nil {
				p.Locales = map[string][]byte{}
			}
			p.Locales[l.String()] = dataLines(buf.Bytes())
		}
	}
	return p, nil
}

func (h *Hub) pushLocal(p push) {
	h.connMu.Lock()
	defer h.connMu.Unlock()
	for c := range h.conns {
		if !p.Sel.matches(c) || !slices.Contains(c.channels, p.Channel) {
			continue
		}
		data := p.Data
		if d, ok := p.Locales[c.locale]; ok {
			data = d
		}
		msg := append(slices.Clip(data), '\n')
		select {
		case c.push <- msg:
		default: // a client this far behind gets the next event instead
		}
	}
}

// Conns returns the number of open streams on this node.
func (h *Hub) Conns() int {
	h.connMu.Lock()
	defer h.connMu.Unlock()
	return len(h.conns)
}

// Present returns the streams open on this node.
func (h *Hub) Present() []Open {
	h.connMu.Lock()
	defer h.connMu.Unlock()
	out := make([]Open, 0, len(h.conns))
	for c := range h.conns {
		out = append(out, c.open())
	}
	return out
}

func (c *conn) open() Open { return Open{Who: c.who, Place: c.place, ID: c.id} }

// enqueue is the projector callback. It must not block.
func (h *Hub) enqueue(batch []catalog.Envelope) {
	h.inMu.Lock()
	h.inbox = append(h.inbox, batch)
	h.inMu.Unlock()
	select {
	case h.inReady <- struct{}{}:
	default:
	}
}

func (h *Hub) run(ctx context.Context) {
	for {
		select {
		case <-ctx.Done():
			return
		case <-h.inReady:
		}
		h.inMu.Lock()
		batches := h.inbox
		h.inbox = nil
		h.inMu.Unlock()
		for _, batch := range batches {
			h.ingest(ctx, batch)
		}
	}
}

func (h *Hub) ingest(ctx context.Context, batch []catalog.Envelope) {
	frames := make([]*frame, 0, len(batch))
	for _, env := range batch {
		if f := h.render(ctx, env); f != nil {
			frames = append(frames, f)
		}
	}
	last := batch[len(batch)-1].Seq

	h.mu.Lock()
	if !h.init {
		h.init = true
		h.floor = batch[0].Seq - 1
	}
	h.ring = append(h.ring, frames...)
	if over := len(h.ring) - RingSize; over > 0 {
		h.floor = h.ring[over-1].seq
		h.ring = append(h.ring[:0:0], h.ring[over:]...)
	}
	h.head = last
	close(h.changed)
	h.changed = make(chan struct{})
	h.mu.Unlock()
}

// render produces a frame, or nil when no channel carries the event.
func (h *Hub) render(ctx context.Context, env catalog.Envelope) *frame {
	regs := h.renderers[env.Name]
	if len(regs) == 0 {
		return nil
	}
	f := &frame{seq: env.Seq, tenant: env.Tenant, actor: env.Actor, name: env.Name, hub: h, env: env}
	rctx := h.BaseContext()
	if tracing.Enabled() && env.Trace != "" {
		var span trace.Span
		rctx, span = tracing.Start(tracing.Parent(rctx, env.Trace), "stream "+env.Name,
			trace.WithAttributes(tracing.Int64("event.seq", int64(env.Seq)), tracing.Int("renderers", len(regs))))
		defer span.End()
		f.trace = tracing.Traceparent(rctx)
	}
	f.html = h.renderHTML(rctx, env, regs)
	for ch := range f.html {
		if to := h.addressed[ch]; to != nil {
			if f.to == nil {
				f.to = map[string]string{}
			}
			f.to[ch] = to(env)
		}
	}
	if len(f.html) > 0 {
		for _, l := range h.inUse() { // as it is now, for everyone watching in another language
			if loc := i18n.Default.Locale(l); loc != nil {
				if f.locale == nil {
					f.locale = map[string]map[string][]byte{}
				}
				f.locale[l] = h.renderHTML(i18n.With(rctx, loc), env, regs)
			}
		}
	}
	b, _ := json.Marshal(env)
	f.json = dataLines(b)
	return f
}

// renderHTML renders an event for each channel that carries it, in ctx's locale.
func (h *Hub) renderHTML(ctx context.Context, env catalog.Envelope, regs []renderReg) map[string][]byte {
	out := map[string][]byte{}
	for _, r := range regs {
		c, err := r.fn(ctx, env)
		if err != nil {
			h.log.ErrorContext(ctx, "render", "event", env.Name, "seq", env.Seq, "err", err)
			continue
		}
		if c == nil {
			continue
		}
		var buf bytes.Buffer
		if err := c.Render(ctx, &buf); err != nil {
			h.log.ErrorContext(ctx, "render", "event", env.Name, "seq", env.Seq, "err", err)
			continue
		}
		out[r.channel] = append(out[r.channel], dataLines(buf.Bytes())...)
	}
	return out
}

// dataLines encodes a payload as SSE data lines ("data: …\n" per line).
func dataLines(b []byte) []byte {
	var out bytes.Buffer
	for line := range bytes.SplitSeq(bytes.TrimRight(b, "\n"), []byte("\n")) {
		out.WriteString("data: ")
		out.Write(bytes.TrimRight(line, "\r"))
		out.WriteByte('\n')
	}
	return out.Bytes()
}

// sub is one connection's view: whose, which channels, and whether it wants JSON.
type sub struct {
	tenant   string
	actor    string
	locale   string
	channels []string
	json     bool
}

type position int

const (
	posOK     position = iota // frames returned; cursor advanced to head
	posBehind                 // cursor older than the ring: replay from the log
	posAhead                  // cursor newer than the hub has seen
)

// since returns frames after cursor that match s, the new cursor and a change channel.
func (h *Hub) since(cursor uint64, s sub) ([]*frame, uint64, position, <-chan struct{}) {
	h.mu.RLock()
	defer h.mu.RUnlock()
	if !h.init {
		seq := h.proj.Seq() // nothing ingested yet: everything up to here is already settled
		switch {
		case cursor < seq:
			return nil, cursor, posBehind, h.changed
		case cursor > seq:
			return nil, cursor, posAhead, h.changed
		}
		return nil, cursor, posOK, h.changed
	}
	if cursor < h.floor {
		return nil, cursor, posBehind, h.changed
	}
	if cursor > h.head {
		return nil, cursor, posAhead, h.changed
	}
	i := sort.Search(len(h.ring), func(i int) bool { return h.ring[i].seq > cursor })
	var out []*frame
	for _, f := range h.ring[i:] {
		if f.tenant == s.tenant && s.wants(f) {
			out = append(out, f)
		}
	}
	return out, h.head, posOK, h.changed
}

func (s sub) wants(f *frame) bool {
	for _, ch := range s.channels {
		if s.sees(f, ch) {
			return true
		}
	}
	return false
}

// sees reports whether f carries channel ch for this connection.
func (s sub) sees(f *frame, ch string) bool {
	if _, ok := f.html[ch]; !ok {
		return false
	}
	to, scoped := f.to[ch]
	return !scoped || (to != "" && to == s.actor)
}

// encode writes a frame as SSE messages for s, reporting whether it wrote any.
func (s sub) encode(w *bytes.Buffer, f *frame) bool {
	var ib [32]byte
	id := append(strconv.AppendUint(append(ib[:0], "id: "...), f.seq, 10), '\n')
	var html bool
	var in map[string][]byte
	for _, ch := range s.channels {
		if !s.sees(f, ch) {
			continue
		}
		if in == nil {
			in = f.in(s.locale)
		}
		if d := in[ch]; len(d) > 0 {
			if !html {
				w.Write(id)
				html = true
			}
			w.Write(d)
		}
	}
	if html {
		w.WriteByte('\n')
	}
	if s.json {
		w.WriteString("event: " + f.name + "\n")
		w.Write(id)
		w.Write(f.json)
		w.WriteByte('\n')
	}
	return html || s.json
}

// replay renders (from, to] for s straight from the log.
func (h *Hub) replay(ctx context.Context, s sub, from, to uint64, emit func(*frame) error) error {
	if h.el == nil || from >= to {
		return nil
	}
	envs, err := h.el.Read(ctx, eventlog.TenantFilter(s.tenant), from+1, to)
	if err != nil {
		return err
	}
	for _, env := range envs {
		if f := h.render(ctx, env); f != nil && s.wants(f) {
			if err := emit(f); err != nil {
				return err
			}
		}
	}
	return nil
}

func parseChannels(raw []string) []string {
	var out []string
	seen := map[string]bool{}
	for _, r := range raw {
		for c := range strings.SplitSeq(r, ",") {
			if c = strings.TrimSpace(c); c != "" && !seen[c] {
				seen[c] = true
				out = append(out, c)
			}
		}
	}
	return out
}
