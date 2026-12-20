# 0024. Actions run to completion

Accepted (M4)

## Context

A click followed at once by a navigation cancels the request.

## Decision

Once received, an action runs with `context.WithoutCancel`, bounded by `CommitTimeout`.

## Consequences

- A change is never lost because its page went away.
