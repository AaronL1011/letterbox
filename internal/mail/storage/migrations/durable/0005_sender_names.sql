-- Public From names are opt-in. Never publish existing profile or rule labels.
CREATE TABLE sender_settings (
    owner_id TEXT PRIMARY KEY,
    default_name TEXT NOT NULL DEFAULT ''
);
ALTER TABLE address_rules ADD COLUMN sender_name TEXT NOT NULL DEFAULT '';
