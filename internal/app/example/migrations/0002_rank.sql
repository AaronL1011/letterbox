-- User order (see internal/platform/rank). Notes created before this migration have
-- no rank and sort first until moved.
ALTER TABLE example_notes ADD COLUMN rank TEXT NOT NULL DEFAULT '';
CREATE INDEX example_notes_order ON example_notes (tenant, rank, id);
