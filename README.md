<h1 align="center">
  <img src="design/letterbox-mark.svg#entrance" width="80" height="104" alt="" />
  <br />
  letterbox
</h1>

The open-source ecosystem for webmail clients was fast asleep, so I built this. Letterbox is an open-source, self-hostable, minimalist webmail application for managing mail across multiple accounts, domains, aliases, and wildcard subdomains.

Built as a single static, CGO-free Go binary with SQLite (+ FTS5) and embedded NATS—no external database or queue required. It's lightweight, fast and installable as a PWA on most devices w/ real-time sync between clients.

## Highlights

- **Calm views, passive arrival:** `Inbox`, `Later` (with durable return timers), `Reading`, `Receipts`, `Drafts`, `Sent`, and `Archive`. Incoming mail stays untouched in upstream IMAP `INBOX`; explicit actions write back Read/Unread, Archive/Unarchive (`INBOX ↔ Archive`), and Sent IMAP `APPEND` cleanly while hard-blocking auto-purge folders (`Trash`/`Spam`).
- **Areas, aliases & wildcards:** Group exact aliases, `+tag` rules, wildcard subdomains (`*@mail.example.com`), and one-off sparse overrides into personal Areas (`Personal`, `Work`, etc.).
- **Provider-sorted mail:** If your provider files wildcard or `+tag` deliveries outside INBOX, choose **Setup → Connected mailboxes → Enable alias folders**. Letterbox checks existing and new folders without moving incoming mail. [Setup and limitations](docs/deployment.md#alias-folders).
- **Sender names:** Set your public name in **Account → Sending identity**. Override it for individual addresses, plus tags, or wildcard rules in **Your addresses**. Compose and replies preview the outgoing name and address. Profile names and private labels are never used as sender names.
- **Identity-safe sending:** Replies automatically resolve the receiving address when authorized, warn on receive-only aliases, enforce a crash-safe Undo-send window, and never silently fall back `From:` on SMTP rejection.
- **New senders screening:** Optional per-address screening holds unseen senders out of your Inbox until you accept them (or mute a noisy one-off wildcard address without deleting upstream mail).
- **Light and dark themes:** Choose **System** (default), **Light**, or **Dark** at the bottom of the mail sidebar or in the Account footer. The choice is saved in this browser and applies to open tabs, including message bodies.
- **Safe HTML rendering:** Strict server-side allowlist sanitizer rendered inside a script-free sandboxed iframe (`script-src 'none'`), remote images blocked by default with per-message opt-in, and seamless auto-sized reading without nested scrollbars.
- **Automatic mail-server discovery:** Enter your email address in `/setup` to auto-discover TLS IMAP/SMTP endpoints (RFC 6186 SRV → SSRF-safe HTTPS Autoconfig → MX provider table) with editable overrides.

## Quick start (local development)

```sh
cp .env.example .env
make build
./bin/app
```

Open `http://127.0.0.1:8080`, sign in via the local dev mailbox (`/_dev/mail`), and connect an IMAP/SMTP mailbox at `/setup`.

## Deployment, backup & verification

- [Self-hosting guide (single binary, systemd, Docker, backup/restore, resource profile)](docs/deployment.md)
- [Product roadmap (M5–M10)](ROADMAP.md)
- [Product & architecture plan](PLAN.md)
- [Interactive UX design reference](design/webmail-ux-mock.html)
- [Animated mailbox SVG mark](design/letterbox-mark.svg)

```sh
# Build static binary
make build

# Run full test suite with race detector
CGO_ENABLED=1 go test -race -count=1 ./...

# Verify hot backup -> wipe -> restore -> blob GC -> reboot end-to-end
./scripts/verify-backup-restore.sh
```

## License

MIT — see [LICENSE](LICENSE).
