# 0015. Memberships live on the tenant's aggregate

Accepted (M2)

## Context

Invariants like "always an owner" span all of a tenant's memberships.

## Decision

All membership events are on the tenant's own aggregate, so they're totally ordered and checked under
optimistic concurrency.

## Consequences

- Membership changes in one tenant serialize; that's rare enough not to matter.
