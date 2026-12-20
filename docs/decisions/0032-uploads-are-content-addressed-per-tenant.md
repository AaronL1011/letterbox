# 0032. Uploads are content-addressed per tenant

Accepted (M6)

## Context

Files need tenant isolation, deduplication and the same authorization as actions.

## Decision

A file is an action field (`blob.File`, with `accept` and `max` tags). Parts are stored only after the action
is authorized, under `tenant/sha256`.

## Consequences

- Isolation is by key; the same file twice is stored once per tenant.
- Offline doesn't queue files yet (backlog).
