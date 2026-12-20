# 0030. Jobs are a JetStream work queue with message schedules

Accepted (M6)

## Context

Background jobs usually need a leader or a poller; both are failure modes in a cluster.

## Decision

A work-queue stream shared by every node; JetStream's own message schedules fire delayed and repeating jobs.
Code-declared schedules are reconciled at start; runtime ones are keyed per use.

## Consequences

- Once per cluster without election or polling.
- `jobs/cron.go` copies nats-server's cron parser and must be kept in step by hand.
