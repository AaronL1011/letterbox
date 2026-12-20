-- Read model for tenancy. Every tenancy event is on the tenant's own aggregate, so
-- version orders all membership changes in a tenant (and guards its invariants).
CREATE TABLE tenancy_tenants (
    id         TEXT    NOT NULL PRIMARY KEY,
    name       TEXT    NOT NULL,
    created_at TEXT    NOT NULL,
    version    INTEGER NOT NULL
) STRICT, WITHOUT ROWID;

CREATE TABLE tenancy_members (
    tenant_id TEXT NOT NULL,
    actor     TEXT NOT NULL,
    role      TEXT NOT NULL,
    joined_at TEXT NOT NULL,
    PRIMARY KEY (tenant_id, actor)
) STRICT, WITHOUT ROWID;
CREATE INDEX tenancy_members_actor ON tenancy_members (actor);

CREATE TABLE tenancy_invites (
    id         TEXT NOT NULL PRIMARY KEY,
    tenant_id  TEXT NOT NULL,
    email      TEXT NOT NULL,
    role       TEXT NOT NULL,
    invited_by TEXT NOT NULL,
    created_at TEXT NOT NULL,
    expires_at TEXT NOT NULL -- RFC 3339 UTC, second precision: compares as text
) STRICT, WITHOUT ROWID;
CREATE INDEX tenancy_invites_tenant ON tenancy_invites (tenant_id);
CREATE INDEX tenancy_invites_email ON tenancy_invites (email);
