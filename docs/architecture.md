# Architecture

How the template works and why it's shaped this way. The README is the tour; this is the map. Decisions
have their own records in [decisions/](decisions/), cited here as (0009).

- [Principles](#principles)
- [Stack](#stack)
- [The shape of a change](#the-shape-of-a-change)
- [Catalog and actions](#catalog-and-actions)
- [Event log](#event-log)
- [Projections and SQLite](#projections-and-sqlite)
- [Streaming](#streaming)
- [Pages and the client](#pages-and-the-client)
- [Offline](#offline)
- [Identity and tenancy](#identity-and-tenancy)
- [Background work](#background-work)
- [Agents](#agents)
- [Uploads, languages and traces](#uploads-languages-and-traces)
- [Clusters](#clusters)
- [Modules and batteries](#modules-and-batteries)
- [Repository layout](#repository-layout)
- [Tooling and tests](#tooling-and-tests)

## Principles

1. **One way to change state.** Every mutation is an action struct, whether it comes from an htmx form, a web
   component, the offline outbox or an agent. Handlers turn actions into events, and events are the only
   things that change data.
2. **The platform first.** HTML over the wire, SSE, `<dialog>`, `popover`, View Transitions, Speculation Rules,
   cascade layers, container queries. JavaScript is for interactions that need it.
3. **Light at rest, strong under load.** One static binary with embedded NATS and SQLite. The same binary
   clusters without code changes.
4. **Generated, never duplicated.** TS types, JSON Schemas (agent tools) and message keys are generated from Go
   and JSON sources. A hand-written copy is a bug.
5. **Every module can be removed.** A battery is one package plus one line in `internal/app/app.go`.
6. **Budgets are enforced, not hoped for.** Payload, binary size, cold start and latency are checked by
   `make budget`, which `make ci` runs.
7. **Generic first.** If something only makes sense for one kind of app, it belongs in that app. The template
   answers "how", never "what" (0008).

## Stack

| Concern            | Choice |
|--------------------|--------|
| Language           | Go (language 1.26, toolchain pinned in `go.mod`); stdlib `net/http` routing, `slog`, iterators |
| HTML               | templ (type-checked components compiled to Go) |
| Hypermedia         | htmx 4 (fetch-based, built-in morphing, `hx-sse:connect`, `<hx-partial>`), vendored and hash-pinned |
| Rich interactions  | Vanilla custom elements in TypeScript, bundled by esbuild's Go API |
| Transport          | SSE for server → client (one stream per tab); `POST /a/{action}` for client → server |
| Event backbone     | Embedded NATS + JetStream; nodes' servers cluster over routes, or join an external cluster |
| Storage            | SQLite (WAL, pure-Go `modernc.org/sqlite`) with sqlc for typed queries |
| Client storage     | IndexedDB, for the outbox only. The page's markup is the snapshot |
| Offline            | A hand-written service worker: precache, saved pages, Background Sync |
| CSS                | Vanilla: `@layer`, nesting, `@container`, `:has()`, OKLCH tokens. No build step |
| IDs and clocks     | UUIDv7 IDs; hybrid logical clocks for conflict ordering |
| Auth               | Passkeys (go-webauthn) with magic links as the fallback; `__Host-` session cookies |
| CSRF               | Go's `http.CrossOriginProtection` (Fetch Metadata) and SameSite cookies |
| Models             | Provider-neutral interface; raw `net/http` adapters for OpenAI Chat Completions and Anthropic Messages |
| Agents in          | An MCP server (Streamable HTTP, stateless JSON) at `/mcp` |
| Observability      | OpenTelemetry traces and metrics, OTLP/HTTP JSON export, trace context carried in events |
| Tooling            | A plain Makefile; Go `tool` directives pin every Go tool |
| Browser tests      | go-rod (Go-native Chrome automation) |

Node is never needed to build or run the app. `make check` uses it for TypeScript 7 (`tsc`) and Biome (0005).

## The shape of a change

Every change takes the same loop: an action goes in, events are appended to the log, each node projects them
into SQLite, and the stream hub sends the re-rendered markup to every open tab.

```mermaid
flowchart LR
    tab["Browser tab<br/>htmx 4 · custom elements<br/>service worker + outbox"]
    subgraph node["Node: one Go binary"]
        ingress["action ingress<br/>POST /a/{name}"] --> handler["handler<br/>read · Expect · Emit"]
        handler -- "append" --> log[("JetStream<br/>EVENTS log")]
        log --> work["reactors · jobs · agent<br/>once per cluster"]
        log --> proj["projector<br/>exactly once"] --> db[("SQLite<br/>projections")]
        proj --> hub["stream hub<br/>render once per channel"]
        handler -. "reads" .-> db
    end
    tab -- "action<br/>(form or JSON)" --> ingress
    hub -- "SSE: HTML partials<br/>to every tab" --> tab
    work -- "actions" --> ingress
```

The same write, step by step:

```mermaid
sequenceDiagram
    participant T as Tab
    participant N as Ingress + handler
    participant L as JetStream log
    participant P as Projector + SQLite
    participant H as Stream hub
    participant O as Every open tab

    T->>N: POST /a/example.create.v1 (Idempotency-Key)
    N->>P: read the rows it decides on (each with its version)
    N->>L: append events, expecting those versions
    L-->>N: seq 42
    L->>P: deliver 42
    P->>P: apply it, with the checkpoint, in one transaction
    N->>P: WaitFor(42)
    P-->>N: reached
    N-->>T: 200 with toasts (303 without JS, JSON for API calls)
    P->>H: committed 42
    H->>O: SSE id 42: the re-rendered partial (this tab too)
```


**The JetStream log is the source of truth; SQLite holds each node's projections** (0001).

- A write is an action; its handler reads projections and emits events, appended to JetStream with an
  expected last sequence per aggregate (optimistic concurrency, no locks) (0009).
- Every node runs a projector that consumes the log into its own SQLite, so reads are local, fast and plain SQL.
- **Read-your-writes:** an action answers once this node's projector has reached the appended sequence. The
  sequence is the consistency token, and in a cluster it follows the browser in a cookie (0035).
- **Scaling** is adding nodes. Each has its own SQLite and they share the NATS cluster, so there's no SQLite
  replication.
- State that must be shared but isn't history (sessions, rate limits, presence, single-use tokens) is in
  **NATS KV**.
- **Rebuild:** delete a node's SQLite and it replays the log. A module added later, or a migration marked
  `-- rebuild`, replays the log into that module's read model alone (0039).

A single node is the same code: embedded NATS with its file store in `APP_DATA_DIR`, beside one SQLite file.

## Catalog and actions

```go
type CreateNote struct {
    NoteID id.ID  `json:"note_id,omitzero" doc:"Client-chosen UUIDv7; defaults to the action ID"`
    Title  string `json:"title" doc:"What the note says (1–200 characters)"`
}
func (a CreateNote) Validate() error { … }                   // explicit; no validation tags

type NoteCreated struct { NoteID id.ID `json:"note_id"`; Title string `json:"title"` }

catalog.DefineAction(c, "example.create.v1", h.create, catalog.Doc("Create a note"))
catalog.DefineEvent[NoteCreated](c, "example.created.v1")

func (h *handlers) create(ctx context.Context, c *catalog.Cmd, a CreateNote) error {
    c.ExpectNew(a.NoteID)                                    // the aggregate must not exist yet
    c.Emit(a.NoteID, NoteCreated{a.NoteID, a.Title})
    return nil
}
```

An action's path through the dispatcher:

```mermaid
flowchart LR
    post["POST /a/{name}<br/>form or JSON"] --> authz["authorize<br/>Allow · Internal"]
    authz --> limit["rate limit"] --> decode["decode into<br/>one struct"] --> validate["Validate()"]
    validate --> handle["handler<br/>Expect · Emit"] --> append["append<br/>one atomic batch"]
    append -- "version moved" --> retry["wait for the projection,<br/>back off (up to 10×)"]
    retry --> handle
    append -- "ok" --> ryw["wait for this node's<br/>projection"] --> reply["303 · toasts · JSON"]
    authz -. "403 / 404" .-> refused["typed error"]
    validate -. "422 + fields" .-> refused
```

- **Names are versioned** (`domain.verb.vN`): actions are imperative (`example.create.v1`), events past tense
  (`example.created.v1`). Changing a message's shape means adding a `.v2` beside it; a field added later must be
  optional, so old events still decode.
- **Handlers** take `(ctx, *Cmd, Action)`. They read projections (each row carries `version`, its aggregate's
  last log sequence), declare expectations (`Expect(agg, version)`, `ExpectNew(agg)`) and `Emit` events. A
  handler is a plain function: testing one means building a `Cmd` and checking what it emitted.
- **One tag set.** `json` tags drive JSON, form decoding and schema generation; `doc` tags describe fields in
  the schema; named string types with `Values() []string` become enums. Unknown fields are rejected, apart from
  `_`-prefixed transport fields in forms (`_key`, `_next`).
- **Policies** sit on the action (0013): `catalog.Allow(roles...)` (default owner, admin and member),
  `catalog.Internal()` (only server code, through `Dispatcher.Do` with a `System` principal; 404 over HTTP and
  left out of codegen) and `catalog.RateLimit(n, per)`. The order is authorize, rate limit, decode, validate.
  A page can run an internal action *on behalf of* a user (`{Actor: user, Role: System}`), so the event still
  records who.
- **Conflicts** are retried up to 10 times with jittered backoff, re-running the handler once the local
  projection reaches the log head. Eight concurrent writers on one aggregate converge.
- **Errors are typed:** validation is 422 with field errors, then 403, 404 and 409 (`catalog.NotFound`, …).
- **Run to completion** (0024): once received, an action finishes even if the client goes away
  (`context.WithoutCancel`, `CommitTimeout`), so a click followed by a navigation keeps its change.
- **Ingress:** `POST /a/{name}` takes a form or JSON, decoded into the same struct. The `Idempotency-Key`
  header (set by the client per request) or a server-rendered `_key` field is the action ID, so retries and
  double submits are harmless.
  - A plain form without JavaScript gets `303` back to the page (`_next`).
  - htmx gets `200` with toasts only (0018): the stream delivers the change to every tab, this one included.
  - JSON gets `{"action_id","seq","duplicate"}`.
  - Every response waits (up to 2 s) until this node's projections include the write.
- **Codegen.** `bin/app gen` has the app describe its own catalog, so `cmd/app` stays the only composition
  root. `make gen` writes `web/gen/catalog.ts` (TS types for every action and event, typed `send` and `on`) and
  `web/gen/schema.json` (JSON Schema for actions and queries, with each one's agent autonomy).

Everything that crosses a boundary is generated from one source (principle 4), and the generated files are
committed (`make ci` fails if they're stale):

```mermaid
flowchart LR
    subgraph fromfiles["from source files"]
        direction LR
        msgs["messages/*.json"] -- "cmd/msggen" --> msggo["typed Go methods<br/>+ TS keys"]
        sql["queries.sql"] -- "sqlc" --> store["typed store/ package"]
        templ["*.templ"] -- "templ generate" --> comps["Go components"]
    end
    subgraph fromcatalog["from the catalog"]
        direction LR
        structs["Go structs<br/>actions · events · queries"] --> catalog["catalog"]
        catalog -- "bin/app gen" --> ts["web/gen/catalog.ts<br/>types · send / on · offline rules"]
        catalog -- "bin/app gen" --> schema["web/gen/schema.json<br/>JSON Schema · x-agent"]
        catalog -- "at run time" --> tools["agent tools · MCP"]
    end
```

## Event log

- One stream, `EVENTS`, on `evt.<tenant>.<aggregate>.<event>`, with atomic publish allowed, deletes and purges
  denied, and a 10-minute duplicate window. Each event's `Nats-Msg-Id` is `<action-id>:<n>`, so a retried
  action is deduplicated by the server.
- **Envelope** (`catalog.Envelope`): `Meta` (`Seq, ID, Name, Tenant, Aggregate, Actor, Agent, Action` (the
  causing action), `Time, Clock, Trace`) and `Data`, stored as NATS headers (`Ev-*`) and a JSON body.
- **Atomic batches** (0009). One event is one publish; several are one ADR-50 atomic batch (NATS ≥ 2.12; raw
  headers, since nats.go has no batch API yet), so all land or none do. An aggregate's expectation rides on its
  *first* message in the batch, because the server rejects checks on subjects already staged in it. The check
  is `Nats-Expected-Last-Subject-Sequence` with the wildcard `…-Subject: evt.<t>.<agg>.>` (NATS ≥ 2.11). A
  duplicate inside a batch is an error (10201), not a silent ack, so idempotency also relies on the projector's
  `_actions` table.
- **Reads** of the log (a note's history, the hub's replay past its ring) use `FetchNoWait`: a waiting fetch
  idles out its whole timeout whenever fewer than a batch match.

## Projections and SQLite

- **The projector** (one per node) is an ordered consumer on `evt.>` from the checkpoint stored in SQLite + 1.
  It batches by what's pending (up to 512 events per transaction) and commits the read models, `_actions` and
  the checkpoint together, so each event takes effect exactly once. A failing handler blocks with backoff and
  never skips. `WaitFor(seq)` gives read-your-writes; `/readyz` waits for catch-up to the head seen at boot.
- One atomic commit can land in two projection transactions. Code that must see a whole commit (an agent step)
  waits for the projector to reach the log's last sequence first.
- **`projection.AfterCommit`** hooks run on every node after each transaction: node-local effects such as
  resetting streams.
- **SQLite:** one writer connection (`_txlock=immediate`) and a `query_only` reader pool; WAL with
  `synchronous=NORMAL`. Migrations are per module (`_migrations(module, version)`), since modules are
  independent. A page reads rows and the projection cursor in one snapshot (`DB.Read`), so it knows exactly
  which sequence it shows.

## Streaming

```mermaid
flowchart LR
    commit["projector commit"] --> render["render once per<br/>channel × locale"]
    subgraph hub["Stream hub (in memory, per node)"]
        render --> ring["ring of recent<br/>SSE frames"]
    end
    ring --> a["tab"]
    ring --> b["tab"]
    ring --> c["tab …"]

    reconnect["reconnect<br/>Last-Event-ID = S"] --> where{"where is S?"}
    where -- "in the ring" --> ring
    where -- "≤ 10,000 behind" --> log[("JetStream log")]
    log -- "replay, then live" --> d["tab"]
    where -- "further behind" --> reset["stream.reset:<br/>the page reloads"]
```

- **The hub** (0010): after each commit the projector hands events to an in-process hub, which renders each
  event once per channel (0011) and per locale in use (0033), off the projector's goroutine, into pre-encoded
  SSE frames. Every SSE connection on the node is fed from the hub: no per-connection JetStream consumer, and
  fan-out is in memory. A ring of recent events serves reconnects; a client behind it is replayed from the log.
  Only one more than 10,000 events behind (or ahead of a node that never catches up) gets
  `event: stream.reset` and reloads.
- **`GET /stream?ch=<channel>…&after=<seq>`**, opened with `hx-sse:connect`, one per tab. A page renders at
  projection sequence *S* and connects with `after=S`, so nothing falls between render and connect; then
  `Last-Event-ID` takes over. A connection without a cursor starts at the *projector's* position, not the
  hub's, which can lag a little.
- **Channels** are registered by modules (`stream.On(hub, channel, renderer)`). A renderer turns an event
  into `<hx-partial hx-target hx-swap>` markup that htmx morphs into the page; with `json=1` the typed envelope
  is also sent as a named event (`event: example.created.v1`) for components. `Hub.Push` sends a partial that
  isn't stored (agent tokens) to a private channel.
- **Who a channel reaches:** everyone in the tenant, by default. A private channel (`Hub.Private`) carries
  each event only to its actor's tabs; an addressed one (`Hub.Addressed(name, to)`) only to the member `to`
  names for it, such as a notification's recipient. Both are stored and replayed like any other.
- `id:` is the log sequence. Id-only heartbeats advance `Last-Event-ID` past events a client didn't subscribe
  to; `retry:` hints and a clean end on `Kernel.Draining()` make restarts smooth.
- **Resets** also mean "your access changed": sign-out, a revoked session, a workspace switch, removal or a
  role change. `stream.Reset(sel)` is cluster-wide (core NATS); `ResetLocal` is for AfterCommit hooks.
- **No compression** (0036): a compressor per open stream costs about 600 KB resident and CPU on every
  message for every tab.
- **htmx facts that shaped this:** htmx 4 processes no `HX-*` response headers and swaps 4xx responses, so
  errors are fragments and per-status behaviour uses `hx-status:NNN`. SSE reconnects reuse the original URL
  plus `Last-Event-ID`, so `?after=` only matters on first connect. `pauseOnBackground` closes background
  tabs' streams, and replay makes resuming exact.
- **Client side** (`web/lib/stream.ts`): leaving a page detaches the stream on `pagehide`, so it ends cleanly;
  a bfcache-restored page whose stream ended reloads. The SSE extension retries a dropped stream but not a
  first connect that failed (a page opened offline), so `stream.ts` retries those with backoff, cut short by
  `online`.

## Pages and the client

- **Navigation** is native multi-page: cross-document View Transitions and Speculation Rules prefetch (sent as
  a `Speculation-Rules` header, which is CSP-clean). `hx-boost` is deliberately not used: pages stay real
  documents, work offline from the service worker and resume their stream by `Last-Event-ID`.
- **View Transitions in a page are opt-in per swap** (0012): a running transition sends clicks to its overlay,
  and a stream update from someone else must never swallow a click. A tiny classic `reveal.js` after the
  stylesheet forces style resolution, working around a Chromium race that skipped transitions on pages ready
  very early.
- **CSP** is strict: `script-src 'self'; style-src 'self'`, no inline script or style. htmx runs with
  `includeIndicatorCSS:false` and without `hx-on` or `js:`; spacing is a data attribute (`data-gap="l"`).
  Plus HSTS (over HTTPS), COOP, CORP, `nosniff` and a Permissions-Policy.
- **Assets** are embedded and hashed when the server starts (no manifest), served `immutable` with `.br`/`.gz`
  siblings negotiated; `web/dist/root/` is served at `/`. The templ helper is `ui.Asset(ctx, "app.js")`.
- **Toasts** (0018): `ui.Toasts()` is a `<toast-stack>` in the top layer, re-raised above modal dialogs. htmx
  error and success responses are `<hx-partial hx-target="#toasts">`. After a no-JS post, `catalog.Success`
  becomes a 60-second `flash` cookie that the next document GET shows (`httpx.WithFlash` skips prefetches).
  Toasts with the same kind and text replace each other.
- **Field errors** (422): `forms.ts` maps `li[data-field]` onto inputs (`setCustomValidity`, `aria-invalid`)
  and drops the toast when every error found its input.
- **Dialogs** are `<dialog closedby="any">` with invoker commands, polyfilled where missing. `hx-confirm` uses
  one `confirmDialog()`. `ui.Modal` renders a dialog for htmx and a full page otherwise, so a modal link is
  also a URL.
- **Command palette:** commands are server-rendered links filtered per principal; page controls join with
  `data-command`; `k.AddSearch` providers answer `GET /_search` (2 runes or more, 1 s timeout, `no-store`).
- **Sortable list:** pointer drag uses layout positions and moves the *neighbour*, never the dragged item
  (which would lose pointer capture and focus). Keyboard: Space, arrows, then Space or Escape, with live
  announcements. Order is a fractional rank (0019); a move names its neighbour, and the server picks the rank
  against the list as shown (rank, then ID), repairing unusable ranks (empty or tied) in the same commit.
- **Per-role UI** follows 0011: `<body data-role>` and CSS hide `data-write` controls from viewers, and
  `[data-readonly]` controls (and ones streamed in later) are `inert`. The server enforces roles regardless.

## Offline

```mermaid
flowchart LR
    subgraph browser["Browser"]
        direction TB
        page["page<br/>server markup + overlay"]
        outbox[("IndexedDB<br/>outbox")]
        sw["service worker<br/>precache · saved pages<br/>Background Sync"]
    end
    node["node"]

    page -- "1 apply at once,<br/>queue" --> outbox
    outbox -- "2 send in order<br/>(one sender: Web Lock)" --> node
    sw -. "send what's queued<br/>after the tab closed" .-> node
    node -- "3 SSE: the merged state" --> page
    sw -. "offline: the saved page" .-> page
```

A pending change, from the click to the server's answer:

```mermaid
stateDiagram-v2
    direction LR
    [*] --> Pending: action (htmx form or post())
    Pending: Pending (shown dimmed, in the outbox)
    Pending --> Sending: online, holds the lock
    Sending --> Pending: network error, 401, 412, 429, 5xx
    Sending --> Confirmed: 2xx with seq
    Sending --> Refused: other 4xx
    Confirmed --> [*]: the stream passes seq
    Refused --> [*]: undone, with a toast or field errors
```

| Layer | Behaviour |
|-------|-----------|
| Service worker | Precaches the hashed assets and `/offline` (the list is prefixed onto `/sw.js` by the server, so a deploy is a new worker). Navigations go network first with navigation preload, saving each good HTML page; offline, or after 4 s, the saved copy, else `/offline`. Background Sync where supported; otherwise replay on `online`, `visibilitychange` and the next page. |
| Snapshot | The page itself (0021): server-rendered markup, saved by the worker and refreshed as the stream changes it. No client-side copy of the data. |
| Outbox | IndexedDB, written by the page and the worker (the page may navigate away before its write commits). Sent oldest first under a Web Lock, so one sender across tabs and the worker, each with its idempotency key, `Action-Age` and `Action-Scope` (0023). 401, 412, 429, 5xx and network errors wait; other 4xx are refused: undone, with a toast or field errors. |
| Writes | `catalog.Offline` actions apply to the markup at once (htmx forms are intercepted; `post()` queues), as an overlay over the server's state, dimmed until confirmed. |
| Conflicts | Per-field last writer wins by HLC. The server turns `Action-Age` into a hybrid logical clock time (by the client's own clock, so skew between devices doesn't matter) and stores it with the event (`Ev-Clock`, 0022); handlers skip changes older than the field's clock (`c.Newer`). Deletes win. Order is a fractional rank, so concurrent reorders never collide. |
| Reconcile | Before a stream swap touches a collection the overlay comes off; after it, pending changes go back on top (a rebase). A confirmed change drops out once the stream has passed its sequence; a no-op (`seq` 0) drops at once; a 5 s fallback covers sequences this page never sees. Back online, the outbox waits for the stream to reconnect, so its catch-up lands first. |

Clocks and ranks are computed on the server only: clients send an age and a neighbour.

Applying a change records each field's server value, so undo is exact. Inserts clone `ui.Prototype`, swapping
`ui.ProtoID` for the new ID (the action ID, which create actions default their ID to). Deletes hide; moves
record that the collection was reordered, and undo re-sorts by `data-order`, then ID. A focused input is never
overwritten. Navigation preload keeps worker-handled navigations real document requests; flash pages and the
magic-link confirm page are `no-store`, so neither is saved. Saved pages are dropped on sign-out and on a
workspace switch.

## Identity and tenancy

```mermaid
flowchart LR
    req["request"] --> mw["middleware<br/>recover · trace · log · security headers<br/>cross-origin check · compression"]
    mw --> identify["Identify (auth)<br/>session cookie → user"]
    identify --> scope["Scope (tenancy)<br/>tenant cookie → membership, role"]
    scope --> principal["Principal<br/>actor · tenant · role · agent"]
    principal --> target["page or action<br/>Allow(roles) · reads in its tenant"]
```

- **Two ports** (0013): `Identify` (who is asking; the auth battery) and `Scope` (which tenant and role; the
  tenancy battery). Without auth everyone is one anonymous owner; without tenancy every user shares the default
  tenant.
- **Users and credentials** are event-sourced in the `system` tenant. One user per email holds across nodes
  without a unique index: the user's ID is derived from the address (`id.Derive`) and created with `ExpectNew`
  (0014).
- **Memberships** are events on the tenant's own aggregate, so they're totally ordered and invariants ("always
  an owner", "admins can't touch owners") hold under concurrency (0015). Invites carry no secret: they're
  accepted by signing in with the invited address (0016).
- **Sessions** are a cookie `<user>.<secret>` (`__Host-session` over HTTPS); the KV key is
  `<user>.<sha256(secret)>`, so a bucket dump can't be replayed and a user's sessions list by prefix. Expiry
  slides, refreshed after an hour of use. Any node serves any request, and revoking works everywhere at once.
- **Magic links** open a confirmation page and only its POST uses the token (mail scanners follow GETs).
  Ceremony and link tokens are hashed in KV and single use (a revision-checked delete).
- **Passkeys** are discoverable credentials with conditional UI (autofill) plus a button. They need a domain,
  so they're off on a bare-IP `APP_PUBLIC_URL`.
- **The current tenant** is a cookie, checked against membership on every request (0017). Switching resets
  the session's streams, so a browser session shows one tenant at a time.
- **Presence:** each node heartbeats its open streams into KV bucket `presence` (key
  `<tenant>.<place>.<actor>.<node>.<stream>`, TTL 60 s, beat 20 s, plus one on connect, and a delete on
  close). A stream's place is the one its page names (`ui.StreamAt`), or none. Expired entries leave
  markers, so every node's watch of the bucket sees arrivals and departures, a dead node's included, and
  reports them to `Presence.OnChange`. It's a hint shown to people, never a check: a page names its own
  place.

## Background work

```mermaid
flowchart LR
    log[("EVENTS log")] --> reactors["one durable consumer<br/>per reactor"]
    queue[("JOBS work queue<br/>+ message schedules")] --> jobs["one durable consumer<br/>for jobs"]
    subgraph nodes["every node pulls from both"]
        direction TB
        n1["node 1"]
        n2["node 2"]
        n3["node 3"]
    end
    reactors -- "each message<br/>to one node" --> nodes
    jobs -- "each job<br/>to one node" --> nodes
    nodes -. "out of retries" .-> dead[("JOBS_DEAD")]
```

If a node dies mid-run, its message is redelivered to another within seconds.

- **Reactors** (`reactor.On[E](k.Reactors, name, fn)`) are durable JetStream consumers for side effects
  (mail, agent steps), shared by every node, so each runs once per cluster.
- **Jobs** (0030, `k.Jobs`): `jobs.Define[T]` with a typed payload, on a JetStream work-queue stream whose own
  message schedules fire delayed and repeating jobs: no leader, no polling. `Enqueue` with `In`/`At` publishes
  a one-shot schedule; `Key` derives the job ID, so a repeat enqueued within two minutes is dropped and a
  delayed one replaces the last. Schedules declared in code (`jobs.Repeat`) are reconciled at start; runtime
  ones (`Schedule`) are keyed per use. A job out of retries is copied to `JOBS_DEAD` with its error (`Dead`,
  `Retry`). Jobs wait for this node's projections to reach the log head (`Queue.Ready`), so they read current
  state. `jobs/cron.go` is nats-server's own cron parser, so `Spec.Next` agrees with when the server fires.
- **Workers:** reactors and jobs share `internal/platform/worker`: a heartbeat (`InProgress` every 20 s
  against a 1 m ack wait), a per-run timeout, panic recovery and a backoff ladder (1 s, 5 s, 30 s, 2 m, 10 m,
  30 m, then hourly). Consumers pull with a 10 s expiry and 1 s heartbeats, so a dead node's work moves within
  seconds.

## Agents

```mermaid
sequenceDiagram
    actor U as Person
    participant L as Log (thread events)
    participant R as Agent reactor
    participant M as Model
    participant D as Dispatcher

    U->>L: agent.asked.v1
    loop each commit wakes the reactor for the next step
        L->>R: the thread, as of version v
        R->>M: transcript + the catalog's tools
        M-->>R: text (streamed to the owner's tabs) and tool calls
        alt tool is Direct
            R->>D: run the action as the person
            D->>L: its events, marked with the agent
        else tool is Confirm (or any routine change)
            R->>L: agent.proposed.v1
            U->>L: agent.decided.v1 (approve or decline)
        end
        R->>L: record the step against version v
    end
    R->>L: agent.run_ended.v1
```

- **Models are configuration** (0028). `llm.Provider` is `Stream(ctx, Request) iter.Seq2[Chunk, error]` (text
  deltas, tool calls, usage, stop reason). Adapters use raw `net/http`, no SDKs: `openai` (Chat Completions,
  which nearly every local server and gateway speaks), `anthropic` (Messages) and `fake` (scripted, plus a dev
  stand-in). `llm.FromEnv` reads `APP_LLM_*` (a preset or URL, model, key, API, headers; more endpoints named
  in `APP_LLM_ENDPOINTS`), and `kernel.New` connects them into `k.Models` (an `llm.Router`), failing at boot
  on a mistake. `connect.Register(api, adapter)` adds another API.
- **The tools are the catalog.** Actions and queries opt in with `catalog.Agent(catalog.Direct|Confirm)`; the
  default is never. Schemas come from the structs, descriptions from `catalog.Doc` and `doc:` tags. A tool runs
  through the dispatcher as the person (`Principal.Agent` set, role re-resolved through `k.Roles` at every
  step), so an agent can never do more than its person, and every event it causes carries `Envelope.Agent`
  (0029). On the wire, tool names swap `.` for `_` (`example_create_v1`); results are JSON (`ok`, `changes` or
  `result`, or `error` with code, message and fields), capped at 16 KB.
- **Queries and views** (0026): `catalog.DefineQuery[Q, R]` is a typed read. A query whose result is a
  `templ.Component` is a view: the assistant shows it in the conversation, rendered for the reader with
  current data whenever the conversation renders.
- **Autonomy:** `Direct` runs; `Confirm` becomes a proposal the person approves or declines (asking something
  else declines what's waiting).
- **Runs are event-sourced conversations** (0025). A thread's events are its transcript (asked, replied with
  calls, tool ran, proposed, decided, run ended). A reactor takes the next step after each commit and records
  the outcome against the thread version it read (`agent.record.v1`), so a stale or duplicate step records
  nothing. Runs survive restarts, run once per cluster, can be stopped (an AfterCommit hook on every node
  cancels the in-flight step) and retried. An action run by an agent is idempotent per thread and call, so a
  redelivered step doesn't repeat it. Every call gets a result in what the model is sent (declined, not run),
  since providers require the pairing; history is trimmed from the oldest question, keeping whole turns.
- **Streaming:** the runner pushes text every 50 ms into `#draft-<thread>` (`Hub.Push`, not stored); the
  recorded reply replaces it.
- **Failures:** rate limits, overloads and network errors are retried (3 attempts, backoff); others end the
  run as `failed` with a sentence for the person and a Try again button. `Options.MaxSteps` (12) bounds model
  turns per question.
- **MCP** (0027) at `/mcp` serves the same tools to any MCP client with a per-user key (read or read-write,
  hashed, revocable). `Confirm` calls become proposals in the key's own thread. It refuses a foreign `Origin`
  (DNS rebinding), answers notifications with 202 and GET with 405, and negotiates the protocol revision
  (2025-11-25 down to 2024-11-05).
- **Routines** (0034) are scheduled agents: a job starts an ordinary conversation of kind `routine` as its
  owner, and every change in it is proposed, whatever the tool's autonomy. Each firing is idempotent (derived
  request and thread IDs). Cron only, in a time zone; the schedule is a JetStream message schedule kept in
  step by a reactor.
- **Evals:** `make eval` runs `agenteval` cases (beside each module in `eval_test.go`, build tag `eval`)
  against the configured model and reports steps, tokens and time. Deterministic tests use `fake.Script`.
  Measured with llama.cpp's `llama-server`: Qwen3 4B passes the example's cases; Qwen3 0.6B adds notes but
  doesn't look up IDs.

## Uploads, languages and traces

- **Uploads** (0032): a file is an action field (`blob.File`) with `accept`/`max` tags, checked at boot.
  Multipart parts are streamed into the store only after the action is authorized; a file named in JSON is
  re-checked against the store. `blob.Files.Save` spools to a temp file while hashing, sniffs the type from the
  first 512 bytes (the client's claim is ignored) and skips the write if the key exists. Keys are
  `tenant/sha256`, served at `/files/{hash}/{name}` to the tenant's members only (404 otherwise), immutable and
  private, with `nosniff` and a `sandbox` CSP. Stores: the NATS object store (default), a directory, or S3 (a
  hand-written SigV4 client, path-style with an endpoint, virtual-hosted on AWS).
- **Languages** (0033): messages live in `messages/<locale>.json` beside the code (`en` is the source).
  `cmd/msggen` checks every locale against English (keys, placeholders, plural forms) and generates typed Go
  methods and TS keys; a missing translation falls back to English and is reported. `Msg` is a templ component
  (escaped text) and `i18n.T` gives a string for attributes. The browser's strings come from `web/messages`,
  sent per page as a JSON script (`#messages`) and read by `web/lib/i18n.ts`, with plurals by
  `Intl.PluralRules`. The locale is the `lang` cookie (the footer picker) or `Accept-Language`, and
  `<html lang dir>` follows it.
- **Traces** (0031): `httpx.WithTracing` starts the request span (W3C `traceparent` in); the dispatcher adds
  action, handle, append and query spans; events carry the trace; the projector, reactors and hub continue it;
  each SSE frame is an `sse send` span. Jobs from a schedule link to the trace that set it. Logs carry
  `trace_id` and `span_id`. Export is our own OTLP/HTTP JSON exporter (the official ones cost about 11 MB);
  hot-path spans are skipped unless tracing is on.

## Clusters

```mermaid
flowchart LR
    lb["any load balancer<br/>no sticky sessions"]
    subgraph node3["node 3"]
        app3["bin/app"] --- db3[("SQLite")]
        app3 --- nats3["NATS + JetStream"]
    end
    subgraph node2["node 2"]
        app2["bin/app"] --- db2[("SQLite")]
        app2 --- nats2["NATS + JetStream"]
    end
    subgraph node1["node 1"]
        app1["bin/app"] --- db1[("SQLite")]
        app1 --- nats1["NATS + JetStream"]
    end
    lb --> app3
    lb --> app2
    lb --> app1
    nats3 <-- "routes" --> nats2
    nats2 <-- "routes" --> nats1
```

The NATS servers route to each other (every pair), forming one JetStream cluster that stores every stream on
three nodes (R3). Each node's SQLite is its own projection of the same log.

- **Same binary** (0035): `APP_NATS_CLUSTER` (this node's route address) and `APP_NATS_ROUTES` (every node's)
  make the embedded server a cluster member. `APP_NATS_CLUSTER_SECRET` guards the routes,
  `APP_NATS_CLUSTER_NAME` names the cluster and `APP_NATS_REPLICAS` sets copies per stream (default min(3,
  nodes)). `APP_NATS_URL` joins an external NATS cluster instead.
- NATS only routes once its client listener is up, so a clustered server listens on a random loopback port
  behind a random token; the process itself still connects in-process. `bus` gives every stream, KV bucket and
  object store the replica count, retries consumer creation while leaders are elected, and waits at startup for
  a meta leader and enough peers.
- **No affinity:** after a write a clustered node sets a `seen` cookie (the commit's sequence; 60 s,
  HttpOnly); whichever node serves the next page waits up to 2 s for its projector to get that far, then logs
  "projection lagging". Streams resume from their cursor on any node.
- **Once per cluster:** reactors, jobs and routines are durable consumers shared by the nodes. AfterCommit
  hooks run on every node. The dev mailbox is shared over core NATS (`app.dev.mail`), and rate limits use NATS
  KV whenever there are peers.
- **Measured:** see the README's [bench table](../README.md#running-as-a-cluster). Streams are signed-in tabs in
  one workspace, so every event goes to every stream; each event is a real 2.2 KB row partial; latency runs
  from sending the action to each tab's copy. On one laptop, past about 100,000 deliveries per second the
  kernel runs out of socket buffers (it holds both ends of every stream), so the numbers are a floor. Gzipped
  streams cost 175 KB each instead of 61 KB and were slower (p99 35 ms instead of 26 ms at 3,000 streams).
  Writes are bounded by the commit (an append, the projection and the wait for it); R3 adds a quorum write. A
  delivery's cost is mostly the write syscall to each socket.

## Modules and batteries

```go
// internal/app/app.go: the composition root (cmd/app runs kernel.Main(app.Modules()...))
func Modules() []kernel.Module {
    return []kernel.Module{
        telemetry.Module(), email.Module(), ratelimit.Module(), auth.Module(), tenancy.Module(),
        uploads.Module(), agent.Module(),
        home.Module(), example.Module(),
    }
}
```

```mermaid
flowchart TB
    main["cmd/app<br/>kernel.Main(app.Modules()...)"]
    batteries["internal/modules: batteries<br/>(each one line to remove)<br/>telemetry · email<br/>ratelimit · auth<br/>tenancy · uploads<br/>agent"]
    features["internal/app: features<br/>home · example<br/>your modules"]
    subgraph platform["internal/platform: the kernel"]
        direction LR
        ports["ports<br/>Identify · Scope<br/>Roles · Users<br/>Mailer · Limiter · Files"]
        core["catalog · action · eventlog<br/>projection · stream<br/>reactor · jobs"]
        infra["bus: embedded NATS<br/>db: SQLite<br/>httpx · assets · i18n<br/>tracing · llm"]
    end
    main --> batteries
    main --> features
    batteries -- "fill" --> ports
    batteries -- "register" --> core
    features -- "register actions, events,<br/>projections, routes" --> core
    core -- "calls" --> ports
    core -- "runs on" --> infra
```

A module is `kernel.ModuleFunc{ID, Fn}`. In `Fn` it adds migrations, catalog entries, projections, stream
renderers, reactors, jobs, routes, header items, palette commands and middleware, and may fill a kernel
**port**:

| Port | Filled by | Default without it |
|------|-----------|--------------------|
| `Identify` | auth | everyone is one anonymous owner |
| `Scope` | tenancy | as identified (the default tenant) |
| `Roles`, `Users` | tenancy, auth | `identity.DefaultRoles`; users known only by ID |
| `Mailer` | email | logs and drops |
| `Limiter` | ratelimit | unlimited |
| `Files` | uploads | uploads refused |
| `SignInPath`, `NoTenantPath` | auth, tenancy | 401, 403 |
| `Models` | configuration (`APP_LLM_*`) | `ErrNoModel` |

| Battery | Contents |
|---------|----------|
| telemetry | OTel traces and metrics; OTLP/HTTP JSON export when configured; a waterfall at `/_dev/traces` |
| email | `Mailer`: SMTP, or the dev mailbox at `/_dev/mail` (shared across a dev cluster); templ emails |
| ratelimit | Token buckets per IP, user or action; local, or NATS KV when there are peers |
| auth | Passkeys, magic links, sessions in NATS KV, `__Host-` cookies |
| tenancy | Workspaces, roles, invites, the switcher |
| uploads | `blob.File` action fields; NATS object store, a directory or S3 |
| agent | The assistant, routines, MCP |

Jobs and i18n are platform, not batteries: every module uses them, and an app with only `en.json` files pays
nothing for i18n. See [the batteries guide](guides/batteries.md) to remove one or write one.

## Repository layout

```
├── Makefile                     # the whole workflow (make help)
├── go.mod                       # the app's dependencies; templ is a tool here
├── tools/tools.mod              # lint, vuln, sqlc and gonew, pinned apart from the app (not a nested go.mod:
│                                #   gonew and the module proxy would leave a nested module out)
├── cmd/
│   ├── app/                     # the binary: runs internal/app.Modules()
│   ├── dev/  webbuild/  msggen/ # development loop, esbuild, message codegen
│   ├── new/  rename/            # module scaffolder (make new); module path rename (make init)
│   ├── budget/  fresh/          # budget enforcement; gonew → make init → make ci proof (make fresh)
│   └── cluster/  loadgen/       # make cluster; make bench
├── internal/
│   ├── platform/                # the kernel: catalog action eventlog bus db projection stream reactor jobs
│   │                            #   worker identity presence limit mail blob i18n tracing llm hlc rank id
│   │                            #   kernel kerneltest config httpx assets codegen devreload
│   ├── modules/                 # batteries: telemetry email ratelimit auth tenancy uploads agent
│   ├── ui/                      # page shell and shared templ components
│   ├── tools/                   # code behind cmd/: scaffold, rename, msggen, webbuild, cluster
│   └── app/                     # app.go (the module list) and feature modules
│       ├── home/
│       └── example/             # the reference module: catalog.go handle.go project.go query.go
│                                #   example.go views.templ queries.sql migrations/ messages/ store/
├── web/
│   ├── styles/                  # tokens, base, layout, components (cascade layers, no build)
│   ├── components/              # <toast-stack> <command-palette> <sortable-list> …
│   ├── lib/                     # client runtime: actions, forms, dialogs, hotkeys, stream, offline, outbox
│   ├── sw/                      # the service worker
│   ├── gen/                     # generated TS and JSON Schema (committed)
│   └── third_party/htmx/        # vendored, hash-pinned (not vendor/: module zips drop vendor directories)
├── e2e/                         # browser tests (build tag e2e)
└── docs/                        # this, guides/, decisions/, backlog.md
```

## Tooling and tests

- **Tools** are pinned with Go `tool` directives: templ in `go.mod`; golangci-lint, govulncheck, sqlc and gonew
  in `tools/tools.mod`, so their dependencies never move the app's.
- **Shutdown:** `Kernel.Draining()` closes first, so streams end while in-flight requests finish
  (`APP_SHUTDOWN_TIMEOUT`).
- **Budgets** (`cmd/budget`, `make budget`) run the real binary: first-route bytes, binary size, cold start
  (the median of three boots, after priming the executable once, since macOS scans a new one on first launch)
  and HTML latency.
- **Tests:** `internal/platform/kerneltest` boots a real kernel per test (embedded NATS, SQLite, HTTP);
  `kerneltest.Cluster` boots several, and the Go cluster tests share one cluster because elections make boot
  slow. `authtest` signs clients in as different users.
- **Browser tests** (`e2e/`, tag `e2e`) use one shared headless Chrome, an incognito profile per user, a 60 s
  limit per page, reduced motion by default, and fail a test on any console error. `Click` and `Type` use CDP
  input only, so they also work with JavaScript off. Each profile reaches the app through its own small proxy,
  so `Offline()` cuts it (Chrome's offline emulation doesn't cover requests a service worker passes on).
  Passkeys use Chrome's virtual authenticator. They're skipped without Chrome, except in CI.
- **The scaffolder** has a test that runs `make new` in a copy of the repo, so its templates can't rot.
- **`make fresh`** (`cmd/fresh`) generates a new app from the working tree the way a user would (a local
  module proxy, then gonew, `make init` and `make ci`), and fails if the module proxy would leave a file out,
  if anything still names the template's module path, or if `make ci` changes what `make init` left. With
  `-drop-example` it first takes the example out of the module list, as a new app would; CI runs that.
- **The example is the platform's fixture:** tests that boot the whole app use `example.With(app.Modules())`,
  and the batteries' tests boot `example.Module()`, so they keep passing when an app stops serving it. The
  offline browser tests are the exception: the client's offline rules are generated from the app's own module
  list, so they skip without the example (`e2e.NeedsOfflineExample`).
- **Profiling:** `go build -tags pprof ./cmd/app` adds `net/http/pprof` on `APP_PPROF_ADDR` (default
  `localhost:6060`).
- **Watchdogs:** Go binaries can catch `SIGALRM` (go-rod does), so browser probes need a `kill -9` watchdog.

The [testing guide](guides/testing.md) shows each layer in use.
