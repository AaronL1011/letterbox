-- name: ListNotes :many
SELECT id, title, done, rank, version, title_clock, done_clock, rank_clock, attachment FROM example_notes
WHERE tenant = ? ORDER BY rank, id;

-- name: GetNote :one
SELECT id, title, done, rank, version, title_clock, done_clock, rank_clock, attachment FROM example_notes
WHERE tenant = ? AND id = ?;

-- name: ListDoneNotes :many
SELECT id, version FROM example_notes
WHERE tenant = ? AND done = 1 ORDER BY id;

-- name: LastRank :one
SELECT CAST(coalesce(max(rank), '') AS TEXT) FROM example_notes WHERE tenant = ?;

-- name: SearchNotes :many
SELECT id, title FROM example_notes
WHERE tenant = ? AND instr(lower(title), lower(sqlc.arg(query))) > 0 ORDER BY rank, id LIMIT 8;

-- name: InsertNote :exec
INSERT INTO example_notes (tenant, id, title, done, rank, version, created_at, updated_at,
                           title_clock, done_clock, rank_clock)
VALUES (?, ?, ?, 0, ?, ?, ?, ?, sqlc.arg(clock), sqlc.arg(clock), sqlc.arg(clock));

-- name: RenameNote :exec
UPDATE example_notes
SET title = sqlc.arg(title), title_clock = max(title_clock, CAST(sqlc.arg(clock) AS TEXT)),
    version = sqlc.arg(version), updated_at = sqlc.arg(updated_at)
WHERE tenant = sqlc.arg(tenant) AND id = sqlc.arg(id);

-- name: SetNoteDone :exec
UPDATE example_notes
SET done = sqlc.arg(done), done_clock = max(done_clock, CAST(sqlc.arg(clock) AS TEXT)),
    version = sqlc.arg(version), updated_at = sqlc.arg(updated_at)
WHERE tenant = sqlc.arg(tenant) AND id = sqlc.arg(id);

-- name: SetNoteRank :exec
UPDATE example_notes
SET rank = sqlc.arg(rank), rank_clock = max(rank_clock, CAST(sqlc.arg(clock) AS TEXT)),
    version = sqlc.arg(version), updated_at = sqlc.arg(updated_at)
WHERE tenant = sqlc.arg(tenant) AND id = sqlc.arg(id);

-- name: AttachToNote :exec
UPDATE example_notes
SET attachment = sqlc.arg(attachment), version = sqlc.arg(version), updated_at = sqlc.arg(updated_at)
WHERE tenant = sqlc.arg(tenant) AND id = sqlc.arg(id);

-- name: DeleteNote :exec
DELETE FROM example_notes WHERE tenant = ? AND id = ?;
