# 0001. The JetStream log is the source of truth

Accepted (M0)

## Context

Every node needs fast local reads, and the app must scale out without SQLite replication tooling. One place
has to hold history that everything else can be rebuilt from.

## Decision

Events are appended to a JetStream stream; that log is the truth. SQLite holds per-node projections (read
models) built from it. State that must be shared but isn't history (sessions, limits, presence, tokens) lives in
NATS KV.

## Consequences

- Reads are local, plain SQL. Adding a node means adding a projector, not a replica.
- Deleting a node's SQLite and restarting rebuilds it from the log.
- Reads are eventually consistent between nodes; read-your-writes needs a sequence token (see 0035).
- No snapshots yet: a rebuild replays the whole log.
