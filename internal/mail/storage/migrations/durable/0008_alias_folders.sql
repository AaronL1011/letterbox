-- Opt-in is per receiving mailbox. The empty name holds the account switch;
-- other rows are owner-selected exceptions, never auto-generated rules.
CREATE TABLE alias_preferences (
    owner_id TEXT NOT NULL,
    account_id TEXT NOT NULL,
    name TEXT NOT NULL,
    choice TEXT NOT NULL,
    revision INTEGER NOT NULL DEFAULT 1,
    PRIMARY KEY (owner_id, account_id, name)
) STRICT;

-- The identity ledger follows a moved message, so keep its origin separately.
CREATE TABLE alias_returns (
    owner_id TEXT NOT NULL,
    account_id TEXT NOT NULL,
    local_msg_id TEXT NOT NULL,
    name TEXT NOT NULL,
    uidvalidity INTEGER NOT NULL,
    PRIMARY KEY (owner_id, account_id, local_msg_id)
) STRICT;
