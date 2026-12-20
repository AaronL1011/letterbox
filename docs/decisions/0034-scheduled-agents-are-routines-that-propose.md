# 0034. Scheduled agents are routines that propose

Accepted (M6)

## Context

Nobody is watching a scheduled run, so it mustn't change things on its own.

## Decision

A routine is a job that starts an ordinary conversation (kind `routine`) as its owner; every change in it is
proposed, whatever the tool's autonomy.

## Consequences

- No second agent runtime; 0003's suggestions are ordinary proposals.
- Deliberately strict; worth revisiting once routines are used (backlog).
