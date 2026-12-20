# 0023. Queued changes are scoped to their session

Accepted (M4)

## Context

An outbox that outlives a sign-out could land changes in the wrong account or workspace.

## Decision

Each queued change carries `Action-Scope` (actor and tenant) and waits (412) rather than land elsewhere.
Saved pages are dropped on sign-out and on a workspace switch.

## Consequences

- Changes queued as one person are never sent as another.
