-- An address is remembered per sending account so disconnect removes its history.
CREATE TABLE recipient_history (
    owner_id TEXT NOT NULL,
    account_id TEXT NOT NULL,
    email TEXT NOT NULL,
    name TEXT NOT NULL DEFAULT '',
    name_key TEXT NOT NULL DEFAULT '',
    name_at INTEGER NOT NULL DEFAULT 0,
    last_used INTEGER NOT NULL,
    visible INTEGER NOT NULL DEFAULT 0,
    PRIMARY KEY(owner_id, account_id, email)
) STRICT;
CREATE INDEX recipient_history_recent ON recipient_history(owner_id, last_used DESC, email);

-- Pre-upgrade envelope lists include Bcc. Keep them searchable, but only show
-- a recipient on empty focus after a known visible To/Cc delivery.
INSERT INTO recipient_history(owner_id, account_id, email, last_used)
SELECT o.owner_id, o.account_id, lower(trim(r.value)), max(coalesce(unixepoch(o.created_at),0))
FROM outbound_operations o, json_each(CASE WHEN json_valid(o.rcpt_json) THEN o.rcpt_json ELSE '[]' END) r
WHERE o.status='sent' AND r.type='text' AND instr(r.value,'@')>1
GROUP BY o.owner_id, o.account_id, lower(trim(r.value));
