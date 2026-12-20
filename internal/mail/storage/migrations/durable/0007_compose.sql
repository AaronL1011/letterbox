ALTER TABLE drafts ADD COLUMN editor TEXT NOT NULL DEFAULT '{}';
-- A late initial autosave must not resurrect a discarded or submitted draft.
CREATE TABLE closed_drafts (
    owner_id TEXT NOT NULL, id TEXT NOT NULL, revision INTEGER NOT NULL,
    PRIMARY KEY (owner_id, id)
);
CREATE TABLE editor_files (
    id TEXT PRIMARY KEY, owner_id TEXT NOT NULL, filename TEXT NOT NULL,
    media_type TEXT NOT NULL, size_bytes INTEGER NOT NULL, blob_key TEXT NOT NULL,
    staged_until INTEGER NOT NULL
);
CREATE INDEX editor_files_expiry ON editor_files(staged_until);
