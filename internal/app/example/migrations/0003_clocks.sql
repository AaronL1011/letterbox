-- Per-field write clocks (internal/platform/hlc) for last-writer-wins merges: an
-- offline change synced late loses to a later one on the same field, and doesn't
-- touch the others. '' sorts first: notes from before clocks lose to any new write.
ALTER TABLE example_notes ADD COLUMN title_clock TEXT NOT NULL DEFAULT '';
ALTER TABLE example_notes ADD COLUMN done_clock  TEXT NOT NULL DEFAULT '';
ALTER TABLE example_notes ADD COLUMN rank_clock  TEXT NOT NULL DEFAULT '';
