# Backlog: known gaps and choices to revisit

Rough edges each milestone left on purpose, and choices worth a second look. Each line names the milestone
that found it. Take items from here, and remove them when they're fixed.

### Gaps

**Identity and UI**
- Presence dots aren't live: they show who was there when the page rendered, though `Presence.OnChange`
  now says when that changes. (M2)
- Expired invites aren't cleaned up. (M2)
- The passkey button stays disabled while the browser's autofill prompt is open. (M2)
- Command palette search is a substring match, not fuzzy. (M3)
- Re-ranking several notes at once streams one update per note. (M3)
- An app's icons are drawn by hand: nothing rasterises `icon.svg` into the PNGs the manifest and iOS want.
  (Tandem)
- `make budget` doesn't count fonts, and nothing preloads them. (Tandem)
- Emails have no HTML layout an app can brand; each battery writes its own. (Tandem)
- The agent, telemetry and dev-mailbox pages still hard-code their English; auth and tenancy are in messages,
  and German covers few of their keys. (Tandem)

**Offline**
- Background Sync is Chromium-only; elsewhere the outbox flushes when a page is open. (M4)
- Attachments aren't queued offline (the outbox doesn't hold multipart forms). (M6)
- The offline fallback page is cached in one language. (M6)

**Agent**
- Views refresh only when their conversation does. (M5)
- Proposals show the tool's arguments as raw JSON. (M5)
- Replies aren't rendered as Markdown. (M5)
- MCP clients aren't told how a proposal was decided. (M5)
- MCP uses static bearer keys, not OAuth. (M5)
- Models' thinking output is discarded. (M5)
- There's no token or cost cap per run, person or workspace. (M5)
- Routines: the only sign of a pending proposal is the dot in the conversation list; every routine uses
  the default model; there's no edit UI (remove and add again); a routine whose owner left the workspace is
  skipped silently. (M6)

**Languages**
- Battery pages (auth, tenancy, agent, telemetry) are English apart from the header. (M6)
- Numbers aren't formatted per language; dates are (`dates`), in English and German only. (M6)

**Jobs and uploads**
- Dead letters can be listed and retried from code only (`Dead`, `Retry`), with no page. (M6)
- Range requests work with the directory store only, not NATS or S3. (M6)

**Platform**
- Trusted Types aren't enforced (`require-trusted-types-for 'script'`): htmx's swaps would need a policy.
  Planned in M0. (M8)
- No Lighthouse score is measured; the M0 target was 100 for performance and accessibility on mobile. (M8)
- Deleting the example folder (not just its line in `app.go`) means deleting the platform tests that use it
  as their fixture; a small test-only fixture module would decouple them. (M8)
- The client's offline rules are generated into the bundle from the app's module list, so an app that takes
  the example out of `app.go` skips the four offline browser tests (`e2e.NeedsOfflineExample`). Sending the
  rules at runtime (with the page, per form or as a cached JSON file) would let a fixture module work offline
  in tests. (M8)
- `make fmt` formats only files git tracks (`git ls-files`), so a new module fails `make check` until it's
  added. (Tandem)
- A sqlc query that mixes `?` with `sqlc.arg()` gets positional parameter names (`Column1`…); the guide could
  say to name every argument. (Tandem)

**Cluster and scale**
- Booting a new cluster takes 4–25 s (JetStream leader elections), so Go tests share one cluster. (M7)
- On macOS, thousands of connections dropping at once can crash a node: each closing socket briefly holds an
  OS thread, and the per-process limit is 4,096. `cmd/loadgen` limits its own closes; the server doesn't,
  since production runs on Linux. (M7)
- One node with 10,000 streams delivers at p99 56 ms, just over the 50 ms aimed for (measured on one laptop
  with the load generator). (M7)
- Every bench number comes from one laptop; nothing has been measured across separate machines. (M7)
- `make cluster`'s load balancer is for local use only. (M7)

### Choices to revisit

- `jobs/cron.go` is a copy of nats-server's cron parser, kept in step with NATS by hand. (M6)
- Routines always propose, whatever a tool's autonomy: deliberately strict. (M6)
- `catalog.Success` takes either a message key or plain text, which is slightly ambiguous. (M6)
- The `seen` wait gives up after 2 s and serves the page anyway (logging "projection lagging"). (M7)
- Streams are replicated to 3 nodes by default; in the bench, a 3-node cluster writes about 30% slower than
  one node (7,800 vs 10,900 actions/s). (M7)
- The rate limiter fails open when NATS KV is unavailable. (M2)
- A single node's JetStream flushes to disk every two minutes (the NATS default), so a power loss or kernel
  crash can lose recent writes; a cluster covers it by replication. A setting for sync-every-write (`SyncAlways`,
  at a cost in write throughput) would let a lone node choose. (M7)
