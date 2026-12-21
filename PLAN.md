# Letterbox — product and implementation plan

**Stage:** M0, M1 & M2 complete; preparing **M3 — Calm workflows**. The
[current mock](design/webmail-ux-mock.html) is the accepted UX direction and maps
directly onto a multi-mailbox, multi-alias, wildcard-subdomain setup (validated
against Migadu). Technical choices below define the concrete v1 scope and build
sequence.

## 1. Product intent

Build an open-source, self-hostable webmail client that makes many addresses—across
multiple mailboxes, domains, aliases, and wildcard subdomains—feel like one
manageable correspondence system. Letterbox connects to existing mail providers; it
is not an SMTP delivery server, mailbox host, or groupware suite.

The organising questions are:

- **What needs my attention?** Conversations, reading, records, and things set aside.
- **Which part of my life is this for?** Personal, Work, or whatever areas the owner
  defines.
- **Which address am I using?** Visible when relevant, chosen safely when replying,
  and never silently substituted on send failure.

Minimalism means fewer decisions and less maintenance, not merely fewer colours.
The interface should work for an ordinary person without teaching them IMAP,
catch-all domains, event sourcing, or a complex rules language.

## 2. UX direction to preserve

### Areas, not account silos

An **area** groups addresses by purpose. It is not a domain, account, or permission
boundary. One area can span providers; one domain can supply addresses to several
areas. Start with one primary area per address rule. **Everything** removes that
filter.

Example mapping (matching the mock). Replace `example.com` with a domain you control:

| Area | Addresses / patterns | Default destination | Send policy |
| --- | --- | --- | --- |
| Personal | `mail@example.com` | Inbox | Via mailbox |
| Personal | `admin@example.com` | Inbox | Via mailbox / identity |
| Personal | `shopping@example.com` | Receipts | Receive only → `mail@` |
| Personal | `read@example.com` | Reading | Receive only → `mail@` |
| Personal | `*@mail.example.com` | Inbox | Via mailbox (`mail@`) |
| Work | `work@example.com` | Inbox | Via mailbox |
| Work | `dev@example.com` | Inbox | Via mailbox / identity |

Selecting an area scopes the current view and search without switching logins or
losing a draft. New-message composition uses an explicit area default, not whichever
address happens to be first in a database query.

### Familiar places for different kinds of mail

| View | Meaning |
| --- | --- |
| Inbox | Conversations that may need attention |
| Later | Deliberately set aside, with an optional return time |
| Reading | Newsletters and messages saved to read |
| Receipts | Bills, deliveries, confirmations, and other records |
| Sent | Submitted outgoing messages |
| Archive | Finished, still searchable; not deleted |

These are product views, not a requirement to create six upstream folders. Keep
classification, deferral, read state, and upstream mailbox membership separate.
Trash and permanent deletion need explicit semantics, but need not occupy the main
navigation in v1.

**New senders** appears as a small Inbox notice, not a separate gatekeeper dashboard.
Screening is **configurable per address rule**: off by default for dedicated
destinations like `shopping@` (Receipts) or `read@` (Reading), and available for
primary/wildcard addresses (`mail@`, `work@`, `*@mail.example.com`). Reviewing
a new sender offers plain choices—let them in, keep in Reading, or not now—and for
wildcard matches (`service@mail.example.com`) offers a one-click option to
keep all future mail to that specific one-off address out of the inbox (creating a
sparse override). “Not now” must not silently create a permanent blocking rule.

### Addresses as a useful background capability

**Your addresses** is a compact address book grouped by area, with a separate
**One-off overrides** section that appears only when specific wildcard-matched
addresses have been customized or suppressed.

- Represent wildcard patterns (`*@mail.example.com`) as a single entry rather
  than polluting the list with every service that ever emailed you.
- Clicking any receiving address in the reader or New senders drawer opens its
  settings—creating a sparse per-address override on save when the address came from
  a wildcard rule.
- Show the receiving address quietly in the list and message details.
- Reply from the receiving address when the match is verified **and sending is
  authorised**. For receive-only aliases (`shopping@`, `read@`), make the fallback
  explicit (*“Receive-only alias · replies use `mail@example.com`”*) and allow
  a deliberate change.
- Distinguish **“keep new mail out of my inbox”** from blocking delivery or moving
  to Trash. Suppression keeps mail searchable and preserved—never routed to an
  auto-purging upstream `Trash` or `Spam` folder.
- Adding a local address entry does not provision it upstream. Immediate use works
  only under a configured catch-all/wildcard domain; otherwise require provider setup.
- Do not claim that an unfamiliar sender proves an address was leaked.

### Interaction and visual language

Preserve the current restrained, warm-neutral palette, readable system typography,
and red accent (`#9e402b`). No dashboard statistics, rainbow alias badges, technical
status panels, compulsory shortcut legends, or decorative SaaS-style cards.

Desktop uses navigation, a message list, and a readable-width message pane. Mobile
uses one pane at a time with a clear back action. The mailbox icon sits left of the
mobile heading and opens navigation with a proper touch target and accessible label.
Search, keyboard shortcuts, and bulk actions accelerate ordinary interactions rather
than being required to discover them. Save drafts across navigation and expose undo
where it is genuinely possible.

**Brand:** retain the lowercase `letterbox` wordmark and red pixel mailbox—box only,
no post. The 40 × 36 CSS pixel header mark shows an envelope whenever the current
area’s Inbox contains mail, read or unread. The favicon always keeps its envelope.
On first entry the box drops closed, rebounds once, and its door swings open and
settles in under a second. View changes, live updates and reduced motion use the
resting pose. The standalone [SVG](design/letterbox-mark.svg) and embedded artwork
stay in sync.

## 3. Locked v1 scope and boundary

- **Single authenticated owner per installation**, connecting multiple mail accounts,
  domains, explicit aliases, and wildcard patterns. Preserve `owner_id` checks in
  every data path so future multi-owner support never becomes an unsafe retrofit;
  areas are never an access-control boundary.
- **Protocol order: IMAP + SMTP first**, validated against Migadu (`imap.migadu.com:993`
  with IMAP IDLE, `smtp.migadu.com:465`/`587`), behind capability-aware adapter
  interfaces so JMAP can be added later without warping IMAP semantics.
- **Upstream sync contract:**
  - **Passive on arrival:** sync never auto-moves incoming mail out of upstream
    `INBOX` into `Reading` or `Receipts`; those are local Letterbox views so other
    IMAP clients stay predictable and loop-free.
  - **Explicit writeback on user action:** read/unread flags, Archive (`INBOX → Archive`),
    and Sent-folder append write back cleanly through durable mutation jobs.
  - **Auto-purge safety:** Archive and “keep new mail out of my inbox” **never**
    move messages to upstream `Trash` or `Junk`/`Spam` (which hosts like Migadu
    auto-purge after 30 days).
  - **Per-account `append_sent` capability:** configurable per account (`true` for
    Migadu SMTP, which does not auto-copy submitted mail to `Sent`; `false` for
    providers that auto-append).
- **In scope for v1:** automatic mail-server discovery during account setup (DNS SRV
  → HTTPS Autoconfig XML → MX provider matching + manual override), multi-account
  IMAP sync + IDLE, mailbox-scoped delivery attribution, wildcard patterns + sparse
  overrides, FTS5 search, sandboxed HTML reading, drafts, authorised reply identity +
  undo-send window, Sent append, read/archive reconciliation, areas,
  Reading/Receipts/Later, and per-address New senders screening.
- **Deferred beyond v1:** shared/team inboxes, household multi-user RBAC, clustering,
  Gmail/Microsoft OAuth onboarding, JMAP (post-v1 against shared contract tests),
  external calendar/address-book sync (local composer contacts are in scope), PGP/S/MIME, provider alias-provisioning APIs, and AI/agent
  workflows.

## 4. Domain model

These are logical boundaries guiding the SQL schema, not final DDL.

| Entity | Responsibility and important fields |
| --- | --- |
| Owner | Privacy boundary for accounts, messages, blobs, actions, and streams. Independent of areas. |
| Account | IMAP/SMTP endpoints, capabilities (`supports_idle`, `supports_move`, `append_sent`, `archive_mailbox`), secret refs, sync health. |
| Area | User-defined name, sort order, and default sending address ID (`Personal`, `Work`, etc.—not hard-coded). |
| Address rule | Stable ID, `owner_id`, `account_id` (receiving mailbox binding), `match_kind` (`exact`, `wildcard_domain`, `plus_tag`), `pattern` (e.g. `dev@example.com` or `*@mail.example.com`), `is_override` (true for sparse wildcard overrides), friendly name, `area_id`, `default_destination` (`inbox`, `reading`, `receipts`), `suppress_inbox`, `screen_new_senders`, `send_policy` (`disabled`, `via_mailbox`, `via_identity`), `send_secret_ref` (when `via_identity`), `fallback_send_address_id`, optional signature. |
| Mailbox | Upstream IMAP folder identity (`name`, `special_use`, `uidvalidity`, `highest_modseq`, `last_uid`), scoped to an account. |
| Message + membership | Stable local ID, `account_id`, provider UID/UIDVALIDITY memberships (separate table because one message can appear in multiple mailboxes), parsed headers, delivery evidence, resolved `delivered_to`, `attribution_confidence`, matched `address_rule_id`, content/blob refs, flags. |
| Conversation | Rebuildable grouping of messages via `In-Reply-To`/`References` (never subject alone) scoped to `owner_id`. |
| Workflow state | Local `view` (`inbox`, `reading`, `receipts`, `later`, `archive`), `archived_at`, `defer_until`, `sender_review_state` (`none`, `pending`, `accepted`, `declined`). Distinct from upstream IMAP flags. |
| Sender decision | `owner_id`, scoped to concrete `delivered_to` (or `address_rule_id`), normalized `sender_email`, `destination`, precedence, and scope (one message vs. future mail). |
| Composer contacts | Owner-private recipient history, keyed by sending account and normalised email. Remember display names and recency from successful sends and synced Sent To/Cc recipients. Offer recent contacts on focus and search by name or address in To, Cc and Bcc. Never include Bcc-only history in the unprompted list. |
| Draft | Mutable content, recipients, selected `from_address`, `account_id`, reply context (`in_reply_to`, `references`), attachments, and revision. |
| Outbound operation | Frozen MIME payload blob ref, stable `operation_id`, RFC `Message-ID`, `from_address`, `send_account_id`, `send_secret_ref`, `send_after` (undo window), atomic cancellation state, SMTP outcome, and separate `sent_append_state`. |
| Remote mutation | Durable desired IMAP change (`mark_read`, `mark_unread`, `archive`, `unarchive`, `append_sent`), target account/mailbox/UID, preconditions, attempts, reconciliation state. |

```text
Owner
 ├─ Accounts (IMAP/SMTP + capabilities) ── Mailboxes ── Memberships ── Messages
 ├─ Areas ◀── Address rules (exact / wildcard / sparse override) ◀── Account bindings
 ├─ Workflow state + Sender decisions ─────────────────────────── Messages / Conversations
 └─ Drafts ── authorised send policy ── Outbound operations ── SMTP + Sent APPEND
```

### Key domain invariants

1. **Address resolution precedence (mailbox-scoped):**
   For a synced message arriving in `account_id`, consider **only** address rules
   bound to that `account_id` (preventing cross-mailbox misattribution when two
   mailboxes both appear in `To`/`Cc`):
   1. `exact` rule or sparse concrete override matching `delivered_to`
   2. `plus_tag` rule matching `delivered_to` (if configured)
   3. `wildcard_domain` rule matching `delivered_to` (e.g. `*@mail.example.com`)
   4. Account primary mailbox address fallback.

2. **Delivery attribution pipeline:**
   - **Inbound mail:** extract candidate addresses in priority order:
     1. Topmost provider-inserted envelope headers (`Delivered-To`, `X-Original-To`,
        `Envelope-To`, topmost trusted `Received ... for <...>`)
     2. `To` / `Cc` headers (filtered to addresses bound to this `account_id`).
   - Providers may expand an alias before stamping `Delivered-To` with the primary
     mailbox. Prefer a matching non-primary envelope recipient. If only the primary
     matches the envelope, use a `To`/`Cc` alias as `header_inferred` only when it
     is the sole distinct matching recipient; otherwise keep the primary.
   - Store the raw evidence and record `attribution_confidence`:
     - `verified_envelope`: envelope header uniquely matched a rule bound to this
       mailbox → eligible to auto-select reply `From:` when `send_policy != disabled`.
     - `header_inferred`: matched via `To`/`Cc` only → display normally, show reply
       picker clearly.
     - `ambiguous`: e.g., Bcc to a multi-alias mailbox with no envelope header →
       attribute to mailbox primary fallback and prompt before replying.
   - **Sent mail:** attribute off the message's `From:` header (constrained to rules
     bound to that `account_id`) so replies sent from `travel@mail.example.com`
     stay in `Personal` and thread naturally with inbound messages. A self-send
     retains independent Sent and inbound copies even with identical Message-IDs.

3. **Sending authorization & zero silent fallback:**
   - `send_policy = via_mailbox`: submits using the parent account's SMTP credentials
     (covers primary addresses, `*@mail.example.com` subdomain addresses, and
     aliases when Wildcard Sending is enabled upstream).
   - `send_policy = via_identity`: submits using a dedicated SMTP credential stored
     in `platform/secrets` (e.g., a Migadu Mailbox Identity for `dev@` or `admin@`).
     Requires an existing dedicated credential; setup does not offer this option
     without a credential provisioning flow. Sent APPEND uses the mailbox login.
   - `send_policy = disabled`: receive-only (`shopping@`, `read@`). UI pre-selects
     `fallback_send_address_id` (defaulting to the account's primary address) and
     explains why.
   - If SMTP rejects `MAIL FROM` / `From:` (e.g., `550`/`553` unauthorized sender),
     **fail the operation visibly and link to that address's sending settings**; never
     silently rewrite `From:` and resend.

4. **Classification & New Senders precedence:**
   Explicit user action wins → sender decision scoped to `(delivered_to, sender)` →
   sparse address override (`suppress_inbox` / `default_destination`) → address rule
   defaults (`suppress_inbox` / `default_destination`). Only when the resolved rule
   has `screen_new_senders = true` and no prior sender decision exists does an
   unseen sender enter the **New senders** queue.

5. **Cross-mailbox duplicates & identity ledger:**
   - An IMAP UID is scoped to `(account_id, mailbox_id, uidvalidity)`. Preserve a
     durable local identity ledger so cache rebuilds, mailbox moves, or UIDVALIDITY
     resets do not orphan workflow state.
   - When one email is delivered to both `work@` and `mail@`, each account stores its
     own remote copy so IMAP read/archive writeback stays exact. Area views (`Work`,
     `Personal`) show the matching copy; `Everything` deduplicates visually by
     conversation/RFC Message-ID while keeping per-copy actions predictable.

## 5. Foundation and data ownership

Build on `bootstrap-template`: Go, templ, htmx 4, SQLite
(`modernc.org/sqlite` WAL + FTS5), and embedded NATS/JetStream. Aim for one static
binary and a documented data directory (`LETTERBOX_DATA_DIR`), with no external
database or queue dependencies.

Keep authentication, rate limiting, observability, and `platform/blob`. Remove the
template's example domain and omit team/agent features initially. Note that
`internal/modules/email` is only for transactional app mail, not webmail sync or
multi-identity SMTP submission.

### Two-plane storage layout

| Plane / Data | Storage and lifecycle |
| --- | --- |
| **Plane A — App-owned config & workflow intent** (areas, address rules, sparse overrides, sender decisions, archive/deferral intent) | Authoritative SQLite tables in `durable.db`. Not replayable from JetStream `EVENTS`; include in backups. |
| **Plane B — Synced mail cache & search** (mailboxes, message headers/metadata, MIME summaries, FTS5 index, conversation cache) | Managed SQLite cache (`mailcache.db`), written directly by the syncer. Rebuildable from upstream IMAP + retained blobs without replaying every email through `EVENTS`. |
| **Durable mutable store** (drafts, frozen outbound operations, remote mutation queue, local identity ledger) | Dedicated SQLite tables in `durable.db` (outside cache resets and outside append-only `EVENTS` so draft edits never bloat the event log). |
| **Secrets** (IMAP/SMTP passwords, Migadu Identity credentials) | Encrypted mutable store (`platform/secrets`, AEAD with an externally supplied key `LETTERBOX_SECRET_KEY`). Events and DB rows hold `secret_ref` IDs only. |
| **Raw messages & attachments** | Content-addressed, owner-scoped files in `blob.Store` (`blobs/`), reference-counted and garbage-collected deliberately. |

Splitting `state.db`, `durable.db`, and `mailcache.db` (or strictly separating their
migration/reset lifecycles) guarantees that **deleting and rebuilding the mail cache
never loses drafts, queued sends, identity mappings, credentials, or workflow intent.**

### Cache-to-SSE bridge (intentional template extension)

`bootstrap-template` assumes UI invalidations originate in `EVENTS`. Direct Plane B
cache writes require a small, explicit bridge:
1. Syncer commits message/membership/FTS changes and advances a monotonic
   `mailcache_revision` in one SQLite transaction.
2. Only **after commit**, publish a lightweight NATS invalidation signal carrying
   `{owner_id, account_id, mailcache_revision, affected_views}` (never raw mail
   payloads).
3. Owner-scoped SSE connections re-render the active view/area slice on signal, and
   recover missed updates on reconnect by comparing `Last-Event-ID` / revision.
   Heartbeats also check the committed revision; the browser retries until its
   rendered cursor catches up. Invalidation hints may be coalesced.

## 6. Friction points resolved by design

1. **Untrusted email HTML:** Parse MIME with strict size/depth/part limits; sanitize
   server-side (`bluemonday` or custom strict allowlist); render in a sandboxed
   iframe (`sandbox="allow-same-origin allow-popups allow-popups-to-escape-sandbox"`, strictly no `allow-scripts`, with `script-src 'none'` CSP) for exact content-height auto-sizing without nested scrollbars.
   served from a dedicated route with a route-level CSP override (`default-src 'none';
   style-src 'unsafe-inline'; img-src 'self' data: cid:; frame-ancestors 'self'`).
   Keep the main application shell CSP strict. Block remote images by default; never
   auto-load tracking pixels.
2. **Receiving identity ≠ sending permission:** Enforce `send_policy` and
   `attribution_confidence` at both UI and submission handler layers. Never silently
   downgrade `From:` on SMTP failure.
3. **Sync is reconciliation, not one-way import:** Run one supervised long-lived
   worker per account (IMAP IDLE with ~25-minute restart, exponential backoff,
   UIDVALIDITY reset recovery, and periodic reconciliation sweep). Keep desired local
   mutations (`remote_mutations`) separate from observed remote state so concurrent
   changes from mobile IMAP clients converge cleanly.
4. **Sending is not exactly-once SMTP:** Persist the frozen MIME blob and
   `outbound_operation` before submission. During the undo window (e.g. 8s), the
   worker atomically claims the row (`status: queued → sending`) only after
   `send_after` has elapsed; Undo atomically transitions `queued → cancelled`. On an
   ambiguous network timeout after `DATA`, mark `uncertain` and surface it clearly
   rather than blindly resending. Track `sent_append_state` independently so a failed
   IMAP `APPEND` retries without re-sending SMTP.
5. **Private live views & attachments:** Every HTML body iframe, attachment download,
   CID inline resource, and SSE stream checks `owner_id` ownership and view/area
   scope. No shared broadcast fragments.
6. **Deletion, backup, and recovery:** Define clear backup scope (`state.db`,
   `durable.db`, encrypted secrets store, `blobs/`, plus `LETTERBOX_SECRET_KEY`
   documented separately). Account login recovery must not depend on receiving a
   reset email inside the locked-out Letterbox instance.
7. **Safe automatic server discovery:** Account setup accepts an email address and
   resolves IMAP/SMTP endpoints through a bounded (~3s total) 3-step cascade:
   1. **DNS SRV records (RFC 6186):** `_imaps._tcp`, `_imap._tcp`,
      `_submissions._tcp`, `_submission._tcp` for the address domain.
   2. **HTTPS Autoconfig XML (Thunderbird standard):**
      `https://autoconfig.<domain>/mail/config-v1.1.xml` and
      `https://<domain>/.well-known/autoconfig/mail/config-v1.1.xml` (size-capped,
      HTTPS only, SSRF-protected against loopback/private/link-local IPs).
   3. **DNS MX provider matching:** maps known MX suffixes (e.g. `*.migadu.com`,
      `*.messagingengine.com`, `*.purelymail.com`, `*.mailbox.org`, `*.posteo.de`,
      `*.zoho.com`) to canonical IMAP/SMTP hosts, ports, and provider capability
      defaults (`append_sent`, `archive_mailbox`, `sent_mailbox`).
   Discovery runs on the email/domain **only**—never transmitting credentials until
   the owner sees the resolved hosts/ports and clicks Connect (with manual editing
   always available for custom/self-hosted hosts). Plaintext endpoints from untrusted
   autoconfig XML are rejected; only implicit TLS (`993`/`465`) and `STARTTLS`
   (`143`/`587`) are accepted.

## 7. Application module boundaries

Keep mail-specific packages under `internal/modules/` (or `internal/mail/`), leaving
`internal/platform/` generic and minimal:

| Package | Owns |
| --- | --- |
| `platform/secrets` | Encrypted credential storage (`secret_ref` CRUD, key validation/rotation hook) |
| `platform/httpx` (seam) | Route-level CSP override helper for sandboxed message-body frames |
| `mail/discover` | Automatic IMAP/SMTP lookup from an email address (RFC 6186 SRV → SSRF-safe HTTPS Autoconfig XML → MX provider table + capability defaults) |
| `mail/accounts` | Account setup, IMAP/SMTP connection test, capability flags, supervised worker lifecycle |
| `mail/addresses` | Areas, address rules (`exact`/`wildcard_domain`/`plus_tag`), sparse overrides, delivery attribution, reply-identity resolution |
| `mail/storage` & `mail/sanitize` | `durable.db` + `mailcache.db` (FTS5), `blob.Store`, MIME parsing & strict HTML sanitization |
| `mail/live` | Post-commit cache→SSE invalidation bridge over embedded NATS with reconnect catch-up |
| `mail/syncer` | IMAP client adapter, IDLE loop, incremental fetch, reconciliation, remote mutation executor |
| `mail/workflow` | Classification engine, New senders screening, sender decisions, Archive/Later durable timers |
| `mail/compose` | Draft persistence, MIME builder, undo-send queue, SMTP submission state machine, Sent APPEND |
| `mail/webmail` | templ views (matching `design/webmail-ux-mock.html`), htmx endpoints, search, private SSE, sandboxed body/attachment routes |

## 8. Execution plan & exit criteria

For IMAP parsing, use **two sanitized raw `.eml` fixtures** from a test mailbox:
one delivered to an alias (`read@example.com`) and one to a wildcard subdomain
address (`travel@mail.example.com`). Preserve the structure of the provider’s
`Delivered-To`, `X-Original-To` and `Received` headers.

| Milestone | Concrete deliverables | Exit condition (must pass before advancing) |
| --- | --- | --- |
| **M0 — Foundation** *(done)* | Generated from `bootstrap-template` without disturbing `design/`. Wired single-owner auth, `platform/secrets`, `durable.db`/`mailcache.db`/`blobs/` split, route-level CSP override, cache→SSE bridge, strict HTML sanitizer + sandboxed iframe body route, and Letterbox shell + SVG mark. | Crash/restart and full `mailcache.db` wipe preserve durable state; hostile HTML cannot escape sandbox; live desktop & mobile shell pass with zero CSP/console errors. |
| **M1 — Read real mail** *(done)* | `mail/discover` automatic IMAP/SMTP lookup (SRV → SSRF-safe HTTPS Autoconfig XML → MX provider table + editable override); `mail/accounts` setup UI + encrypted creds + live IMAP/SMTP connection test; `mail/mimeparse` safe MIME & attachment extractor; `mail/addresses` Areas + rules (`exact` + `wildcard_domain` + `plus_tag` + sparse overrides) + mailbox-scoped delivery attribution; `mail/syncer` incremental IMAP sync + supervised IDLE worker + UIDVALIDITY reset recovery + re-attribution on rule edit; Areas, message list/reader, owner-scoped attachments & CID inline images, and FTS5 search. | Live DNS lookup for a Migadu-hosted test mailbox auto-detects Migadu endpoints & `append_sent`; multi-account sync attributes `dev@`, `read@`, `shopping@`, and `*@mail.example.com` cleanly; UIDVALIDITY resets & resyncs produce zero duplicates; attachments, CID images, and FTS5 search pass with strict owner isolation. |
| **M2 — Reply, compose & writeback** *(done)* | Durable drafts across navigation/reloads (`Drafts` view + `/compose` + inline reply persistence); reply identity resolution (`verified_envelope` auto-select, receive-only fallback notice, hard fail with zero silent fallback on SMTP rejection); compose + inline reply; crash-safe undo-send queue (`internal/mail/sender`); TLS/STARTTLS SMTP submit (`via_mailbox` + `via_identity`); per-account `Sent` IMAP APPEND; Read/Unread and Archive/Unarchive (`INBOX ↔ Archive`) remote writeback + reconciliation with auto-purge `Trash`/`Spam` guard. | Replies to `travel@mail.example.com` send as `travel@mail.example.com` via `mail@` SMTP and APPEND to `Sent`; receive-only replies warn and default to `mail@`; Undo cancels cleanly before submission and restores the exact draft; SMTP `550`/`553` marks failed and restores draft without rewriting `From:`; archiving updates `Archive` without ever touching `Trash`/`Spam`. |
| **M3 — Calm workflows** *(done)* | `Reading` and `Receipts` default routing (passive on IMAP arrival); `Later` with durable return timers (`defer_until`, startup + 30s ticker surviving restarts); per-address `screen_new_senders` + New senders dialog (with one-click wildcard override muting); "Your addresses" slide-over drawer + clickable header address rules/sparse overrides + "Keep new mail out of my inbox"; per-message remote-images opt-in (`SandboxedBodyAllowImagesCSP`); keyboard shortcuts (`j`/`k`/`e`/`l`/`r`/`c`/`/`/`?`/`⌘↩`) & dark-ink floating Undo toasts. | Unseen sender to `work@` or `something@mail.example.com` lands in New senders; `shopping@`/`read@` bypass screening straight to Receipts/Reading; muting a one-off address creates a sparse override without deleting upstream mail; Later timers survive restart. |
| **M4 — Release hardening** *(done)* | Single-binary packaging (`Dockerfile`, `deploy/docker-compose.yml`, `deploy/letterbox.service`, `cmd/app` `backup`/`restore`/`gc` subcommands), `docs/deployment.md` (with out-of-band login recovery), `scripts/verify-backup-restore.sh`, reference-checked blob GC (`CollectGarbageBlobs` + hourly worker), clean account disconnection (`DeleteAccount` without touching upstream IMAP), `:focus-visible` + dialog focus restoration + 320px–3440px breakpoint + `prefers-reduced-motion` audit, and 2,000-message SQLite/FTS5/memory profiling. | Clean install → connect 2 accounts → read/reply/archive → backup → wipe → restore passes end-to-end with zero lost state and documented resource footprint. |

### Required fixture & test coverage (built alongside M0–M3)
Sanitized/synthetic fixtures only—never commit private mail:
- Real-world MIME (multipart/alternative, nested forwards, non-UTF8 charsets, CID inline images, oversized attachments).
- Hostile HTML (XSS, `<base>`, `<meta refresh>`, remote CSS/images, SVG scripts).
- Delivery attribution edge cases (Migadu `Delivered-To`, mailing list `To:`, Bcc ambiguity, cross-mailbox duplicate `Message-ID`, Sent message `From:` attribution).
- IMAP/SMTP resilience (UIDVALIDITY reset, expunges, concurrent mobile-client archive, SMTP `550`/`553` unauthorized sender, post-`DATA` timeout, Sent APPEND retry, Undo race).

## 9. Locked project identity

- **Go module path:** see the `module` directive in [go.mod](go.mod)
- **License:** MIT
- **Architectural defaults:** single-owner first, IMAP + SMTP first, passive arrival
  + explicit Read/Archive/Sent writeback, two-plane SQLite + embedded NATS +
  `platform/secrets`.

**Current step:** M0, M1, M2, M3 & M4 complete — v1 release-ready!
