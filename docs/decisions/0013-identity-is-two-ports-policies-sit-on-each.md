# 0013. Identity is two ports; policies sit on each action

Accepted (M2)

## Context

Auth and tenancy must be removable batteries, and authorization must hold for forms, JSON and agents
alike.

## Decision

The kernel has an `Identify` port (who: auth) and a `Scope` port (tenant and role: tenancy). Each action
declares its policy (`Allow`, `Internal`, `RateLimit`), checked by the dispatcher for every transport.

## Consequences

- Without auth everyone is one anonymous owner; without tenancy everyone shares the default tenant.
- Authorization is visible next to the action it guards.
