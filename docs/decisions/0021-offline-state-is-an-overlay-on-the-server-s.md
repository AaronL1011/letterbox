# 0021. Offline state is an overlay on the server's markup

Accepted (M4)

## Context

A client-side store means a second copy of every model and its rendering.

## Decision

The page is the snapshot, saved by the service worker. Pending changes are an overlay re-applied over each
stream swap (a rebase), and declarative markup (`data-<field>`, `data-bind`, `ui.Prototype`) says how a
change shows.

## Consequences

- No client-side models, no client rendering of server templates.
- Offline shows pages you've opened, not arbitrary queries.
