# 0036. Event streams aren't compressed

Accepted (M7)

## Context

A gzip writer per open stream costs about 600 KB resident and CPU on every message for every tab.

## Decision

`text/event-stream` responses are sent uncompressed; HTML and JSON still are.

## Consequences

- About 60 KB per open stream instead of 175 KB, and p99 delivery 26 ms instead of 35 ms (at 3,000 streams).
- Streams use more bandwidth; partials are small.
