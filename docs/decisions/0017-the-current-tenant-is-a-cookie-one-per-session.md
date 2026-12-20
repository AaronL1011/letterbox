# 0017. The current tenant is a cookie, one per session

Accepted (M2)

## Context

People belong to several workspaces; streams and saved pages must not mix them.

## Decision

The current tenant is a cookie checked against membership on every request. Switching resets the session's
streams, so a browser session shows one tenant at a time.

## Consequences

- Two workspaces side by side need two browser profiles.
