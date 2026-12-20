CREATE TABLE IF NOT EXISTS cache_revisions (
	owner_id   TEXT PRIMARY KEY,
	revision   INTEGER NOT NULL DEFAULT 0,
	updated_at TEXT NOT NULL
) STRICT;

CREATE TABLE IF NOT EXISTS mailboxes (
	id             TEXT PRIMARY KEY,
	owner_id       TEXT NOT NULL,
	account_id     TEXT NOT NULL,
	name           TEXT NOT NULL,
	special_use    TEXT NOT NULL DEFAULT '',
	uidvalidity    INTEGER NOT NULL DEFAULT 0,
	highest_modseq INTEGER NOT NULL DEFAULT 0,
	last_uid       INTEGER NOT NULL DEFAULT 0,
	updated_at     TEXT NOT NULL
) STRICT;
CREATE UNIQUE INDEX IF NOT EXISTS idx_mailboxes_unique ON mailboxes(owner_id, account_id, name);

CREATE TABLE IF NOT EXISTS messages (
	local_msg_id           TEXT PRIMARY KEY,
	owner_id               TEXT NOT NULL,
	account_id             TEXT NOT NULL,
	conversation_id        TEXT NOT NULL DEFAULT '',
	rfc_message_id         TEXT NOT NULL DEFAULT '',
	in_reply_to            TEXT NOT NULL DEFAULT '',
	sender_name            TEXT NOT NULL DEFAULT '',
	sender_email           TEXT NOT NULL DEFAULT '',
	delivered_to           TEXT NOT NULL DEFAULT '',
	attribution_confidence TEXT NOT NULL DEFAULT 'ambiguous', -- verified_envelope | header_inferred | ambiguous
	matched_rule_id        TEXT NOT NULL DEFAULT '',
	area_id                TEXT NOT NULL DEFAULT '',
	view                   TEXT NOT NULL DEFAULT 'inbox',
	subject                TEXT NOT NULL DEFAULT '',
	preview                TEXT NOT NULL DEFAULT '',
	body_text              TEXT NOT NULL DEFAULT '',
	sanitized_html         TEXT NOT NULL DEFAULT '',
	blocked_remote_images  INTEGER NOT NULL DEFAULT 0,
	raw_blob_key           TEXT NOT NULL DEFAULT '',
	has_attachments        INTEGER NOT NULL DEFAULT 0,
	unread                 INTEGER NOT NULL DEFAULT 0,
	is_sent                INTEGER NOT NULL DEFAULT 0,
	received_at            TEXT NOT NULL
);
CREATE INDEX IF NOT EXISTS idx_messages_owner_view ON messages(owner_id, view, received_at DESC);
CREATE INDEX IF NOT EXISTS idx_messages_owner_area ON messages(owner_id, area_id, view, received_at DESC);
CREATE INDEX IF NOT EXISTS idx_messages_conversation ON messages(owner_id, conversation_id, received_at ASC);

CREATE TABLE IF NOT EXISTS message_memberships (
	owner_id     TEXT NOT NULL,
	account_id   TEXT NOT NULL,
	mailbox_id   TEXT NOT NULL,
	uidvalidity  INTEGER NOT NULL,
	uid          INTEGER NOT NULL,
	local_msg_id TEXT NOT NULL,
	flags_json   TEXT NOT NULL DEFAULT '[]',
	PRIMARY KEY (owner_id, account_id, mailbox_id, uidvalidity, uid)
) STRICT;
CREATE INDEX IF NOT EXISTS idx_memberships_local ON message_memberships(local_msg_id);

CREATE VIRTUAL TABLE IF NOT EXISTS messages_fts USING fts5(
	subject,
	sender_name,
	sender_email,
	delivered_to,
	body_text,
	content='messages',
	content_rowid='rowid',
	tokenize='unicode61 remove_diacritics 2'
);

CREATE TRIGGER IF NOT EXISTS messages_ai AFTER INSERT ON messages BEGIN
	INSERT INTO messages_fts(rowid, subject, sender_name, sender_email, delivered_to, body_text)
	VALUES (new.rowid, new.subject, new.sender_name, new.sender_email, new.delivered_to, new.body_text);
END;

CREATE TRIGGER IF NOT EXISTS messages_ad AFTER DELETE ON messages BEGIN
	INSERT INTO messages_fts(messages_fts, rowid, subject, sender_name, sender_email, delivered_to, body_text)
	VALUES ('delete', old.rowid, old.subject, old.sender_name, old.sender_email, old.delivered_to, old.body_text);
END;

CREATE TRIGGER IF NOT EXISTS messages_au AFTER UPDATE ON messages BEGIN
	INSERT INTO messages_fts(messages_fts, rowid, subject, sender_name, sender_email, delivered_to, body_text)
	VALUES ('delete', old.rowid, old.subject, old.sender_name, old.sender_email, old.delivered_to, old.body_text);
	INSERT INTO messages_fts(rowid, subject, sender_name, sender_email, delivered_to, body_text)
	VALUES (new.rowid, new.subject, new.sender_name, new.sender_email, new.delivered_to, new.body_text);
END;
