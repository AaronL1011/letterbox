# Deploying Letterbox

Letterbox ships as a single static, CGO-free Go binary with embedded SQLite (including FTS5) and embedded NATS—no external database, Redis, or message broker required.

## 1. Required production configuration

Generate a 32-byte encryption key for `secrets.db` (keep a copy in your password manager—**never** commit it or store it alongside backups):

```bash
openssl rand -hex 32
```

Set these environment variables in production (`APP_ENV=prod`):

| Variable | Required | Description |
| --- | --- | --- |
| `APP_ENV` | Yes | Set to `prod` (enforces HTTPS cookies and requires `LETTERBOX_SECRET_KEY`). |
| `APP_PUBLIC_URL` | Yes | Public origin, e.g. `https://mail.example.com` (used for WebAuthn passkeys and magic links). |
| `APP_ADDR` | No | Listen address (default `127.0.0.1:8080`). Put Caddy/nginx/Traefik with TLS in front. |
| `APP_DATA_DIR` | No | Persistent state directory (default `./data`; `/var/lib/letterbox` in Docker/systemd). |
| `LETTERBOX_SECRET_KEY` | Yes (prod) | 64-char hex or base64 32-byte AES-256-GCM key for `secrets.db`. |
| `LETTERBOX_OWNER_EMAIL` | Recommended | Locks sign-in strictly to your single owner email address. |
| `APP_SMTP_URL` | Recommended | Transactional SMTP (`smtps://user:pass@host:465`) for sending login magic links. |
| `APP_MAIL_FROM` | Recommended | Sender address for login magic links. |

### Install Letterbox on a device

Serve the production build at the root of its own HTTPS origin. Keep `/app.webmanifest`, `/sw.js`, `/offline`, the root icons, `/screenshots/` and `/static/` accessible before sign-in. Development mode disables the service worker.

- **Chrome or Edge:** open the site in a regular window and choose **Install** in the address bar or browser menu. On Android the option may appear under **Add to Home screen**.
- **iPhone or iPad:** open the site in Safari, choose **Share → Add to Home Screen**, and enable **Open as Web App** if offered.

Launch from the new icon. Check the mailbox isn't cropped, the app opens without browser tabs, and it shows the inbox or sign-in screen. On phones, check the navigation and search field in both orientations. The **Write a message** launcher shortcut is available on supported platforms.

The install previews in `web/static/root/screenshots/` are public. Use only fictional mail when refreshing them. After changing `web/static/root/icon.svg`, regenerate the checked-in artwork with `uv run scripts/pwa-icons.py`, then rebuild with `make build`.

### Out-of-band login recovery

**Do not rely solely on receiving login magic links inside a Letterbox instance you are locked out of:**
1. After signing in the first time, open **Account** (`/account`) and register at least **two passkeys** (e.g., laptop + phone or hardware security key).
2. Because Letterbox connects to your upstream IMAP/SMTP server passively, you can always read a login magic link directly in your mail provider's webmail or a standard IMAP client if you lose every passkey.
3. If `APP_SMTP_URL` is unset, Letterbox logs login links to stdout/journald (`journalctl -u letterbox`) so an SSH/host admin can always recover access.

---

## 2. Running with a single binary + systemd

```bash
# Build static binary + web assets
make build

# Install binary & assets
sudo install -m 0755 bin/app /usr/local/bin/letterbox
sudo mkdir -p /usr/local/share/letterbox /etc/letterbox
sudo cp -r web/dist /usr/local/share/letterbox/dist

# Create /etc/letterbox/env (chmod 0600, owned by root)
# Set APP_ENV=prod, APP_PUBLIC_URL, APP_WEB_DIR=/usr/local/share/letterbox/dist,
# LETTERBOX_SECRET_KEY, LETTERBOX_OWNER_EMAIL, APP_SMTP_URL, APP_MAIL_FROM.

sudo cp deploy/letterbox.service /etc/systemd/system/letterbox.service
sudo systemctl daemon-reload
sudo systemctl enable --now letterbox
```

Reverse-proxy `127.0.0.1:8080` behind TLS (for example, Caddy: `reverse_proxy 127.0.0.1:8080`). Remember to disable proxy response buffering on `/mail/stream` if using nginx (`proxy_buffering off;`) so SSE updates arrive immediately.

---

## 3. Running with Docker

```bash
export APP_PUBLIC_URL="https://mail.example.com"
export LETTERBOX_OWNER_EMAIL="you@example.com"
export LETTERBOX_SECRET_KEY="$(openssl rand -hex 32)"

docker compose -f deploy/docker-compose.yml up -d --build
```

---

## 4. Data layout, deletion semantics, and backup / restore

Inside `APP_DATA_DIR`:

- `durable.db` — owner configuration, Areas, address rules & sparse overrides, sender decisions, Later/Reading workflow overrides, drafts, outbound queue, remote mutation queue, identity ledger. **Back up.**
- `secrets.db` — AES-256-GCM encrypted IMAP/SMTP credentials. **Back up** (keep `LETTERBOX_SECRET_KEY` separately).
- `state.db` — authentication users, passkeys, sessions. **Back up.**
- `blobs/` — content-addressed raw `.eml` messages, attachments, and frozen outbound MIME. **Back up.**
- `mailcache.db` — synced metadata + FTS5 search index. **Rebuildable; excluded from backups.**

### Mail pipeline upgrades and recovery

Back up before upgrading. Stop the old process before starting the new one: run only one outbound worker against a data directory. SQLite migrations run on startup. Previously merged copies (e.g. sending to your own alias) are invalidated locally and fetched separately at the next IMAP sync. To reapply an alias to older cached mail, save the address again in **Your addresses**.

- **Delivery unconfirmed:** Letterbox could not establish whether SMTP accepted the message, including when the process stopped during delivery. It will not resubmit automatically. Confirm with the recipient before sending another copy.
- **Sent copy pending:** SMTP already accepted the message. Only saving to the IMAP Sent folder is retried, with backoff. The client checks the original Message-ID in Sent first. Do not resend the message to fix the missing copy.
- **Archive support:** The server must support MOVE or UIDPLUS. Letterbox refuses a mailbox-wide EXPUNGE, which could delete other mail marked for deletion by another client.

### Alias folders

After upgrading the image with the existing data volume and secret key, open **Setup → Connected mailboxes**. Under the receiving mailbox choose **Enable alias folders**. The control appears after saving a wildcard (`*@mail.example.com`) or plus-tag (`mail+*@example.com`) rule for that account. No reconnect, DNS change, IMAP subscription or manual move is required. Existing accounts stay opted out until enabled.

- Letterbox checks personal top-level folders and direct children of INBOX, including unsubscribed folders. It reads selected delivery headers before downloading matching messages. System folders and deeper trees are excluded. For a folder called `shop`, only deliveries matching the corresponding `shop@mail.example.com` or `mail+shop@example.com` candidate are automatically imported.
- Use **Review folders** to inspect unmatched counts, ignore a folder, or bind a folder for deliveries with no identifiable recipient. Binding is not sending permission and requires reply confirmation. Turning off alias discovery hides those copies locally; it doesn't delete server mail.
- **Sync now** requests a fresh check. Refresh Setup to see the separate folder check time and any failures. The worker normally checks for new folders about every 30 seconds. History is processed newest first in batches. Servers without LIST-STATUS rotate through individual STATUS requests; large accounts or slow providers can take longer.
- To verify a Docker upgrade, check an existing delivery, send to a new alias twice without manual sync, and verify that Archive → Restore returns a copy to its original folder in another client. If the folder disappeared or was replaced, explicitly choose **Restore to INBOX instead**. Never disconnect the mailbox to force a rescan.

### Upstream safety & deletion semantics

- **Passive on arrival:** Letterbox never moves incoming mail out of upstream `INBOX` automatically (`Reading`, `Receipts`, `Later`, `New senders`, and `Mute address` are local durable state).
- **Explicit writeback only:** Only Read/Unread, Archive/Unarchive (original INBOX or alias folder ↔ Archive), and Sent IMAP `APPEND` write back to IMAP. `Trash`, `Spam`, `Junk`, and `Deleted*` folders are hard-blocked against automatic purge targets.
- **Disconnecting a mailbox:** Clicking **Remove** on an account in `/setup` stops its sync worker, deletes its local durable rows, encrypted credential, cached mail, and unreferenced blobs—it **never** deletes mail on your IMAP server.
- **Blob garbage collection:** Runs automatically every hour (`15m` grace window) or on demand via `letterbox gc [--now]`.

### Hot backup & verified restore

The binary includes hot SQLite `VACUUM INTO` backup and checksum-verified restore subcommands:

```bash
# Consistent live backup (safe while Letterbox is running)
APP_DATA_DIR=/var/lib/letterbox LETTERBOX_SECRET_KEY=... letterbox backup /backups/letterbox-2026-04-18

# Stop service, restore (verifies SHA-256 manifest before touching data dir), restart
sudo systemctl stop letterbox
APP_DATA_DIR=/var/lib/letterbox letterbox restore /backups/letterbox-2026-04-18
sudo systemctl start letterbox
```

Run the automated end-to-end backup/wipe/restore verification script at any time:

```bash
make build
./scripts/verify-backup-restore.sh
```

---

## 5. Measured resource footprint

Measured on `darwin/arm64` via `go test -race -v -run TestM4SQLiteAndMemoryFootprint ./internal/mail/storage/...` with **2,000 messages across 2 accounts** (full SQLite + FTS5 index):

| Metric | Measured value |
| --- | --- |
| Static binary (`bin/app`) | ~28 MB (CGO-free, includes SQLite + embedded NATS) |
| `mailcache.db` (2,000 msgs + FTS5) | 1.78 MB (~0.9 KB/msg metadata + search index) |
| `durable.db` | 4 KB – 64 KB |
| Inbox list query | ~14 ms |
| FTS5 full-text search query | ~4.5 ms |
| Live Go heap after GC | < 1 MB idle (~15–35 MB total RSS with embedded NATS + active IMAP IDLE workers) |
