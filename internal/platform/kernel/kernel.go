// Package kernel is the composition root's runtime: it loads config, builds the
// shared services, lets modules register themselves, and runs the HTTP server with
// graceful shutdown.
//
// Lifecycle: New constructs every service without I/O, so modules can register
// against them (and `app gen` can describe the catalog). Start does the I/O: it
// migrates SQLite, boots NATS, opens the event log and starts the projector and the
// stream hub. Serve runs HTTP and then tears down in reverse order.
//
// A module is a self-contained package with one entry point:
//
//	func Module() kernel.Module
//
// Removing a feature means deleting its line in internal/app/app.go and its folder.
//
// Batteries plug into ports: fields with working defaults that a battery replaces
// during Register (Identify, Scope, Roles, Users, Mailer, Limiter, Files,
// SignInPath, NoTenantPath), or add to (Models, which New fills from APP_LLM_* settings).
// Code that needs a capability reads the port when it runs, never at registration,
// so module order doesn't matter and removing a battery falls back to the default.
package kernel

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net"
	"net/http"
	"net/url"
	"os"
	"os/signal"
	"path/filepath"
	"runtime/debug"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"time"

	"github.com/aaronl1011/letterbox/internal/platform/action"
	"github.com/aaronl1011/letterbox/internal/platform/assets"
	"github.com/aaronl1011/letterbox/internal/platform/blob"
	"github.com/aaronl1011/letterbox/internal/platform/bus"
	"github.com/aaronl1011/letterbox/internal/platform/catalog"
	"github.com/aaronl1011/letterbox/internal/platform/codegen"
	"github.com/aaronl1011/letterbox/internal/platform/config"
	"github.com/aaronl1011/letterbox/internal/platform/db"
	"github.com/aaronl1011/letterbox/internal/platform/devreload"
	"github.com/aaronl1011/letterbox/internal/platform/eventlog"
	"github.com/aaronl1011/letterbox/internal/platform/hlc"
	"github.com/aaronl1011/letterbox/internal/platform/httpx"
	"github.com/aaronl1011/letterbox/internal/platform/i18n"
	"github.com/aaronl1011/letterbox/internal/platform/identity"
	"github.com/aaronl1011/letterbox/internal/platform/jobs"
	"github.com/aaronl1011/letterbox/internal/platform/limit"
	"github.com/aaronl1011/letterbox/internal/platform/llm"
	"github.com/aaronl1011/letterbox/internal/platform/llm/connect"
	"github.com/aaronl1011/letterbox/internal/platform/mail"
	"github.com/aaronl1011/letterbox/internal/platform/presence"
	"github.com/aaronl1011/letterbox/internal/platform/projection"
	"github.com/aaronl1011/letterbox/internal/platform/reactor"
	"github.com/aaronl1011/letterbox/internal/platform/stream"
	"github.com/aaronl1011/letterbox/internal/platform/tracing"
	"github.com/aaronl1011/letterbox/internal/ui"
	"github.com/aaronl1011/letterbox/web"

	"github.com/a-h/templ"
	"go.opentelemetry.io/otel/metric"
)

// Scoper refines an identified principal's tenant and role (the tenancy battery).
type Scoper func(r *http.Request, p identity.Principal) (identity.Principal, error)

// Module is a unit of functionality that registers routes, actions, events, jobs…
type Module interface {
	Name() string
	Register(k *Kernel) error
}

// ModuleFunc adapts a function into a Module.
type ModuleFunc struct {
	ID string
	Fn func(k *Kernel) error
}

func (m ModuleFunc) Name() string             { return m.ID }
func (m ModuleFunc) Register(k *Kernel) error { return m.Fn(k) }

// OfflinePath is the page the service worker shows for pages this device hasn't saved.
const OfflinePath = "/offline"

// Kernel exposes the shared services modules build on.
type Kernel struct {
	Config config.Config
	Log    *slog.Logger
	Assets *assets.Assets
	BootID string // changes every process start; used by dev reload

	Catalog   *catalog.Catalog      // every action and event
	DB        *db.DB                // node-local projections
	Projector *projection.Projector // event log → DB
	Stream    *stream.Hub           // DB commits → browsers
	Actions   *action.Dispatcher    // the one way to change state
	Reactors  *reactor.Set          // events → side effects, once per cluster
	Jobs      *jobs.Queue           // background work: now, later or on a schedule, once per cluster
	Presence  *presence.Tracker     // who has a live stream open, and where, cluster-wide (OnChange before Start)

	// Ports (see the package doc).
	Identify     identity.Resolver  // who is asking; default: everyone is one anonymous owner
	Scope        Scoper             // which tenant and role a signed-in actor acts in (nil = as identified)
	Roles        identity.Roles     // an actor's current role in a tenant, outside a request; default: identity.DefaultRoles
	Users        identity.Directory // who an actor is; default: known only by ID
	Mailer       mail.Mailer        // default: logs and drops
	Limiter      limit.Limiter      // default: unlimited
	SignInPath   string             // where signed-out visitors go ("" = answer 401)
	NoTenantPath string             // where users without a tenant go ("" = answer 403)
	Models       *llm.Router        // language models by endpoint name, from APP_LLM_* (llm.FromEnv); empty = ErrNoModel
	Files        *blob.Files        // uploaded files (blob.File action fields); default nil: uploads refused

	// The app's look (look.go): set by the kernel.Brand and kernel.Shell lines in app.go.
	Brand ui.Brand  // name and colours; read at registration too (Brand applies first)
	Shell ui.Layout // every page's frame (nil: ui.DefaultShell)
	// AccountSettings optionally adds app-specific preferences to the auth account page.
	AccountSettings func(context.Context) (templ.Component, error)

	// Available after Start.
	Bus    *bus.Bus
	Events *eventlog.Log

	mux      *http.ServeMux
	ready    atomic.Bool
	started  bool
	stopCore context.CancelFunc
	header   []headerItem
	commands []ui.Command
	searches []ui.Search
	channels []string // every page's stream subscribes to these
	use      []httpx.Middleware
	env      ui.Env
	envOnce  sync.Once
	onStart  []func(context.Context) error
	onStop   []func(context.Context) error
	workers  []func(context.Context)
	modules  []string
	draining chan struct{}
}

// Draining is closed when graceful shutdown begins. Long-lived handlers (SSE streams)
// must return when it closes, so in-flight requests can finish while streams end.
func (k *Kernel) Draining() <-chan struct{} { return k.draining }

// Handle registers a route using net/http pattern syntax ("GET /tasks/{id}").
func (k *Kernel) Handle(pattern string, h http.Handler) { k.mux.Handle(pattern, h) }

// HandleFunc registers a route handler function.
func (k *Kernel) HandleFunc(pattern string, h http.HandlerFunc) { k.mux.Handle(pattern, h) }

// OnStart registers a startup hook. Hooks run in registration order once the bus and
// event log are up (k.Bus, k.Events), before projections start and before serving.
// Use them for I/O a module needs, such as creating KV buckets.
func (k *Kernel) OnStart(fn func(context.Context) error) { k.onStart = append(k.onStart, fn) }

type headerItem struct {
	order int
	c     templ.Component
}

// AddHeader adds an item to the shell header. Lower order renders first.
func (k *Kernel) AddHeader(order int, c templ.Component) {
	k.header = append(k.header, headerItem{order, c})
}

// AddPageChannel makes every page's stream (ui.Stream) subscribe to channel too,
// for a header item kept live on every page, such as a notification bell.
func (k *Kernel) AddPageChannel(channel string) { k.channels = append(k.channels, channel) }

// AddCommand offers a command in the command palette (⌘K), typically a page:
//
//	k.AddCommand(ui.Command{Label: "Notes", Href: "/notes", Group: "Go to"})
func (k *Kernel) AddCommand(c ui.Command) { k.commands = append(k.commands, c) }

// AddSearch adds a search provider to the command palette. Providers run in
// registration order for queries of two or more characters; each should return a
// handful of results, scoped to the request's principal.
func (k *Kernel) AddSearch(fn ui.Search) { k.searches = append(k.searches, fn) }

// search serves the palette's results: GET /_search?q=…
func (k *Kernel) search(w http.ResponseWriter, r *http.Request) {
	q := strings.TrimSpace(r.URL.Query().Get("q"))
	var out []ui.Command
	if len([]rune(q)) >= 2 && len(q) <= 200 {
		ctx, cancel := context.WithTimeout(r.Context(), time.Second)
		defer cancel()
		for _, fn := range k.searches {
			cs, err := fn(ctx, q)
			if err != nil {
				k.Log.WarnContext(ctx, "search", "err", err)
				continue
			}
			out = append(out, cs...)
		}
	}
	w.Header().Set("Cache-Control", "no-store")
	httpx.Render(w, r, http.StatusOK, ui.SearchResults(out))
}

// RequireUser guards a page for signed-in users (a tenant is optional).
func (k *Kernel) RequireUser(h http.Handler) http.Handler { return k.require(h, false) }

// RequireMember guards a page for signed-in members of a tenant. Visitors are sent
// to SignInPath, users without a tenant to NoTenantPath, each returning here after.
func (k *Kernel) RequireMember(h http.Handler) http.Handler { return k.require(h, true) }

func (k *Kernel) require(h http.Handler, tenant bool) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		p, _ := identity.From(r.Context())
		next := r.URL.RequestURI()
		switch {
		case !p.Authenticated():
			if u := ui.SignInURL(r.Context(), next); u != "" {
				http.Redirect(w, r, u, http.StatusSeeOther)
				return
			}
			httpx.Render(w, r, http.StatusUnauthorized, ui.ActionErrorPage(&catalog.Error{Code: catalog.CodeUnauthorized, Message: "Sign in to continue."}, "/"))
			return
		case tenant && !p.InTenant():
			if k.NoTenantPath != "" {
				http.Redirect(w, r, k.NoTenantPath+"?next="+url.QueryEscape(next), http.StatusSeeOther)
				return
			}
			httpx.Render(w, r, http.StatusForbidden, ui.ActionErrorPage(catalog.Forbidden("You're not a member here."), "/"))
			return
		}
		h.ServeHTTP(w, r)
	})
}

// Use adds middleware around every route. It runs after the request's principal is
// resolved, in registration order (the first added is outermost).
func (k *Kernel) Use(mw httpx.Middleware) { k.use = append(k.use, mw) }

// OnStop registers a shutdown hook. Hooks run in reverse registration order.
func (k *Kernel) OnStop(fn func(context.Context) error) { k.onStop = append(k.onStop, fn) }

// Go registers a background worker that runs for the lifetime of the server. Its
// context is cancelled when shutdown begins.
func (k *Kernel) Go(fn func(context.Context)) { k.workers = append(k.workers, fn) }

// Main runs the app and exits non-zero on failure. Use it from cmd/app.
//
//	app          serve (configured by APP_* environment variables)
//	app gen DIR  write generated client types and schemas under DIR (the repo root)
func Main(mods ...Module) {
	if len(os.Args) > 2 && os.Args[1] == "gen" {
		if err := Gen(os.Args[2], mods...); err != nil {
			fmt.Fprintln(os.Stderr, "gen:", err)
			os.Exit(1)
		}
		return
	}
	if err := Run(context.Background(), mods...); err != nil {
		fmt.Fprintln(os.Stderr, "fatal:", err)
		os.Exit(1)
	}
}

// Run loads configuration from the environment and serves until SIGINT/SIGTERM.
func Run(ctx context.Context, mods ...Module) error {
	cfg, err := config.Load()
	if err != nil {
		return err
	}
	k, err := New(cfg, mods...)
	if err != nil {
		return err
	}
	ctx, stop := signal.NotifyContext(ctx, os.Interrupt, syscall.SIGTERM)
	defer stop()
	return k.Serve(ctx)
}

// Gen registers modules without starting anything and writes generated artifacts.
func Gen(root string, mods ...Module) error {
	cfg, _ := config.LoadFrom(func(string) string { return "" })
	cfg.Env = config.Test
	k, err := New(cfg, mods...)
	if err != nil {
		return err
	}
	return codegen.Write(k.Catalog, root)
}

// New builds a kernel and registers modules. It does no I/O.
func New(cfg config.Config, mods ...Module) (*Kernel, error) {
	k := &Kernel{
		Config:   cfg,
		Log:      newLogger(cfg),
		BootID:   fmt.Sprintf("%x", time.Now().UnixNano()),
		Identify: identity.Anonymous,
		Roles:    identity.DefaultRoles,
		Users:    identity.Nobody{},
		Models:   llm.NewRouter(),
		Limiter:  limit.Unlimited{},
		mux:      http.NewServeMux(),
		draining: make(chan struct{}),
	}
	slog.SetDefault(k.Log)
	k.Mailer = mail.Log{Logger: k.Log}
	if err := connect.Env(k.Models, cfg.Get); err != nil {
		return nil, err // a misconfigured model fails at boot, not on first use
	}

	database, err := db.Open(filepath.Join(cfg.DataDir, "app.db"))
	if err != nil {
		return nil, err
	}
	k.DB = database
	k.DB.Migrations("platform", projection.Migrations())
	k.Catalog = catalog.New()
	k.Projector = projection.New(k.Catalog, k.DB, k.Log)
	k.Stream = stream.New(k.Catalog, k.Projector, k.Log)
	k.Presence = presence.New(cfg.Node, k.Log)
	k.Actions = action.New(k.Catalog, k.DB, k.Projector, k.Log)
	k.Actions.Clock = hlc.New(cfg.Node, nil)
	k.Reactors = reactor.New(k.Catalog, k.Projector, k.Log)
	k.Jobs = jobs.New(k.Log)
	k.Jobs.Ready = k.CatchUp

	var a *assets.Assets
	dist := web.Dist()
	if cfg.Dev() {
		dist = os.DirFS(cfg.WebDir)
	}
	a, err = assets.New(dist, cfg.Dev())
	if err != nil {
		return nil, err
	}
	k.Assets = a
	k.mux.Handle("GET "+assets.Prefix, a)
	for _, p := range a.RootFiles() {
		k.mux.Handle("GET "+p, a)
	}

	if cfg.Dev() {
		r := devreload.New(cfg.WebDir, k.BootID, a, k.Log, k.draining)
		k.Handle("GET "+devreload.Path, r)
		k.Go(r.Watch)
	}

	// Offline support: the service worker and the page it shows for pages this
	// device hasn't saved.
	k.Handle("GET "+assets.ServiceWorkerPath, a.ServiceWorker(OfflinePath))
	k.HandleFunc("GET "+OfflinePath, func(w http.ResponseWriter, r *http.Request) {
		httpx.Render(w, r.WithContext(ui.Unscoped(r.Context())), http.StatusOK, ui.OfflinePage())
	})

	k.HandleFunc("GET /healthz", func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(http.StatusNoContent) })
	k.HandleFunc("GET /readyz", func(w http.ResponseWriter, _ *http.Request) {
		if !k.ready.Load() || !k.Projector.Ready() {
			w.WriteHeader(http.StatusServiceUnavailable)
			return
		}
		w.WriteHeader(http.StatusNoContent)
	})

	k.Stream.BaseContext = func() context.Context { return ui.ContextWithEnv(context.Background(), k.uiEnv()) }
	k.Handle("POST "+action.Path+"{name}", action.Handler(k.Actions, action.Views{
		Error: ui.ActionError, Success: ui.ActionSuccess, ErrorPage: ui.ActionErrorPage,
		SignIn: func(r *http.Request, back string) string { return ui.SignInURL(r.Context(), back) },
	}, k.Log))
	k.Handle("GET "+stream.Path, k.Stream.Handler(k.draining, k.Resolve))
	k.HandleFunc("GET /_search", k.search)
	k.HandleFunc("POST "+ui.LocalePath, k.setLocale)

	k.HandleFunc("GET "+ui.ManifestPath, k.serveManifest)

	for _, m := range mods {
		if b, ok := m.(brandModule); ok {
			k.Brand = b.b
		}
	}
	k.Brand = ui.BrandOf(k.Brand)
	for _, m := range mods {
		sets, handlers := len(k.DB.Modules()), k.Projector.Len()
		if err := m.Register(k); err != nil {
			return nil, fmt.Errorf("module %s: %w", m.Name(), err)
		}
		// The module's projections belong to the read model its migrations name,
		// so a rebuild of that read model replays into them (package projection).
		model := m.Name()
		if added := k.DB.Modules()[sets:]; len(added) == 1 {
			model = added[0]
		}
		k.Projector.Tag(handlers, model)
		k.modules = append(k.modules, m.Name())
	}
	if err := k.Actions.CheckFileTags(); err != nil {
		return nil, err
	}
	return k, nil
}

// Handler returns the fully wrapped root handler.
func (k *Kernel) Handler() http.Handler {
	mw := []httpx.Middleware{
		httpx.WithRecover(k.Log),
		httpx.WithRequestID(),
		httpx.WithTracing(untraced),
		httpx.WithLogging(k.Log),
		httpx.WithSecurityHeaders(httpx.SecurityOptions{HSTS: k.Config.Secure()}),
		httpx.WithCrossOriginProtection(),
		httpx.WithCompression(),
		withSpeculationRules(k.Assets),
		httpx.WithFlash(),
		k.withSeen(), // before anything reads state (identity reads memberships)
		withLocale,
		ui.WithEnv(k.uiEnv()),
		k.withIdentity(),
	}
	return httpx.Chain(httpx.Routed(k.mux), append(mw, k.use...)...)
}

// SeenCookie carries, in a cluster, the last sequence a browser's own change
// committed at, so whichever node serves its next request first catches up to
// it: read-your-writes across nodes, with no sticky sessions.
const SeenCookie = "seen"

// seenWait bounds how long a request waits for this node to catch up.
const seenWait = 2 * time.Second

func (k *Kernel) setSeen(w http.ResponseWriter, seq uint64) {
	http.SetCookie(w, &http.Cookie{
		Name: SeenCookie, Value: strconv.FormatUint(seq, 10), Path: "/", MaxAge: 60,
		HttpOnly: true, Secure: k.Config.Secure(), SameSite: http.SameSiteLaxMode,
	})
}

// withSeen holds a request until this node has projected the browser's last
// change (see SeenCookie). Streams have a cursor of their own, and static
// assets don't depend on state.
func (k *Kernel) withSeen() httpx.Middleware {
	return func(next http.Handler) http.Handler {
		if k.Bus == nil || !k.Bus.Clustered() {
			return next
		}
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if c, err := r.Cookie(SeenCookie); err == nil && r.URL.Path != stream.Path && !strings.HasPrefix(r.URL.Path, assets.Prefix) {
				if seq, err := strconv.ParseUint(c.Value, 10, 64); err == nil && seq > k.Projector.Seq() {
					ctx, cancel := context.WithTimeout(r.Context(), seenWait)
					if k.Projector.WaitFor(ctx, seq) != nil && r.Context().Err() == nil {
						k.Log.WarnContext(r.Context(), "projection lagging", "want", seq, "have", k.Projector.Seq())
					}
					cancel()
				}
			}
			next.ServeHTTP(w, r)
		})
	}
}

// withLocale negotiates each request's language, except for static assets: the
// same in every language, they mustn't Vary on it (a service worker's cache
// honours Vary, so a cached asset could miss when the page needs it offline).
func withLocale(next http.Handler) http.Handler {
	localized := i18n.Default.Middleware(next)
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if strings.HasPrefix(r.URL.Path, assets.Prefix) {
			next.ServeHTTP(w, r)
			return
		}
		localized.ServeHTTP(w, r)
	})
}

// setLocale remembers someone's language (the footer's picker) in a cookie.
func (k *Kernel) setLocale(w http.ResponseWriter, r *http.Request) {
	l := i18n.Default.Locale(r.PostFormValue("lang"))
	if l == nil {
		http.Error(w, "unknown language", http.StatusBadRequest)
		return
	}
	http.SetCookie(w, &http.Cookie{
		Name: i18n.Cookie, Value: l.String(), Path: "/", MaxAge: 400 * 24 * 60 * 60,
		HttpOnly: true, Secure: k.Config.Secure(), SameSite: http.SameSiteLaxMode,
	})
	if httpx.IsHTMX(r) {
		w.Header().Set("HX-Refresh", "true")
		w.WriteHeader(http.StatusNoContent)
		return
	}
	next := httpx.SafeNext(r.PostFormValue("next"), "")
	if next == "" {
		next = "/"
		if ref, err := url.Parse(r.Referer()); err == nil && ref.Host == r.Host {
			next = httpx.SafeNext(ref.RequestURI(), "/")
		}
	}
	http.Redirect(w, r, next, http.StatusSeeOther)
}

// untraced leaves long-lived and static requests out of traces: a stream's
// deliveries are traced with the change they carry instead.
func untraced(r *http.Request) bool {
	p := r.URL.Path
	return p == stream.Path || p == devreload.Path || p == "/healthz" || p == "/readyz" ||
		strings.HasPrefix(p, assets.Prefix) || strings.HasPrefix(p, "/_dev/")
}

// uiEnv is computed once, after every module has registered.
func (k *Kernel) uiEnv() ui.Env {
	k.envOnce.Do(func() {
		items := slices.Clone(k.header)
		slices.SortStableFunc(items, func(a, b headerItem) int { return a.order - b.order })
		k.env = ui.Env{Assets: k.Assets, Dev: k.Config.Dev(), Brand: k.Brand, Shell: k.Shell, SignIn: k.SignInPath, Commands: k.commands, Search: len(k.searches) > 0, Channels: k.channels}
		for _, it := range items {
			k.env.Header = append(k.env.Header, it.c)
		}
	})
	return k.env
}

// Resolve determines a request's principal through the Identify and Scope ports.
func (k *Kernel) Resolve(r *http.Request) (identity.Principal, error) {
	p, err := k.Identify(r)
	if err != nil || !p.Authenticated() || k.Scope == nil {
		return p, err
	}
	return k.Scope(r, p)
}

// withIdentity attaches the request's principal. Failure leaves it unset, and
// handlers that need it answer 401.
func (k *Kernel) withIdentity() httpx.Middleware {
	return func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			p, err := k.Resolve(r)
			if err != nil {
				k.Log.WarnContext(r.Context(), "identify", "err", err)
				p = identity.Principal{} // treat as a visitor
			}
			r = r.WithContext(identity.With(r.Context(), p))
			next.ServeHTTP(w, r)
		})
	}
}

// Start performs startup I/O: storage, bus, event log, projector and stream hub.
// It's idempotent, and Serve calls it. Tests call it directly to use the kernel
// without a listener, then call Stop.
func (k *Kernel) Start(ctx context.Context) error {
	if k.started {
		return nil
	}
	if err := os.MkdirAll(k.Config.DataDir, 0o750); err != nil {
		return fmt.Errorf("data dir: %w", err)
	}
	if err := k.DB.Migrate(ctx); err != nil {
		return err
	}
	b, err := bus.Start(bus.Options{
		URL: k.Config.NATSURL, StoreDir: filepath.Join(k.Config.DataDir, "nats"), Name: k.Config.Node, Log: k.Log,
		Cluster: bus.Cluster{
			Name: k.Config.Cluster.Name, Listen: k.Config.Cluster.Listen,
			Routes: k.Config.Cluster.Routes, Secret: k.Config.Cluster.Secret,
		},
		Replicas: k.Config.Cluster.Replicas,
	})
	if err != nil {
		return err
	}
	k.Bus = b
	el, err := eventlog.Open(ctx, b.Conn, b.JS)
	if err != nil {
		return errors.Join(err, b.Close(ctx))
	}
	k.Events = el
	k.Actions.Attach(el)
	k.Actions.Limiter = k.Limiter
	k.Actions.Files = k.Files
	if b.Clustered() {
		k.Actions.Committed = k.setSeen
	}
	for _, fn := range k.onStart {
		if err := fn(ctx); err != nil {
			return errors.Join(err, b.Close(ctx))
		}
	}

	core, stop := context.WithCancel(context.Background())
	k.stopCore = stop
	fail := func(err error) error { stop(); return errors.Join(err, b.Close(ctx)) }
	if err := k.Stream.Start(core, el, b.Conn); err != nil {
		return fail(err)
	}
	if err := k.Projector.Start(core, el); err != nil {
		return fail(err)
	}
	// Jobs before reactors: a reactor catching up on start may enqueue or schedule.
	if err := k.Jobs.Start(core, b.JS); err != nil {
		return fail(err)
	}
	if err := k.Reactors.Start(core, el); err != nil {
		return fail(err)
	}
	if err := k.Presence.Start(core, b.JS, k.streams); err != nil {
		return fail(err)
	}
	k.Stream.OnOpen = func(ctx context.Context, o stream.Open) { k.Presence.Touch(ctx, presence.Stream(o)) }
	k.Stream.OnClose = func(ctx context.Context, o stream.Open) { k.Presence.Leave(ctx, presence.Stream(o)) }
	if err := k.gauges(); err != nil {
		return fail(err)
	}
	k.started = true
	return nil
}

// gauges reports this node's live state as metrics.
func (k *Kernel) gauges() error {
	m := tracing.Meter()
	conns, err := m.Int64ObservableGauge("app.stream.connections", metric.WithDescription("Open stream connections on this node"))
	if err != nil {
		return err
	}
	seq, err := m.Int64ObservableGauge("app.projector.seq", metric.WithDescription("The last event this node has projected"))
	if err != nil {
		return err
	}
	reg, err := m.RegisterCallback(func(_ context.Context, o metric.Observer) error {
		o.ObserveInt64(conns, int64(k.Stream.Conns()))
		o.ObserveInt64(seq, int64(k.Projector.Seq())) //nolint:gosec // sequences fit in int64
		return nil
	}, conns, seq)
	if err != nil {
		return err
	}
	k.OnStop(func(context.Context) error { return reg.Unregister() })
	return nil
}

// CatchUp waits until this node's projections include everything committed so
// far, so what's read next is current (as of the call).
func (k *Kernel) CatchUp(ctx context.Context) error {
	head, err := k.Events.LastSeq(ctx)
	if err != nil {
		return err
	}
	ctx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	return k.Projector.WaitFor(ctx, head)
}

// Stop releases what Start acquired, after the hooks registered with OnStop.
func (k *Kernel) Stop(ctx context.Context) error {
	var errs []error
	for i := len(k.onStop) - 1; i >= 0; i-- {
		errs = append(errs, k.onStop[i](ctx))
	}
	k.onStop = nil
	if k.started {
		k.stopCore()
		errs = append(errs, k.Bus.Close(ctx))
		k.started = false
	}
	errs = append(errs, k.DB.Close())
	return errors.Join(errs...)
}

// Serve listens on Config.Addr until ctx is cancelled, then shuts down gracefully.
func (k *Kernel) Serve(ctx context.Context) error {
	var lc net.ListenConfig
	ln, err := lc.Listen(ctx, "tcp", k.Config.Addr)
	if err != nil {
		return err
	}
	return k.ServeListener(ctx, ln)
}

// ServeListener is Serve on an existing listener (used by tests and tools).
func (k *Kernel) ServeListener(ctx context.Context, ln net.Listener) error {
	if err := k.Start(ctx); err != nil {
		_ = ln.Close()
		return errors.Join(err, k.DB.Close())
	}
	srv := &http.Server{
		Handler:           k.Handler(),
		ReadHeaderTimeout: 5 * time.Second,
		IdleTimeout:       120 * time.Second,
		// No global WriteTimeout: SSE streams are long-lived. Handlers that need one
		// set it with http.ResponseController.
		ErrorLog: slog.NewLogLogger(k.Log.Handler(), slog.LevelWarn),
	}

	wctx, stopWorkers := context.WithCancel(ctx)
	defer stopWorkers()
	for _, fn := range k.workers {
		go fn(wctx)
	}

	errc := make(chan error, 1)
	go func() { errc <- srv.Serve(ln) }()
	k.ready.Store(true)
	k.Log.Info("listening", "addr", ln.Addr().String(), "env", k.Config.Env, "modules", k.modules, "rev", Revision())

	select {
	case err := <-errc:
		return errors.Join(err, k.Stop(context.Background()))
	case <-ctx.Done():
	}

	k.ready.Store(false)
	close(k.draining)
	stopWorkers()
	k.Log.Info("shutting down")
	sctx, cancel := context.WithTimeout(context.Background(), k.Config.ShutdownTimeout)
	defer cancel()
	errs := []error{srv.Shutdown(sctx), k.Stop(sctx)}
	if err := errors.Join(errs...); err != nil && !errors.Is(err, http.ErrServerClosed) {
		return err
	}
	return nil
}

// withSpeculationRules advertises prefetch rules on document navigations through the
// Speculation-Rules header. It's CSP-clean, with no inline <script type=speculationrules>.
func withSpeculationRules(a *assets.Assets) httpx.Middleware {
	return func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.Header.Get("Sec-Fetch-Dest") == "document" && a.Has("speculation.json") {
				w.Header().Set("Speculation-Rules", `"`+a.URL("speculation.json")+`"`)
			}
			next.ServeHTTP(w, r)
		})
	}
}

func newLogger(cfg config.Config) *slog.Logger {
	opts := &slog.HandlerOptions{Level: cfg.LogLevel}
	if cfg.Dev() {
		return slog.New(tracing.LogHandler(slog.NewTextHandler(os.Stderr, opts)))
	}
	return slog.New(tracing.LogHandler(slog.NewJSONHandler(os.Stderr, opts)))
}

// Revision is the VCS revision the binary was built from ("dev" if unknown).
func Revision() string {
	if bi, ok := debug.ReadBuildInfo(); ok {
		for _, s := range bi.Settings {
			if s.Key == "vcs.revision" && len(s.Value) >= 7 {
				return s.Value[:7]
			}
		}
	}
	return "dev"
}

// streams lists this node's open streams, for presence's heartbeat.
func (k *Kernel) streams() []presence.Stream {
	open := k.Stream.Present()
	out := make([]presence.Stream, len(open))
	for i, o := range open {
		out[i] = presence.Stream(o)
	}
	return out
}
