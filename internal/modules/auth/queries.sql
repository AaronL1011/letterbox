-- name: GetUser :one
SELECT id, email, name, version FROM auth_users WHERE id = ?;

-- name: GetUserByEmail :one
SELECT id, email, name, version FROM auth_users WHERE email = ?;

-- name: InsertUser :exec
INSERT INTO auth_users (id, email, name, created_at, version) VALUES (?, ?, ?, ?, ?);

-- name: RenameUser :exec
UPDATE auth_users SET name = ?, version = ? WHERE id = ?;

-- name: ListPasskeys :many
SELECT id, user_id, name, credential, created_at, last_used_at FROM auth_passkeys
WHERE user_id = ? ORDER BY created_at;

-- name: GetPasskey :one
SELECT id, user_id, name, credential, created_at, last_used_at FROM auth_passkeys WHERE id = ?;

-- name: InsertPasskey :exec
INSERT INTO auth_passkeys (id, user_id, name, credential, created_at) VALUES (?, ?, ?, ?, ?);

-- name: TouchPasskey :exec
UPDATE auth_passkeys SET credential = ?, last_used_at = ? WHERE id = ?;

-- name: DeletePasskey :exec
DELETE FROM auth_passkeys WHERE id = ?;

-- name: BumpUser :exec
UPDATE auth_users SET version = ? WHERE id = ?;
