# 0037. Apps are generated with gonew; the tree stays gonew-safe

Accepted (M8)

## Context

gonew copies a module from the module proxy and rewrites Go imports and the module line, nothing else. The
proxy's zips leave out nested modules and `vendor/` directories, and the module path also appears in templ
files, `sqlc.yaml` and string constants.

## Decision

Keep the tree something the proxy copies whole: the tools' module file is `tools/tools.mod` (not a nested
`go.mod`), and vendored htmx is in `web/third_party`. `make init` finishes the rename (`cmd/rename`, which
rewrites every text file but Markdown), regenerates and starts a git repository. `make fresh` proves the whole
path in CI.

## Consequences

- Starting an app is `gonew` then `make init`; renaming later is `go run ./cmd/rename new/path`.
- `make tidy` copies `tools.mod` to a temporary `go.mod` to tidy it.
- A new vendor directory or nested module fails `make fresh`.
