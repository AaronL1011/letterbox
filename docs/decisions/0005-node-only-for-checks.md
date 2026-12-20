# 0005. Node only for checks

Accepted (M0)

## Context

TypeScript type-checking and linting are worth having; a Node build pipeline isn't.

## Decision

esbuild's Go API bundles the client. Node is used only by `make check`, for TypeScript 7 (`tsc`) and Biome.
It's never needed to build or run the app.

## Consequences

- `make dev`, `make build` and the binary work with Go alone.
- CI installs Node for the check step only.
