# 0010. SSE fan-out from the local projector

Accepted (M1)

## Context

A JetStream consumer per browser tab doesn't scale, and tabs need exactly what the projection now shows.

## Decision

Each node's projector hands committed events to an in-process hub that feeds every SSE connection on the
node, with a ring buffer for reconnects and the log for anything older.

## Consequences

- Fan-out is in memory: 10,000 streams on one laptop node at p99 56 ms.
- A stream never shows an event before the page's data includes it.
- Very far behind clients get `stream.reset` and reload.
