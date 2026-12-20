# 0035. A cluster is the same binary, without affinity

Accepted (M7)

## Context

Scaling out must not need a different deployment or sticky load balancing.

## Decision

Each node's embedded NATS server routes to the others into one JetStream cluster (R3 by default); an
external cluster stays an option. Read-your-writes follows a short-lived `seen` cookie, streams resume from
their cursor on any node, and once-only work is a shared durable consumer.

## Consequences

- Any load balancer works; losing a node is survived.
- R3 writes are about 30% slower than one node's in the bench.
- Booting a new cluster takes seconds of leader election.
