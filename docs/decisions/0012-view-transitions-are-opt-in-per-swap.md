# 0012. View Transitions are opt-in per swap

Accepted (M1)

## Context

A running view transition sends clicks to its overlay; a stream update from someone else must never swallow
a click.

## Decision

htmx's global transitions are off; a swap opts in. Navigations use cross-document transitions.

## Consequences

- Streamed updates never animate unless asked to.
