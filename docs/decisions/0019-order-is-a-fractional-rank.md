# 0019. Order is a fractional rank

Accepted (M3)

## Context

Reordering by index breaks under concurrency and offline replay.

## Decision

Order is a base-62 rank string (`internal/platform/rank`, golden vectors in `testdata/`). A move names its
neighbour; the server picks the rank between it and the next row.

## Consequences

- Concurrent moves never collide; ranks grow slowly with repeated inserts in one gap.
- Clients never compute ranks (see 0022).
