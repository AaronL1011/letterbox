CREATE TABLE IF NOT EXISTS accounts (
	id               TEXT PRIMARY KEY,
	owner_id         TEXT NOT NULL,
	name             TEXT NOT NULL,
	primary_email    TEXT NOT NULL,
	imap_host        TEXT NOT NULL,
	imap_port        INTEGER NOT NULL DEFAULT 993,
	smtp_host        TEXT NOT NULL,
	smtp_port        INTEGER NOT NULL DEFAULT 465,
	secret_ref       TEXT NOT NULL,
	supports_idle    INTEGER NOT NULL DEFAULT 1,
	supports_move    INTEGER NOT NULL DEFAULT 1,
	append_sent      INTEGER NOT NULL DEFAULT 1,
	archive_mailbox  TEXT NOT NULL DEFAULT 'Archive',
	sent_mailbox     TEXT NOT NULL DEFAULT 'Sent',
	status           TEXT NOT NULL DEFAULT 'active',
	last_error       TEXT NOT NULL DEFAULT '',
	created_at       TEXT NOT NULL,
	updated_at       TEXT NOT NULL
) STRICT;
CREATE INDEX IF NOT EXISTS idx_accounts_owner ON accounts(owner_id);

CREATE TABLE IF NOT EXISTS areas (
	id                      TEXT PRIMARY KEY,
	owner_id                TEXT NOT NULL,
	name                    TEXT NOT NULL,
	sort_order              INTEGER NOT NULL DEFAULT 0,
	default_send_address_id TEXT NOT NULL DEFAULT '',
	created_at              TEXT NOT NULL,
	updated_at              TEXT NOT NULL
) STRICT;
CREATE INDEX IF NOT EXISTS idx_areas_owner ON areas(owner_id, sort_order);

CREATE TABLE IF NOT EXISTS address_rules (
	id                       TEXT PRIMARY KEY,
	owner_id                 TEXT NOT NULL,
	account_id               TEXT NOT NULL,
	match_kind               TEXT NOT NULL, -- exact | wildcard_domain | plus_tag
	pattern                  TEXT NOT NULL, -- e.g. dev@aaronlewis.online or *@mail.aaronlewis.online
	is_override              INTEGER NOT NULL DEFAULT 0,
	friendly_name            TEXT NOT NULL,
	area_id                  TEXT NOT NULL,
	default_destination      TEXT NOT NULL DEFAULT 'inbox', -- inbox | reading | receipts
	suppress_inbox           INTEGER NOT NULL DEFAULT 0,
	screen_new_senders       INTEGER NOT NULL DEFAULT 0,
	send_policy              TEXT NOT NULL DEFAULT 'disabled', -- disabled | via_mailbox | via_identity
	send_secret_ref          TEXT NOT NULL DEFAULT '',
	fallback_send_address_id TEXT NOT NULL DEFAULT '',
	signature                TEXT NOT NULL DEFAULT '',
	created_at               TEXT NOT NULL,
	updated_at               TEXT NOT NULL
) STRICT;
CREATE UNIQUE INDEX IF NOT EXISTS idx_address_rules_unique ON address_rules(owner_id, account_id, match_kind, pattern);
CREATE INDEX IF NOT EXISTS idx_address_rules_owner ON address_rules(owner_id, area_id);

CREATE TABLE IF NOT EXISTS sender_decisions (
	id            TEXT PRIMARY KEY,
	owner_id      TEXT NOT NULL,
	delivered_to  TEXT NOT NULL,
	sender_email  TEXT NOT NULL,
	destination   TEXT NOT NULL, -- inbox | reading | receipts | archive
	created_at    TEXT NOT NULL,
	updated_at    TEXT NOT NULL
) STRICT;
CREATE UNIQUE INDEX IF NOT EXISTS idx_sender_decisions_unique ON sender_decisions(owner_id, delivered_to, sender_email);

CREATE TABLE IF NOT EXISTS identity_ledger (
	local_msg_id   TEXT PRIMARY KEY,
	owner_id       TEXT NOT NULL,
	account_id     TEXT NOT NULL,
	rfc_message_id TEXT NOT NULL DEFAULT '',
	mailbox_name   TEXT NOT NULL,
	uidvalidity    INTEGER NOT NULL,
	uid            INTEGER NOT NULL,
	created_at     TEXT NOT NULL,
	updated_at     TEXT NOT NULL
) STRICT;
CREATE INDEX IF NOT EXISTS idx_identity_ledger_uid ON identity_ledger(owner_id, account_id, mailbox_name, uidvalidity, uid);
CREATE INDEX IF NOT EXISTS idx_identity_ledger_rfc ON identity_ledger(owner_id, account_id, rfc_message_id);

CREATE TABLE IF NOT EXISTS workflow_overrides (
	local_msg_id        TEXT PRIMARY KEY,
	owner_id            TEXT NOT NULL,
	view                TEXT NOT NULL DEFAULT 'inbox', -- inbox | reading | receipts | later | archive
	archived_at         TEXT NOT NULL DEFAULT '',
	defer_until         TEXT NOT NULL DEFAULT '',
	sender_review_state TEXT NOT NULL DEFAULT 'none', -- none | pending | accepted | declined
	updated_at          TEXT NOT NULL
) STRICT;
CREATE INDEX IF NOT EXISTS idx_workflow_owner_view ON workflow_overrides(owner_id, view);

CREATE TABLE IF NOT EXISTS drafts (
	id              TEXT PRIMARY KEY,
	owner_id        TEXT NOT NULL,
	account_id      TEXT NOT NULL DEFAULT '',
	from_address    TEXT NOT NULL DEFAULT '',
	to_json         TEXT NOT NULL DEFAULT '[]',
	cc_json         TEXT NOT NULL DEFAULT '[]',
	bcc_json        TEXT NOT NULL DEFAULT '[]',
	subject         TEXT NOT NULL DEFAULT '',
	body_text       TEXT NOT NULL DEFAULT '',
	reply_to_msg_id TEXT NOT NULL DEFAULT '',
	in_reply_to     TEXT NOT NULL DEFAULT '',
	references_hdr  TEXT NOT NULL DEFAULT '',
	revision        INTEGER NOT NULL DEFAULT 1,
	updated_at      TEXT NOT NULL
) STRICT;
CREATE INDEX IF NOT EXISTS idx_drafts_owner ON drafts(owner_id, updated_at DESC);

CREATE TABLE IF NOT EXISTS outbound_operations (
	id                TEXT PRIMARY KEY,
	owner_id          TEXT NOT NULL,
	draft_id          TEXT NOT NULL DEFAULT '',
	account_id        TEXT NOT NULL,
	from_address      TEXT NOT NULL,
	send_secret_ref   TEXT NOT NULL DEFAULT '',
	rfc_message_id    TEXT NOT NULL,
	mime_blob_key     TEXT NOT NULL,
	status            TEXT NOT NULL, -- queued | sending | sent | cancelled | failed | uncertain
	send_after        TEXT NOT NULL,
	sent_append_state TEXT NOT NULL DEFAULT 'pending', -- pending | done | skipped | failed
	last_error        TEXT NOT NULL DEFAULT '',
	created_at        TEXT NOT NULL,
	updated_at        TEXT NOT NULL
) STRICT;
CREATE INDEX IF NOT EXISTS idx_outbound_owner_status ON outbound_operations(owner_id, status, send_after);

CREATE TABLE IF NOT EXISTS remote_mutations (
	id            TEXT PRIMARY KEY,
	owner_id      TEXT NOT NULL,
	account_id    TEXT NOT NULL,
	local_msg_id  TEXT NOT NULL,
	op            TEXT NOT NULL, -- mark_read | mark_unread | archive | unarchive | append_sent
	payload_json  TEXT NOT NULL DEFAULT '{}',
	status        TEXT NOT NULL DEFAULT 'pending', -- pending | done | failed
	attempts      INTEGER NOT NULL DEFAULT 0,
	next_retry_at TEXT NOT NULL DEFAULT '',
	last_error    TEXT NOT NULL DEFAULT '',
	created_at    TEXT NOT NULL,
	updated_at    TEXT NOT NULL
) STRICT;
CREATE INDEX IF NOT EXISTS idx_remote_mutations_pending ON remote_mutations(status, next_retry_at);
