#!/usr/bin/env bash
# Verifies Letterbox's end-to-end backup -> wipe -> restore -> gc -> boot flow
# against the compiled single static binary (bin/app).
set -euo pipefail

ROOT="$(cd "$(dirname "$0")/.." && pwd)"
BIN="${LETTERBOX_BIN:-$ROOT/bin/app}"

if [[ ! -x "$BIN" ]]; then
  echo "error: binary not found at $BIN (run 'make build' first)" >&2
  exit 1
fi

TMP="$(mktemp -d /tmp/letterbox-backup-verify.XXXXXX)"
trap 'kill "${SRV_PID:-}" 2>/dev/null || true; rm -rf "$TMP"' EXIT

DATA="$TMP/data"
BACKUP="$TMP/backup"
PORT="${VERIFY_PORT:-18098}"
SECRET_KEY="$(openssl rand -hex 32)"

export APP_ENV=prod
export APP_ADDR="127.0.0.1:${PORT}"
export APP_PUBLIC_URL="http://127.0.0.1:${PORT}"
export APP_DATA_DIR="$DATA"
export APP_WEB_DIR="$ROOT/web/dist"
export LETTERBOX_SECRET_KEY="$SECRET_KEY"
export LETTERBOX_OWNER_EMAIL="mail@aaronlewis.online"

echo "1. Booting fresh Letterbox instance to initialize databases..."
"$BIN" >"$TMP/srv1.log" 2>&1 &
SRV_PID=$!
for _ in $(seq 1 40); do
  if curl -sf "http://127.0.0.1:${PORT}/readyz" >/dev/null; then
    break
  fi
  sleep 0.15
done
curl -sf "http://127.0.0.1:${PORT}/readyz" >/dev/null
kill "$SRV_PID"; wait "$SRV_PID" 2>/dev/null || true; unset SRV_PID

echo "2. Seeding durable state (2 accounts, areas, address rules, draft, Later override) + live & orphan blobs..."
sqlite3 "$DATA/durable.db" <<'SQL'
INSERT INTO areas (id, owner_id, name, sort_order, created_at, updated_at) VALUES
  ('area-p', 'owner-v', 'Personal', 0, '2026-04-18T00:00:00Z', '2026-04-18T00:00:00Z'),
  ('area-w', 'owner-v', 'Work',     1, '2026-04-18T00:00:00Z', '2026-04-18T00:00:00Z');
INSERT INTO accounts (id, owner_id, name, primary_email, username, imap_host, imap_port, imap_tls, smtp_host, smtp_port, smtp_tls, secret_ref, status, created_at, updated_at) VALUES
  ('acc-1', 'owner-v', 'Personal', 'mail@aaronlewis.online', 'mail@aaronlewis.online', 'imap.migadu.com', 993, 'tls', 'smtp.migadu.com', 465, 'tls', 'sec-1', 'paused', '2026-04-18T00:00:00Z', '2026-04-18T00:00:00Z'),
  ('acc-2', 'owner-v', 'Work',     'work@aaronlewis.online', 'work@aaronlewis.online', 'imap.migadu.com', 993, 'tls', 'smtp.migadu.com', 465, 'tls', 'sec-2', 'paused', '2026-04-18T00:00:00Z', '2026-04-18T00:00:00Z');
INSERT INTO address_rules (id, owner_id, account_id, match_kind, pattern, is_override, friendly_name, area_id, default_destination, suppress_inbox, screen_new_senders, send_policy, created_at, updated_at) VALUES
  ('r-wild', 'owner-v', 'acc-1', 'wildcard_domain', '*@mail.aaronlewis.online', 0, 'One-off', 'area-p', 'inbox', 0, 1, 'via_mailbox', '2026-04-18T00:00:00Z', '2026-04-18T00:00:00Z'),
  ('r-mute', 'owner-v', 'acc-1', 'exact', 'noisy@mail.aaronlewis.online', 1, 'Noisy', 'area-p', 'archive', 1, 0, 'disabled', '2026-04-18T00:00:00Z', '2026-04-18T00:00:00Z');
INSERT INTO drafts (id, owner_id, account_id, from_address, to_json, subject, body_text, updated_at) VALUES
  ('dr-1', 'owner-v', 'acc-1', 'mail@aaronlewis.online', '["nina@example.org"]', 'Backup check', 'Still here after restore!', '2026-04-18T00:00:00Z');
INSERT INTO workflow_overrides (owner_id, local_msg_id, view, defer_until, defer_label, updated_at) VALUES
  ('owner-v', 'msg-later-1', 'later', '2099-04-19T08:00:00Z', 'Tomorrow morning', '2026-04-18T00:00:00Z');
SQL

# Seed one live outbound blob and one orphaned blob on disk.
LIVE_HASH="$(printf 'From: mail@aaronlewis.online\r\n\r\nLive outbound' | shasum -a 256 | awk '{print $1}')"
ORPHAN_HASH="$(printf 'orphaned junk blob' | shasum -a 256 | awk '{print $1}')"
mkdir -p "$DATA/blobs/owner-v/${LIVE_HASH:0:2}" "$DATA/blobs/owner-v/${ORPHAN_HASH:0:2}"
printf 'From: mail@aaronlewis.online\r\n\r\nLive outbound' > "$DATA/blobs/owner-v/${LIVE_HASH:0:2}/${LIVE_HASH}"
printf 'message/rfc822' > "$DATA/blobs/owner-v/${LIVE_HASH:0:2}/${LIVE_HASH}.type"
printf 'orphaned junk blob' > "$DATA/blobs/owner-v/${ORPHAN_HASH:0:2}/${ORPHAN_HASH}"
printf 'application/octet-stream' > "$DATA/blobs/owner-v/${ORPHAN_HASH:0:2}/${ORPHAN_HASH}.type"
sqlite3 "$DATA/durable.db" "INSERT INTO outbound_operations (id, owner_id, account_id, from_address, rfc_message_id, rcpt_json, mime_blob_key, status, send_after, sent_append_state, created_at, updated_at) VALUES ('out-1', 'owner-v', 'acc-1', 'mail@aaronlewis.online', '<verify-out@aaronlewis.online>', '[\"nina@example.org\"]', '${LIVE_HASH}', 'queued', '2099-01-01T00:00:00Z', 'pending', '2026-04-18T00:00:00Z', '2026-04-18T00:00:00Z');"

echo "3. Running blob GC (--now) before backup..."
GC_OUT="$("$BIN" gc --now)"
echo "$GC_OUT"
test ! -f "$DATA/blobs/owner-v/${ORPHAN_HASH:0:2}/${ORPHAN_HASH}"
test -f "$DATA/blobs/owner-v/${LIVE_HASH:0:2}/${LIVE_HASH}"

echo "4. Taking verified hot backup -> $BACKUP..."
"$BIN" backup "$BACKUP" >/dev/null
test -f "$BACKUP/manifest.json"
test -f "$BACKUP/durable.db"
test -f "$BACKUP/secrets.db"
test ! -f "$BACKUP/mailcache.db"
test ! -f "$BACKUP/dev-secret.key"

echo "5. Wiping $DATA completely..."
rm -rf "$DATA"

echo "6. Restoring $BACKUP -> $DATA..."
"$BIN" restore "$BACKUP"

echo "7. Rebooting restored instance and verifying zero lost durable state..."
"$BIN" >"$TMP/srv2.log" 2>&1 &
SRV_PID=$!
for _ in $(seq 1 40); do
  if curl -sf "http://127.0.0.1:${PORT}/readyz" >/dev/null; then
    break
  fi
  sleep 0.15
done
curl -sf "http://127.0.0.1:${PORT}/readyz" >/dev/null
kill "$SRV_PID"; wait "$SRV_PID" 2>/dev/null || true; unset SRV_PID

ACCTS="$(sqlite3 "$DATA/durable.db" "SELECT COUNT(*) FROM accounts;")"
RULES="$(sqlite3 "$DATA/durable.db" "SELECT COUNT(*) FROM address_rules;")"
DRAFT="$(sqlite3 "$DATA/durable.db" "SELECT body_text FROM drafts WHERE id='dr-1';")"
LATER="$(sqlite3 "$DATA/durable.db" "SELECT defer_label FROM workflow_overrides WHERE local_msg_id='msg-later-1';")"
test "$ACCTS" = "2"
test "$RULES" = "2"
test "$DRAFT" = "Still here after restore!"
test "$LATER" = "Tomorrow morning"
test -f "$DATA/blobs/owner-v/${LIVE_HASH:0:2}/${LIVE_HASH}"
test -f "$DATA/mailcache.db"

echo "PASS: backup -> wipe -> restore -> gc -> reboot verified with zero lost state."
