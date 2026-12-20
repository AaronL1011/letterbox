# 0026. Agent views are queries

Accepted (M5)

## Context

Agents should show the person things, not only describe them, without a second registry.

## Decision

A `catalog.DefineQuery` returning a `templ.Component` is a view, called like any tool and rendered live for
the reader. It replaced the planned `views.compose.v1`.

## Consequences

- Views get the catalog's typing, schemas and authorization for free.
- Which views exist is up to the app.
