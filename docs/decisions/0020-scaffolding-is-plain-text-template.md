# 0020. Scaffolding is plain text/template

Accepted (M3)

## Context

`make new` must produce a working module without a code-generation framework.

## Decision

Templates are `text/template` files with `[[ ]]` delimiters (so templ and Go braces are untouched); wiring
is a marker line in `internal/app/app.go`.

## Consequences

- A test runs the scaffolder in a copy of the repo, so the templates stay working.
