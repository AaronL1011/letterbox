# 0009. Deciders with optimistic concurrency and atomic batches

Accepted (M1)

## Context

Handlers need consistent decisions without locks, across nodes, and actions that emit several events must not
half-apply.

## Decision

Handlers read projections, declare the version they decided on (`Expect`, `ExpectNew`) and emit events.
The append checks each aggregate's last subject sequence; several events commit as one JetStream atomic batch.
On a conflict the dispatcher re-runs the handler on fresh state.

## Consequences

- No locks, no distributed transactions; contention costs retries, bounded at 10.
- Needs NATS ≥ 2.12 (atomic batches) and ≥ 2.11 (wildcard subject checks).
- Handlers must be pure functions of what they read, since they may run more than once.
