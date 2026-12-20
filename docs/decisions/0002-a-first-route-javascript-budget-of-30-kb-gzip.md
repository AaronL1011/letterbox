# 0002. A first-route JavaScript budget of 30 KB gzip

Accepted (M0)

## Context

Hypermedia apps drift into shipping frameworks. A number enforced in CI keeps the client small.

## Decision

The JS a first visit downloads must stay at or under 30 KB gzip, checked by `make budget` against the real
binary, beside CSS (10 KB), HTML (14 KB), binary size (30 MB), cold start (50 ms) and HTML p99 (10 ms).

## Consequences

- Every client dependency competes for the same budget; htmx 4 and its SSE extension take most of it.
- Features that would need a client framework are done with server-rendered markup and small custom elements.
