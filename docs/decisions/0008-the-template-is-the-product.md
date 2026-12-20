# 0008. The template is the product

Accepted (M0)

## Context

A template that grows product features stops being a template. Apps need to own their copy.

## Decision

The template ships mechanisms only. Apps are generated from it with gonew (see 0037) and own the result. Its
only domain code is the deletable `example` module, which is both documentation and the fixture for the
platform's own end-to-end tests. Anything generic an app needs is pushed back upstream.

## Consequences

- Every feature request is judged by "is this how, or what?".
- The example must exercise every mechanism, so it's larger than a toy.
- Deleting the example also means deleting the platform tests that use it (see the backlog).
