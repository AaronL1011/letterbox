# Letterbox — implementation roadmap

Development after [v1](PLAN.md). M5 completed plain-text composition and sending. M6 brings provider-sorted alias mail into Letterbox. M7 changes how the editor and mailbox work together. M8–M10 cover retrieval, address management and scale.

## M5 — Complete compose, reply and forward

[Detailed M5 scope: editor layout, delivery order, htmx interactions and acceptance tests](docs/m5.md)

- [x] **Autosave while typing.** Give new messages and inline replies a stable draft ID. Debounce saves, preserve partially typed recipients and show Saving / Saved / Retry. Check draft revisions so a stale tab cannot overwrite a newer edit or resurrect a sent draft.
- [x] **Attach files.** Support a file picker, drag-and-drop and clipboard images. Show filename, size, upload progress, remove and retry. Check total encoded message size before sending. Keep draft files through reload, Undo and failed sends; release unused blobs on discard.
- [x] **Reply and Reply all.** Honour `Reply-To`, show the actual recipients and make To/Cc/Bcc editable inline. Deduplicate recipients and exclude the owner’s participating addresses from Reply all. Suggest recipients from past correspondence; support Bcc-only sends.
- [x] **Quote and forward.** Put an editable, collapsible quote below the reply. Forward with an editable subject, original headers and removable copies of the original attachments. Don’t attach the originals to normal replies.
- [x] **Choose From by context.** Add a default sending address to each Area and a signature to each identity. Offer **Write from this address** on a received message without inheriting its recipients or thread. Switching From replaces only the untouched signature, never the user’s text.
- [x] **Fix two mailbox behaviours.** Make **Not now** dismiss once without saving a sender rule. Show stalled accounts in the mailbox and let the owner reconnect without deleting local state.

**Implementation:** Share draft fields and validation between `internal/mail/webmail/compose.templ` and `m2.go`. Extend draft storage and outbound snapshots with attachment references. Build `multipart/mixed` in `internal/mail/sender/mime.go`.

**Verify:** Reply all from an alias, attach a PDF, reload, send, undo and reopen. Check the recipients, From, body, file and reply headers survive. Verify Bcc stays out of delivered headers.

## M6 — Provider-sorted alias mail

[Detailed M6 scope: folder discovery, delivery order and acceptance tests](docs/m6.md)

- [x] Discover existing and newly created IMAP folders for wildcard and plus-tag deliveries without requiring a rule per folder or an INBOX event.
- [x] Verify the recipient per message, apply normal routing and reply safeguards, and show alias sync health separately from INBOX status.
- [x] Preserve the actual source folder for read/unread, Archive and Undo. Keep arrival and local organisation passive upstream.
- [ ] **Live Docker acceptance:** Enable on an existing Migadu account. Recover mail already filed outside INBOX, receive a brand-new alias and a repeat delivery without manual sync, and confirm restore returns the message to its original folder in another client.

## M7 — Rebuild the composer and refine daily use

Desktop: a compose sheet over the mailbox, not a trip away from it. Mobile: the same draft in a full-screen editor with a reachable send bar.

```text
New message                                  Minimise  Expand  Close
From     Alex <work@example.com> ▾
To       [Maya Chen ×]  Add recipient…                     Cc  Bcc
Subject  Revised estimate
───────────────────────────────────────────────────────────────────
Hi Maya,

[estimate.pdf · 248 KB ×]
───────────────────────────────────────────────────────────────────
Attach   Format   Signature        Saved just now   Discard  Send ▾
```

- [x] **Remember recipients.** Show recent contacts when To, Cc or Bcc receives focus. Search by name or any part of an address. Learn from successful sends and existing IMAP Sent mail, across the owner’s devices. Retain names after a mail cache rebuild. Never learn from drafts, cancelled sends or failed attempts.
- [ ] **Manage contacts in context.** Let the owner give a bare address a private name, edit it or forget a suggestion directly from the composer. Keep private names off the wire and prevent forgotten contacts from resurfacing during a history rebuild.
- [ ] **One draft, three surfaces.** Expand an inline reply into the sheet or full page. Minimise to a subject chip, consult another message, then restore selection, scroll and files. Close saves; only Discard deletes. Keep `/compose` as a standalone route.
- [ ] **Formatting on demand.** Offer emphasis, links, lists, quotes, inline images and clear formatting. Preserve plain-text mode. Sanitise pasted HTML and send HTML plus a plain-text alternative using `multipart/alternative`; embed inline images by Content-ID.
- [ ] **Send menu.** Add Send later and Send & archive. Let users edit or cancel scheduled mail before submission. Archive the original only after confirmed submission. Warn about an empty subject or a mentioned but missing attachment.
- [ ] **Offline and mobile.** Distinguish device-only edits from server saves, retry on reconnect and flag files still awaiting upload. Preserve list position on Back, add swipe-to-archive with Undo and preview PDFs and images in the reader.
- [ ] **Attention controls.** Use the owner’s time zone for scheduling and custom Later reminders. Add opt-in push and badges by Area. **Follow conversation** lets replies to that thread reach Inbox even when the address routes to quiet Reading or Receipts.

**Verify:** Find a previous recipient by typing their name without knowing the address. Repeat after a cache rebuild, add a second recipient without replacing the first, and confirm another owner cannot see either. Minimise a formatted reply, open another message, resume offline, reconnect and schedule it. Check the received message in both HTML and plain-text clients.

## M8 — Search, threads and bulk triage

- [ ] Replace the 120-row list/search cap with stable cursor pagination. Show indexing progress and add filters for sender, receiving alias or wildcard, Area, date, unread, star and attachment filename.
- [ ] Group Inbox and Sent using message references, not subject alone. Collapse older messages and quoted history. Keep reply identity and actions tied to the selected copy.
- [ ] Add range selection, long-press, select-all-matching, bulk move/read/archive with Undo, IMAP stars and configurable automatic read marking. Keep keyboard focus on the next row after an action.
- [ ] Expose provider folders under **More**. Add explicit Trash, Junk and Restore actions with retention notices. Never use auto-purging folders for Archive or mute.

**Verify:** Find an invoice beyond the first 120 results, open its correspondence and bulk-archive a filtered selection without touching another Area.

## M9 — Address management and purpose-specific views

- [ ] Add **Create and copy** to Your addresses for existing catch-alls. Choose local part, Area and destination together. Show send permission without implying provider provisioning.
- [ ] Open an address from any message to see first/last use, senders and related mail across views. Show **Why is this here?** with the matching rule, its scope and a reversible edit. Keep untouched wildcard matches out of settings.
- [ ] Group New senders by sender and receiving address. Preview full mail before deciding. Separate one-message actions, future routing, address mute and unsubscribe.
- [ ] Add reading-position recovery and subscription controls to Reading, merchant filters and direct invoice downloads to Receipts, and **Remind me if no reply** to sent threads.

**Verify:** Route one shop’s promotions away from Inbox, retain support replies and invoices, then reverse the rule without affecting the same sender at another address.

## M10 — Large mailboxes and recovery

- [ ] Backfill history in resumable batches behind new mail. Avoid full-folder flag scans where provider capabilities allow. Measure initial sync, search latency, memory and disk at 100,000+ messages across providers.
- [ ] Export and import Areas, address rules and sender decisions without credentials. Test outages, upgrades and full restores with real-sized fixtures. Check keyboard, screen reader and mobile flows throughout M5–M10.

**Verify:** Interrupt a backfill, resume it and restore to a fresh installation. Compare message counts, drafts, rules and reminders; verify ordinary mail remains usable in another IMAP client.
