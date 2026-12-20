# 0025. Agent runs are event-sourced conversations

Accepted (M5)

## Context

Agent runs must survive restarts, run once per cluster, be stoppable and auditable.

## Decision

A thread's events are its transcript; a reactor takes each next step after a commit and records it against
the thread version it read, so a stale or duplicate step records nothing.

## Consequences

- No separate job system for agents; durability, once-per-cluster and audit come from the log.
- Token streaming is a side channel (`Hub.Push`), not stored.
