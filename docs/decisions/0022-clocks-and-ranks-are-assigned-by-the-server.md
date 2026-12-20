# 0022. Clocks and ranks are assigned by the server

Accepted (M4)

## Context

Client clocks are skewed and porting HLC and rank logic to TS would duplicate it.

## Decision

A queued change carries its age (`Action-Age`, by the client's own clock); the server turns it into an HLC
time stored with the event (`Ev-Clock`). Handlers merge per field, last writer wins.

## Consequences

- No TS port of the clock or the rank; skew between devices doesn't matter.
- Only ages travel, so a wrong device clock can't reorder history.
