-- One worker owns this rebuildable LIST snapshot and its scan checkpoints.
CREATE TABLE alias_scans (
    owner_id TEXT NOT NULL,
    account_id TEXT NOT NULL,
    snapshot TEXT NOT NULL,
    PRIMARY KEY (owner_id, account_id)
) STRICT;
