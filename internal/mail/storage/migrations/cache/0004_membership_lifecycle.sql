-- Only remove a cached message after its last physical copy goes away.
-- The durable ledger and workflow intent survive for a subsequent move/reset.
CREATE TRIGGER memberships_prune AFTER DELETE ON message_memberships
WHEN NOT EXISTS (SELECT 1 FROM message_memberships WHERE local_msg_id = OLD.local_msg_id)
BEGIN
    DELETE FROM message_attachments WHERE local_msg_id = OLD.local_msg_id AND owner_id = OLD.owner_id;
    DELETE FROM messages WHERE local_msg_id = OLD.local_msg_id AND owner_id = OLD.owner_id;
END;

-- Old versions merged distinct live copies by Message-ID. Re-fetch those
-- copies on the next scan, including their individual headers and flags.
DELETE FROM message_memberships WHERE local_msg_id IN (
    SELECT local_msg_id FROM message_memberships GROUP BY local_msg_id HAVING COUNT(*) > 1
);
