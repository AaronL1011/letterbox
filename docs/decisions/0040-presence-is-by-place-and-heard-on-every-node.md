# 0040. Presence is by place, and heard on every node

Accepted (after M8, found by the first generated app)

## Context

Presence said who had a stream open in a tenant, as of the moment someone asked. Tandem wants more: "Sam is
here too" on the list or note Sam has open, which appears and goes while you look. That needs to know where
each stream is, and to hear when that changes, on whichever node serves the person looking. Each node only
knows its own streams, and a node that dies says nothing.

## Decision

- **A page names its place.** `ui.StreamAt(place, …)` adds `place=` to its stream; `ui.Stream` names none.
  The place is opaque to the template ("note:…", "list:…") and at most 200 bytes.
- **One key per stream**: `<tenant>.<place>.<actor>.<node>.<stream>` in the `presence` bucket, written on
  open and every heartbeat, deleted on close. Two tabs don't fight over one key, and closing one leaves the
  other.
- **Every node watches the bucket.** The bucket keeps a marker for each entry that expires (NATS's limit
  markers), so a dead node's streams go within the TTL, and every watcher sees it as a delete.
  `Presence.OnChange` hears a person arrive at a place (their first stream there) and leave it (their
  last). It runs on every node, so it pushes with `Hub.PushLocal`: a cluster-wide `Push` would deliver it
  once per node.
- **It's a hint.** A page names its own place, so anyone may claim to be anywhere in their tenant. Show
  presence; never decide access with it.

## Consequences

- An app shows live presence in a few lines: `StreamAt` on the page, and an `OnChange` that pushes a
  partial to `stream.Selector{Tenant, Place}`.
- A newcomer hears their own arrival too; an app renders everyone at the place, not "you".
- Each node holds the whole tenant-wide presence map in memory; at this scale (thousands of streams), that
  is small.
- Presence isn't an event: nothing is kept, and a reconnecting page renders who is there afresh.
