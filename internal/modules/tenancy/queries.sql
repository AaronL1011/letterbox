-- name: GetTenant :one
SELECT id, name, version FROM tenancy_tenants WHERE id = ?;

-- name: InsertTenant :exec
INSERT INTO tenancy_tenants (id, name, created_at, version) VALUES (?, ?, ?, ?);

-- name: RenameTenant :exec
UPDATE tenancy_tenants SET name = ?, version = ? WHERE id = ?;

-- name: BumpTenant :exec
UPDATE tenancy_tenants SET version = ? WHERE id = ?;

-- name: GetMember :one
SELECT role FROM tenancy_members WHERE tenant_id = ? AND actor = ?;

-- name: ListMembers :many
SELECT actor, role, joined_at FROM tenancy_members WHERE tenant_id = ? ORDER BY joined_at, actor;

-- name: CountOwners :one
SELECT count(*) FROM tenancy_members WHERE tenant_id = ? AND role = 'owner';

-- name: ListMemberships :many
SELECT t.id, t.name, m.role FROM tenancy_members m
JOIN tenancy_tenants t ON t.id = m.tenant_id
WHERE m.actor = ? ORDER BY t.name, t.id;

-- name: InsertMember :exec
INSERT INTO tenancy_members (tenant_id, actor, role, joined_at) VALUES (?, ?, ?, ?);

-- name: SetMemberRole :exec
UPDATE tenancy_members SET role = ? WHERE tenant_id = ? AND actor = ?;

-- name: DeleteMember :exec
DELETE FROM tenancy_members WHERE tenant_id = ? AND actor = ?;

-- name: GetInvite :one
SELECT i.id, i.tenant_id, i.email, i.role, i.invited_by, i.expires_at, t.name AS tenant_name
FROM tenancy_invites i JOIN tenancy_tenants t ON t.id = i.tenant_id
WHERE i.id = ?;

-- name: ListInvites :many
SELECT id, email, role, invited_by, expires_at FROM tenancy_invites
WHERE tenant_id = ? AND expires_at > ? ORDER BY created_at, id;

-- name: PendingInviteFor :one
SELECT id FROM tenancy_invites WHERE tenant_id = ? AND email = ? AND expires_at > ? LIMIT 1;

-- name: ListInvitesForEmail :many
SELECT i.id, i.tenant_id, i.role, t.name AS tenant_name
FROM tenancy_invites i JOIN tenancy_tenants t ON t.id = i.tenant_id
WHERE i.email = ? AND i.expires_at > ? ORDER BY i.created_at, i.id;

-- name: InsertInvite :exec
INSERT INTO tenancy_invites (id, tenant_id, email, role, invited_by, created_at, expires_at)
VALUES (?, ?, ?, ?, ?, ?, ?);

-- name: DeleteInvite :exec
DELETE FROM tenancy_invites WHERE id = ?;
