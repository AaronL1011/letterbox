# 0011. Stream partials are per channel, not per viewer

Accepted (M1)

## Context

Rendering each event once per viewer multiplies the cost of fan-out by the audience.

## Decision

An event is rendered once per channel (and per locale in use, 0033). Per-viewer differences are CSS
(`data-role`, `data-write`) or components reading the JSON envelope.

## Consequences

- Partials can't contain per-viewer secrets or "you" markup.
- Role-based UI is hidden by CSS and enforced by the server.
