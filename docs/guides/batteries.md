# Batteries

A battery is a module that fills one or more kernel **ports**, so the rest of the app works with or without it
(0013). Each is one folder in `internal/modules` and one line in `internal/app/app.go`. The
[architecture](../architecture.md#modules-and-batteries) has the full list of ports and their defaults.

## Removing one

Delete its line (and import) in `internal/app/app.go`, run `make ci`, then delete the folder if nothing else
imports it (`go build ./...` will say). Its tables stay in existing databases, unused; its events stay in the
log.

| Remove | What changes |
|--------|--------------|
| `telemetry` | no traces or metrics, no `/_dev/traces` |
| `email` | mail is logged and dropped, magic links and invites included, so keep email with auth |
| `ratelimit` | no per-IP POST limit, and `catalog.RateLimit` on actions isn't enforced |
| `auth` | everyone is one anonymous owner: no sign-in, no sessions, no passkeys |
| `tenancy` | everyone shares the default tenant: no workspaces, roles or invites. Needs auth to be useful |
| `uploads` | actions with a `blob.File` field are refused (and the example's attach button fails) |
| `agent` | no assistant, routines or `/mcp`; `catalog.Agent` options are ignored |

Order in the list doesn't matter for ports: modules read them when they're used, after every module has
registered. It decides only the order of things modules add in turn, such as middleware.

Several batteries' tests boot the example module as their fixture, so they keep passing whether or not your
app serves it (see [new app](new-app.md#the-example-module)).

## Writing one

A battery is an ordinary module that also sets a port. `ratelimit` is a small, complete one:

```go
func Module() kernel.Module {
	return kernel.ModuleFunc{ID: "ratelimit", Fn: func(k *kernel.Kernel) error {
		mode := k.Config.Get("APP_RATELIMIT", defaultMode(k.Config)) // its own settings
		…
		switch mode {
		case "local":
			l := NewLocal()
			k.Limiter = l                                            // fill the port
			k.Go(l.Sweep)                                            // a background loop, stopped on shutdown
		case "kv":
			kv := &KV{}
			k.Limiter = kv
			k.OnStart(func(ctx context.Context) error { return kv.Open(ctx, k.Bus.JS) }) // needs NATS
		}
		k.Use(…)                                                     // middleware
		return nil
	}}
}
```

What a module can use, in `Fn`:

- **Configuration:** `k.Config.Get("APP_…", default)`. A battery reads its own settings and fails `Fn` with a
  message naming the variable when one is wrong, so a mistake stops the boot.
- **Ports:** `Identify`, `Scope`, `Roles`, `Users`, `Mailer`, `Limiter`, `Files`, `SignInPath`, `NoTenantPath`.
  Set them in `Fn`, and read other modules' ports when you use them (`k.Mailer.Send` in a handler), not in
  `Fn`, so the order of modules never matters.
- **Data:** `k.DB.Migrations(name, fs)` for its tables, `k.Catalog` for actions and events, `k.Projector` for
  projections, `k.Reactors` and `k.Jobs` for work, `k.Stream` for live partials.
- **HTTP:** `k.Handle`, `k.HandleFunc`, `k.Use` (middleware), `k.RequireUser` and `k.RequireMember`.
- **UI:** `k.AddHeader(order, component)` for the header, `k.AddCommand` and `k.AddSearch` for the palette.
- **Lifecycle:** `k.OnStart` (after NATS and the event log are up; `k.Bus` and `k.Events` are set by then),
  `k.OnStop`, `k.Go` for loops, and `k.Draining()` for long-lived handlers.

Anything that must be shared between nodes goes in NATS (`k.Bus.JS` for KV buckets and streams), never in
process memory, unless it's a cache that may differ per node.

A battery is generic by definition (principle 7): it answers "how" for every app. If it only makes sense for
yours, it's a feature module in `internal/app` instead.

## Testing one

`kerneltest.Start(t, yourbattery.Module(), …)` boots a real kernel with it; `kerneltest.StartWith` sets
environment variables (`Options.Env`). To test it across nodes, `kerneltest.Cluster`. Look at
`internal/modules/ratelimit` for a battery tested both alone and over NATS KV.
