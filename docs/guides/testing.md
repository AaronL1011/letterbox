# Testing

Four layers, from fastest to most real. Most of a module's tests are the first two.

| Layer | Runs | Command |
|-------|------|---------|
| Deciders | a handler as a plain function, with a fake reader | `go test ./internal/app/<name>/` |
| Kernel | real NATS, SQLite and HTTP in the test process | `make test` (everything, with `-race`) |
| Browser | the whole app in headless Chrome | `make e2e` (`E2E_HEADFUL=1` to watch) |
| Agent evals | a real model against scenario cases | `make eval` (with `APP_LLM_*` set) |

## Deciders

A handler takes state, an action and a `*catalog.Cmd`, and records events and expectations, so it's tested
without a database: register the module's catalog, build a `Cmd` with `catalog.NewCmd`, call the handler and
check `Events()`, `Expectations()` and `Err()`. `internal/app/example/handle_test.go` covers concurrency
(expected versions), last-writer-wins merges (`cmd.Clock`) and rank repairs this way.

## Kernel

`internal/platform/kerneltest` boots a real kernel in a temporary directory and serves it on a local port:

```go
h := kerneltest.Start(t, projects.Module())             // or StartWith(t, kerneltest.Options{Env: …}, …)
tab := h.Stream(t, "", "", projects.Channel)            // an open tab's SSE stream
r := h.MustDo(t, "projects.create.v1", map[string]any{"title": "Q3"})   // an action, as JSON
m := tab.Next(t)                                        // the partial every tab receives
code, body := h.Page(t, projects.Path)                  // a page, as HTML
resp := h.Form(t, "projects.create.v1", url.Values{"title": {"x"}, "_next": {"/projects"}})  // no-JS post
```

- Requests come from one anonymous owner in the default tenant unless the test signs in. For several users,
  boot `auth` and `tenancy` (or `app.Modules()`) and use `h.NewClient()` with `authtest.SignIn(t, c, email)`;
  `authtest.Mail` reads what was sent.
- `h.Do` returns the status and the JSON result (`Seq`, `Duplicate`) instead of failing; pass a key to test
  idempotency. `Stream.Quiet(t, d)` asserts nothing arrives; `Stream.Reset(t)` expects a reset.
- `kerneltest.StartIn(t, h.Dir, …)` restarts on the same data directory (restarts, replay, catch-up).
- `kerneltest.Cluster(t, n, mods)` boots n nodes in one JetStream cluster; `c.On(h2)` sends a client's next
  requests to another node with the same cookies. Clusters take seconds to elect leaders, so share one per
  test function (see `internal/app/cluster_test.go`).
- Model calls use the `fake` provider: `fake.NewScript(fake.Call(…), fake.Say(…))` scripts each turn, so agent
  tests are deterministic (see `internal/modules/agent/agent_test.go`).

## Browser

`e2e/` (build tag `e2e`) boots the whole app (`app.Modules()`, plus the example as the fixture) and drives
Chrome through go-rod:

```go
app := e2e.Start(t)
alice := app.Member(t, "alice@example.com", "Acme")    // signed in, with a workspace
bob := app.Join(t, alice, "bob@example.com")            // invited and joined
alice.Goto("/example").Live()                           // wait for the stream to connect
alice.Click(`#notes button`).Wait("note added", func() bool { return bob.Has("…") })
bob.Offline()                                           // cut this profile's network
```

Each user is an incognito profile reaching the app through its own small proxy, so `Offline` cuts it for real
(service worker requests included). Any console error fails the test; each page has a 60 s limit; motion is
reduced unless `Motion()`. `E2E_SHOTS=dir` saves a screenshot when a `Wait` times out, and `p.Shot(name)` on
demand. The tests skip without Chrome, except in CI. Run `make web` first if you run them with `go test`.

## Everything

`make ci` is what CI runs: `check` (formatting, vet, golangci-lint, `tsc`, Biome, govulncheck), `test`,
`budget`, `e2e`, and a check that generated code is committed. `make fresh` (`FRESH_FLAGS=-drop-example` in
CI) checks that a new app generated from this tree passes `make ci`.
