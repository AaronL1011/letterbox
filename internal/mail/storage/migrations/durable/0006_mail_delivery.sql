-- Legacy queued operations have no local draft snapshot and use MIME recovery.
ALTER TABLE outbound_operations ADD COLUMN draft_snapshot TEXT NOT NULL DEFAULT '';
ALTER TABLE outbound_operations ADD COLUMN append_attempts INTEGER NOT NULL DEFAULT 0;
ALTER TABLE outbound_operations ADD COLUMN append_after INTEGER NOT NULL DEFAULT 0;
CREATE INDEX idx_append_due ON outbound_operations(append_after)
    WHERE status = 'sent' AND sent_append_state IN ('pending','failed');

-- Pending IMAP actions describe the latest desired state of two independent
-- properties: location and read flag. Remove older intents, including retries.
DELETE FROM remote_mutations WHERE status = 'pending'
  AND op IN ('archive','unarchive','mark_read','mark_unread')
  AND rowid NOT IN (
    SELECT MAX(rowid) FROM remote_mutations WHERE status = 'pending'
      AND op IN ('archive','unarchive','mark_read','mark_unread')
      GROUP BY owner_id, account_id, local_msg_id, op IN ('archive','unarchive')
  );
CREATE INDEX idx_mutation_message ON remote_mutations(account_id, local_msg_id) WHERE status = 'pending';
