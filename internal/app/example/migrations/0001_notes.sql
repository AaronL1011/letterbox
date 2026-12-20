-- Read model for the example module. It's rebuilt from the event log at any time:
-- drop the table, reset the checkpoint, restart.
CREATE TABLE example_notes (
    tenant     TEXT    NOT NULL,
    id         TEXT    NOT NULL,
    title      TEXT    NOT NULL,
    done       INTEGER NOT NULL DEFAULT 0,
    version    INTEGER NOT NULL, -- log sequence of the note's last event (optimistic concurrency)
    created_at TEXT    NOT NULL,
    updated_at TEXT    NOT NULL,
    PRIMARY KEY (tenant, id)
) STRICT, WITHOUT ROWID;
