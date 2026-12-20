# 0007. Evergreen browsers, progressive enhancement for the new parts

Accepted (M0)

## Context

View Transitions, Speculation Rules and Background Sync aren't everywhere yet.

## Decision

Target evergreen browsers. Newer platform features are enhancements: the app works without them.

## Consequences

- Background Sync is Chromium-only; elsewhere the outbox flushes when a page is open.
- Every action form also works with JavaScript off.
