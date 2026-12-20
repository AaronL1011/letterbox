# 0039. A module added later catches up from the log

Accepted (after M8, found by the first generated app)

## Context

The log is the source of truth (0001), so a read model can always be rebuilt from it. But nothing did that
on its own. A module added to an app that already had events started with empty tables and filled them from
the next event onwards, and its reactors only saw events from after their first start. In Tandem, the
`household` module arrived after the first member had signed up and made a household: that member had no
name in the people read model ("Someone"), and the household was never seeded, while a member who joined
later was fine. The only remedy was deleting `app.db`, which rebuilds every module, for one module's sake.

## Decision

- **Projections.** A module's first migration, or any migration whose first line is `-- rebuild`, queues its
  read model for a rebuild (`_rebuilds`, written in the migration's transaction). On start, before going
  live, the projector replays the log up to its checkpoint into that module's handlers alone, in chunks that
  record how far they got, so a crash resumes. The kernel tags each handler with the read model its module's
  migrations name. Live streams and after-commit hooks don't see the replay.
- **Reactors.** `reactor.FromStart()` starts a reactor's consumer at the beginning of the log, for reactors
  that keep something true of every tenant or member (seed this, assign that). Adding it to a running
  reactor replaces the consumer once, which replays its events. Its handler must be idempotent; an action
  dispatched with a derived ID is. The default stays "from now", because a mailer mustn't mail history.

## Consequences

- Adding a module, or changing what a projection keeps, needs no manual step on any node: write a migration
  that changes the tables (and empties them, marked `-- rebuild`), and the node refills them.
- On a brand-new database there's nothing to replay, so it costs nothing. On a large log, the first start
  after adding a module takes as long as reading the log once.
- A projection still mustn't read other modules' tables: during a rebuild they're ahead of it.
