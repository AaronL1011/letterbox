# 0029. An agent is always someone's

Accepted (M5)

## Context

An agent must never do more than the person it acts for, and its actions must be attributable.

## Decision

`Principal.Agent` names the agent; events record it (`Ev-Agent`); its role is the person's, re-resolved
through `k.Roles` at every step or request.

## Consequences

- Removing or demoting a person applies to their agents at once.
