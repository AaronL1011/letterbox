# 0014. Users are event-sourced, unique by derived ID

Accepted (M2)

## Context

One user per email must hold across nodes, and the log has no unique indexes.

## Decision

Users and credentials are events in the `system` tenant. A user's ID is derived from the address
(`id.Derive`) and created with `ExpectNew`, so a second signup with the same address conflicts.

## Consequences

- Uniqueness is enforced by the log itself.
- Changing a user's email means a new derived key, not an update in place.
