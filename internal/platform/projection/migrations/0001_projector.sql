-- The projector's position in the event log. It's advanced in the same transaction
-- as the read-model writes, so each event applies exactly once.
CREATE TABLE _projector (
    id  INTEGER PRIMARY KEY CHECK (id = 1),
    seq INTEGER NOT NULL
) STRICT;
INSERT INTO _projector (id, seq) VALUES (1, 0);

-- Committed actions, for idempotent retries: same key, same result.
CREATE TABLE _actions (
    tenant    TEXT NOT NULL,
    action_id TEXT NOT NULL,
    seq       INTEGER NOT NULL,
    PRIMARY KEY (tenant, action_id)
) STRICT, WITHOUT ROWID;
