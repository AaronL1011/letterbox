ALTER TABLE messages ADD COLUMN to_header TEXT NOT NULL DEFAULT '';
ALTER TABLE messages ADD COLUMN cc_header TEXT NOT NULL DEFAULT '';
ALTER TABLE messages ADD COLUMN references_hdr TEXT NOT NULL DEFAULT '';
ALTER TABLE messages ADD COLUMN attribution_evidence TEXT NOT NULL DEFAULT '';
ALTER TABLE messages ADD COLUMN matched_rule_pattern TEXT NOT NULL DEFAULT '';

CREATE TABLE IF NOT EXISTS message_attachments (
	id           TEXT PRIMARY KEY,
	owner_id     TEXT NOT NULL,
	local_msg_id TEXT NOT NULL,
	filename     TEXT NOT NULL DEFAULT '',
	content_type TEXT NOT NULL DEFAULT 'application/octet-stream',
	content_id   TEXT NOT NULL DEFAULT '',
	is_inline    INTEGER NOT NULL DEFAULT 0,
	size_bytes   INTEGER NOT NULL DEFAULT 0,
	blob_key     TEXT NOT NULL
) STRICT;
CREATE INDEX IF NOT EXISTS idx_attachments_msg ON message_attachments(owner_id, local_msg_id);
CREATE INDEX IF NOT EXISTS idx_attachments_cid ON message_attachments(owner_id, local_msg_id, content_id);
