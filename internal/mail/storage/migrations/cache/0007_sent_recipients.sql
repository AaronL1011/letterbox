-- Keep the migration backlog separate so recording progress doesn't rebuild FTS.
CREATE TABLE pending_sent_recipients (
    owner_id TEXT NOT NULL,
    local_msg_id TEXT NOT NULL REFERENCES messages(local_msg_id) ON DELETE CASCADE,
    PRIMARY KEY(owner_id, local_msg_id)
) STRICT;
INSERT INTO pending_sent_recipients SELECT owner_id, local_msg_id FROM messages WHERE is_sent=1;
CREATE TRIGGER sent_recipients_insert AFTER INSERT ON messages WHEN new.is_sent=1 BEGIN
    INSERT OR IGNORE INTO pending_sent_recipients VALUES(new.owner_id, new.local_msg_id);
END;
CREATE TRIGGER sent_recipients_change AFTER UPDATE OF to_header, cc_header, is_sent ON messages
WHEN new.is_sent=1 AND (old.is_sent=0 OR old.to_header!=new.to_header OR old.cc_header!=new.cc_header) BEGIN
    INSERT OR IGNORE INTO pending_sent_recipients VALUES(new.owner_id, new.local_msg_id);
END;
