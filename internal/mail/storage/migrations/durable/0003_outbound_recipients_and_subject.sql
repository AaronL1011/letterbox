ALTER TABLE outbound_operations ADD COLUMN rcpt_json TEXT NOT NULL DEFAULT '[]';
ALTER TABLE outbound_operations ADD COLUMN to_display TEXT NOT NULL DEFAULT '';
ALTER TABLE outbound_operations ADD COLUMN subject TEXT NOT NULL DEFAULT '';
ALTER TABLE outbound_operations ADD COLUMN send_username TEXT NOT NULL DEFAULT '';
