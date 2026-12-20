-- A note's attached file (blob.File as JSON; '' for none). The bytes are in the
-- file store, by hash; this only names them.
ALTER TABLE example_notes ADD COLUMN attachment TEXT NOT NULL DEFAULT '';
