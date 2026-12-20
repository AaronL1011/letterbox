-- Users and their passkeys. Rebuilt from the event log (tenant "system").
CREATE TABLE auth_users (
    id         TEXT    NOT NULL PRIMARY KEY,
    email      TEXT    NOT NULL UNIQUE,
    name       TEXT    NOT NULL DEFAULT '',
    created_at TEXT    NOT NULL,
    version    INTEGER NOT NULL
) STRICT, WITHOUT ROWID;

CREATE TABLE auth_passkeys (
    id           TEXT NOT NULL PRIMARY KEY, -- credential ID, base64url
    user_id      TEXT NOT NULL,
    name         TEXT NOT NULL,
    credential   TEXT NOT NULL,             -- the WebAuthn credential record (JSON)
    created_at   TEXT NOT NULL,
    last_used_at TEXT
) STRICT, WITHOUT ROWID;

CREATE INDEX auth_passkeys_user ON auth_passkeys (user_id);
