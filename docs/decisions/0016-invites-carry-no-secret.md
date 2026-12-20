# 0016. Invites carry no secret

Accepted (M2)

## Context

Invite links leak (forwarded mail, scanners). Magic links already verify an address.

## Decision

An invite names an address; it's accepted by signing in with it. Magic-link and passkey tokens are hashed in
KV and single use.

## Consequences

- A forwarded invite is useless to anyone else.
- Expired invites aren't cleaned up yet (backlog).
