# 0006. MIT licence and GitHub Actions CI from the start

Accepted (M0)

## Context

A template is copied; its licence and CI travel with every app.

## Decision

MIT. GitHub Actions runs `make ci`, and `make fresh` in a parallel job, on every push and pull request.

## Consequences

- Generated apps inherit both and can change either.
