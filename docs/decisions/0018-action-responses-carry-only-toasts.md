# 0018. Action responses carry only toasts

Accepted (M3)

## Context

If action responses swapped content, the stream and the response would race to render the same change.

## Decision

An htmx action response is toasts only (errors, `catalog.Success`); every state change arrives on the stream.
Action forms target the toast stack, so a response lands even when the stream removed its form first.

## Consequences

- One rendering path for changes: the stream, for every tab including the actor's.
- No-JS posts redirect, with success as a flash cookie.
